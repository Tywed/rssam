package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *PostgresStore) ListWebhooks(ctx context.Context, userID int64, limit, offset int) ([]Webhook, int, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 10000 {
		limit = 10000
	}
	if offset < 0 {
		offset = 0
	}
	q := `
SELECT ` + webhookSQLColumns + `, count(*) OVER()
FROM webhooks
WHERE user_id = $1
ORDER BY id DESC
LIMIT $2 OFFSET $3`
	rows, err := s.db.Query(ctx, q, userID, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("list webhooks: %w", err)
	}
	defer rows.Close()

	out := make([]Webhook, 0, limit)
	total := 0
	for rows.Next() {
		var w Webhook
		dest := append(webhookScanDest(&w), &total)
		if err := rows.Scan(dest...); err != nil {
			return nil, 0, fmt.Errorf("scan webhooks: %w", err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate webhooks: %w", err)
	}
	return out, total, nil
}

func (s *PostgresStore) ListEnabledWebhooks(ctx context.Context, userID int64, limit int) ([]Webhook, error) {
	if limit <= 0 {
		limit = 1000
	}
	q := `
SELECT ` + webhookSQLColumns + `
FROM webhooks
WHERE user_id = $1 AND enabled = TRUE
ORDER BY id DESC
LIMIT $2`
	rows, err := s.db.Query(ctx, q, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("list enabled webhooks: %w", err)
	}
	defer rows.Close()

	out := make([]Webhook, 0, 32)
	for rows.Next() {
		var w Webhook
		if err := rows.Scan(webhookScanDest(&w)...); err != nil {
			return nil, fmt.Errorf("scan enabled webhooks: %w", err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate enabled webhooks: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) CreateWebhook(ctx context.Context, params CreateWebhookParams) (Webhook, error) {
	kind, displayURL, cfg, err := ResolveWebhookWrite(params.Kind, params.URL, params.ProviderConfig)
	if err != nil {
		return Webhook{}, err
	}

	method := strings.ToUpper(strings.TrimSpace(params.Method))
	if method == "" {
		method = "POST"
	}
	headers := params.Headers
	if len(headers) == 0 {
		headers = []byte(`{}`)
	}
	if !json.Valid(headers) {
		return Webhook{}, errors.New("headers must be valid JSON object")
	}
	if err := ValidateWebhookBodyTemplate(params.BodyTemplate); err != nil {
		return Webhook{}, err
	}
	onSuccess, err := NormalizeWebhookOnSuccess(params.OnSuccessEntry)
	if err != nil {
		return Webhook{}, err
	}
	name, err := NormalizeWebhookName(params.Name)
	if err != nil {
		return Webhook{}, err
	}
	secret := params.Secret
	if kind != WebhookKindHTTP {
		secret = ""
	}
	digest, err := NormalizeDigestMinutes(params.DigestMinutes)
	if err != nil {
		return Webhook{}, err
	}

	var out Webhook
	q := `
INSERT INTO webhooks(user_id, name, url, method, headers, body_template, secret, enabled, on_success_entry, kind, provider_config, system_alerts, digest_minutes)
VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11::jsonb, $12, $13)
RETURNING ` + webhookSQLColumns
	if err := s.db.QueryRow(ctx, q,
		params.UserID,
		name,
		displayURL,
		method,
		headers,
		params.BodyTemplate,
		secret,
		params.Enabled,
		onSuccess,
		kind,
		cfg,
		params.SystemAlerts,
		digest,
	).Scan(webhookScanDest(&out)...); err != nil {
		return Webhook{}, fmt.Errorf("create webhook: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) GetWebhook(ctx context.Context, userID int64, id int64) (Webhook, error) {
	q := `
SELECT ` + webhookSQLColumns + `
FROM webhooks
WHERE id = $1 AND user_id = $2`
	var out Webhook
	if err := s.db.QueryRow(ctx, q, id, userID).Scan(webhookScanDest(&out)...); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Webhook{}, ErrNotFound
		}
		return Webhook{}, fmt.Errorf("get webhook: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) UpdateWebhook(ctx context.Context, params UpdateWebhookParams) (Webhook, error) {
	method := strings.ToUpper(strings.TrimSpace(params.Method))
	if method == "" {
		method = "POST"
	}

	headers := params.Headers
	if len(headers) == 0 {
		headers = []byte(`{}`)
	}
	if !json.Valid(headers) {
		return Webhook{}, errors.New("headers must be valid JSON object")
	}
	if err := ValidateWebhookBodyTemplate(params.BodyTemplate); err != nil {
		return Webhook{}, err
	}
	onSuccess, err := NormalizeWebhookOnSuccess(params.OnSuccessEntry)
	if err != nil {
		return Webhook{}, err
	}
	digest, err := NormalizeDigestMinutes(params.DigestMinutes)
	if err != nil {
		return Webhook{}, err
	}

	var out Webhook
	err = withTx(ctx, s.db, func(tx pgx.Tx) error {
		var existingKind string
		var existingCfg []byte
		var existingName string
		secret := ""
		if err := tx.QueryRow(ctx, `SELECT kind, provider_config, secret, name FROM webhooks WHERE id = $1 AND user_id = $2`, params.ID, params.UserID).Scan(&existingKind, &existingCfg, &secret, &existingName); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("load webhook: %w", err)
		}
		cfgIn := params.ProviderConfig
		kindHint := params.Kind
		if strings.TrimSpace(kindHint) == "" {
			kindHint = existingKind
		}
		kindNorm, err := NormalizeWebhookKind(kindHint)
		if err != nil {
			return err
		}
		if kindNorm == WebhookKindTelegram {
			cfgIn = MergeTelegramToken(cfgIn, existingCfg)
		}
		kind, displayURL, cfg, err := ResolveWebhookWrite(kindNorm, params.URL, cfgIn)
		if err != nil {
			return err
		}
		if params.Secret != nil {
			secret = *params.Secret
		}
		if kind != WebhookKindHTTP {
			secret = ""
		}
		name := existingName
		if params.Name != nil {
			n, nerr := NormalizeWebhookName(*params.Name)
			if nerr != nil {
				return nerr
			}
			name = n
		}

		q := `
UPDATE webhooks
SET name = $2,
    url = $3,
    method = $4,
    headers = $5::jsonb,
    body_template = $6,
    secret = $7,
    enabled = $8,
    on_success_entry = $9,
    kind = $10,
    provider_config = $11::jsonb,
    system_alerts = $13,
    digest_minutes = $14,
    updated_at = now()
WHERE id = $1 AND user_id = $12
RETURNING ` + webhookSQLColumns
		if err := tx.QueryRow(ctx, q,
			params.ID,
			name,
			displayURL,
			method,
			headers,
			params.BodyTemplate,
			secret,
			params.Enabled,
			onSuccess,
			kind,
			cfg,
			params.UserID,
			params.SystemAlerts,
			digest,
		).Scan(webhookScanDest(&out)...); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("update webhook: %w", err)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Webhook{}, ErrNotFound
		}
		return Webhook{}, fmt.Errorf("update webhook: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) SetWebhookEnabled(ctx context.Context, userID, id int64, enabled bool) error {
	const q = `
UPDATE webhooks
SET enabled = $3,
    updated_at = now()
WHERE id = $1 AND user_id = $2`
	cmd, err := s.db.Exec(ctx, q, id, userID, enabled)
	if err != nil {
		return fmt.Errorf("set webhook enabled: %w", err)
	}
	if cmd.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) DeleteWebhook(ctx context.Context, userID int64, id int64) error {
	return withTx(ctx, s.db, func(tx pgx.Tx) error {
		var lockedID int64
		if err := tx.QueryRow(ctx, `SELECT id FROM webhooks WHERE id=$1 AND user_id=$2 FOR UPDATE`, id, userID).Scan(&lockedID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("lock webhook: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM filter_actions a USING filters f WHERE a.filter_id=f.id AND f.user_id=$1 AND a.action_type='webhook' AND ltrim(ltrim(btrim(a.action_param), '+'), '0')=$2::bigint::text`, userID, id); err != nil {
			return fmt.Errorf("delete webhook filter actions: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM webhooks WHERE id=$1 AND user_id=$2`, id, userID); err != nil {
			return fmt.Errorf("delete webhook: %w", err)
		}
		return nil
	})
}

func (s *PostgresStore) EnqueueWebhookLogs(ctx context.Context, webhookIDs []int64, entryID int64) error {
	if entryID <= 0 || len(webhookIDs) == 0 {
		return nil
	}
	return s.enqueueWebhookLogs(ctx, webhookIDs, entryID, nil)
}

func (s *PostgresStore) EnqueueOwnedWebhookLog(ctx context.Context, userID, webhookID, entryID int64) error {
	if entryID <= 0 || webhookID <= 0 {
		return nil
	}
	return s.enqueueWebhookLogs(ctx, []int64{webhookID}, entryID, &userID)
}

func (s *PostgresStore) enqueueWebhookLogs(ctx context.Context, webhookIDs []int64, entryID int64, ownerID *int64) error {
	// A digest webhook's rows become due at the end of the current window
	// (windows are aligned to local midnight, like poll hours); everything
	// else is due immediately.
	const q = `
INSERT INTO webhook_logs(webhook_id, entry_id, feed_id, status, attempt, next_retry_at)
SELECT w.id, e.id, e.feed_id, 'pending', 0,
  CASE WHEN w.digest_minutes > 0
       THEN date_bin(make_interval(mins => w.digest_minutes), now(), $3::timestamptz) + make_interval(mins => w.digest_minutes)
       ELSE now() END
FROM webhooks w, entries e
WHERE w.id = ANY($1::bigint[]) AND e.id = $2 AND ($4::bigint IS NULL OR w.user_id = $4)
ON CONFLICT (webhook_id, entry_id) DO NOTHING`
	_, err := s.db.Exec(ctx, q, webhookIDs, entryID, DigestWindowOrigin(time.Now()), ownerID)
	if err != nil {
		return fmt.Errorf("enqueue webhook logs: %w", err)
	}
	return nil
}

// Every pending/failed row carries next_retry_at (enqueue, retry schedule,
// digest window, manual retry; migration 0043 backfills), so the claim is a
// plain range on webhook_logs_due_idx: rows parked for a digest window are
// never read until they are due. Nothing is written: this process is the
// only deliverer (TryWorkerLock) and remembers which webhooks it is busy with
// or has paused (excludeWebhooks); a restart finds interrupted rows still
// due. One row per webhook is returned, the oldest: deliveries of a webhook
// go out one at a time, in order.
func (s *PostgresStore) ClaimDueWebhookLogs(ctx context.Context, limit int, excludeWebhooks []int64) ([]WebhookLog, error) {
	if limit <= 0 {
		return nil, nil
	}
	if excludeWebhooks == nil {
		excludeWebhooks = []int64{}
	}
	const q = `
SELECT ` + claimedWebhookLogCols + `, w.digest_minutes
FROM (
  SELECT DISTINCT ON (webhook_id) *
  FROM webhook_logs
  WHERE status IN ('pending','failed')
    AND next_retry_at <= now()
    AND NOT (webhook_id = ANY($2::bigint[]))
  ORDER BY webhook_id, next_retry_at ASC, id ASC
) webhook_logs
JOIN webhooks w ON w.id = webhook_logs.webhook_id
ORDER BY webhook_logs.next_retry_at ASC, webhook_logs.id ASC
LIMIT $1`
	rows, err := s.db.Query(ctx, q, limit, excludeWebhooks)
	if err != nil {
		return nil, fmt.Errorf("claim due webhook logs: %w", err)
	}
	defer rows.Close()
	return scanClaimedWebhookLogs(rows, limit, true)
}

const claimedWebhookLogCols = `
  webhook_logs.id,
  webhook_logs.webhook_id,
  webhook_logs.entry_id,
  webhook_logs.status,
  webhook_logs.attempt,
  webhook_logs.next_retry_at,
  webhook_logs.last_status_code,
  webhook_logs.last_error,
  webhook_logs.response_snippet,
  webhook_logs.created_at,
  webhook_logs.updated_at`

func scanClaimedWebhookLogs(rows pgx.Rows, capHint int, withDigest bool) ([]WebhookLog, error) {
	out := make([]WebhookLog, 0, capHint)
	for rows.Next() {
		var l WebhookLog
		dest := []any{
			&l.ID,
			&l.WebhookID,
			&l.EntryID,
			&l.Status,
			&l.Attempt,
			&l.NextRetryAt,
			&l.LastStatusCode,
			&l.LastError,
			&l.ResponseSnippet,
			&l.CreatedAt,
			&l.UpdatedAt,
		}
		if withDigest {
			dest = append(dest, &l.DigestMinutes)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan claimed webhook log: %w", err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate claimed webhook logs: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) MarkWebhookLogSent(ctx context.Context, logID int64, attempt int, statusCode int, responseSnippet string) error {
	// The persistent per-webhook counters (migration 0031) are bumped in the
	// same statement so they cannot drift from the log row.
	const q = `
WITH l AS (
  UPDATE webhook_logs
  SET status = 'sent',
      last_status_code = $2,
      last_error = NULL,
      response_snippet = NULLIF($3, ''),
      attempt = $4,
      next_retry_at = NULL,
      updated_at = now()
  WHERE id = $1
  RETURNING webhook_id
)
UPDATE webhooks w
SET sent_total = w.sent_total + 1,
    last_sent_at = now()
FROM l
WHERE w.id = l.webhook_id`
	_, err := s.db.Exec(ctx, q, logID, statusCode, responseSnippet, attempt)
	if err != nil {
		return fmt.Errorf("mark webhook log sent: %w", err)
	}
	return nil
}

func (s *PostgresStore) MarkWebhookLogFailed(ctx context.Context, logID int64, statusCode *int, errMsg string, responseSnippet string, attempt int, nextRetryAt *time.Time, dead bool) error {
	status := "failed"
	if dead {
		status = "dead"
	}
	// last_error/last_error_at record every failed attempt, failed_total and
	// last_failed_at only final failures (dead). A delivery parked because the
	// webhook is disabled is not an error of the webhook, so the counters are
	// only touched for enabled webhooks or final failures.
	const q = `
WITH l AS (
  UPDATE webhook_logs
  SET status = $2,
      last_status_code = $3,
      last_error = $4,
      response_snippet = $5,
      attempt = $6,
      next_retry_at = $7,
      updated_at = now()
  WHERE id = $1
  RETURNING webhook_id
)
UPDATE webhooks w
SET last_error = $4,
    last_error_at = now(),
    failed_total = w.failed_total + CASE WHEN $8 THEN 1 ELSE 0 END,
    last_failed_at = CASE WHEN $8 THEN now() ELSE w.last_failed_at END
FROM l
WHERE w.id = l.webhook_id
  AND (w.enabled OR $8)`
	_, err := s.db.Exec(ctx, q, logID, status, statusCode, errMsg, responseSnippet, attempt, nextRetryAt, dead)
	if err != nil {
		return fmt.Errorf("mark webhook log failed: %w", err)
	}
	return nil
}

func (s *PostgresStore) ListWebhookLogs(ctx context.Context, webhookID int64, limit, offset int) ([]WebhookLog, int, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 10000 {
		limit = 10000
	}
	if offset < 0 {
		offset = 0
	}
	const q = `
SELECT id, webhook_id, entry_id, status, attempt, next_retry_at, last_status_code, last_error, response_snippet, created_at, updated_at, count(*) OVER()
FROM webhook_logs
WHERE webhook_id = $1
ORDER BY created_at DESC, id DESC
LIMIT $2 OFFSET $3`
	rows, err := s.db.Query(ctx, q, webhookID, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("list webhook logs: %w", err)
	}
	defer rows.Close()

	out := make([]WebhookLog, 0, limit)
	total := 0
	for rows.Next() {
		var l WebhookLog
		if err := rows.Scan(
			&l.ID,
			&l.WebhookID,
			&l.EntryID,
			&l.Status,
			&l.Attempt,
			&l.NextRetryAt,
			&l.LastStatusCode,
			&l.LastError,
			&l.ResponseSnippet,
			&l.CreatedAt,
			&l.UpdatedAt,
			&total,
		); err != nil {
			return nil, 0, fmt.Errorf("scan webhook log: %w", err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate webhook logs: %w", err)
	}
	return out, total, nil
}

func (s *PostgresStore) RetryWebhookLogNow(ctx context.Context, userID, logID int64) error {
	const q = `
UPDATE webhook_logs l
SET status = 'pending',
    next_retry_at = now(),
    updated_at = now()
FROM webhooks w
WHERE l.id = $1 AND l.webhook_id = w.id AND w.user_id = $2 AND l.status <> 'sent'`
	cmd, err := s.db.Exec(ctx, q, logID, userID)
	if err != nil {
		return fmt.Errorf("retry webhook log: %w", err)
	}
	if cmd.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Ensure PostgresStore implements interfaces at compile time.
var _ WebhookStore = (*PostgresStore)(nil)
var _ WebhookLogStore = (*PostgresStore)(nil)
