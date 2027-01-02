package vk

import (
	"context"
	"fmt"
	"sync"
	"time"

	"rssam/internal/bridge/v1"
	"rssam/internal/model"
)

// Handler is the VK bridge: a feed is either a search (newsfeed.search,
// vk-search://q) or one wall (wall.get, https://vk.com/name); the URL decides
// on every poll. Search keeps a time cursor in FetchState; a wall keeps no
// cursor (see fetchWall).
type Handler struct {
	client *Client
	cfgMu  sync.RWMutex
	cfg    Config

	mu          sync.Mutex
	rateLimited map[string]time.Time // normalized query -> until
}

func NewHandler(client *Client, cfg Config) *Handler {
	return &Handler{
		client:      client,
		cfg:         cfg.withDefaults(),
		rateLimited: make(map[string]time.Time),
	}
}

// UpdateConfig replaces global VK bridge settings at runtime.
func (h *Handler) UpdateConfig(cfg Config) {
	cfg = cfg.withDefaults()
	h.cfgMu.Lock()
	h.cfg = cfg
	h.cfgMu.Unlock()
	if h.client != nil {
		h.client.UpdateConfig(cfg)
	}
}

func (h *Handler) Name() string { return FeedType }

func (h *Handler) DetectFeedType(feedURL string) string {
	if DetectFeedURL(feedURL) || DetectGroupFeedURL(feedURL) {
		return FeedType
	}
	return ""
}

// FetchState is per-feed bridge cursor for VK search.
type FetchState struct {
	Query            string     `json:"q,omitempty"`
	LastEndTime      int64      `json:"last_end_time,omitempty"`
	RateLimitedUntil *time.Time `json:"rate_limited_until,omitempty"`
}

// FetchResult is the outcome of a VK search poll.
type FetchResult struct {
	Entries []bridge.Entry
	State   FetchState
}

// Fetch implements bridge.Handler; State is FetchState for searches and
// empty for walls.
func (h *Handler) Fetch(ctx context.Context, req bridge.Request) (bridge.Response, error) {
	if !DetectFeedURL(req.FeedURL) {
		return h.fetchWall(ctx, req)
	}
	var st FetchState
	_ = bridge.DecodeState(req.State, &st)
	res, err := h.fetch(ctx, req.FeedURL, st)
	return bridge.Response{Entries: res.Entries, State: bridge.EncodeState(res.State)}, err
}

func (h *Handler) fetch(ctx context.Context, feedURL string, st FetchState) (FetchResult, error) {
	if h == nil || h.client == nil {
		return FetchResult{}, ErrMissingToken
	}

	query, err := ResolveQuery(feedURL, st.Query)
	if err != nil {
		return FetchResult{}, err
	}
	st.Query = query

	now := time.Now().UTC()
	if st.RateLimitedUntil != nil && now.Before(*st.RateLimitedUntil) {
		return FetchResult{State: st}, fmt.Errorf("vk: rate limited until %s", st.RateLimitedUntil.Format(time.RFC3339))
	}
	if h.isQueryRateLimited(query, now) {
		return FetchResult{State: st}, fmt.Errorf("vk: rate limited (in-memory)")
	}

	lastEnd := st.LastEndTime
	win := ComputeTimeWindow(lastEnd, h.config().DefaultLookback, h.config().Overlap, now)

	// Split only overflowing windows, retaining a hard request budget. All
	// subwindows must succeed before the high-water cursor advances.
	const maxSearchPages = 10
	const maxSearchRequests = 40
	requests := 0
	count := min(h.config().DefaultCount, 100)
	var fetchWindow func(int64, int64) ([]bridge.Entry, error)
	fetchWindow = func(start, end int64) ([]bridge.Entry, error) {
		next := ""
		seen := map[string]bool{}
		var entries []bridge.Entry
		for page := 0; page < maxSearchPages; page++ {
			requests++
			if requests > maxSearchRequests {
				return nil, fmt.Errorf("vk: search request budget exhausted")
			}
			body, apiErr, err := h.client.Search(ctx, SearchParams{Query: query, Count: count, StartTime: start, EndTime: end, StartFrom: next})
			if err != nil {
				return nil, err
			}
			if apiErr != nil {
				if apiErr.ErrorCode == 6 {
					until := now.Add(h.config().RateLimitCooldown)
					st.RateLimitedUntil = &until
					h.setQueryRateLimit(query, until)
					return nil, fmt.Errorf("vk: rate limited (error %d)", apiErr.ErrorCode)
				}
				return nil, mapAPIError(apiErr, now, h.config().RateLimitCooldown)
			}
			ownerNames := buildOwnerNames(body.Profiles, body.Groups)
			for _, post := range body.Items {
				entries = append(entries, entryFromPost(post, ownerNames))
			}
			fullLimit := page == maxSearchPages-1 && (body.NextFrom != "" || len(body.Items) >= count)
			if fullLimit {
				// Inclusive boundaries intentionally overlap at midpoint;
				// entry hashes deduplicate the shared boundary safely.
				if end-start <= 1 {
					return nil, fmt.Errorf("vk: search cannot safely split saturated time window")
				}
				mid := start + (end-start)/2
				left, e := fetchWindow(start, mid)
				if e != nil {
					return nil, e
				}
				right, e := fetchWindow(mid, end)
				if e != nil {
					return nil, e
				}
				return append(left, right...), nil
			}
			if body.NextFrom == "" {
				return entries, nil
			}
			if seen[body.NextFrom] {
				return nil, fmt.Errorf("vk: repeated pagination token")
			}
			seen[body.NextFrom] = true
			next = body.NextFrom
		}
		return nil, fmt.Errorf("vk: search pagination incomplete")
	}
	entries, err := fetchWindow(win.StartTime, win.EndTime)
	if err != nil {
		if st.RateLimitedUntil != nil {
			return FetchResult{State: st}, err
		}
		return FetchResult{}, err
	}

	st.LastEndTime = win.EndTime
	st.RateLimitedUntil = nil

	return FetchResult{
		Entries: entries,
		State:   st,
	}, nil
}

func entryFromPost(post wallPost, ownerNames map[int]string) bridge.Entry {
	entryURL := model.NormalizeURL(postURL(post.OwnerID, post.ID))
	title := titleFromPost(post)
	content := BuildContentHTML(post, ownerNames)
	author := postAuthor(post, ownerNames)

	var pub *time.Time
	if post.Date > 0 {
		t := time.Unix(int64(post.Date), 0).UTC()
		pub = &t
	}

	hash := model.DedupHashFromString(DedupKey(post.OwnerID, post.ID))

	var authorPtr *string
	if author != "" {
		authorPtr = &author
	}

	return bridge.Entry{
		Title:       title,
		URL:         entryURL,
		Content:     content,
		Author:      authorPtr,
		PublishedAt: pub,
		Hash:        hash,
	}
}

func (h *Handler) isQueryRateLimited(query string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for q, until := range h.rateLimited {
		if !now.Before(until) {
			delete(h.rateLimited, q)
		}
	}
	until, ok := h.rateLimited[query]
	return ok && now.Before(until)
}

func (h *Handler) setQueryRateLimit(query string, until time.Time) {
	h.mu.Lock()
	h.rateLimited[query] = until
	h.mu.Unlock()
}

func (h *Handler) config() Config {
	h.cfgMu.RLock()
	defer h.cfgMu.RUnlock()
	return h.cfg
}
