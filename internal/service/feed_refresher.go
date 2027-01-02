package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"rssam/internal/bridge/v1"
	"rssam/internal/proxy"
	maxbridge "rssam/internal/reader/max"
	"rssam/internal/reader/telegram"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"rssam/internal/filter"
	"rssam/internal/metrics"
	"rssam/internal/reader"
	"rssam/internal/storage"

	"github.com/cespare/xxhash/v2"
)

// FeedSubscribers is the slice of the subscription store the refresher needs.
type FeedSubscribers interface {
	ListFeedSubscribers(ctx context.Context, feedID int64) ([]storage.Subscription, error)
}

type FeedRefresher struct {
	Feeds    storage.FeedStore
	Entries  storage.EntryStore
	Dedup    storage.EntryDedupStore
	Registry *reader.HandlerRegistry
	// Subscribers lists who reads a feed: filters, webhooks and realtime
	// events are applied per subscriber (nil = nobody, as for a feed with no
	// subscribers).
	Subscribers FeedSubscribers

	Filters storage.FilterStore
	Matches storage.FilterMatchStore
	Labels  storage.LabelStore
	Engine  *filter.Engine
	// Queries evaluates `query` rules in SQL (nil = such rules never match).
	Queries filter.QueryMatcher

	Webhooks    storage.WebhookStore
	WebhookLogs storage.WebhookLogStore

	// PollLog receives one row per finished poll attempt (nil = history off).
	PollLog storage.FeedPollLogStore

	Realtime RealtimePublisher

	// Log receives persistence errors that must not abort a poll but must not
	// disappear either (nil = slog.Default()).
	Log *slog.Logger

	// StoreEntriesMode is the instance floor of feeds' store_mode — see
	// STORE_ENTRIES_MODE.
	StoreEntriesMode string

	// CircuitBreakerThreshold consecutive poll errors before pausing background polling (0 = default 10).
	CircuitBreakerThreshold int

	MinPollInterval time.Duration
	MaxPollInterval time.Duration
	// AdaptiveMaxInterval caps adaptive_interval feeds; Activity supplies the
	// weekly item count (nil = adaptive polling off).
	AdaptiveMaxInterval time.Duration
	Activity            storage.FeedActivityStore
	// SilentAfter / SilentInterval mirror FEED_SILENT_DAYS /
	// FEED_SILENT_INTERVAL: a healthy feed without an item for SilentAfter
	// is polled every SilentInterval instead of its own interval (either 0
	// = off).
	SilentAfter    time.Duration
	SilentInterval time.Duration
	// DormantAfter / DormantInterval mirror FEED_DORMANT_DAYS /
	// FEED_DORMANT_INTERVAL: the second, slower tier of the same rule.
	DormantAfter    time.Duration
	DormantInterval time.Duration

	// PollHours supplies per-category polling windows (nil = no windows).
	PollHours storage.CategoryPollHoursStore

	// okLogged holds the feeds whose latest poll-log row this process has
	// confirmed to be "ok": the row of a healthy feed does not change on the
	// next successful poll, so the poll log is not asked again until the
	// feed fails (or the process restarts).
	okLogged sync.Map
	// soft counts the soft failures in a row of each feed (softFailureLimit).
	soft softStreaks
	// Hosts caps concurrent polls per source host (nil = no cap).
	Hosts *HostLimiter

	filterCache    ttlCache[[]storage.Filter]
	pollHoursCache ttlCache[pollHoursCacheItem]
}

// storeMode resolves the feed's effective storage mode: the instance
// setting only ever raises it (dedup_only → at least filtered, relay →
// relay).
func (r *FeedRefresher) storeMode(feed storage.Feed) string {
	mode, err := storage.NormalizeStoreMode(feed.StoreMode)
	if err != nil {
		mode = storage.StoreModeFull
	}
	switch strings.ToLower(strings.TrimSpace(r.StoreEntriesMode)) {
	case storage.StoreModeRelay:
		return storage.StoreModeRelay
	case "dedup_only", storage.StoreModeFiltered:
		if mode == storage.StoreModeFull {
			return storage.StoreModeFiltered
		}
	}
	return mode
}

type RealtimePublisher interface {
	// PublishNewEntries notifies every subscriber in subs; feed carries the
	// catalog row, each subscription its own category.
	PublishNewEntries(ctx context.Context, feed storage.Feed, subs []storage.Subscription, newEntries []storage.Entry)
	// PublishFeedStatusChanged receives the feed as it looks *after* the poll
	// was persisted (ParsingErrorCount, PollPaused, NextCheckAt, LastError,
	// LastCheckedAt are already updated on the copy). subs are the feed's
	// subscriptions as loaded for the poll (nil when unknown).
	PublishFeedStatusChanged(feed storage.Feed, subs []storage.Subscription, err error)
}

var (
	ErrFetchFeed     = errors.New("fetch feed")
	ErrCreateEntries = errors.New("create entries")
)

func (r *FeedRefresher) circuitThreshold() int {
	if r.CircuitBreakerThreshold > 0 {
		return r.CircuitBreakerThreshold
	}
	return 10
}

