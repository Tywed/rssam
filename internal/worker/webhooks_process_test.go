package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"rssam/internal/storage"
)

type memWebhookDelivery struct {
	mu sync.Mutex

	loadErr error
	markErr error
	// failOnCancelled makes status writes fail with the ctx error, as a
	// database does.
	failOnCancelled   bool
	delCtx            storage.WebhookDeliveryContext
	incomplete        int
	resolvedOnSuccess string

	logs     map[int64]storage.WebhookLog
	stripped []int64
	// shared makes StripEntryPayloadAfterWebhook answer ErrEntryShared.
	shared  bool
	removed []int64
	deleted []int64
	read    []int64
}

func newMemWebhookDelivery(log storage.WebhookLog, ctx storage.WebhookDeliveryContext) *memWebhookDelivery {
	return &memWebhookDelivery{
		delCtx: ctx,
		logs:   map[int64]storage.WebhookLog{log.ID: log},
	}
}

func (m *memWebhookDelivery) LoadWebhookDeliveryContext(context.Context, int64) (storage.WebhookDeliveryContext, error) {
	if m.loadErr != nil {
		return storage.WebhookDeliveryContext{}, m.loadErr
	}
	return m.delCtx, nil
}

func (m *memWebhookDelivery) MarkWebhookLogSent(ctx context.Context, logID int64, attempt int, statusCode int, snippet string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.markErr != nil {
		return m.markErr
	}
	if m.failOnCancelled && ctx.Err() != nil {
		return ctx.Err()
	}
	l := m.logs[logID]
	l.Status = "sent"
	if snippet != "" {
		l.ResponseSnippet = &snippet
	}
	l.Attempt = attempt
	code := statusCode
	l.LastStatusCode = &code
	l.NextRetryAt = nil
	m.logs[logID] = l
	return nil
}

func (m *memWebhookDelivery) MarkWebhookLogFailed(ctx context.Context, logID int64, statusCode *int, errMsg string, snippet string, attempt int, nextRetryAt *time.Time, dead bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.markErr != nil {
		return m.markErr
	}
	if m.failOnCancelled && ctx.Err() != nil {
		return ctx.Err()
	}
	l := m.logs[logID]
	if snippet != "" {
		l.ResponseSnippet = &snippet
	}
	if dead {
		l.Status = "dead"
	} else {
		l.Status = "failed"
	}
	l.Attempt = attempt
	l.LastStatusCode = statusCode
	msg := errMsg
	l.LastError = &msg
	l.NextRetryAt = nextRetryAt
	m.logs[logID] = l
	return nil
}

func (m *memWebhookDelivery) StripEntryPayloadAfterWebhook(_ context.Context, entryID int64, _ int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shared {
		return storage.ErrEntryShared
	}
	m.stripped = append(m.stripped, entryID)
	return nil
}

func (m *memWebhookDelivery) EntryWebhookOutcome(context.Context, int64, int64) (int, string, error) {
	if m.resolvedOnSuccess != "" {
		return m.incomplete, m.resolvedOnSuccess, nil
	}
	return m.incomplete, m.delCtx.Webhook.OnSuccessEntry, nil
}

func (m *memWebhookDelivery) DeleteRelayEntryAfterWebhook(_ context.Context, entryID, _ int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.incomplete > 0 {
		return false, nil
	}
	m.deleted = append(m.deleted, entryID)
	return true, nil
}

func (m *memWebhookDelivery) MarkEntryRemovedKeepPayload(_ context.Context, _ int64, entryID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed = append(m.removed, entryID)
	return nil
}

func (m *memWebhookDelivery) MarkEntryReadIfActive(_ context.Context, _ int64, entryID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.read = append(m.read, entryID)
	return nil
}

func (m *memWebhookDelivery) log(id int64) storage.WebhookLog {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.logs[id]
}

func processTestRunner(store *memWebhookDelivery, timeout time.Duration) *Runner {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return &Runner{
		WebhookDelivery: store,
		Cfg: Config{
			WebhookMaxAttempts: 10,
			WebhookTimeout:     timeout,
			WebhookRetryBase:   time.Second,
			WebhookRetryMax:    time.Hour,
		},
	}
}

func TestWebhookHTTPRetryable(t *testing.T) {
	if webhookHTTPRetryable(400) || webhookHTTPRetryable(404) {
		t.Fatal("4xx should not retry")
	}
	if !webhookHTTPRetryable(408) || !webhookHTTPRetryable(429) || !webhookHTTPRetryable(500) {
		t.Fatal("408/429/5xx should retry")
	}
}

