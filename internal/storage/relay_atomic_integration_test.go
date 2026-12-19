//go:build integration

package storage

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestIntegration_RelayAtomicDeliveryAndRetention(t *testing.T) {
	s := isolatedStore(t)
	ctx := context.Background()
	u := newIntegrationUser(t, s, "atomic")
	feed := newFeedForUser(t, s, u.ID, "relay", 60)
	mk := func() Webhook {
		w, err := s.CreateWebhook(ctx, CreateWebhookParams{UserID: u.ID, Name: "atomic", URL: "https://example.com", Method: "POST", Headers: []byte(`{}`), Enabled: true, Kind: WebhookKindHTTP})
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	a, b := mk(), mk()
	p := FilteredPollParams{FeedID: feed.ID, Relay: true, Entries: []CreateEntryParams{{Title: "test", URL: "https://example.com/item", Hash: "atomic-test"}}, RelayRecipients: map[string][]RelayWebhookRecipient{"atomic-test": {{UserID: u.ID, WebhookID: a.ID}, {UserID: u.ID, WebhookID: b.ID}}}}
	_, entries, err := s.StoreFilteredPoll(ctx, p)
	if err != nil || len(entries) != 1 {
		t.Fatalf("store %v %v", entries, err)
	}
	logs := claimAllDueWebhookLogs(t, s)
	if len(logs) != 2 {
		t.Fatalf("expected two atomically queued deliveries, got %d", len(logs))
	}
	if err = s.MarkWebhookLogSent(ctx, logs[0].ID, 1, 200, ""); err != nil {
		t.Fatal(err)
	}
	deleted, err := s.DeleteRelayEntryAfterWebhook(ctx, entries[0].ID, logs[0].ID)
	if err != nil || deleted {
		t.Fatalf("premature delete %v %v", deleted, err)
	}
	_, err = s.db.Exec(ctx, `UPDATE entries SET removed_at=now()-interval '100 days' WHERE id=$1`, entries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(ctx, `UPDATE webhook_logs SET created_at=now()-interval '100 days' WHERE entry_id=$1`, entries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.RunRetentionCleanup(ctx, RetentionCleanupOpts{RemovedEntriesBefore: time.Now().Add(-30 * 24 * time.Hour), WebhookLogsBefore: time.Now().Add(-30 * 24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	var entryCount, pendingCount int
	if err = s.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM entries WHERE id=$1),(SELECT count(*) FROM webhook_logs WHERE entry_id=$1 AND status='pending')`, entries[0].ID).Scan(&entryCount, &pendingCount); err != nil || entryCount != 1 || pendingCount != 1 {
		t.Fatalf("retention entry=%d pending=%d err=%v", entryCount, pendingCount, err)
	}
}
func TestIntegration_RelayEnqueueFailureRollsBack(t *testing.T) {
	s := isolatedStore(t)
	ctx := context.Background()
	u := newIntegrationUser(t, s, "rollback")
	feed := newFeedForUser(t, s, u.ID, "relay", 60)
	w, err := s.CreateWebhook(ctx, CreateWebhookParams{UserID: u.ID, Name: "fail", URL: "https://example.com", Method: "POST", Headers: []byte(`{}`), Enabled: true, Kind: WebhookKindHTTP})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(ctx, `CREATE FUNCTION test_reject_delivery() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'simulated enqueue failure'; END $$; CREATE TRIGGER test_reject_delivery BEFORE INSERT ON webhook_logs FOR EACH ROW EXECUTE FUNCTION test_reject_delivery()`)
	if err != nil {
		t.Fatal(err)
	}
	p := FilteredPollParams{FeedID: feed.ID, Relay: true, Entries: []CreateEntryParams{{Title: "test", URL: "https://example.com/x", Hash: "rollback-test"}}, RelayRecipients: map[string][]RelayWebhookRecipient{"rollback-test": {{UserID: u.ID, WebhookID: w.ID}}}, Dedup: []FeedEntryDedupParams{{Hash: "other-test"}}}
	if _, _, err = s.StoreFilteredPoll(ctx, p); err == nil {
		t.Fatal("expected failure")
	}
	known, err := s.FilterKnownEntryHashes(ctx, feed.ID, []string{"rollback-test", "other-test"})
	if err != nil || len(known) != 0 {
		t.Fatalf("transaction not rolled back: %v %v", known, err)
	}
}

func TestIntegration_DeleteWebhookCleansOnlyOwnedFilterAction(t *testing.T) {
	s := isolatedStore(t)
	ctx := context.Background()
	u := newIntegrationUser(t, s, "filterdelete")
	mk := func() Webhook {
		w, err := s.CreateWebhook(ctx, CreateWebhookParams{UserID: u.ID, Name: "hook", URL: "https://example.com", Method: "POST", Headers: []byte(`{}`), Enabled: true, Kind: WebhookKindHTTP})
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	a, b := mk(), mk()
	f, err := s.CreateFilter(ctx, CreateFilterParams{UserID: u.ID, Name: "filter", Enabled: true, Actions: []CreateFilterActionParams{{ActionType: FilterActionWebhook, ActionParam: fmt.Sprintf("%d", a.ID)}, {ActionType: FilterActionWebhook, ActionParam: fmt.Sprintf("%d", b.ID)}, {ActionType: FilterActionDelete}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteWebhook(ctx, u.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	f, err = s.GetFilter(ctx, u.ID, f.ID)
	if err != nil || len(f.Actions) != 2 {
		t.Fatalf("filter actions=%+v err=%v", f.Actions, err)
	}
	for _, a := range f.Actions {
		if a.ActionType == FilterActionWebhook && a.ActionParam != fmt.Sprint(b.ID) {
			t.Fatalf("wrong webhook action %+v", a)
		}
	}
}

func TestIntegration_OrphanMigrationPreservesOtherActions(t *testing.T) {
	s := isolatedStore(t)
	ctx := context.Background()
	u := newIntegrationUser(t, s, "orphan")
	w, err := s.CreateWebhook(ctx, CreateWebhookParams{UserID: u.ID, Name: "hook", URL: "https://example.com", Method: "POST", Headers: []byte(`{}`), Enabled: true, Kind: WebhookKindHTTP})
	if err != nil {
		t.Fatal(err)
	}
	f, err := s.CreateFilter(ctx, CreateFilterParams{UserID: u.ID, Name: "filter", Enabled: true, Actions: []CreateFilterActionParams{{ActionType: FilterActionWebhook, ActionParam: fmt.Sprint(w.ID)}, {ActionType: FilterActionDelete}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(ctx, `INSERT INTO filter_actions(filter_id,action_type,action_param) VALUES($1,'webhook','99999999999999999999999999')`, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	sql, err := os.ReadFile("../migrations/0076_webhook_filter_orphans.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, string(sql)); err != nil {
		t.Fatal(err)
	}
	f, err = s.GetFilter(ctx, u.ID, f.ID)
	if err != nil || len(f.Actions) != 2 {
		t.Fatalf("orphan cleanup: actions=%+v err=%v", f.Actions, err)
	}
}