func (r *FeedRefresher) logger() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// recordFailure persists the circuit-breaker counter, refresh meta and the
// error-backoff next_check_at for a failed poll, and returns the feed as it
// now looks in the database (for the WebSocket status event). Persistence
// errors are logged, not swallowed: a dead database would otherwise silently
// stop feeds from being paused/marked.
func (r *FeedRefresher) recordFailure(ctx context.Context, feed storage.Feed, now time.Time, cause error, bridgeState []byte) storage.Feed {
	after := feed
	after.ParsingErrorCount = feed.ParsingErrorCount + 1
	after.PollPaused = feed.PollPaused || after.ParsingErrorCount >= r.circuitThreshold()
	after.LastError = storage.RedactFeedError(cause)
	after.LastCheckedAt = &now
	// Same backoff the worker applies to the job: base interval × 2^errors.
	// A bot challenge skips the walk: it will not clear by itself.
	min, max := r.pollBounds()
	next := storage.FeedNextCheckAfterError(now, feed.IntervalMinutes, after.ParsingErrorCount, min, max)
	if errors.Is(cause, reader.ErrBotChallenge) {
		next = now.Add(max)
	}
	after.NextCheckAt = &next
	if err := r.Feeds.RecordFeedPollFailure(ctx, storage.RecordFeedPollFailureParams{
		ID:          feed.ID,
		Error:       after.LastError,
		Threshold:   r.circuitThreshold(),
		CheckedAt:   now,
		NextCheckAt: next,
		BridgeState: bridgeState,
	}); err != nil {
		r.logger().Error("record feed poll failure failed", "feed_id", feed.ID, "err", err)
	}
	return after
}

// recordPoll appends one row to the per-feed poll history (best effort).
// feed is the row as loaded before the poll: a feed that was healthy and
// stayed healthy leaves the history untouched (RecordFeedPoll would find
// its ok row and do nothing), so the call is skipped once that row is known.
func (r *FeedRefresher) recordPoll(ctx context.Context, feed storage.Feed, at time.Time, started time.Time, inserted int, cause error) {
	if r.PollLog == nil {
		return
	}
	feedID := feed.ID
	if cause == nil && feed.LastError == "" {
		if _, ok := r.okLogged.Load(feedID); ok {
			return
		}
	}
	p := storage.RecordFeedPollParams{
		FeedID:   feedID,
		At:       at,
		OK:       cause == nil,
		Inserted: inserted,
		Duration: time.Since(started),
	}
	if cause != nil {
		p.Error = storage.RedactFeedError(cause)
	}
	if err := r.PollLog.RecordFeedPoll(ctx, p); err != nil {
		r.logger().Warn("record feed poll log failed", "feed_id", feedID, "err", err)
		return
	}
	if cause == nil {
		r.okLogged.Store(feedID, struct{}{})
	} else {
		r.okLogged.Delete(feedID)
	}
}

func (r *FeedRefresher) pollBounds() (min, max time.Duration) {
	min = r.MinPollInterval
	if min <= 0 {
		min = time.Minute
	}
	max = r.MaxPollInterval
	if max <= 0 {
		max = 24 * time.Hour
	}
	return min, max
}

func (r *FeedRefresher) scheduleNextCheck(ctx context.Context, feedID int64, intervalMinutes int, from time.Time) (time.Time, error) {
	min, max := r.pollBounds()
	next := storage.FeedNextCheckAt(from, intervalMinutes, min, max)
	if r.Feeds == nil {
		return next, nil
	}
	return next, r.Feeds.SetFeedNextCheckAt(ctx, feedID, next)
}

// RescheduleFeed sets next_check_at from now using the feed interval (e.g. after interval change).
func (r *FeedRefresher) RescheduleFeed(ctx context.Context, feedID int64, intervalMinutes int) error {
	_, err := r.scheduleNextCheck(ctx, feedID, intervalMinutes, time.Now().UTC())
	return err
}

// RefreshFeed polls a feed and persists entries. Use ResetCircuit first for manual recovery.
func (r *FeedRefresher) RefreshFeed(ctx context.Context, feedID int64) (inserted int, err error) {
	if r.Feeds == nil || r.Entries == nil || r.Registry == nil {
		return 0, errors.New("feed refresher is not configured")
	}
	feed, err := r.Feeds.GetFeedByID(ctx, feedID)
	if err != nil {
		return 0, fmt.Errorf("get feed: %w", err)
	}
	return r.RefreshLoadedFeed(ctx, feed)
}

// RefreshLoadedFeed polls an already-loaded feed (worker already fetched it for pause checks).
func (r *FeedRefresher) RefreshLoadedFeed(ctx context.Context, feed storage.Feed) (inserted int, err error) {
	return r.refreshLoaded(ctx, feed, false)
}

