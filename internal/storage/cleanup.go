package storage

import (
	"context"
	"fmt"
	"time"
)

const deleteBatchSize = 5000

// RetentionCutoff returns the UTC instant before which rows are eligible for deletion.
func RetentionCutoff(now time.Time, retentionDays int) time.Time {
	return now.UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour)
}

// RetentionCleanupOpts controls one retention cleanup run.
type RetentionCleanupOpts struct {
	RemovedEntriesBefore time.Time
	WebhookLogsBefore    time.Time
	// FilterMatchesBefore zero value skips filter_matches cleanup.
	FilterMatchesBefore time.Time
	// FeedPollLogBefore zero value skips feed_poll_log cleanup.
	FeedPollLogBefore time.Time
	// AuditLogBefore zero value skips audit_log cleanup.
	AuditLogBefore time.Time
	// DedupBefore drops feed_entry_dedup rows first seen before it, on top
	// of the per-feed entry_retention_days rule; zero skips it.
	DedupBefore time.Time
}

// RetentionCleanupResult reports how many rows were deleted per table.
type RetentionCleanupResult struct {
	RemovedEntries  int64
	WebhookLogs     int64
	FilterMatches   int64
	FeedPollLog     int64
	AuditLog        int64
	FeedEntries     int64
	FeedEntryDedup  int64
	ExpiredSessions int64
}

func (s *PostgresStore) RunRetentionCleanup(ctx context.Context, opts RetentionCleanupOpts) (RetentionCleanupResult, error) {
	var result RetentionCleanupResult
	now := time.Now().UTC()

	n, err := s.purgeRemovedEntries(ctx, opts.RemovedEntriesBefore.UTC())
	if err != nil {
		return result, fmt.Errorf("delete removed entries: %w", err)
	}
	result.RemovedEntries = n

	n, err = s.deleteInBatches(ctx, `
DELETE FROM webhook_logs
WHERE id IN (
  SELECT done.id FROM webhook_logs done
  WHERE done.created_at < $1 AND done.status NOT IN ('pending', 'failed')
    AND NOT EXISTS (SELECT 1 FROM webhook_logs active WHERE active.entry_id=done.entry_id AND active.status IN ('pending','failed'))
  LIMIT $2
)`, opts.WebhookLogsBefore.UTC(), deleteBatchSize)
	if err != nil {
		return result, fmt.Errorf("delete webhook logs: %w", err)
	}
	result.WebhookLogs = n

	if !opts.FilterMatchesBefore.IsZero() {
		n, err = s.deleteInBatches(ctx, `
DELETE FROM filter_matches
WHERE id IN (
  SELECT id FROM filter_matches
  WHERE matched_at < $1
  LIMIT $2
)`, opts.FilterMatchesBefore.UTC(), deleteBatchSize)
		if err != nil {
			return result, fmt.Errorf("delete filter matches: %w", err)
		}
		result.FilterMatches = n
	}

	// A feed's newest row is kept whatever its age: it is the feed's current
	// status and the poller relies on it staying there (recordPoll).
	if !opts.FeedPollLogBefore.IsZero() {
		n, err = s.deleteInBatches(ctx, `
DELETE FROM feed_poll_log
WHERE id IN (
  SELECT l.id FROM feed_poll_log l
  WHERE l.at < $1
    AND l.id <> (SELECT max(m.id) FROM feed_poll_log m WHERE m.feed_id = l.feed_id)
  LIMIT $2
)`, opts.FeedPollLogBefore.UTC(), deleteBatchSize)
		if err != nil {
			return result, fmt.Errorf("delete feed poll log: %w", err)
		}
		result.FeedPollLog = n
	}

	if !opts.AuditLogBefore.IsZero() {
		n, err = s.deleteInBatches(ctx, `
DELETE FROM audit_log
WHERE id IN (
  SELECT id FROM audit_log
  WHERE at < $1
  LIMIT $2
)`, opts.AuditLogBefore.UTC(), deleteBatchSize)
		if err != nil {
			return result, fmt.Errorf("delete audit log: %w", err)
		}
		result.AuditLog = n
	}

	n, err = s.deleteInBatches(ctx, `
DELETE FROM entries
WHERE id IN (
  SELECT e.id FROM entries e
  JOIN feeds f ON e.feed_id = f.id
  WHERE f.entry_retention_days IS NOT NULL
    AND NOT EXISTS (SELECT 1 FROM user_entries ue WHERE ue.entry_id = e.id AND ue.starred)
    AND NOT EXISTS (SELECT 1 FROM webhook_logs wl WHERE wl.entry_id=e.id AND wl.status IN ('pending','failed'))
    AND e.created_at < $1::timestamptz - (f.entry_retention_days * INTERVAL '1 day')
  LIMIT $2
)`, now, deleteBatchSize)
	if err != nil {
		return result, fmt.Errorf("delete feed entries by retention: %w", err)
	}
	result.FeedEntries = n

	n, err = s.deleteInBatches(ctx, `
DELETE FROM feed_entry_dedup
WHERE (feed_id, hash) IN (
  SELECT d.feed_id, d.hash FROM feed_entry_dedup d
  JOIN feeds f ON d.feed_id = f.id
  WHERE f.entry_retention_days IS NOT NULL
    AND d.first_seen_at < $1::timestamptz - (f.entry_retention_days * INTERVAL '1 day')
  LIMIT $2
)`, now, deleteBatchSize)
	if err != nil {
		return result, fmt.Errorf("delete feed entry dedup by retention: %w", err)
	}
	result.FeedEntryDedup = n

	if !opts.DedupBefore.IsZero() {
		// Keep at least the newest 200 hashes per feed, including ties at
		// the boundary. The feed-local retention above remains authoritative.
		n, err = s.deleteInBatches(ctx, `
WITH boundaries AS MATERIALIZED (
  SELECT f.id, b.first_seen_at
  FROM feeds f
  CROSS JOIN LATERAL (
    SELECT first_seen_at FROM feed_entry_dedup
    WHERE feed_id = f.id ORDER BY first_seen_at DESC OFFSET 199 LIMIT 1
  ) b
)
DELETE FROM feed_entry_dedup
WHERE (feed_id, hash) IN (
  SELECT d.feed_id, d.hash FROM boundaries b
  JOIN feed_entry_dedup d ON d.feed_id = b.id
  WHERE d.first_seen_at < $1 AND d.first_seen_at < b.first_seen_at
  LIMIT $2
)`, opts.DedupBefore.UTC(), deleteBatchSize)
		if err != nil {
			return result, fmt.Errorf("delete feed entry dedup by age: %w", err)
		}
		result.FeedEntryDedup += n
	}

	n, err = s.DeleteExpiredSessions(ctx, now)
	if err != nil {
		return result, fmt.Errorf("delete expired sessions: %w", err)
	}
	result.ExpiredSessions = n

	return result, nil
}

