package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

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
	feed := storage.Feed{ID: 8, OwnerID: 1, FeedURL: ts.URL, FeedType: "rss", IntervalMinutes: 5, ETag: `"old"`, BridgeState: []byte(`{"rss":{"body":"old"}}`)}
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
