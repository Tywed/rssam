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

func TestIntegrationRSSIdentityMigration(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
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
	store := storage.NewPostgresStore(pool)
	for _, mode := range []string{storage.StoreModeFull, storage.StoreModeFiltered, storage.StoreModeRelay} {
		t.Run(mode, func(t *testing.T) {
			user, err := store.CreateUser(ctx, storage.CreateUserParams{Username: fmt.Sprintf("identity_%s_%d", mode, time.Now().UnixNano()), PasswordHash: "test"})
			if err != nil {
				t.Fatal(err)
			}
			defer store.DeleteUser(ctx, user.ID)
			document := `<rss version="2.0"><channel><title>T</title><item><title>one</title><guid isPermaLink="false">id1</guid><link>https://example.com/shared</link></item><item><title>two</title><guid isPermaLink="false">id2</guid><link>https://example.com/shared</link></item></channel></rss>`
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, document) }))
			defer srv.Close()
			feed, err := store.CreateFeed(ctx, user.ID, storage.CreateFeedParams{FeedURL: srv.URL, FeedType: "rss", Title: "identity", IntervalMinutes: 5, StoreMode: mode})
			if err != nil {
				t.Fatal(err)
			}
			oldHash := model.DedupHashFromURL("https://example.com/shared")
			if n, _, e := store.CreateEntries(ctx, feed.ID, []storage.CreateEntryParams{{Title: "one", URL: "https://example.com/shared", Hash: oldHash}}); e != nil || n != 1 {
				t.Fatalf("seed n=%d err=%v", n, e)
			}
			r := &FeedRefresher{Feeds: store, Entries: store, Dedup: store, Subscribers: store, Registry: reader.NewHandlerRegistry(reader.NewRSSHandler(reader.NewRSSFetcher(srv.Client(), "test", nil, "")))}
			n, err := r.RefreshLoadedFeed(ctx, feed)
			if err != nil || (mode == storage.StoreModeFull && n != 1) {
				t.Fatalf("migration n=%d err=%v", n, err)
			}
			firstHash := model.DedupHashFromString("rss:guid:id1")
			known, err := store.FilterKnownEntryHashes(ctx, feed.ID, []string{firstHash})
			if err != nil || len(known) != 1 {
				t.Fatalf("missing migrated hash: %v %v", known, err)
			}
			feed, err = store.GetFeedByID(ctx, feed.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(feed.BridgeState), "identity_v2") {
				t.Fatalf("state=%s", feed.BridgeState)
			}
			document = `<rss version="2.0"><channel><title>T</title><item><title>one</title><guid isPermaLink="false">id1</guid><link>https://example.com/shared</link></item><item><title>two</title><guid isPermaLink="false">id2</guid><link>https://example.com/shared</link></item><item><title>three</title><guid isPermaLink="false">id3</guid><link>https://example.com/shared</link></item></channel></rss>`
			n, err = r.RefreshLoadedFeed(ctx, feed)
			if err != nil {
				t.Fatal(err)
			}
			if mode == storage.StoreModeFull && n != 1 {
				t.Fatalf("new entry count=%d", n)
			}
			secondHash := model.DedupHashFromString("rss:guid:id2")
			thirdHash := model.DedupHashFromString("rss:guid:id3")
			known, err = store.FilterKnownEntryHashes(ctx, feed.ID, []string{firstHash, secondHash, thirdHash})
			if err != nil || len(known) != 3 {
				t.Fatalf("second item lost: %v %v", known, err)
			}
			feed, err = store.GetFeedByID(ctx, feed.ID)
			if err != nil {
				t.Fatal(err)
			}
			n, err = r.RefreshFeedManual(ctx, feed.ID)
			if err != nil || n != 0 {
				t.Fatalf("manual repeat n=%d err=%v state=%s", n, err, feed.BridgeState)
			}
		})
	}
}

func TestIntegrationRSSLateLegacyAndSharedURL(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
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
	for _, mode := range []string{storage.StoreModeFull, storage.StoreModeFiltered, storage.StoreModeRelay} {
		t.Run(mode, func(t *testing.T) {
			u, err := s.CreateUser(ctx, storage.CreateUserParams{Username: fmt.Sprintf("late_%s_%d", mode, time.Now().UnixNano()), PasswordHash: "x"})
			if err != nil {
				t.Fatal(err)
			}
			defer s.DeleteUser(ctx, u.ID)
			doc := `<rss version="2.0"><channel><title>T</title><item><guid isPermaLink="false">id-a</guid><link>https://example.com/a</link></item></channel></rss>`
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, doc) }))
			defer srv.Close()
			f, err := s.CreateFeed(ctx, u.ID, storage.CreateFeedParams{FeedURL: srv.URL, FeedType: "rss", Title: "late", IntervalMinutes: 5, StoreMode: mode})
			if err != nil {
				t.Fatal(err)
			}
			for _, url := range []string{"https://example.com/a", "https://example.com/b"} {
				if _, _, err = s.CreateEntries(ctx, f.ID, []storage.CreateEntryParams{{Hash: model.DedupHashFromURL(url), URL: url}}); err != nil {
					t.Fatal(err)
				}
			}
			r := &FeedRefresher{Feeds: s, Entries: s, Dedup: s, Subscribers: s, Registry: reader.NewHandlerRegistry(reader.NewRSSHandler(reader.NewRSSFetcher(srv.Client(), "", nil, "")))}
			if n, e := r.RefreshLoadedFeed(ctx, f); e != nil || n != 0 {
				t.Fatalf("first %d %v", n, e)
			}
			f, err = s.GetFeedByID(ctx, f.ID)
			if err != nil {
				t.Fatal(err)
			}
			doc = `<rss version="2.0"><channel><title>T</title><item><guid isPermaLink="false">id-b</guid><link>https://example.com/b</link></item></channel></rss>`
			if n, e := r.RefreshLoadedFeed(ctx, f); e != nil || n != 0 {
				t.Fatalf("old later %d %v", n, e)
			}
			f, err = s.GetFeedByID(ctx, f.ID)
			if err != nil {
				t.Fatal(err)
			}
			doc = `<rss version="2.0"><channel><title>T</title><item><guid isPermaLink="false">id-c</guid><link>https://example.com/b</link></item></channel></rss>`
			n, err := r.RefreshLoadedFeed(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			if mode == storage.StoreModeFull && n != 1 {
				t.Fatalf("new GUID suppressed %d", n)
			}
			known, err := s.FilterKnownEntryHashes(ctx, f.ID, []string{model.DedupHashFromString("rss:guid:id-b"), model.DedupHashFromString("rss:guid:id-c")})
			if err != nil || len(known) != 2 {
				t.Fatalf("missing identities %v %v", known, err)
			}
		})
	}
}