func TestProcessWebhookLog_SentAppliesOnSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"result":{"text":"echo of the whole message"}}`))
	}))
	defer srv.Close()

	log := storage.WebhookLog{ID: 1, EntryID: 42, Status: "pending", Attempt: 0}
	del := storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{
			Enabled:        true,
			URL:            srv.URL,
			Method:         http.MethodPost,
			OnSuccessEntry: storage.WebhookOnSuccessMarkRead,
		},
		Entry: storage.Entry{ID: 42, Title: "Hello"},
		Feed:  storage.WebhookFeed{ID: 7, Title: "Feed"},
	}
	store := newMemWebhookDelivery(log, del)
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)

	got := store.log(1)
	if got.Status != "sent" {
		t.Fatalf("status=%s", got.Status)
	}
	if got.Attempt != 1 {
		t.Fatalf("attempt=%d", got.Attempt)
	}
	if len(store.read) != 1 || store.read[0] != 42 {
		t.Fatalf("mark_read not applied: %v", store.read)
	}
	if got.ResponseSnippet != nil {
		t.Fatalf("a successful delivery must not keep the response body, got %q", *got.ResponseSnippet)
	}
}

func TestProcessWebhookLog_400DeadNoRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"description":"chat not found"}`))
	}))
	defer srv.Close()

	log := storage.WebhookLog{ID: 2, EntryID: 9, Status: "pending", Attempt: 0}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{Enabled: true, URL: srv.URL, Method: http.MethodPost},
		Entry:   storage.Entry{ID: 9},
	})
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)

	got := store.log(2)
	if got.Status != "dead" {
		t.Fatalf("status=%s", got.Status)
	}
	if got.NextRetryAt != nil {
		t.Fatalf("expected no retry, got %v", got.NextRetryAt)
	}
	if got.ResponseSnippet == nil || !strings.Contains(*got.ResponseSnippet, "chat not found") {
		t.Fatal("a failed delivery must keep the response body for diagnosis")
	}
}

func TestProcessWebhookLog_500And408Retry(t *testing.T) {
	t.Parallel()
	for _, code := range []int{http.StatusRequestTimeout, http.StatusInternalServerError} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(code)
			}))
			defer srv.Close()
			log := storage.WebhookLog{ID: int64(code), EntryID: 1, Status: "pending", Attempt: 0}
			store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
				Webhook: storage.Webhook{Enabled: true, URL: srv.URL, Method: http.MethodPost},
				Entry:   storage.Entry{ID: 1},
			})
			processTestRunner(store, 0).processWebhookLog(context.Background(), log)
			got := store.log(int64(code))
			if got.Status != "failed" {
				t.Fatalf("status=%s", got.Status)
			}
			if got.NextRetryAt == nil {
				t.Fatal("expected next_retry_at")
			}
			if got.Attempt != 1 {
				t.Fatalf("attempt=%d", got.Attempt)
			}
		})
	}
}

func TestProcessWebhookLog_DisabledParksWithoutBurningAttempt(t *testing.T) {
	log := storage.WebhookLog{ID: 3, EntryID: 1, Status: "pending", Attempt: 2}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{Enabled: false, URL: "http://127.0.0.1/unused", Method: http.MethodPost},
	})
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)
	got := store.log(3)
	if got.Status != "failed" {
		t.Fatalf("status=%s want failed", got.Status)
	}
	if got.Attempt != 2 {
		t.Fatalf("attempt=%d want 2", got.Attempt)
	}
	if got.NextRetryAt == nil {
		t.Fatal("expected park next_retry_at")
	}
}

func TestProcessWebhookLog_LoadNotFoundDead(t *testing.T) {
	log := storage.WebhookLog{ID: 4, EntryID: 1, Attempt: 0}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{})
	store.loadErr = storage.ErrNotFound
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)
	got := store.log(4)
	if got.Status != "dead" {
		t.Fatalf("status=%s", got.Status)
	}
	if got.NextRetryAt != nil {
		t.Fatalf("retry=%v", got.NextRetryAt)
	}
}

func TestProcessWebhookLog_LoadTransientFailed(t *testing.T) {
	log := storage.WebhookLog{ID: 5, EntryID: 1, Attempt: 0}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{})
	store.loadErr = errors.New("db down")
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)
	got := store.log(5)
	if got.Status != "failed" {
		t.Fatalf("status=%s", got.Status)
	}
	if got.NextRetryAt == nil {
		t.Fatal("expected retry")
	}
	if got.Attempt != 1 {
		t.Fatalf("attempt=%d", got.Attempt)
	}
}

func TestProcessWebhookLog_HashSkippedWhenOtherLogsIncomplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	log := storage.WebhookLog{ID: 6, EntryID: 99, Attempt: 0}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{
			Enabled:        true,
			URL:            srv.URL,
			Method:         http.MethodPost,
			OnSuccessEntry: storage.WebhookOnSuccessHash,
		},
		Entry: storage.Entry{ID: 99},
	})
	store.incomplete = 1
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)
	if store.log(6).Status != "sent" {
		t.Fatalf("status=%s", store.log(6).Status)
	}
	if len(store.stripped) != 0 {
		t.Fatalf("hash should wait, stripped=%v", store.stripped)
	}
}

