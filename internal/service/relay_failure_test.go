package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"rssam/internal/filter"
	"rssam/internal/reader"
	"rssam/internal/storage"
)

type failedEntryWriter struct{ storage.EntryStore }

func (w failedEntryWriter) CreateEntries(context.Context, int64, []storage.CreateEntryParams) (int, []storage.Entry, error) {
	return 0, nil, errors.New("simulated failure")
}

type captureFailureStore struct {
	*statusFeedStore
	failure storage.RecordFeedPollFailureParams
}

func (s *captureFailureStore) RecordFeedPollFailure(ctx context.Context, p storage.RecordFeedPollFailureParams) error {
	s.failure = p
	return s.statusFeedStore.RecordFeedPollFailure(ctx, p)
}
func TestRefreshFailureDoesNotAdvanceBridgeCursor(t *testing.T) {
	feed := storage.Feed{ID: 7, OwnerID: 1, FeedURL: "https://example.com/f", IntervalMinutes: 10, BridgeState: []byte(`{"cursor":1}`)}
	h := &stubHandler{res: reader.FetchResponse{Entries: []storage.CreateEntryParams{{Title: "a", URL: "https://example.com/a", Hash: "a"}}, BridgeState: reader.BridgeState{"cursor": json.RawMessage(`2`)}}}
	r, fs, _, _ := newStatusRefresher(h, feed)
	capture := &captureFailureStore{statusFeedStore: fs}
	r.Feeds = capture
	r.Entries = failedEntryWriter{}
	if _, err := r.RefreshLoadedFeed(context.Background(), feed); !errors.Is(err, ErrCreateEntries) {
		t.Fatalf("expected storage failure: %v", err)
	}
	if len(capture.failure.BridgeState) != 0 {
		t.Fatalf("uncommitted cursor persisted: %s", capture.failure.BridgeState)
	}
}

func TestEmpty202FailsPollAndPreservesValidators(t *testing.T) {
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("If-None-Match") != `"old"` {
			t.Errorf("validator=%q", r.Header.Get("If-None-Match"))
		}
		w.Header().Set("ETag", `"new"`)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer ts.Close()
	feed := storage.Feed{ID: 8, OwnerID: 1, FeedURL: ts.URL, FeedType: "rss", IntervalMinutes: 5, ETag: `"old"`, BridgeState: []byte(`{"rss":{"body":"old","identity_v2":true}}`)}
	handler := reader.NewRSSHandler(reader.NewRSSFetcher(ts.Client(), "test", nil, ""))
	r, fs, pl, _ := newStatusRefresher(handler, feed)
	for i := 0; i < 2; i++ {
		if _, err := r.RefreshLoadedFeed(context.Background(), feed); !errors.Is(err, ErrFetchFeed) {
			t.Fatalf("202 poll %d: %v", i, err)
		}
	}
	if calls != 2 || fs.failures != 2 || fs.updates != 0 || len(pl.rows) != 2 || pl.rows[0].OK {
		t.Fatalf("poll calls=%d failures=%d updates=%d log=%+v", calls, fs.failures, fs.updates, pl.rows)
	}
	if fs.feed.ETag != `"old"` {
		t.Fatalf("etag changed: %q", fs.feed.ETag)
	}
}

type subscriberFailure struct{}

func (subscriberFailure) ListFeedSubscribers(context.Context, int64) ([]storage.Subscription, error) {
	return nil, errors.New("db unavailable")
}
func TestFilteredSubscriberFailureDoesNotRememberHashes(t *testing.T) {
	d := &memDedupStore{}
	e := &memFilteredPoll{dedup: d}
	r := &FeedRefresher{Dedup: d, Entries: e, Filters: &memFilterList{}, Engine: filter.New(filter.Config{}), Subscribers: subscriberFailure{}}
	f := storage.Feed{ID: 1}
	_, _, _, _, err := r.processEntriesFiltered(context.Background(), f, &feedSubs{r: r, feedID: 1}, []storage.CreateEntryParams{{Hash: "x"}}, false, &storage.UpdateFeedRefreshMetaParams{}, false)
	if err == nil || len(d.recorded) != 0 {
		t.Fatalf("err=%v recorded=%v", err, d.recorded)
	}
}
func TestManualRSSRefreshBypassesConditionalHeaders(t *testing.T) {
	var etag, modified string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		etag = r.Header.Get("If-None-Match")
		modified = r.Header.Get("If-Modified-Since")
		_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>T</title><item><title>one</title><link>https://example.com/a</link></item></channel></rss>`))
	}))
	defer ts.Close()
	f := storage.Feed{ID: 8, FeedURL: ts.URL, FeedType: "rss", ETag: `"old"`, LastModified: "Mon, 02 Jan 2006 15:04:05 GMT", IntervalMinutes: 5, BridgeState: []byte(`{"rss":{"body":"old","identity_v2":true}}`)}
	r, _, _, _ := newStatusRefresher(reader.NewRSSHandler(reader.NewRSSFetcher(ts.Client(), "", nil, "")), f)
	if _, err := r.RefreshFeedManual(context.Background(), f.ID); err != nil {
		t.Fatal(err)
	}
	if etag != "" || modified != "" {
		t.Fatalf("sent conditional headers %q %q", etag, modified)
	}
}
