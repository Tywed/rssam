//go:build integration

package service

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"rssam/internal/migrations"
	"rssam/internal/model"
	"rssam/internal/reader"
	"rssam/internal/storage"
)

// TestSyntheticRSSLoad is opt-in and MUST use an isolated throwaway database.
func TestSyntheticRSSLoad(t *testing.T) {
	if os.Getenv("RSSAM_SYNTHETIC_LOAD") != "1" {
		t.Skip("opt-in synthetic load")
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Fatal("DATABASE_URL required")
	}
	ctx := context.Background()
	pool, err := storage.NewPostgresPool(ctx, dsn, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = migrations.Apply(ctx, pool, slog.Default()); err != nil {
		t.Fatal(err)
	}
	s := storage.NewPostgresStore(pool)
	u, err := s.CreateUser(ctx, storage.CreateUserParams{Username: fmt.Sprintf("load_%d", time.Now().UnixNano()), PasswordHash: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.DeleteUser(ctx, u.ID)
	var doc strings.Builder
	doc.WriteString(`<rss version="2.0"><channel><title>T</title>`)
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&doc, `<item><guid isPermaLink="false">id-%d</guid><link>https://example.org/%d</link><title>news %d</title></item>`, i, i, i)
	}
	doc.WriteString(`</channel></rss>`)
	version := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := strings.Replace(doc.String(), "<title>T</title>", fmt.Sprintf("<title>T%d</title>", version), 1)
		if version == 2 {
			body = strings.ReplaceAll(body, "id-", "next-id-")
			body = strings.ReplaceAll(body, "example.org/", "example.org/new/")
		}
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	r := &FeedRefresher{Feeds: s, Entries: s, Dedup: s, Subscribers: s, Registry: reader.NewHandlerRegistry(reader.NewRSSHandler(reader.NewRSSFetcher(srv.Client(), "benchmark", nil, "")))}
	const total = 2259
	feeds := make([]int64, 0, total)
	for i := 0; i < total; i++ {
		f, e := s.CreateFeed(ctx, u.ID, storage.CreateFeedParams{FeedURL: fmt.Sprintf("%s/feed/%d", srv.URL, i), FeedType: "rss", Title: "Synthetic", IntervalMinutes: 5, StoreMode: storage.StoreModeRelay})
		if e != nil {
			t.Fatal(e)
		}
		feeds = append(feeds, f.ID)
	}
	poll := func() time.Duration {
		start := time.Now()
		for _, id := range feeds {
			f, e := s.GetFeedByID(ctx, id)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = r.RefreshLoadedFeed(ctx, f); e != nil {
				t.Fatal(e)
			}
		}
		return time.Since(start)
	}
	wal := func() string {
		var s string
		if err := pool.QueryRow(ctx, "select pg_current_wal_insert_lsn()::text").Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	delta := func(a, b string) int64 {
		var n int64
		if err := pool.QueryRow(ctx, "select pg_wal_lsn_diff($2::pg_lsn,$1::pg_lsn)::bigint", a, b).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if os.Getenv("RSSAM_SYNTHETIC_LEGACY") == "1" {
		legacy := make([]string, 20)
		for i := range legacy {
			legacy[i] = model.DedupHashFromURL(fmt.Sprintf("https://example.org/%d", i))
		}
		if _, e := pool.Exec(ctx, `INSERT INTO feed_entry_dedup(feed_id,hash) SELECT f.id,rssam_dedup_key(h.hash) FROM unnest($1::bigint[]) f(id) CROSS JOIN unnest($2::text[]) h(hash)`, feeds, legacy); e != nil {
			t.Fatal(e)
		}
		before := wal()
		elapsed := poll()
		after := wal()
		var bytes int64
		var rows int64
		if e := pool.QueryRow(ctx, `SELECT pg_total_relation_size('rss_legacy_claims'),(SELECT count(*) FROM rss_legacy_claims)`).Scan(&bytes, &rows); e != nil {
			t.Fatal(e)
		}
		t.Logf("legacy feeds=%d items_per_feed=20 elapsed=%s wal_bytes=%d claims=%d claims_table_bytes=%d", total, elapsed, delta(before, after), rows, bytes)
		return
	}
	first := poll()
	version = 1
	a := wal()
	changed := poll()
	b := wal()
	unchanged := poll()
	c := wal()
	version = 2
	fresh := poll()
	d := wal()
	t.Logf("synthetic feeds=%d items_per_feed=20 warmup=%s changed_body=%s wal_changed=%d unchanged=%s wal_unchanged=%d fresh=%s wal_fresh=%d", total, first, changed, delta(a, b), unchanged, delta(b, c), fresh, delta(c, d))
}