// purgeRemovedEntries drops the entries left without any reader: those
// every current subscriber of the feed removed before `before` (the
// removal rows are kept until then; the table holds only exceptions and
// stays small) and those stripped after webhook delivery (removed_at).
// Returns the number of entries deleted.
func (s *PostgresStore) purgeRemovedEntries(ctx context.Context, before time.Time) (int64, error) {
	total, err := s.deleteInBatches(ctx, `
DELETE FROM entries
WHERE id IN (
  SELECT e.id
  FROM entries e
  WHERE EXISTS (SELECT 1 FROM user_entries ue WHERE ue.entry_id = e.id AND ue.status = '`+EntryStatusRemoved+`' AND ue.updated_at < $1)
    AND EXISTS (SELECT 1 FROM subscriptions s WHERE s.feed_id = e.feed_id)
    AND NOT EXISTS (
      SELECT 1 FROM subscriptions s
      WHERE s.feed_id = e.feed_id
        AND NOT EXISTS (SELECT 1 FROM user_entries x WHERE x.entry_id = e.id AND x.user_id = s.user_id AND x.status = '`+EntryStatusRemoved+`' AND x.updated_at < $1))
    AND NOT EXISTS (SELECT 1 FROM user_entries x WHERE x.entry_id = e.id AND x.starred)
    AND NOT EXISTS (SELECT 1 FROM webhook_logs wl WHERE wl.entry_id=e.id AND wl.status IN ('pending','failed'))
  LIMIT $2
)`, before, deleteBatchSize)
	if err != nil {
		return total, err
	}
	n, err := s.deleteInBatches(ctx, `
DELETE FROM entries
WHERE id IN (SELECT e.id FROM entries e WHERE e.removed_at < $1 AND NOT EXISTS (SELECT 1 FROM webhook_logs wl WHERE wl.entry_id=e.id AND wl.status IN ('pending','failed')) LIMIT $2)`, before, deleteBatchSize)
	return total + n, err
}

func (s *PostgresStore) deleteInBatches(ctx context.Context, q string, args ...any) (int64, error) {
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		cmd, err := s.db.Exec(ctx, q, args...)
		if err != nil {
			return total, err
		}
		n := cmd.RowsAffected()
		total += n
		if n < deleteBatchSize {
			return total, nil
		}
	}
}

// ValidateEntryRetentionDays checks feed retention setting (nil/0 = disabled).
func ValidateEntryRetentionDays(days *int) error {
	if days == nil || *days == 0 {
		return nil
	}
	if *days < MinFeedEntryRetentionDays || *days > MaxFeedEntryRetentionDays {
		return fmt.Errorf("entry_retention_days must be between %d and %d", MinFeedEntryRetentionDays, MaxFeedEntryRetentionDays)
	}
	return nil
}
