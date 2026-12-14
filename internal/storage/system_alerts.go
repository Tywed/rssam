package storage

import (
	"context"
	"fmt"
	"time"
)

// SystemAlertFeed is a feed named in a system alert.
type SystemAlertFeed struct {
	ID    int64
	Title string
	Error string
	// Gone: the error says the source no longer exists (adminFeedsGoneWhere).
	Gone bool
}

// SystemAlertWebhook is a webhook named in a system alert.
type SystemAlertWebhook struct {
	ID        int64
	Name      string
	LastError string
}

// SystemAlertStore feeds the alerter with the current problem sets; every
// query is a filtered scan of a small table (feeds/webhooks), no history.
type SystemAlertStore interface {
	ListSystemAlertWebhooks(ctx context.Context) ([]Webhook, error)
	// ListPausedFeeds: feeds stopped by the circuit breaker or a 410.
	ListPausedFeeds(ctx context.Context) ([]SystemAlertFeed, error)
	// ListSilentFeeds: healthy feeds without a new item for silentAfter;
	// inbound feeds without a delivery for their interval_minutes.
	ListSilentFeeds(ctx context.Context, silentAfter time.Duration) ([]SystemAlertFeed, error)
	ListDormantFeeds(ctx context.Context, dormantAfter time.Duration) ([]SystemAlertFeed, error)
	// ListDeadFeeds: gone or blocked feeds without a successful poll for
	// DeadFeedAfter (Gone separates the two classes).
	ListDeadFeeds(ctx context.Context) ([]SystemAlertFeed, error)
	// ListFailingWebhooks: enabled webhooks whose last final delivery died.
	ListFailingWebhooks(ctx context.Context) ([]SystemAlertWebhook, error)
	RecordAudit(ctx context.Context, ev AuditEvent) error
	// FeedTypeStats: feeds per type with the ones whose page the bridge
	// cannot read.
	FeedTypeStats(ctx context.Context) ([]FeedTypeStat, error)
}

func (s *PostgresStore) ListSystemAlertWebhooks(ctx context.Context) ([]Webhook, error) {
	rows, err := s.db.Query(ctx, `SELECT `+webhookSQLColumns+` FROM webhooks WHERE system_alerts AND enabled ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list system alert webhooks: %w", err)
	}
	defer rows.Close()
	var out []Webhook
	for rows.Next() {
		var w Webhook
		if err := rows.Scan(webhookScanDest(&w)...); err != nil {
			return nil, fmt.Errorf("scan system alert webhook: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ListPausedFeeds(ctx context.Context) ([]SystemAlertFeed, error) {
	// A 410 feed is manual_paused with last_error kept; a user pause clears
	// the error, so the error text separates the two.
	return s.queryAlertFeeds(ctx, `
SELECT f.id, f.title, ps.last_error, `+adminFeedsGoneWhere+`
FROM `+feedsFrom+`
WHERE ps.poll_paused OR (f.manual_paused AND COALESCE(ps.last_error, '') <> '')
ORDER BY f.id`)
}

func (s *PostgresStore) ListSilentFeeds(ctx context.Context, silentAfter time.Duration) ([]SystemAlertFeed, error) {
	return s.queryAlertFeeds(ctx, `
SELECT f.id, f.title,
  CASE WHEN f.feed_type = '`+FeedTypeInbound+`' THEN 'нет доставок дольше ' || f.interval_minutes || ' мин.' ELSE '' END, FALSE
FROM `+feedsFrom+`
WHERE `+adminFeedsSilentWhere(silentAfter)+`
ORDER BY f.id`)
}

// ListDormantFeeds: polled feeds without an item for dormantAfter (nil when
// the tier is off); the detail is how long ago the last item was.
func (s *PostgresStore) ListDormantFeeds(ctx context.Context, dormantAfter time.Duration) ([]SystemAlertFeed, error) {
	if dormantAfter <= 0 {
		return nil, nil
	}
	return s.queryAlertFeeds(ctx, `
SELECT f.id, f.title,
  CASE WHEN ps.last_entry_at IS NULL THEN 'ни одной записи с момента добавления'
       ELSE 'последняя запись ' || to_char(ps.last_entry_at AT TIME ZONE 'UTC', 'YYYY-MM-DD') END, FALSE
FROM `+feedsFrom+`
WHERE `+adminFeedsDormantWhere(dormantAfter)+`
ORDER BY f.id`)
}

func (s *PostgresStore) ListDeadFeeds(ctx context.Context) ([]SystemAlertFeed, error) {
	return s.queryAlertFeeds(ctx, `
SELECT f.id, f.title, ps.last_error, `+adminFeedsGoneWhere+`
FROM `+feedsFrom+`
WHERE `+adminFeedsDeadWhere+`
ORDER BY f.id`)
}

func (s *PostgresStore) queryAlertFeeds(ctx context.Context, q string) ([]SystemAlertFeed, error) {
	rows, err := s.db.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list alert feeds: %w", err)
	}
	defer rows.Close()
	var out []SystemAlertFeed
	for rows.Next() {
		var f SystemAlertFeed
		if err := rows.Scan(&f.ID, &f.Title, &f.Error, &f.Gone); err != nil {
			return nil, fmt.Errorf("scan alert feed: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ListFailingWebhooks(ctx context.Context) ([]SystemAlertWebhook, error) {
	rows, err := s.db.Query(ctx, `
SELECT id, name, COALESCE(last_error, '')
FROM webhooks
WHERE enabled
  AND last_failed_at IS NOT NULL
  AND (last_sent_at IS NULL OR last_failed_at > last_sent_at)
ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list failing webhooks: %w", err)
	}
	defer rows.Close()
	var out []SystemAlertWebhook
	for rows.Next() {
		var w SystemAlertWebhook
		if err := rows.Scan(&w.ID, &w.Name, &w.LastError); err != nil {
			return nil, fmt.Errorf("scan failing webhook: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

var _ SystemAlertStore = (*PostgresStore)(nil)

// AllFeedsQuiet returns true if there are active feeds but none has produced
// a new item since the cutoff. A new feed starts its grace at creation.
func (s *PostgresStore) AllFeedsQuiet(ctx context.Context, cutoff time.Time) (bool, error) {
	var active, recent bool
	err := s.db.QueryRow(ctx, `
SELECT count(*) > 0, COALESCE(bool_or(GREATEST(f.created_at, COALESCE(ps.last_entry_at, f.created_at)) >= $1), false)
FROM feeds f JOIN feed_poll_state ps ON ps.feed_id = f.id
WHERE NOT f.manual_paused AND NOT ps.poll_paused`, cutoff).Scan(&active, &recent)
	if err != nil {
		return false, fmt.Errorf("all feeds quiet: %w", err)
	}
	return active && !recent, nil
}
