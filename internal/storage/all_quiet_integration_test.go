//go:build integration

package storage

import (
	"context"
	"fmt"
	"rssam/internal/auth"
	"testing"
	"time"
)

func TestIntegration_AllFeedsQuiet(t *testing.T) {
	store := isolatedStore(t)
	ctx := context.Background()
	pw, err := auth.HashPassword("test")
	if err != nil {
		t.Fatal(err)
	}
	u, err := store.CreateUser(ctx, CreateUserParams{Username: fmt.Sprintf("allquiet_%d", time.Now().UnixNano()), PasswordHash: pw})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.DeleteUser(context.Background(), u.ID) })
	f, err := store.CreateFeed(ctx, u.ID, CreateFeedParams{FeedURL: fmt.Sprintf("https://example.com/%d", time.Now().UnixNano()), FeedType: "rss", Title: "test", IntervalMinutes: 15})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = store.db.Exec(context.Background(), `DELETE FROM feeds WHERE id=$1`, f.ID) })
	// This global check runs against a private schema.
	_, err = store.db.Exec(ctx, `UPDATE feeds SET created_at=now()-interval '3 hours' WHERE id=$1`, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	quiet, err := store.AllFeedsQuiet(ctx, time.Now().Add(-2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !quiet {
		t.Fatal("old active feed should be quiet")
	}
	_, err = store.db.Exec(ctx, `UPDATE feed_poll_state SET last_entry_at=now() WHERE feed_id=$1`, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	quiet, err = store.AllFeedsQuiet(ctx, time.Now().Add(-2*time.Hour))
	if err != nil || quiet {
		t.Fatalf("new item should reset alert: %v, %v", quiet, err)
	}
	_, err = store.db.Exec(ctx, `UPDATE feeds SET manual_paused=true WHERE id=$1`, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	quiet, err = store.AllFeedsQuiet(ctx, time.Now().Add(-2*time.Hour))
	if err != nil || quiet {
		t.Fatalf("no active feeds should not alert: %v, %v", quiet, err)
	}
}