func TestProcessWebhookLog_HashAppliedWhenAlone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	log := storage.WebhookLog{ID: 7, EntryID: 99, Attempt: 0}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{
			Enabled:        true,
			URL:            srv.URL,
			Method:         http.MethodPost,
			OnSuccessEntry: storage.WebhookOnSuccessHash,
		},
		Entry: storage.Entry{ID: 99},
	})
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)
	if len(store.stripped) != 1 {
		t.Fatalf("expected strip, got %v", store.stripped)
	}
}

// A hash action on a feed with other readers degrades to a per-user
// removal instead of erasing the shared payload.
func TestProcessWebhookLog_HashOnSharedFeedRemovesForUserOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	log := storage.WebhookLog{ID: 7, EntryID: 99, Attempt: 0}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{
			Enabled:        true,
			URL:            srv.URL,
			Method:         http.MethodPost,
			OnSuccessEntry: storage.WebhookOnSuccessHash,
		},
		Entry: storage.Entry{ID: 99},
	})
	store.shared = true
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)
	if len(store.stripped) != 0 || len(store.removed) != 1 || store.removed[0] != 99 {
		t.Fatalf("stripped=%v removed=%v, want per-user removal only", store.stripped, store.removed)
	}
}

func TestProcessWebhookLog_HashAppliedWhenPeerWebhookHasNone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	log := storage.WebhookLog{ID: 8, EntryID: 99, Attempt: 0}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{
			Enabled:        true,
			URL:            srv.URL,
			Method:         http.MethodPost,
			OnSuccessEntry: storage.WebhookOnSuccessNone,
		},
		Entry: storage.Entry{ID: 99},
	})
	store.resolvedOnSuccess = storage.WebhookOnSuccessHash
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)
	if len(store.stripped) != 1 {
		t.Fatalf("peer hash should apply after last delivery, stripped=%v", store.stripped)
	}
}

func TestProcessWebhookLog_TelegramOK(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	cfg, _ := json.Marshal(storage.TelegramProviderConfig{
		APIBase:  srv.URL,
		BotToken: "tok",
		ChatID:   "42",
	})
	log := storage.WebhookLog{ID: 8, EntryID: 1, Attempt: 0}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{
			Enabled:        true,
			Kind:           storage.WebhookKindTelegram,
			ProviderConfig: cfg,
		},
		Entry: storage.Entry{ID: 1, Title: "Hello", URL: "https://example.com/a"},
		Feed:  storage.WebhookFeed{Title: "Feed"},
	})
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)
	if store.log(8).Status != "sent" {
		t.Fatalf("status=%s err=%v", store.log(8).Status, store.log(8).LastError)
	}
	if !strings.Contains(gotPath, "sendMessage") {
		t.Fatalf("path=%s", gotPath)
	}
}

func TestProcessWebhookLog_TelegramOKFalseDead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":false,"description":"chat not found"}`))
	}))
	defer srv.Close()
	cfg, _ := json.Marshal(storage.TelegramProviderConfig{
		APIBase:  srv.URL,
		BotToken: "tok",
		ChatID:   "42",
	})
	log := storage.WebhookLog{ID: 9, EntryID: 1, Attempt: 0}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{Enabled: true, Kind: storage.WebhookKindTelegram, ProviderConfig: cfg},
		Entry:   storage.Entry{ID: 1, Title: "Hello"},
	})
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)
	got := store.log(9)
	if got.Status != "dead" {
		t.Fatalf("status=%s", got.Status)
	}
	if got.NextRetryAt != nil {
		t.Fatal("expected no retry")
	}
}

func TestProcessWebhookLog_MaxSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/channel/id/99/messages" {
			t.Errorf("path=%s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"success":true,"message":{"id":1,"text":"x","time":1,"type":"text"}}`))
	}))
	defer srv.Close()
	cfg, _ := json.Marshal(storage.MaxProviderConfig{
		APIBase:  srv.URL,
		Target:   storage.MaxTargetChatID,
		TargetID: "99",
	})
	log := storage.WebhookLog{ID: 10, EntryID: 1, Attempt: 0}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{Enabled: true, Kind: storage.WebhookKindMax, ProviderConfig: cfg},
		Entry:   storage.Entry{ID: 1, Title: "Hello"},
	})
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)
	if store.log(10).Status != "sent" {
		t.Fatalf("status=%s err=%v", store.log(10).Status, store.log(10).LastError)
	}
}

