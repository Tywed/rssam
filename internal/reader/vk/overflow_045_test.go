package vk

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestSearchOverflowSplitsWindowAndKeepsBothSides(t *testing.T) {
	var firstStart, firstEnd string
	calls := 0
	children := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		q := r.URL.Query()
		start, end := q.Get("start_time"), q.Get("end_time")
		if firstStart == "" {
			firstStart, firstEnd = start, end
		}
		token := ""
		id := calls
		if start == firstStart && end == firstEnd {
			token = fmt.Sprintf("page-%d", calls)
		} else {
			children[start+":"+end] = true
		}
		_ = json.NewEncoder(w).Encode(searchResponse{Response: &searchResponseBody{NextFrom: token, Items: []wallPost{{ID: id, OwnerID: 1, Date: 100, Text: "test"}}}})
	}))
	defer srv.Close()
	c := &Client{http: srv.Client(), cfg: Config{AccessToken: "tok"}, apiURL: srv.URL}
	h := NewHandler(c, Config{AccessToken: "tok"})
	res, err := h.fetch(context.Background(), "vk-search://test", FetchState{LastEndTime: time.Now().Add(-10 * time.Minute).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 12 || len(children) != 2 || len(res.Entries) != 2 || res.State.LastEndTime <= 0 {
		t.Fatalf("calls=%d children=%v entries=%d state=%+v", calls, children, len(res.Entries), res.State)
	}
}
func TestSearchOverflowSameSecondFailsWithoutCursor(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		q := r.URL.Query()
		start, _ := strconv.ParseInt(q.Get("start_time"), 10, 64)
		end, _ := strconv.ParseInt(q.Get("end_time"), 10, 64)
		_ = json.NewEncoder(w).Encode(searchResponse{Response: &searchResponseBody{NextFrom: fmt.Sprint(calls), Items: []wallPost{{ID: calls, OwnerID: 1, Date: int(start)}}}})
		_ = end
	}))
	defer srv.Close()
	c := &Client{http: srv.Client(), cfg: Config{AccessToken: "tok"}, apiURL: srv.URL}
	h := NewHandler(c, Config{AccessToken: "tok", Overlap: time.Nanosecond})
	result, err := h.fetch(context.Background(), "vk-search://test", FetchState{LastEndTime: time.Now().Unix()})
	if err == nil || result.State.LastEndTime != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}