// RefreshFeedManual resets the circuit breaker then polls (POST /v1/feeds/{id}/refresh).
func (r *FeedRefresher) RefreshFeedManual(ctx context.Context, feedID int64) (inserted int, err error) {
	if r.Feeds != nil {
		if err := r.Feeds.ResetFeedPollCircuit(ctx, feedID); err != nil {
			r.logger().Warn("reset feed poll circuit failed", "feed_id", feedID, "err", err)
		}
	}
	if r.Feeds == nil || r.Entries == nil || r.Registry == nil {
		return 0, errors.New("feed refresher is not configured")
	}
	feed, err := r.Feeds.GetFeedByID(ctx, feedID)
	if err != nil {
		return 0, fmt.Errorf("get feed: %w", err)
	}
	feed.PollPaused = false
	feed.ParsingErrorCount = 0
	return r.refreshLoaded(ctx, feed, true)
}

func (r *FeedRefresher) refreshLoaded(ctx context.Context, feed storage.Feed, manual bool) (inserted int, err error) {
	if r.Feeds == nil || r.Entries == nil || r.Registry == nil {
		return 0, errors.New("feed refresher is not configured")
	}
	feedID := feed.ID
	if feed.FeedType == reader.FeedTypeInbound {
		return 0, ErrInboundFeed
	}
	if !manual && storage.FeedPollingBlocked(feed) {
		return 0, ErrFeedCircuitOpen
	}

	started := time.Now()
	now := started.UTC()
	subs := &feedSubs{r: r, feedID: feedID}
	window, hasWindow := r.pollWindow(ctx, feed)
	if !manual && hasWindow && !window.Contains(now) {
		return 0, ErrOutsidePollWindow{At: window.NextOpen(now)}
	}
	if !manual {
		host := PollHost(feed.FeedURL, feed.FeedType)
		release, ok := r.Hosts.Acquire(host)
		if !ok {
			return 0, ErrHostBusy{Host: host, At: hostBusyRetry(now, feedID)}
		}
		defer release()
	}
	bridgeState := reader.ParseBridgeState(feed.BridgeState)
	if manual {
		bridgeState = fullRefetchState(&feed, bridgeState)
	}
	// A bug in a bridge is this feed's failure, not the worker's end:
	// counted, logged, backed off like any other.
	defer func() {
		if v := recover(); v != nil {
			cause := recoveredPanic(r.logger(), v, "feed_id", feedID, "feed_type", feed.FeedType)
			inserted, err = 0, r.failPoll(ctx, feed, subs, now, started, bridgeState, cause, ErrFetchFeed, false)
		}
	}()

	etagRequest, lastModifiedRequest := feed.ETag, feed.LastModified
	if manual {
		etagRequest, lastModifiedRequest = "", ""
	}
	res, fetchErr := r.Registry.Fetch(ctx, reader.FetchRequest{
		FeedURL:       feed.FeedURL,
		FeedType:      feed.FeedType,
		UserAgent:     feed.UserAgent,
		ETag:          etagRequest,
		LastModified:  lastModifiedRequest,
		BridgeState:   bridgeState,
		FetchViaProxy: feed.FetchViaProxy,
		TLSInsecure:   feed.TLSInsecure,
	})
	if fetchErr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			// The process is stopping (not the fetch timing out): nothing
			// is known about the source, nothing is recorded.
			return 0, fetchErr
		}
		if proxy.IsUnavailable(fetchErr) {
			// The proxy path failed before the source was asked; the feed
			// keeps its ordinary schedule and its error counter.
			fetchErr = ErrProxyUnavailable{At: r.nextCheckAfterPoll(ctx, feed, now, time.Time{}), Err: fetchErr}
		}
		if le, ok := bridge.AsLayout(fetchErr); ok {
			return 0, r.deferLayout(ctx, feed, now, le)
		}
		if _, ok := reader.RetryAt(fetchErr); ok {
			// Our own limiter (Max rate limit, Telegram slots, proxy pool)
			// said "not now": nothing was fetched, so the feed is neither
			// failed nor polled. Like a poll outside poll_hours it leaves no
			// poll-log row — on a fleet of Max/Telegram feeds the ok/deferred
			// alternation defeated repeat_count coalescing and produced
			// 3 M poll-log INSERT+DELETE a month for nothing.
			return 0, fetchErr
		}
		if !manual && feed.ParsingErrorCount == 0 && !errors.Is(fetchErr, reader.ErrFeedGone) && IsSoftFailure(fetchErr) && r.soft.next(feedID) {
			next := r.nextCheckAfterPoll(ctx, feed, now, time.Time{})
			if silentNext, silent := r.silentNextCheck(feed, now, next); silent {
				next = silentNext
			}
			if hasWindow {
				next = window.NextOpen(next)
			}
			return 0, r.deferSoft(ctx, feed, now, next, fetchErr)
		}
		return 0, r.failPoll(ctx, feed, subs, now, started, res.BridgeState, fetchErr, ErrFetchFeed, errors.Is(fetchErr, reader.ErrFeedGone))
	}
	r.soft.reset(feedID)

	etag := strings.TrimSpace(res.ETag)
	lastMod := strings.TrimSpace(res.LastModified)
	if !res.ValidatorsAuthoritative {
		if etag == "" {
			etag = feed.ETag
		}
		if lastMod == "" {
			lastMod = feed.LastModified
		}
	}
	next := r.nextCheckAfterPoll(ctx, feed, now, res.MinNextCheck)
	silentNext, silent := r.silentNextCheck(feed, now, next)
	if silent {
		next = silentNext
	}
	if hasWindow {
		next = window.NextOpen(next)
	}
	movedTo := movedFeedURL(feed, res.NewURL)
	if movedTo != "" {
		r.logger().Info("feed moved permanently", "feed_id", feedID, "from", feed.FeedURL, "to", movedTo)
	}
	meta := storage.UpdateFeedRefreshMetaParams{
		ID:            feedID,
		ETag:          etag,
		LastModified:  lastMod,
		LastCheckedAt: now,
		LastError:     "",
		BridgeState:   bridgeStateJSON(res.BridgeState),
		NextCheckAt:   &next,
		NewFeedURL:    movedTo,
		Succeeded:     true,
	}

	// NewEntries counts items the feed delivered for the first time,
	// including hash-only ones that never become entries; it stamps
	// last_entry_at.
	metaStored := false
	if !res.NotModified {
		var insertedEntries []storage.Entry
		inserted, insertedEntries, metaStored, err = r.storeFetched(ctx, feed, subs, res.Entries, &meta)
		if err != nil {
			// The source cursor belongs to the uncommitted entries: never advance it on a storage failure.
			return 0, r.failPoll(ctx, feed, subs, now, started, reader.BridgeState{}, err, ErrCreateEntries, false)
		}
		// Relay delivery rows are committed together with the entries.
		if r.storeMode(feed) != storage.StoreModeRelay || !metaStored {
			r.afterStore(ctx, feed, subs, insertedEntries)
		}
	}
	if silent && meta.NewEntries > 0 {
		// The feed woke up: back to its own interval from this poll on.
		next = r.nextCheckAfterPoll(ctx, feed, now, res.MinNextCheck)
		if hasWindow {
			next = window.NextOpen(next)
		}
		meta.NextCheckAt = &next
		if metaStored {
			if err := r.Feeds.SetFeedNextCheckAt(ctx, feedID, next); err != nil {
				r.logger().Error("set next_check_at after silence failed", "feed_id", feedID, "err", err)
			}
		}
	}
	if !metaStored {
		if err := r.Feeds.UpdateFeedRefreshMeta(ctx, meta); err != nil {
			r.logger().Error("update feed refresh meta failed", "feed_id", feedID, "err", err)
		}
	}
	r.recordPoll(ctx, feed, now, started, inserted, nil)
	if r.Realtime != nil {
		after := feed
		after.ParsingErrorCount = 0
		after.PollPaused = false
		after.LastError = ""
		after.LastCheckedAt = &now
		after.NextCheckAt = &next
		r.Realtime.PublishFeedStatusChanged(after, subs.loaded(), nil)
	}

	return inserted, nil
}

