//go:build integration

package storage

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestIntegrationConcurrentRSSLegacyClaim(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	u, err := s.CreateUser(ctx, CreateUserParams{Username: fmt.Sprintf("claim_%d", time.Now().UnixNano()), PasswordHash: "x"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.DeleteUser(ctx, u.ID)
	f, err := s.CreateFeed(ctx, u.ID, CreateFeedParams{FeedURL: fmt.Sprintf("https://example.com/claim/%d", time.Now().UnixNano()), Title: "claim", FeedType: "rss", IntervalMinutes: 5})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var total int
	var errs []error
	for _, alias := range []string{"alias-one", "alias-two"} {
		wg.Add(1)
		go func(a string) {
			defer wg.Done()
			won, e := s.SaveRSSLegacyClaims(ctx, f.ID, []RSSLegacyClaim{{LegacyHash: "old", AliasHash: a}})
			mu.Lock()
			defer mu.Unlock()
			total += len(won)
			if e != nil {
				errs = append(errs, e)
			}
		}(alias)
	}
	wg.Wait()
	if len(errs) != 0 || total != 1 {
		t.Fatalf("won=%d errors=%v", total, errs)
	}
	known, err := s.FilterKnownEntryHashes(ctx, f.ID, []string{"alias-one", "alias-two"})
	if err != nil || len(known) != 1 {
		t.Fatalf("known=%v err=%v", known, err)
	}
}
