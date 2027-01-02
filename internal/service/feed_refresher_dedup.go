package service

import (
	"context"
	"fmt"
	"strings"

	"rssam/internal/filter"
	"rssam/internal/reader"
	"rssam/internal/storage"
)

func entryFromCreateParams(feedID int64, p storage.CreateEntryParams) storage.Entry {
	return storage.Entry{
		FeedID:      feedID,
		Title:       p.Title,
		URL:         p.URL,
		Content:     p.Content,
		Author:      p.Author,
		PublishedAt: p.PublishedAt,
		Hash:        p.Hash,
		Status:      storage.EntryStatusUnread,
	}
}

// filteredPollWriter stores a filtered poll in one transaction.
type filteredPollWriter interface {
	StoreFilteredPoll(ctx context.Context, params storage.FilteredPollParams) (int, []storage.Entry, error)
}

// processEntriesFiltered is the filtered/relay path. In filtered mode a new
// item becomes an entry only when it matches a filter. In relay mode it is
// also kept when a subscriber has a webhook: that webhook is a delivery
// target of its own and does not wait for a filter. Filter webhook actions
// are still added when a filter matches. With neither a filter match nor a
// subscription webhook, only the hash is kept. A relay filter match that
// names no webhook still goes through as an entry so the store can collapse
// it when the insert finds no delivery row. metaStored reports that meta
// went into the same transaction.
func (r *FeedRefresher) processEntriesFiltered(
	ctx context.Context,
	feed storage.Feed,
	subs *feedSubs,
	entries []storage.CreateEntryParams,
	relay bool,
	meta *storage.UpdateFeedRefreshMetaParams,
	sanitize bool,
	preKnown ...map[string]struct{},
) (inserted int, insertedEntries []storage.Entry, fresh int, metaStored bool, err error) {
	if r.Dedup == nil {
		return 0, nil, 0, false, fmt.Errorf("dedup store is not configured")
	}
	if len(entries) == 0 {
		return 0, nil, 0, false, nil
	}
	feedID := feed.ID

	hashes := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.TrimSpace(e.Hash) != "" {
			hashes = append(hashes, e.Hash)
		}
	}
	var known map[string]struct{}
	if len(preKnown) > 0 {
		known = preKnown[0]
	}
	if known == nil {
		var err error
		known, err = r.Dedup.FilterKnownEntryHashes(ctx, feedID, hashes)
		if err != nil {
			return 0, nil, 0, false, err
		}
	}

	var toDedup []storage.FeedEntryDedupParams
	freshParams := make([]storage.CreateEntryParams, 0, len(entries))
	freshEntries := make([]storage.Entry, 0, len(entries))
	for _, p := range entries {
		if p.Hash == "" {
			continue
		}
		if _, ok := known[p.Hash]; ok {
			continue
		}
		known[p.Hash] = struct{}{}
		if sanitize {
			p.Content = reader.SanitizeHTML(p.Content)
		}
		freshParams = append(freshParams, p)
		freshEntries = append(freshEntries, entryFromCreateParams(feedID, p))
	}
	fresh = len(freshEntries)
	type subscriberFilters struct {
		filters  []storage.Filter
		sub      storage.Subscription
		matchCtx filter.MatchContext
	}
	var perSub []subscriberFilters
	if fresh > 0 && r.Filters != nil && r.Engine != nil {
		for _, sub := range subs.get(ctx) {
			filters, err := r.listEnabledFiltersCached(ctx, sub.UserID)
			if err != nil {
				return 0, nil, 0, false, fmt.Errorf("list filters: %w", err)
			}
			if len(filters) == 0 {
				continue
			}
			perSub = append(perSub, subscriberFilters{
				filters:  filters,
				sub:      sub,
				matchCtx: filter.MatchContext{FeedID: feedID, CategoryID: feed.CategoryID},
			})
		}
	}

	if subs.err != nil {
		return 0, nil, 0, false, fmt.Errorf("list subscribers: %w", subs.err)
	}

	queryHits := make([][]map[string]bool, len(perSub))
	for i, sf := range perSub {
		if relay {
			items := make([]storage.QueryMatchItem, len(freshEntries))
			for k, e := range freshEntries {
				items[k] = filter.QueryItemFromEntry(e)
			}
			queryHits[i], err = filter.QueryHits(ctx, r.Queries, sf.filters, items)
			if err != nil {
				return 0, nil, 0, false, fmt.Errorf("evaluate query rules: %w", err)
			}
		} else {
			items := make([]storage.QueryMatchItem, len(freshEntries))
			for k, e := range freshEntries {
				items[k] = filter.QueryItemFromEntry(e)
			}
			queryHits[i], err = filter.QueryHits(ctx, r.Queries, sf.filters, items)
			if err != nil {
				return 0, nil, 0, false, fmt.Errorf("evaluate query rules: %w", err)
			}
		}
	}

	wantedParams := make([]storage.CreateEntryParams, 0, len(freshParams))
	relayRecipients := make(map[string][]storage.RelayWebhookRecipient)
	for i, e := range freshEntries {
		p := freshParams[i]
		matched := false
		for j, sf := range perSub {
			matchCtx := sf.matchCtx
			if queryHits[j] != nil {
				matchCtx.QueryHits = queryHits[j][i]
			}
			matches, matchErr := r.Engine.MatchEntryWithContext(e, matchCtx, sf.filters)
			if matchErr != nil && relay {
				return 0, nil, 0, false, fmt.Errorf("match filters: %w", matchErr)
			}
			if matchErr == nil && len(matches) > 0 {
				matched = true
				if !relay {
					break
				}
				ids := make(map[int64]bool)
				for _, m := range matches {
					ids[m.FilterID] = true
				}
				for _, f := range sf.filters {
					if !ids[f.ID] {
						continue
					}
					for _, a := range f.Actions {
						if strings.EqualFold(strings.TrimSpace(a.ActionType), storage.FilterActionWebhook) {
							if id, ok := filter.ParseActionParamID(a.ActionParam); ok {
								relayRecipients[p.Hash] = append(relayRecipients[p.Hash], storage.RelayWebhookRecipient{UserID: sf.sub.UserID, WebhookID: id})
							}
						}
					}
				}
			}
		}
		// The subscription webhook delivers this item whether or not a
		// filter matched. It is not added in filtered mode: there the
		// webhook only follows items a filter already kept.
		hasSubWebhook := false
		if relay {
			for _, sub := range subs.get(ctx) {
				if sub.WebhookID != nil {
					hasSubWebhook = true
					relayRecipients[p.Hash] = append(relayRecipients[p.Hash], storage.RelayWebhookRecipient{UserID: sub.UserID, WebhookID: *sub.WebhookID})
				}
			}
		}
		if matched || hasSubWebhook {
			wantedParams = append(wantedParams, p)
		} else {
			toDedup = append(toDedup, storage.FeedEntryDedupParams{Hash: p.Hash})
		}
	}

	if w, ok := r.Entries.(filteredPollWriter); ok {
		meta.NewEntries = fresh
		inserted, insertedEntries, err = w.StoreFilteredPoll(ctx, storage.FilteredPollParams{
			FeedID: feedID, Entries: wantedParams, Dedup: toDedup, Relay: relay, Meta: meta, RelayRecipients: relayRecipients,
		})
		if err != nil {
			return 0, nil, fresh, false, err
		}
		return inserted, insertedEntries, fresh, true, nil
	}
	if len(wantedParams) > 0 {
		inserted, insertedEntries, err = r.Entries.CreateEntries(ctx, feedID, wantedParams)
		if err != nil {
			return inserted, insertedEntries, fresh, false, err
		}
	}
	if len(toDedup) > 0 {
		if _, err := r.Dedup.RecordFeedEntryDedup(ctx, feedID, toDedup); err != nil {
			return inserted, insertedEntries, fresh, false, err
		}
	}
	return inserted, insertedEntries, fresh, false, nil
}