// fullRefetchState strips every shortcut a manual refresh must not take:
// the RSS body hash, the item-set hash and the Max and Telegram cursors.
func fullRefetchState(feed *storage.Feed, st reader.BridgeState) reader.BridgeState {
	st = reader.RSSFullRefetchState(st)
	feed.ItemsHash = ""
	switch reader.NormalizeFeedType(feed.FeedType) {
	case reader.FeedTypeMax:
		var ms maxbridge.FetchState
		_ = bridge.DecodeState(st.Raw(reader.FeedTypeMax), &ms)
		ms.LastEndTimeMs = 0
		st = st.With(reader.FeedTypeMax, bridge.EncodeState(ms))
	case reader.FeedTypeTelegram:
		var o telegram.BridgeOverride
		_ = bridge.DecodeState(st.Raw(reader.FeedTypeTelegram), &o)
		o.LastMessageID, o.LastChannel = 0, ""
		st = st.With(reader.FeedTypeTelegram, bridge.EncodeState(o))
	}
	return st
}

// failPoll records a failed poll (circuit counter, poll log, realtime
// status) and returns the error wrapped in kind. gone parks the feed the
// way an admin would: a 410 is final, neither the backoff nor the daily
// reset should poll it again; the error text stays visible on the feed
// until someone deletes it or changes the URL.
func (r *FeedRefresher) failPoll(ctx context.Context, feed storage.Feed, subs *feedSubs, now, started time.Time, state reader.BridgeState, cause, kind error, gone bool) error {
	after := r.recordFailure(ctx, feed, now, cause, bridgeStateJSON(state))
	if gone {
		if err := r.Feeds.SetFeedManualPaused(ctx, feed.ID, true); err != nil {
			r.logger().Error("pause gone feed failed", "feed_id", feed.ID, "err", err)
		} else {
			after.ManualPaused = true
		}
	}
	err := fmt.Errorf("%w: %w", kind, cause)
	r.recordPoll(ctx, feed, now, started, 0, err)
	if r.Realtime != nil {
		r.Realtime.PublishFeedStatusChanged(after, subs.loaded(), err)
	}
	return &PollFailed{Feed: after, Err: err}
}

