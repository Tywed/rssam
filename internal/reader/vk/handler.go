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

	// Follow VK's opaque next_from token, retaining the original time window.
	// If the limit is reached or a token repeats, fail without advancing the
	// cursor rather than permanently skip an unseen page.
	const maxSearchPages = 10
	next := ""
	seen := map[string]bool{}
	var entries []bridge.Entry
	for page := 0; page < maxSearchPages; page++ {
		body, apiErr, err := h.client.Search(ctx, SearchParams{
			Query: query, Count: h.config().DefaultCount,
			StartTime: win.StartTime, EndTime: win.EndTime, StartFrom: next,
		})
		if err != nil {
			return FetchResult{}, err
		}
		if apiErr != nil {
			if apiErr.ErrorCode == 6 {
				until := now.Add(h.config().RateLimitCooldown)
				st.RateLimitedUntil = &until
				h.setQueryRateLimit(query, until)
				return FetchResult{State: st}, fmt.Errorf("vk: rate limited (error %d)", apiErr.ErrorCode)
			}
			return FetchResult{}, mapAPIError(apiErr, now, h.config().RateLimitCooldown)
		}
		ownerNames := buildOwnerNames(body.Profiles, body.Groups)
		for _, post := range body.Items {
			// The overlapping time window intentionally reaches before the
			// cursor: storage dedup, not timestamp, identifies old posts.
			entries = append(entries, entryFromPost(post, ownerNames))
		}
		if body.NextFrom == "" {
			// VK may stop exposing further results at its search cap. A full
			// last allowed page is ambiguous, so do not advance the cursor.
			if page == maxSearchPages-1 && len(body.Items) >= h.config().DefaultCount {
				return FetchResult{}, fmt.Errorf("vk: search pagination limit reached")
			}
			break
		}
		if seen[body.NextFrom] || page == maxSearchPages-1 {
			return FetchResult{}, fmt.Errorf("vk: search pagination incomplete")
		}
		seen[body.NextFrom] = true
		next = body.NextFrom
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