func TestProcessWebhookLog_RelayEntryDeletedAfterLastDelivery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	log := storage.WebhookLog{ID: 9, EntryID: 99, Attempt: 0}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{
			Enabled:        true,
			URL:            srv.URL,
			Method:         http.MethodPost,
			OnSuccessEntry: storage.WebhookOnSuccessMarkRead,
		},
		Entry: storage.Entry{ID: 99},
		Feed:  storage.WebhookFeed{ID: 1, StoreMode: storage.StoreModeRelay},
	})
	store.incomplete = 1
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)
	if store.log(9).Status != "sent" || len(store.deleted) != 0 || len(store.read) != 0 || len(store.stripped) != 0 {
		t.Fatalf("relay with a peer pending: status=%s deleted=%v read=%v stripped=%v", store.log(9).Status, store.deleted, store.read, store.stripped)
	}
	store.incomplete = 0
	processTestRunner(store, 0).processWebhookLog(context.Background(), log)
	if len(store.deleted) != 1 || store.deleted[0] != 99 || len(store.stripped) != 0 || len(store.read) != 0 {
		t.Fatalf("relay alone: deleted=%v stripped=%v read=%v", store.deleted, store.stripped, store.read)
	}
}

func TestProcessWebhookLog_ReportsWhetherStatusWasStored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	log := storage.WebhookLog{ID: 10, EntryID: 99}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{Enabled: true, URL: srv.URL, Method: http.MethodPost},
		Entry:   storage.Entry{ID: 99},
	})
	if !processTestRunner(store, 0).processWebhookLog(context.Background(), log) {
		t.Fatal("stored=false after a successful mark")
	}
	store.markErr = errors.New("db down")
	if processTestRunner(store, 0).processWebhookLog(context.Background(), log) {
		t.Fatal("stored=true although the mark failed")
	}
}

// A transport error quotes the request URL, which for Telegram carries the
// bot token: the log row must not.
func TestProcessWebhookLog_TransportErrorHidesBotToken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + ln.Addr().String()
	_ = ln.Close()
	const token = "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11"
	cfg, _ := json.Marshal(storage.TelegramProviderConfig{APIBase: closed, BotToken: token, ChatID: "7"})
	log := storage.WebhookLog{ID: 1, WebhookID: 3, EntryID: 42, Status: "pending"}
	store := newMemWebhookDelivery(log, storage.WebhookDeliveryContext{
		Webhook: storage.Webhook{ID: 3, Enabled: true, Kind: storage.WebhookKindTelegram, ProviderConfig: cfg},
		Entry:   storage.Entry{ID: 42, Title: "Hello"}, Feed: storage.WebhookFeed{ID: 7},
	})
	processTestRunner(store, time.Second).processWebhookLog(context.Background(), log)
	got := store.log(1)
	if got.Status != "failed" || got.LastError == nil {
		t.Fatalf("row=%+v", got)
	}
	if strings.Contains(*got.LastError, token) {
		t.Fatalf("bot token in last_error: %s", *got.LastError)
	}
	if !strings.Contains(*got.LastError, "/bot***/sendMessage") || !strings.Contains(*got.LastError, "connection refused") {
		t.Fatalf("last_error=%s", *got.LastError)
	}
}

func TestHTTPDeliveryIDStableOnRetry(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("X-RSSAM-Delivery"))
		if len(got) == 1 {
			w.WriteHeader(500)
		} else {
			w.WriteHeader(200)
		}
	}))
	defer srv.Close()
	l := storage.WebhookLog{ID: 4321, EntryID: 42, Status: "pending"}
	d := storage.WebhookDeliveryContext{Webhook: storage.Webhook{Enabled: true, URL: srv.URL, Headers: json.RawMessage(`{"X-RSSAM-Delivery":"spoof"}`)}, Entry: storage.Entry{ID: 42}}
	store := newMemWebhookDelivery(l, d)
	r := processTestRunner(store, 0)
	r.processWebhookLog(context.Background(), l)
	r.processWebhookLog(context.Background(), store.log(l.ID))
	if len(got) != 2 || got[0] != "4321" || got[1] != got[0] {
		t.Fatalf("delivery ids = %v", got)
	}
}

func TestOnSuccessSkippedWhenSentStatusFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	l := storage.WebhookLog{ID: 1, WebhookID: 2, EntryID: 42, Status: "pending"}
	dc := storage.WebhookDeliveryContext{Webhook: storage.Webhook{Enabled: true, URL: srv.URL, Kind: storage.WebhookKindHTTP}, Feed: storage.WebhookFeed{StoreMode: storage.StoreModeRelay}}
	st := newMemWebhookDelivery(l, dc)
	st.markErr = errors.New("db unavailable")
	r := processTestRunner(st, 0)
	r.processWebhookLog(context.Background(), l)
	if len(st.deleted) != 0 || st.log(1).Status != "pending" {
		t.Fatalf("deleted=%v status=%q", st.deleted, st.log(1).Status)
	}
}