// PollFailed is the error of a poll whose failure the refresher has already
// recorded: Feed carries the row as persisted (error count, breaker,
// next_check_at), so the caller needs no second read.
type PollFailed struct {
	Feed storage.Feed
	Err  error
}

func (e *PollFailed) Error() string { return e.Err.Error() }
func (e *PollFailed) Unwrap() error { return e.Err }

// LayoutErrorPrefix starts feeds.last_error while a bridge cannot read the
// source's page; the bridges page and the system alerter count such feeds.
const LayoutErrorPrefix = storage.LayoutErrorPrefix

// deferLayout handles a poll whose page the bridge did not recognise: the
// source may have changed its markup for everyone, so the feed is neither
// failed (no error counter, no breaker, no poll-log row) nor silently
// skipped. One UPDATE marks last_error and the next ordinary check; the
// worker does not write next_check_at again.
func (r *FeedRefresher) deferLayout(ctx context.Context, feed storage.Feed, now time.Time, le *bridge.LayoutError) error {
	next := r.nextCheckAfterPoll(ctx, feed, now, time.Time{})
	meta := storage.UpdateFeedRefreshMetaParams{
		ID:            feed.ID,
		ETag:          feed.ETag,
		LastModified:  feed.LastModified,
		LastCheckedAt: now,
		LastError:     LayoutErrorPrefix + le.Marker,
		NextCheckAt:   &next,
	}
	if err := r.Feeds.UpdateFeedRefreshMeta(ctx, meta); err != nil {
		r.logger().Error("record layout error failed", "feed_id", feed.ID, "err", err)
	}
	return ErrLayoutDeferred{At: next, Err: le}
}

// entryMetaWriter is the store that can write a poll's entries and the
// feed's refresh metadata in one transaction (PostgresStore); other stores
// get the two calls.
type entryMetaWriter interface {
	CreateEntriesWithRefreshMeta(ctx context.Context, feedID int64, entries []storage.CreateEntryParams, meta storage.UpdateFeedRefreshMetaParams) (int, []storage.Entry, error)
}

