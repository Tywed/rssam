// Package bridge is the contract between the rssam core and a source bridge
// (Telegram, VK, Rutube, Dzen, …). A bridge turns a subscription address into
// entries; it depends on nothing but this package, so it is built and tested
// without the storage layer or the HTTP server. The core adapts a Handler
// into its registry (reader.Adapt) and persists State per feed.
//
// The import path carries the major version: a breaking change to Request,
// Response or Handler lands in bridge/v2 while v1 keeps compiling for the
// bridges that have not moved yet.
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Version is the contract version this package describes.
const Version = 1

// Entry is one item a bridge produced. Hash is the dedup key (sha256 of a
// stable source id, or of the normalized URL when the source has none).
type Entry struct {
	Title       string
	URL         string
	Content     string
	Author      *string
	PublishedAt *time.Time
	Hash        string
	// LegacyHash is an optional previous dedup key used for a one-time transition.
	LegacyHash string
	Enclosures []Enclosure
}

// Enclosure is an attached media file.
type Enclosure struct {
	URL      string
	Size     int64
	MIMEType string
}

// Request is what the core hands to a bridge for one poll.
type Request struct {
	FeedURL      string
	FeedType     string
	UserAgent    string
	ETag         string
	LastModified string
	// State is the bridge's own document as stored after the previous poll
	// (nil on the first one). Its shape is private to the bridge.
	State         json.RawMessage
	FetchViaProxy bool
	TLSInsecure   bool
}

// Response is the outcome of one poll.
type Response struct {
	Entries      []Entry
	ETag         string
	LastModified string
	// NotModified reports that the source had nothing new; Entries is empty.
	NotModified bool
	// State replaces the stored document; nil keeps the previous one.
	State json.RawMessage
	// MinNextCheck is the source's own freshness hint (max-age, <ttl>); the
	// core never polls earlier than this, but may poll later.
	MinNextCheck time.Time
	// NewURL is a permanent-redirect destination the feed should move to.
	NewURL string
}

// Handler is a source bridge. Name is the feed type it serves and the key of
// its State inside feeds.bridge_state; DetectFeedType returns that name when
// feedURL belongs to the bridge and "" otherwise.
type Handler interface {
	Name() string
	DetectFeedType(feedURL string) string
	Fetch(ctx context.Context, req Request) (Response, error)
}

// TitleDiscoverer is optional: a Handler that can name a subscription before
// the first poll (the feed form suggests the title, API fills an empty one).
type TitleDiscoverer interface {
	DiscoverTitle(ctx context.Context, feedURL string) (string, error)
}

// RetryAtError is a fetch error that should be retried at a given time
// without counting as a feed failure (rate limits, cool-downs).
type RetryAtError interface {
	error
	RetryAt() time.Time
}

// RetryAt extracts the retry time from err when it is a RetryAtError.
func RetryAt(err error) (time.Time, bool) {
	if e, ok := errors.AsType[RetryAtError](err); ok {
		at := e.RetryAt()
		if !at.IsZero() {
			return at, true
		}
	}
	return time.Time{}, false
}

// LayoutError: the source answered, but not with the page or document the
// bridge knows how to read — a redesign, a captcha, a stub for bots. The
// feed itself is fine, so the refresher defers the poll instead of counting
// a failure and the fleet of such feeds is reported per bridge. Marker
// names the element whose absence was noticed.
type LayoutError struct {
	Bridge string
	Marker string
	Err    error
}

func (e *LayoutError) Error() string {
	s := e.Bridge + ": layout not recognised (" + e.Marker + ")"
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

func (e *LayoutError) Unwrap() error { return e.Err }

// AsLayout returns the LayoutError inside err, if any.
func AsLayout(err error) (*LayoutError, bool) {
	return errors.AsType[*LayoutError](err)
}

// SlotLimiter is a bridge whose fetches are bounded by slots (a request
// interval, a concurrency limit, an API cool-down). The dispatcher asks it
// how many feeds it can take right now and claims no more than that, so a
// due feed waits in the table instead of occupying a worker that the
// bridge would only turn away or make wait. inflight is how many polls of
// this bridge the dispatcher has handed out and not seen finish: a poll
// just claimed has not reserved its slot yet, so the bridge must count the
// larger of its own in-flight requests and inflight as taken. until is when
// a slot is next expected when free is 0.
type SlotLimiter interface {
	FreeSlots(now time.Time, inflight int) (free int, until time.Time)
}

// DeferBridgeWide reports whether a RetryAtError stands for the whole bridge
// (its fetch slots or its API are busy until RetryAt), so the worker holds
// every feed of that type rather than trying them one after another.
func DeferBridgeWide(err error) bool {
	var e interface {
		error
		DeferBridgeWide() bool
	}
	return errors.As(err, &e) && e.DeferBridgeWide()
}

// DeferReason labels a RetryAtError for metrics: "poll_hours", "slots", "host",
// "proxy", "layout"; errors without the method count as "rate_limit".
func DeferReason(err error) string {
	var e interface {
		error
		DeferReason() string
	}
	if errors.As(err, &e) {
		return e.DeferReason()
	}
	return "rate_limit"
}

// DecodeState unmarshals a stored State into v; an empty document is not an
// error and leaves v untouched.
func DecodeState(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, v)
}

// EncodeState marshals v for Response.State.
func EncodeState(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}
