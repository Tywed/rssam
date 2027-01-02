package storage

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// RSSLegacyClaims records the assignment of pre-0.4.4 URL keys without
// treating bookkeeping keys as delivered articles in activity statistics.
type RSSLegacyClaim struct{ LegacyHash, AliasHash string }
type RSSLegacyClaims interface {
	KnownRSSLegacyClaims(context.Context, int64, []string) (map[string]struct{}, error)
	SaveRSSLegacyClaims(context.Context, int64, []RSSLegacyClaim) ([]string, error)
}

func (s *PostgresStore) KnownRSSLegacyClaims(ctx context.Context, feedID int64, hashes []string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	if len(hashes) == 0 {
		return out, nil
	}
	rows, err := s.db.Query(ctx, `SELECT h.hash FROM unnest($2::text[]) h(hash) JOIN rss_legacy_claims c ON c.feed_id=$1 AND c.legacy_hash=rssam_dedup_key(h.hash)`, feedID, hashes)
	if err != nil {
		return nil, fmt.Errorf("read RSS legacy claims: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var h string
		if err = rows.Scan(&h); err != nil {
			return nil, err
		}
		out[h] = struct{}{}
	}
	return out, rows.Err()
}
func (s *PostgresStore) SaveRSSLegacyClaims(ctx context.Context, feedID int64, claims []RSSLegacyClaim) ([]string, error) {
	var won []string
	err := withTx(ctx, s.db, func(tx pgx.Tx) error {
		keys := make([]string, len(claims))
		byKey := map[string]string{}
		for i, c := range claims {
			keys[i] = c.LegacyHash
			byKey[c.LegacyHash] = c.AliasHash
		}
		rows, err := tx.Query(ctx, `WITH ins AS (INSERT INTO rss_legacy_claims(feed_id,legacy_hash) SELECT $1,rssam_dedup_key(h.hash) FROM unnest($2::text[]) h(hash) ON CONFLICT DO NOTHING RETURNING legacy_hash) SELECT h.hash FROM unnest($2::text[]) h(hash) JOIN ins ON ins.legacy_hash=rssam_dedup_key(h.hash)`, feedID, keys)
		if err != nil {
			return fmt.Errorf("save RSS legacy claims: %w", err)
		}
		for rows.Next() {
			var key string
			if err = rows.Scan(&key); err != nil {
				rows.Close()
				return err
			}
			won = append(won, key)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		var aliases []FeedEntryDedupParams
		for _, key := range won {
			if hash := byKey[key]; hash != "" {
				aliases = append(aliases, FeedEntryDedupParams{Hash: hash})
			}
		}
		_, err = recordFeedEntryDedup(ctx, tx, feedID, aliases)
		return err
	})
	if err != nil {
		return nil, err
	}
	return won, nil
}