// storeFetched applies the feed's rules and stores what is new, filling in
// meta.NewEntries and meta.ItemsHash. metaStored reports that meta was
// written together with the entries and needs no further update. ItemsHash
// stays nil when the item set is the same as last time: then nothing can
// be inserted (every hash is already in entries or feed_entry_dedup) and
// the stored hash needs no update.
//
// Sanitizing is the dearest step of a poll (48 % of its CPU on a 20-item
// feed, with XML parsing at 33 %), so it runs as late as possible: a feed
// with blocked/keep rules is sanitized before the rules so that they match
// the text a reader would see; otherwise full feeds are sanitized after the
// item-set check and filtered/relay feeds after dedup, for new items only.
func (r *FeedRefresher) storeFetched(ctx context.Context, feed storage.Feed, subs *feedSubs, fetched []bridge.Entry, meta *storage.UpdateFeedRefreshMetaParams) (inserted int, insertedEntries []storage.Entry, metaStored bool, err error) {
	sanitized := strings.TrimSpace(feed.BlockedRules) != "" || strings.TrimSpace(feed.KeepRules) != ""
	if sanitized {
		reader.SanitizeEntries(fetched)
	}

	entries := reader.ApplyFeedRules(fetched, feed.BlockedRules, feed.KeepRules)
	entries = reader.ApplyURLRewriteRules(entries, feed.RewriteRules)
	h := itemSetHash(entries)
	if h != "" && h == feed.ItemsHash {
		return 0, nil, false, nil
	}
	// Legacy keys remain useful after the first upgraded poll: old items may
	// reappear later. A compact claim key assigns each old URL identity at
	// most once; no new-ID gets lost merely because it shares that URL.
	var rssKnown map[string]struct{}
	var hashes []string
	var legacyKeys []string
	for _, e := range fetched {
		if e.LegacyHash != "" && e.LegacyHash != e.Hash {
			hashes = append(hashes, e.LegacyHash)
			legacyKeys = append(legacyKeys, e.LegacyHash)
		}
	}
	if len(hashes) > 0 {
		for _, e := range fetched {
			if e.Hash != "" {
				hashes = append(hashes, e.Hash)
			}
		}
		if r.Dedup == nil {
			return 0, nil, false, fmt.Errorf("dedup store required for RSS identity transition")
		}
		known, e := r.Dedup.FilterKnownEntryHashes(ctx, feed.ID, hashes)
		rssKnown = known
		if e != nil {
			return 0, nil, false, fmt.Errorf("check RSS identities: %w", e)
		}
		oldKeys := legacyKeys[:0]
		for _, key := range legacyKeys {
			if _, ok := known[key]; ok {
				oldKeys = append(oldKeys, key)
			}
		}
		if len(oldKeys) > 0 {
			claims, ok := r.Dedup.(storage.RSSLegacyClaims)
			if !ok {
				return 0, nil, false, fmt.Errorf("RSS legacy claim store is not configured")
			}
			recorded, e := claims.KnownRSSLegacyClaims(ctx, feed.ID, oldKeys)
			if e != nil {
				return 0, nil, false, fmt.Errorf("read RSS legacy claims: %w", e)
			}
			claimed := map[string]bool{}
			// Known V2 IDs already occupy the legacy key, even when their order
			// in the upstream document changes.
			for _, item := range fetched {
				if item.LegacyHash == "" || item.Hash == item.LegacyHash {
					continue
				}
				_, old := known[item.LegacyHash]
				_, seen := known[item.Hash]
				_, marked := recorded[item.LegacyHash]
				if marked || (old && seen) {
					claimed[item.LegacyHash] = true
				}
			}
			var newClaims []storage.RSSLegacyClaim
			markerIndex := map[string]int{}
			for _, item := range fetched {
				if item.LegacyHash == "" || item.Hash == item.LegacyHash {
					continue
				}
				if _, old := known[item.LegacyHash]; !old {
					continue
				}
				if _, marked := recorded[item.LegacyHash]; marked {
					continue
				}
				idx, exists := markerIndex[item.LegacyHash]
				if !exists {
					idx = len(newClaims)
					markerIndex[item.LegacyHash] = idx
					newClaims = append(newClaims, storage.RSSLegacyClaim{LegacyHash: item.LegacyHash})
				}
				if !claimed[item.LegacyHash] {
					newClaims[idx].AliasHash = item.Hash
					claimed[item.LegacyHash] = true
				}
			}
			if len(newClaims) > 0 {
				won, e := claims.SaveRSSLegacyClaims(ctx, feed.ID, newClaims)
				if e != nil {
					return 0, nil, false, fmt.Errorf("save RSS identity aliases: %w", e)
				}
				wonSet := map[string]bool{}
				for _, key := range won {
					wonSet[key] = true
				}
				var lostAliases []string
				for _, claim := range newClaims {
					if claim.AliasHash == "" {
						continue
					}
					if wonSet[claim.LegacyHash] {
						rssKnown[claim.AliasHash] = struct{}{}
					} else {
						lostAliases = append(lostAliases, claim.AliasHash)
					}
				}
				if len(lostAliases) > 0 {
					again, e := r.Dedup.FilterKnownEntryHashes(ctx, feed.ID, lostAliases)
					if e != nil {
						return 0, nil, false, fmt.Errorf("recheck RSS identity claims: %w", e)
					}
					for key := range again {
						rssKnown[key] = struct{}{}
					}
				}
			}
		}
	}

	meta.ItemsHash = &h
	mode := r.storeMode(feed)
	if mode == storage.StoreModeFull && !sanitized {
		reader.SanitizeEntries(entries)
	}
	if mode != storage.StoreModeFull {
		inserted, insertedEntries, meta.NewEntries, metaStored, err = r.processEntriesFiltered(ctx, feed, subs, entries, mode == storage.StoreModeRelay, meta, !sanitized, rssKnown)
	} else if w, ok := r.Entries.(entryMetaWriter); ok {
		inserted, insertedEntries, err = w.CreateEntriesWithRefreshMeta(ctx, feed.ID, entries, *meta)
		meta.NewEntries = inserted
		metaStored = err == nil
	} else {
		inserted, insertedEntries, err = r.Entries.CreateEntries(ctx, feed.ID, entries)
		meta.NewEntries = inserted
	}
	if err != nil {
		return 0, nil, false, err
	}
	return inserted, insertedEntries, metaStored, nil
}

// silentNextCheck applies FEED_SILENT_INTERVAL and FEED_DORMANT_INTERVAL:
// a feed that has not produced an item (entry or dedup hash; a new feed
// counts from creation) for SilentAfter is next checked SilentInterval from
// now, for DormantAfter — DormantInterval from now, unless its own schedule
// is already later. The admin page's cards use the same definitions. On the production fleet 535 of 1272 Telegram channels were
// silent for a month yet polled every 5 minutes — 29 % of all polls.
func (r *FeedRefresher) silentNextCheck(feed storage.Feed, now, next time.Time) (time.Time, bool) {
	lastItem := feed.CreatedAt
	if feed.LastEntryAt != nil {
		lastItem = *feed.LastEntryAt
	}
	if lastItem.IsZero() {
		return next, false
	}
	age := now.Sub(lastItem)
	var d time.Duration
	switch {
	case r.DormantAfter > 0 && r.DormantInterval > 0 && age >= r.DormantAfter:
		d = r.DormantInterval
	case r.SilentAfter > 0 && r.SilentInterval > 0 && age >= r.SilentAfter:
		d = r.SilentInterval
	default:
		return next, false
	}
	_, hi := r.pollBounds()
	if hi > 0 && d > hi {
		d = hi
	}
	if silentNext := now.Add(d); silentNext.After(next) {
		return silentNext, true
	}
	return next, false
}

