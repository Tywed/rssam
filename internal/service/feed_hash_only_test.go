package service

import (
	"context"
	"testing"

	"rssam/internal/filter"
	"rssam/internal/storage"
)

type memDedupStore struct {
	recorded []storage.FeedEntryDedupParams
	known    map[string]struct{}
	claims   map[string]struct{}
}

func (m *memDedupStore) FilterKnownEntryHashes(_ context.Context, _ int64, hashes []string) (map[string]struct{}, error) {
	if m.known == nil {
		m.known = map[string]struct{}{}
	}
	out := make(map[string]struct{}, len(hashes))
	for _, h := range hashes {
		if _, ok := m.known[h]; ok {
			out[h] = struct{}{}
		}
	}
	return out, nil
}

func (m *memDedupStore) RecordFeedEntryDedup(_ context.Context, _ int64, items []storage.FeedEntryDedupParams) (int, error) {
	m.recorded = append(m.recorded, items...)
	for _, it := range items {
		if m.known == nil {
			m.known = map[string]struct{}{}
		}
		m.known[it.Hash] = struct{}{}
	}
	return len(items), nil
}

func (m *memDedupStore) KnownRSSLegacyClaims(_ context.Context, _ int64, keys []string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	for _, k := range keys {
		if _, ok := m.claims[k]; ok {
			out[k] = struct{}{}
		}
	}
	return out, nil
}
func (m *memDedupStore) SaveRSSLegacyClaims(ctx context.Context, id int64, claims []storage.RSSLegacyClaim) ([]string, error) {
	if m.claims == nil {
		m.claims = map[string]struct{}{}
	}
	var won []string
	var aliases []storage.FeedEntryDedupParams
	for _, c := range claims {
		if _, ok := m.claims[c.LegacyHash]; ok {
			continue
		}
		m.claims[c.LegacyHash] = struct{}{}
		won = append(won, c.LegacyHash)
		if c.AliasHash != "" {
			aliases = append(aliases, storage.FeedEntryDedupParams{Hash: c.AliasHash})
		}
	}
	_, err := m.RecordFeedEntryDedup(ctx, id, aliases)
	return won, err
}

func (m *memDedupStore) StripEntryPayloadAfterWebhook(context.Context, int64, int64) error {
	return nil
}
func (m *memDedupStore) CollapseEntriesToHashes(context.Context, storage.CollapseEntriesParams) (int64, error) {
	return 0, nil
}

type memEntryCreate struct {
	created []storage.CreateEntryParams
	// empty makes every insert a no-op, as ON CONFLICT DO NOTHING would.
	empty bool
}

func (m *memEntryCreate) CreateEntries(_ context.Context, _ int64, entries []storage.CreateEntryParams) (int, []storage.Entry, error) {
	if m.empty {
		return 0, nil, nil
	}
	m.created = append(m.created, entries...)
	out := make([]storage.Entry, 0, len(entries))
	for i, e := range entries {
		out = append(out, storage.Entry{
			ID:      int64(i + 1),
			FeedID:  1,
			Title:   e.Title,
			Content: e.Content,
			Hash:    e.Hash,
		})
	}
	return len(entries), out, nil
}

func (m *memEntryCreate) GetEntry(context.Context, int64, int64) (storage.Entry, error) {
	return storage.Entry{}, storage.ErrNotFound
}
func (m *memEntryCreate) GetFeedEntry(context.Context, int64, int64, int64) (storage.Entry, error) {
	return storage.Entry{}, storage.ErrNotFound
}
func (m *memEntryCreate) UpdateEntryContent(context.Context, int64, storage.UpdateEntryContentParams) (storage.Entry, error) {
	return storage.Entry{}, nil
}
func (m *memEntryCreate) UpdateEntry(context.Context, int64, int64, int64, storage.UpdateEntryParams) (storage.Entry, error) {
	return storage.Entry{}, nil
}
func (m *memEntryCreate) ListEntries(context.Context, int64, storage.ListEntriesFilter) ([]storage.Entry, int, error) {
	return nil, 0, nil
}
func (m *memEntryCreate) ListFeedEntries(context.Context, int64, int64, storage.ListEntriesFilter) ([]storage.Entry, int, error) {
	return nil, 0, nil
}
func (m *memEntryCreate) SearchEntries(context.Context, int64, storage.SearchEntriesFilter) ([]storage.Entry, int, error) {
	return nil, 0, nil
}
func (m *memEntryCreate) ListEnclosuresByEntryIDs(context.Context, []int64) (map[int64][]storage.Enclosure, error) {
	return nil, nil
}
func (m *memEntryCreate) CountUnreadByFeed(context.Context, int64, int64) (int, error) { return 0, nil }
func (m *memEntryCreate) CountUnreadByCategory(context.Context, int64, int64) (int, error) {
	return 0, nil
}
func (m *memEntryCreate) CountUnreadGlobalForUser(context.Context, int64) (int, error) { return 0, nil }
func (m *memEntryCreate) UnreadCountsForUser(context.Context, int64) (map[int64]int, map[int64]int, error) {
	return nil, nil, nil
}
func (m *memEntryCreate) BulkUpdateEntries(context.Context, int64, []int64, storage.BulkEntryUpdate) (int, error) {
	return 0, nil
}
func (m *memEntryCreate) MarkAllFeedEntriesRead(context.Context, int64, int64) (int, error) {
	return 0, nil
}
func (m *memEntryCreate) MarkAllCategoryEntriesRead(context.Context, int64, int64) (int, error) {
	return 0, nil
}
func (m *memEntryCreate) MarkAllLabelEntriesRead(context.Context, int64, int64) (int, error) {
	return 0, nil
}
func (m *memEntryCreate) MarkAllEntriesRead(context.Context, int64) (int, error) { return 0, nil }
func (m *memEntryCreate) MarkEntriesRemoved(context.Context, int64, []int64) (int, error) {
	return 0, nil
}