// nextCheckAfterPoll: the feed's interval, raised by the adaptive schedule
// and by the source's own freshness hint (max-age/Expires/<ttl>). Hints
// only ever postpone a poll, never bring it forward, and stay inside the
// configured maximum.
func (r *FeedRefresher) nextCheckAfterPoll(ctx context.Context, feed storage.Feed, now, minNextCheck time.Time) time.Time {
	lo, hi := r.pollBounds()
	next := storage.FeedNextCheckAt(now, feed.IntervalMinutes, lo, hi)
	if adaptive := r.adaptiveNextCheck(ctx, feed, now, lo, hi); adaptive.After(next) {
		next = adaptive
	}
	if minNextCheck.After(next) {
		next = minNextCheck
		if limit := now.Add(hi); next.After(limit) {
			next = limit
		}
	}
	return next
}

// feedSubs loads the feed's subscriptions on first use: only a poll that
// brings new items or fails needs them, and on the production fleet that
// is one poll in twenty.
type feedSubs struct {
	r      *FeedRefresher
	feedID int64
	done   bool
	subs   []storage.Subscription
	err    error
}

func (s *feedSubs) get(ctx context.Context) []storage.Subscription {
	if s.done {
		return s.subs
	}
	s.done = true
	if s.r.Subscribers == nil {
		return nil
	}
	subs, err := s.r.Subscribers.ListFeedSubscribers(ctx, s.feedID)
	if err != nil {
		s.r.logger().Error("list feed subscribers failed", "feed_id", s.feedID, "err", err)
		s.err = err
		return nil
	}
	s.subs = subs
	return subs
}

// loaded returns the subscriptions if a step of this poll already needed
// them, nil otherwise (the realtime publisher loads its own then).
func (s *feedSubs) loaded() []storage.Subscription {
	if !s.done {
		return nil
	}
	return s.subs
}

// movedFeedURL returns the permanent-redirect destination worth storing:
// different from the current URL and still a plain http(s) feed address (a
// hop onto a bridge domain would change the feed type under the user).
func movedFeedURL(feed storage.Feed, newURL string) string {
	newURL = strings.TrimSpace(newURL)
	if newURL == "" || newURL == feed.FeedURL {
		return ""
	}
	switch reader.NormalizeFeedType(feed.FeedType) {
	case "", reader.FeedTypeRSS, reader.FeedTypeAtom, reader.FeedTypeJSON:
	default:
		return ""
	}
	if reader.DetectFeedTypeFromURL(newURL) != reader.FeedTypeRSS {
		return ""
	}
	return newURL
}

func bridgeStateJSON(st reader.BridgeState) []byte {
	if st.IsEmpty() {
		return nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return nil
	}
	return b
}

// afterStore runs the subscribers' filters over the new entries and
// announces them. Relay entries exist for webhooks only: no filter_matches,
// no label or delete actions, no realtime push.
func (r *FeedRefresher) afterStore(ctx context.Context, feed storage.Feed, fs *feedSubs, entries []storage.Entry) {
	if len(entries) == 0 {
		return
	}
	relay := r.storeMode(feed) == storage.StoreModeRelay
	subs := fs.get(ctx)
	for _, sub := range subs {
		r.applySubscriberFilters(ctx, feed, sub, entries, relay)
	}
	if r.Realtime != nil && !relay {
		r.Realtime.PublishNewEntries(ctx, feed, subs, entries)
	}
	if relay {
		r.dropUndeliveredRelayEntries(ctx, entries)
	}
}

// relayOrphanDropper removes relay entries that got no delivery row.
type relayOrphanDropper interface {
	DropUndeliveredRelayEntries(ctx context.Context, entryIDs []int64) (int, error)
}

// dropUndeliveredRelayEntries turns a relay entry nobody enqueued (the
// subscription has no webhook, the matched filter has no webhook action, the
// webhook was deleted) into a dedup hash at once: a relay entry can only ever
// leave the table through a delivery, so without one it would sit there until
// REMOVED_RETENTION_DAYS and then be forgotten and fetched again.
func (r *FeedRefresher) dropUndeliveredRelayEntries(ctx context.Context, entries []storage.Entry) {
	d, ok := r.Entries.(relayOrphanDropper)
	if !ok {
		return
	}
	ids := make([]int64, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.ID)
	}
	if _, err := d.DropUndeliveredRelayEntries(ctx, ids); err != nil {
		r.logger().Warn("relay: drop undelivered entries failed", "err", err)
	}
}