type memFilterList struct {
	filters []storage.Filter
}

func (m *memFilterList) ListFilters(context.Context, int64, int, int) ([]storage.Filter, int, error) {
	return nil, 0, nil
}
func (m *memFilterList) CreateFilter(context.Context, storage.CreateFilterParams) (storage.Filter, error) {
	return storage.Filter{}, nil
}
func (m *memFilterList) GetFilter(context.Context, int64, int64) (storage.Filter, error) {
	return storage.Filter{}, storage.ErrNotFound
}
func (m *memFilterList) UpdateFilter(context.Context, storage.UpdateFilterParams) (storage.Filter, error) {
	return storage.Filter{}, nil
}
func (m *memFilterList) DeleteFilter(context.Context, int64, int64) error { return nil }
func (m *memFilterList) ListEnabledFilters(context.Context, int64, int) ([]storage.Filter, error) {
	return m.filters, nil
}

func TestFeedRefresherPerFeedHashOnly(t *testing.T) {
	dedup := &memDedupStore{}
	entries := &memEntryCreate{}
	filters := &memFilterList{filters: []storage.Filter{{
		ID: 1, UserID: 1, Enabled: true, FeedScope: storage.FilterFeedScopeAll,
		Rules: []storage.FilterRule{{Field: "title", Pattern: "match", Op: "regex"}},
	}}}
	r := &FeedRefresher{
		Dedup:   dedup,
		Entries: entries,
		Filters: filters,
		Engine:  filter.New(filter.Config{}),
	}
	feed := storage.Feed{ID: 1, OwnerID: 1, StoreMode: storage.StoreModeFiltered}

	inserted, created, fresh, _, err := r.processEntriesFiltered(context.Background(), feed, fixedSubs(r, feed.ID, storage.Subscription{UserID: 1, FeedID: feed.ID}), []storage.CreateEntryParams{
		{Title: "skip me", Hash: "h1", URL: "https://example.com/1"},
		{Title: "match item", Hash: "h2", URL: "https://example.com/2", Content: "body"},
	}, false, &storage.UpdateFeedRefreshMetaParams{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if inserted != 1 || len(created) != 1 || fresh != 2 {
		t.Fatalf("inserted=%d created=%d fresh=%d, want 1/1/2", inserted, len(created), fresh)
	}
	if len(dedup.recorded) != 1 || dedup.recorded[0].Hash != "h1" {
		t.Fatalf("dedup recorded=%+v", dedup.recorded)
	}
	if len(entries.created) != 1 || entries.created[0].Hash != "h2" {
		t.Fatalf("full entry created=%+v", entries.created)
	}
}

// memFilteredPoll records the relay poll the refresher hands to the store,
// including which webhooks were named for each hash.
type memFilteredPoll struct {
	memEntryCreate
	dedup *memDedupStore
	last  storage.FilteredPollParams
}

func (m *memFilteredPoll) StoreFilteredPoll(ctx context.Context, p storage.FilteredPollParams) (int, []storage.Entry, error) {
	m.last = p
	n, entries, err := m.CreateEntries(ctx, p.FeedID, p.Entries)
	if err != nil {
		return 0, nil, err
	}
	if len(p.Dedup) > 0 {
		if _, err := m.dedup.RecordFeedEntryDedup(ctx, p.FeedID, p.Dedup); err != nil {
			return n, entries, err
		}
	}
	return n, entries, nil
}

func whPtr(id int64) *int64 { return &id }

func TestRelaySubscriptionWebhookWithoutFilterMatch(t *testing.T) {
	dedup := &memDedupStore{}
	entries := &memFilteredPoll{dedup: dedup}
	filters := &memFilterList{filters: []storage.Filter{{
		ID: 9, UserID: 1, Enabled: true, FeedScope: storage.FilterFeedScopeAll,
		Rules:   []storage.FilterRule{{Field: "title", Pattern: "match", Op: "regex"}},
		Actions: []storage.FilterAction{{ActionType: storage.FilterActionWebhook, ActionParam: "3"}},
	}}}
	r := &FeedRefresher{Dedup: dedup, Entries: entries, Filters: filters, Engine: filter.New(filter.Config{})}
	feed := storage.Feed{ID: 1, OwnerID: 1, StoreMode: storage.StoreModeRelay}
	sub := storage.Subscription{UserID: 1, FeedID: feed.ID, WebhookID: whPtr(6)}

	_, _, _, _, err := r.processEntriesFiltered(context.Background(), feed, fixedSubs(r, feed.ID, sub), []storage.CreateEntryParams{
		{Title: "other item", Hash: "h-plain", URL: "https://example.com/1"},
		{Title: "match item", Hash: "h-hit", URL: "https://example.com/2"},
	}, true, &storage.UpdateFeedRefreshMetaParams{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries.last.Dedup) != 0 {
		t.Fatalf("dedup=%+v, both items have a delivery target", entries.last.Dedup)
	}
	got := map[string][]int64{}
	for hash, rec := range entries.last.RelayRecipients {
		for _, rc := range rec {
			got[hash] = append(got[hash], rc.WebhookID)
		}
	}
	if len(got["h-plain"]) != 1 || got["h-plain"][0] != 6 {
		t.Fatalf("plain recipients=%v, want subscription webhook 6", got["h-plain"])
	}
	if len(got["h-hit"]) != 2 || got["h-hit"][0] != 3 || got["h-hit"][1] != 6 {
		t.Fatalf("matched recipients=%v, want filter webhook 3 then subscription webhook 6", got["h-hit"])
	}

	// No subscription webhook: the unmatched item collapses to a hash, the
	// filter match is still delivered.
	dedup = &memDedupStore{}
	entries = &memFilteredPoll{dedup: dedup}
	r.Dedup, r.Entries = dedup, entries
	_, _, _, _, err = r.processEntriesFiltered(context.Background(), feed, fixedSubs(r, feed.ID, storage.Subscription{UserID: 1, FeedID: feed.ID}), []storage.CreateEntryParams{
		{Title: "other item", Hash: "h-plain", URL: "https://example.com/1"},
		{Title: "match item", Hash: "h-hit", URL: "https://example.com/2"},
	}, true, &storage.UpdateFeedRefreshMetaParams{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries.last.Dedup) != 1 || entries.last.Dedup[0].Hash != "h-plain" {
		t.Fatalf("dedup=%+v, want the unmatched item", entries.last.Dedup)
	}
	if len(entries.last.Entries) != 1 || entries.last.Entries[0].Hash != "h-hit" {
		t.Fatalf("entries=%+v, want the filter match", entries.last.Entries)
	}
	if rec := entries.last.RelayRecipients["h-hit"]; len(rec) != 1 || rec[0].WebhookID != 3 {
		t.Fatalf("matched recipients=%+v, want filter webhook 3", rec)
	}
	if rec := entries.last.RelayRecipients["h-plain"]; len(rec) != 0 {
		t.Fatalf("plain recipients=%+v, want none", rec)
	}
}

func TestStoreMode(t *testing.T) {
	r := &FeedRefresher{StoreEntriesMode: "full"}
	if got := r.storeMode(storage.Feed{StoreMode: storage.StoreModeFiltered}); got != storage.StoreModeFiltered {
		t.Fatalf("per-feed filtered: got %q", got)
	}
	if got := r.storeMode(storage.Feed{}); got != storage.StoreModeFull {
		t.Fatalf("default: got %q", got)
	}
	r.StoreEntriesMode = "dedup_only"
	if got := r.storeMode(storage.Feed{}); got != storage.StoreModeFiltered {
		t.Fatalf("dedup_only floor: got %q", got)
	}
	if got := r.storeMode(storage.Feed{StoreMode: storage.StoreModeRelay}); got != storage.StoreModeRelay {
		t.Fatalf("dedup_only keeps relay: got %q", got)
	}
	r.StoreEntriesMode = "relay"
	if got := r.storeMode(storage.Feed{}); got != storage.StoreModeRelay {
		t.Fatalf("relay floor: got %q", got)
	}
}