func (r *FeedRefresher) applySubscriberFilters(ctx context.Context, feed storage.Feed, sub storage.Subscription, entries []storage.Entry, relay bool) {
	var filters []storage.Filter
	if r.Filters != nil && r.Matches != nil && r.Engine != nil {
		filters, _ = r.listEnabledFiltersCached(ctx, sub.UserID)
	}
	if len(filters) == 0 {
		r.enqueueSubscriptionWebhookBestEffort(ctx, sub, entries)
		return
	}
	matchCtx := filter.MatchContext{FeedID: feed.ID, CategoryID: feed.CategoryID}
	queryHits := r.queryHitsBestEffort(ctx, feed.ID, filters, entries)
	now := time.Now().UTC()
	for i, e := range entries {
		start := time.Now()
		if queryHits != nil {
			matchCtx.QueryHits = queryHits[i]
		}
		matches, err := r.Engine.MatchEntryWithContext(e, matchCtx, filters)
		metrics.FilterProcessingDuration.Observe(time.Since(start).Seconds())
		if err != nil {
			continue
		}
		matchedFilterIDs := make(map[int64]struct{}, len(matches))
		if len(matches) > 0 && relay {
			for _, m := range matches {
				matchedFilterIDs[m.FilterID] = struct{}{}
			}
			r.applyFilterActions(ctx, sub.UserID, e, filters, matchedFilterIDs, true)
		} else if len(matches) > 0 {
			toInsert := make([]storage.CreateFilterMatchParams, 0, len(matches))
			for _, m := range matches {
				toInsert = append(toInsert, storage.CreateFilterMatchParams{
					FilterID:  m.FilterID,
					EntryID:   e.ID,
					MatchedAt: now,
					Details:   m.Details,
				})
				matchedFilterIDs[m.FilterID] = struct{}{}
			}
			if inserted, err := r.Matches.CreateFilterMatches(ctx, toInsert); err == nil && inserted > 0 {
				metrics.FilterMatchesTotal.Add(float64(inserted))
			}
			r.applyFilterActions(ctx, sub.UserID, e, filters, matchedFilterIDs, false)
		}
		if sub.WebhookID != nil && r.WebhookLogs != nil {
			_ = r.WebhookLogs.EnqueueWebhookLogs(ctx, []int64{*sub.WebhookID}, e.ID)
		}
	}
}

// adaptiveNextCheck returns the stretched next poll time for feeds with
// adaptive_interval, or the zero time when the feature does not apply. The
// weekly item count is one indexed read; on error the base interval stands.
func (r *FeedRefresher) adaptiveNextCheck(ctx context.Context, feed storage.Feed, now time.Time, min, max time.Duration) time.Time {
	if !feed.AdaptiveInterval || r.Activity == nil || r.AdaptiveMaxInterval <= 0 {
		return time.Time{}
	}
	ceiling := r.AdaptiveMaxInterval
	if ceiling > max {
		ceiling = max
	}
	base := storage.FeedNextCheckAt(now, feed.IntervalMinutes, min, max).Sub(now)
	if ceiling <= base {
		return time.Time{}
	}
	items, err := r.Activity.CountFeedItemsSince(ctx, feed.ID, now.Add(-storage.AdaptivePollWindow))
	if err != nil {
		r.logger().Warn("count feed items failed; adaptive interval skipped", "feed_id", feed.ID, "err", err)
		return time.Time{}
	}
	var silentFor time.Duration
	if items == 0 {
		lastItem := feed.CreatedAt
		if feed.LastEntryAt != nil {
			lastItem = *feed.LastEntryAt
		}
		if !lastItem.IsZero() {
			silentFor = now.Sub(lastItem)
		}
	}
	return now.Add(storage.AdaptivePollInterval(base, items, silentFor, ceiling, max))
}

// queryHitsBestEffort runs one SQL for all `query` rules of the batch; on
// failure those rules are treated as non-matching (regex rules still apply)
// and the error is logged once per poll rather than per entry.
func (r *FeedRefresher) queryHitsBestEffort(ctx context.Context, feedID int64, filters []storage.Filter, entries []storage.Entry) []map[string]bool {
	items := make([]storage.QueryMatchItem, len(entries))
	for i, e := range entries {
		items[i] = filter.QueryItemFromEntry(e)
	}
	hits, err := filter.QueryHits(ctx, r.Queries, filters, items)
	if err != nil && r.Log != nil {
		r.Log.Warn("query rules skipped for this refresh", "feed_id", feedID, "err", err)
	}
	return hits
}

func (r *FeedRefresher) enqueueSubscriptionWebhookBestEffort(ctx context.Context, sub storage.Subscription, entries []storage.Entry) {
	if sub.WebhookID == nil || r.WebhookLogs == nil || len(entries) == 0 {
		return
	}
	for _, e := range entries {
		_ = r.WebhookLogs.EnqueueWebhookLogs(ctx, []int64{*sub.WebhookID}, e.ID)
	}
}

// itemSetHash fingerprints the set of item hashes after the feed's rules;
// order and content changes do not count, only which items are present.
func itemSetHash(entries []bridge.Entry) string {
	if len(entries) == 0 {
		return ""
	}
	hashes := make([]string, 0, len(entries))
	for _, e := range entries {
		hashes = append(hashes, e.Hash)
	}
	sort.Strings(hashes)
	d := xxhash.New()
	for _, h := range hashes {
		_, _ = d.WriteString(h)
		_, _ = d.Write([]byte{0})
	}
	return strconv.FormatUint(d.Sum64(), 16)
}
