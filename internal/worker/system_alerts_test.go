package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"rssam/internal/proxy"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"rssam/internal/storage"
)

type memAlertStore struct {
	mu          sync.Mutex
	hooks       []storage.Webhook
	paused      []storage.SystemAlertFeed
	silent      []storage.SystemAlertFeed
	dormant     []storage.SystemAlertFeed
	dead        []storage.SystemAlertFeed
	failing     []storage.SystemAlertWebhook
	types       []storage.FeedTypeStat
	audit       []storage.AuditEvent
	settings    map[string]json.RawMessage
	sets        int
	allQuiet    bool
	allQuietErr error
}

func (m *memAlertStore) ListSystemAlertWebhooks(context.Context) ([]storage.Webhook, error) {
	return m.hooks, nil
}
func (m *memAlertStore) ListPausedFeeds(context.Context) ([]storage.SystemAlertFeed, error) {
	return m.paused, nil
}
func (m *memAlertStore) ListSilentFeeds(context.Context, time.Duration) ([]storage.SystemAlertFeed, error) {
	return m.silent, nil
}
func (m *memAlertStore) ListDormantFeeds(context.Context, time.Duration) ([]storage.SystemAlertFeed, error) {
	return m.dormant, nil
}
func (m *memAlertStore) ListDeadFeeds(context.Context) ([]storage.SystemAlertFeed, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dead, nil
}
func (m *memAlertStore) ListFailingWebhooks(context.Context) ([]storage.SystemAlertWebhook, error) {
	return m.failing, nil
}
func (m *memAlertStore) FeedTypeStats(context.Context) ([]storage.FeedTypeStat, error) {
	return m.types, nil
}
func (m *memAlertStore) RecordAudit(_ context.Context, ev storage.AuditEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audit = append(m.audit, ev)
	return nil
}
func (m *memAlertStore) GetAppSetting(_ context.Context, key string) (json.RawMessage, error) {
	if v, ok := m.settings[key]; ok {
		return v, nil
	}
	return nil, storage.ErrNotFound
}
func (m *memAlertStore) SetAppSetting(_ context.Context, key string, v json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.settings == nil {
		m.settings = map[string]json.RawMessage{}
	}
	m.settings[key] = v
	m.sets++
	return nil
}

type alertSink struct {
	mu     sync.Mutex
	bodies []string
}

func (s *alertSink) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf strings.Builder
		b := make([]byte, 1<<16)
		n, _ := r.Body.Read(b)
		buf.Write(b[:n])
		s.mu.Lock()
		s.bodies = append(s.bodies, buf.String())
		s.mu.Unlock()
		if strings.Contains(r.URL.Path, "/bot") {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (s *alertSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

func newAlerter(store *memAlertStore, cfg SystemAlertsConfig) *systemAlerter {
	r := &Runner{Log: discardLogger(), Cfg: Config{WebhookTimeout: 2 * time.Second}}
	return &systemAlerter{r: r, store: store, cfg: cfg}
}

func TestSystemAlerts_FirstPassSeedsThenAlertsOnlyNewProblems(t *testing.T) {
	sink := &alertSink{}
	srv := sink.server(t)
	store := &memAlertStore{
		hooks:  []storage.Webhook{{ID: 1, Enabled: true, SystemAlerts: true, Kind: storage.WebhookKindHTTP, URL: srv.URL}},
		paused: []storage.SystemAlertFeed{{ID: 10, Title: "Old broken", Error: "dial tcp"}},
	}
	a := newAlerter(store, SystemAlertsConfig{SilentAfter: 7 * 24 * time.Hour, DormantAfter: 90 * 24 * time.Hour})
	a.load(context.Background())
	ctx := context.Background()

	// Fresh start: existing problems are recorded, not announced.
	a.pass(ctx)
	if sink.count() != 0 || len(store.audit) != 0 || store.sets != 1 {
		t.Fatalf("first pass must only seed: sent=%d audit=%d sets=%d", sink.count(), len(store.audit), store.sets)
	}
	// Nothing changed: no write.
	a.pass(ctx)
	if store.sets != 1 {
		t.Fatalf("unchanged state must not be rewritten: sets=%d", store.sets)
	}

	// One more feed pauses, one goes silent, a webhook starts failing.
	store.paused = append(store.paused, storage.SystemAlertFeed{ID: 11, Title: "New broken", Error: "HTTP 500"},
		storage.SystemAlertFeed{ID: 14, Title: "Vanished", Error: "unexpected status code: 404", Gone: true})
	store.silent = []storage.SystemAlertFeed{{ID: 12, Title: "Quiet"}}
	store.dormant = []storage.SystemAlertFeed{{ID: 13, Title: "Asleep", Error: "ни одной записи с момента добавления"}}
	store.failing = []storage.SystemAlertWebhook{{ID: 2, Name: "tg", LastError: "chat not found"}}
	a.pass(ctx)
	if sink.count() != 4 || len(store.audit) != 4 {
		t.Fatalf("sent=%d audit=%d", sink.count(), len(store.audit))
	}
	joined := strings.Join(sink.bodies, "\n")
	if !strings.Contains(joined, "Ленты без записей дольше 90 дн.") || !strings.Contains(joined, "#13 Asleep — ни одной записи") || !strings.Contains(joined, `"alert":"feeds_dormant"`) {
		t.Fatalf("dormant alert:\n%s", joined)
	}
	if strings.Contains(joined, "Old broken") || !strings.Contains(joined, "New broken") || !strings.Contains(joined, "HTTP 500") {
		t.Fatalf("only the new feed must be reported:\n%s", joined)
	}
	if !strings.Contains(joined, "из них исчезли (404/410/канал не найден): 1") || !strings.Contains(joined, "#14 Vanished") {
		t.Fatalf("gone line:\n%s", joined)
	}
	if !strings.Contains(joined, "Quiet") || !strings.Contains(joined, "chat not found") || !strings.Contains(joined, `"event_type":"system_alert"`) {
		t.Fatalf("payload:\n%s", joined)
	}
	if store.audit[0].Action != storage.AuditSystemAlert || store.audit[0].ActorName != "worker" || store.audit[0].TargetType != "feeds_paused" {
		t.Fatalf("audit %+v", store.audit[0])
	}

	// Same state again: silence.
	a.pass(ctx)
	if sink.count() != 4 {
		t.Fatalf("repeat alert for unchanged problems: %d", sink.count())
	}

	// Feed recovers and breaks again: announced again.
	store.paused = store.paused[:1]
	a.pass(ctx)
	store.paused = append(store.paused, storage.SystemAlertFeed{ID: 11, Title: "New broken", Error: "HTTP 500"})
	a.pass(ctx)
	if sink.count() != 5 {
		t.Fatalf("re-broken feed must be re-announced: %d", sink.count())
	}

	// State survives a restart through app_settings.
	b := newAlerter(store, SystemAlertsConfig{SilentAfter: 7 * 24 * time.Hour})
	b.load(ctx)
	if !b.seeded || !b.state.Paused[11] || !b.state.Silent[12] || !b.state.Dormant[13] || !b.state.Webhooks[2] {
		t.Fatalf("state not restored: %+v", b.state)
	}
	b.pass(ctx)
	if sink.count() != 5 {
		t.Fatalf("restart must not re-alert: %d", sink.count())
	}
}

func TestSystemAlerts_UpdateAndBackupTelegram(t *testing.T) {
	sink := &alertSink{}
	srv := sink.server(t)
	cfg, _ := json.Marshal(storage.TelegramProviderConfig{APIBase: srv.URL, BotToken: "t", ChatID: "7"})
	store := &memAlertStore{
		hooks: []storage.Webhook{{ID: 1, Enabled: true, SystemAlerts: true, Kind: storage.WebhookKindTelegram, ProviderConfig: cfg}},
	}
	dir := t.TempDir()
	old := filepath.Join(dir, "rssam-20260101_000000.dump")
	if err := os.WriteFile(old, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(old, time.Now().Add(-48*time.Hour), time.Now().Add(-48*time.Hour))
	latest := "v0.1.13"
	a := newAlerter(store, SystemAlertsConfig{
		BackupDir: dir, BackupMaxAge: 36 * time.Hour,
		CurrentVersion: "0.1.12",
		Compare:        func(a, b string) int { return strings.Compare(strings.TrimPrefix(a, "v"), strings.TrimPrefix(b, "v")) },
		LatestRelease:  func() string { return latest },
	})
	// Saved state from a previous run: nothing was broken.
	store.settings = map[string]json.RawMessage{AppSettingSystemAlertState: json.RawMessage(`{}`)}
	a.load(context.Background())
	a.pass(context.Background())
	if sink.count() != 2 {
		t.Fatalf("want update + backup alerts, got %d: %v", sink.count(), sink.bodies)
	}
	joined := strings.Join(sink.bodies, "\n")
	if !strings.Contains(joined, "v0.1.13") || !strings.Contains(joined, "Бэкап устарел") || !strings.Contains(joined, `"parse_mode":"HTML"`) {
		t.Fatalf("bodies:\n%s", joined)
	}

	// Fresh backup clears the flag; the same release is not repeated; a newer one is.
	fresh := filepath.Join(dir, "rssam-20260913_000000.dump")
	if err := os.WriteFile(fresh, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.pass(context.Background())
	if sink.count() != 2 || a.state.Backup {
		t.Fatalf("count=%d backup=%v", sink.count(), a.state.Backup)
	}
	latest = "v0.1.14"
	a.pass(context.Background())
	if sink.count() != 3 || a.state.Release != "v0.1.14" {
		t.Fatalf("count=%d release=%q", sink.count(), a.state.Release)
	}

	// Backup dir gone: no judgement, no alert.
	a.cfg.BackupDir = filepath.Join(dir, "missing")
	a.state.Backup = false
	a.pass(context.Background())
	if sink.count() != 3 {
		t.Fatalf("missing dir must not alert: %d", sink.count())
	}
}

func TestSystemAlerts_NoSubscribersResetsBaseline(t *testing.T) {
	sink := &alertSink{}
	srv := sink.server(t)
	store := &memAlertStore{paused: []storage.SystemAlertFeed{{ID: 1, Title: "x"}}}
	a := newAlerter(store, SystemAlertsConfig{})
	a.load(context.Background())
	a.pass(context.Background())
	if a.seeded {
		t.Fatal("no subscribers: nothing to seed")
	}
	store.hooks = []storage.Webhook{{ID: 1, Enabled: true, SystemAlerts: true, Kind: storage.WebhookKindHTTP, URL: srv.URL}}
	a.pass(context.Background())
	if sink.count() != 0 || !a.seeded || !a.state.Paused[1] {
		t.Fatalf("first pass with a new subscriber seeds silently: sent=%d state=%+v", sink.count(), a.state)
	}
}

func TestFeedsAlert_ListCapAndEscaping(t *testing.T) {
	feeds := make([]storage.SystemAlertFeed, 0, 25)
	for i := 25; i >= 1; i-- {
		feeds = append(feeds, storage.SystemAlertFeed{ID: int64(i), Title: "f<b>", Error: strings.Repeat("e", 200)})
	}
	m := feedsAlert("feeds_paused", "T", feeds, true)
	if !strings.Contains(m.HTML, "f&lt;b&gt;") || strings.Contains(m.HTML, "f<b>") {
		t.Fatalf("html not escaped: %s", m.HTML)
	}
	if !strings.Contains(m.Plain, "… ещё 5") || strings.Count(m.Plain, "\n• ") != alertListMax {
		t.Fatalf("plain:\n%s", m.Plain)
	}
	if !strings.HasPrefix(m.Plain, "T\n• #1 ") {
		t.Fatalf("must be sorted by id: %s", m.Plain[:40])
	}
	if ids := m.Details["feed_ids"].([]int64); len(ids) != 25 {
		t.Fatalf("details ids=%d", len(ids))
	}
	if !strings.Contains(m.Plain, strings.Repeat("e", 120)+"…") {
		t.Fatal("error must be truncated to 120 runes")
	}
}

func TestSystemAlerts_ProxyDownOnceUntilRecovered(t *testing.T) {
	sink := &alertSink{}
	srv := sink.server(t)
	cfg, _ := json.Marshal(storage.TelegramProviderConfig{APIBase: srv.URL, BotToken: "t", ChatID: "7"})
	store := &memAlertStore{
		hooks:    []storage.Webhook{{ID: 1, Enabled: true, SystemAlerts: true, Kind: storage.WebhookKindTelegram, ProviderConfig: cfg}},
		settings: map[string]json.RawMessage{AppSettingSystemAlertState: json.RawMessage(`{}`)},
	}
	down := false
	a := newAlerter(store, SystemAlertsConfig{
		ProxyOutage: func() (proxy.OutageStatus, bool) {
			if !down {
				return proxy.OutageStatus{}, false
			}
			return proxy.OutageStatus{Since: time.Now().Add(-12 * time.Minute), Failures: 31, LastErr: "dial tcp: i/o timeout"}, true
		},
	})
	a.load(context.Background())
	a.pass(context.Background())
	if sink.count() != 0 {
		t.Fatalf("healthy proxy must not alert: %v", sink.bodies)
	}
	down = true
	a.pass(context.Background())
	a.pass(context.Background())
	if sink.count() != 1 || !a.state.Proxy {
		t.Fatalf("want exactly one proxy alert, got %d: %v", sink.count(), sink.bodies)
	}
	if b := sink.bodies[0]; !strings.Contains(b, "Прокси недоступен") || !strings.Contains(b, "31") || !strings.Contains(b, "i/o timeout") {
		t.Fatalf("body: %s", b)
	}
	down = false
	a.pass(context.Background())
	down = true
	a.pass(context.Background())
	if sink.count() != 2 || a.state.Proxy != true {
		t.Fatalf("a new outage after recovery must alert again: %d", sink.count())
	}
}

// A bridge alerts once when at least three of its feeds (or all of a
// smaller fleet) see unrecognised markup, and once more when it recovers.
func TestSystemAlerts_BridgeLayoutOncePerIncident(t *testing.T) {
	sink := &alertSink{}
	srv := sink.server(t)
	cfg, _ := json.Marshal(storage.TelegramProviderConfig{APIBase: srv.URL, BotToken: "t", ChatID: "7"})
	store := &memAlertStore{
		hooks:    []storage.Webhook{{ID: 1, Enabled: true, SystemAlerts: true, Kind: storage.WebhookKindTelegram, ProviderConfig: cfg}},
		settings: map[string]json.RawMessage{AppSettingSystemAlertState: json.RawMessage(`{}`)},
		types: []storage.FeedTypeStat{
			{FeedType: "telegram", Total: 300, Layout: 2, LayoutMarker: "tgme_channel_info"},
			{FeedType: "smotrim", Total: 2, Layout: 2, LayoutMarker: "__NUXT__"},
			{FeedType: "rss", Total: 50},
		},
	}
	a := newAlerter(store, SystemAlertsConfig{})
	a.load(context.Background())
	a.pass(context.Background())
	if sink.count() != 1 || !strings.Contains(sink.bodies[0], "Мост smotrim не узнаёт страницу источника") || !strings.Contains(sink.bodies[0], "2 из 2 лент, маркер __NUXT__") {
		t.Fatalf("two telegram feeds of 300 are noise, two smotrim of two are an incident: %v", sink.bodies)
	}
	store.types[0].Layout = 3
	a.pass(context.Background())
	a.pass(context.Background())
	if sink.count() != 2 || !strings.Contains(sink.bodies[1], "Мост telegram не узнаёт страницу источника") || !strings.Contains(sink.bodies[1], "3 из 300") {
		t.Fatalf("telegram incident must alert exactly once: %v", sink.bodies)
	}
	if !a.state.Layout["telegram"] || !a.state.Layout["smotrim"] {
		t.Fatalf("state=%+v", a.state.Layout)
	}
	store.types[0].Layout = 0
	store.types[1].Layout = 1
	a.pass(context.Background())
	if sink.count() != 3 || !strings.Contains(sink.bodies[2], "Мост telegram снова читает страницы источника") {
		t.Fatalf("recovery: %v", sink.bodies)
	}
	if a.state.Layout["telegram"] || !a.state.Layout["smotrim"] {
		t.Fatalf("state after recovery=%+v", a.state.Layout)
	}
	var saved systemAlertState
	if err := json.Unmarshal(store.settings[AppSettingSystemAlertState], &saved); err != nil || !saved.Layout["smotrim"] || saved.Layout["telegram"] {
		t.Fatalf("persisted state=%s err=%v", store.settings[AppSettingSystemAlertState], err)
	}
}

// Dead feeds: one list per day at most, the latecomers wait for the next
// list; a feed that leaves the set is reported at once.
func TestSystemAlerts_DeadFeedsOnceADay(t *testing.T) {
	sink := &alertSink{}
	srv := sink.server(t)
	store := &memAlertStore{
		hooks: []storage.Webhook{{ID: 1, Enabled: true, SystemAlerts: true, Kind: storage.WebhookKindHTTP, URL: srv.URL}},
	}
	a := newAlerter(store, SystemAlertsConfig{})
	a.load(context.Background())
	ctx := context.Background()
	a.pass(ctx) // seed

	store.dead = []storage.SystemAlertFeed{
		{ID: 1, Title: "Vanished", Error: "unexpected status code: 404", Gone: true},
		{ID: 2, Title: "Credits", Error: "maxstat api error insufficient_credits"},
	}
	a.pass(ctx)
	if sink.count() != 1 || !a.state.Dead[1] || !a.state.Dead[2] || a.state.DeadAt.IsZero() {
		t.Fatalf("first dead list: sent=%d state=%+v", sink.count(), a.state)
	}
	body := sink.bodies[0]
	if !strings.Contains(body, "исчезли (404/410/канал не найден): 1") || !strings.Contains(body, "квота/кредиты: 1") {
		t.Fatalf("title: %s", body)
	}

	// A third dead feed the same day waits; it is not marked announced.
	store.dead = append(store.dead, storage.SystemAlertFeed{ID: 3, Title: "Later", Error: "no such host", Gone: true})
	a.pass(ctx)
	if sink.count() != 1 || a.state.Dead[3] {
		t.Fatalf("same-day latecomer must wait: sent=%d dead=%v", sink.count(), a.state.Dead)
	}
	// Next day it goes out alone.
	a.state.DeadAt = a.state.DeadAt.Add(-deadAlertEvery)
	a.pass(ctx)
	if sink.count() != 2 || !a.state.Dead[3] || !strings.Contains(sink.bodies[1], "#3 Later") || strings.Contains(sink.bodies[1], "#1 ") {
		t.Fatalf("next-day list: sent=%d body=%s", sink.count(), sink.bodies[len(sink.bodies)-1])
	}

	// Feed 1 answers again: reported immediately, dropped from the set.
	store.dead = store.dead[1:]
	a.pass(ctx)
	if sink.count() != 3 || a.state.Dead[1] || !strings.Contains(sink.bodies[2], "снова отвечают") || !strings.Contains(sink.bodies[2], "#1") {
		t.Fatalf("recovery: sent=%d body=%s", sink.count(), sink.bodies[len(sink.bodies)-1])
	}
	a.pass(ctx)
	if sink.count() != 3 {
		t.Fatalf("stable set must be quiet: sent=%d", sink.count())
	}
}

func (m *memAlertStore) AllFeedsQuiet(context.Context, time.Time) (bool, error) {
	return m.allQuiet, m.allQuietErr
}

func TestAllQuietAlertLifecycle(t *testing.T) {
	store := &memAlertStore{}
	a := newAlerter(store, SystemAlertsConfig{AllQuietAfter: 2 * time.Hour})
	a.seeded = true
	a.started = time.Now().Add(-time.Hour)
	store.allQuiet = true
	msgs, next, err := a.diff(context.Background())
	if err != nil || next.AllQuiet {
		t.Fatalf("startup grace: %+v %v", next, err)
	}
	for _, m := range msgs {
		if m.Kind == "all_quiet" {
			t.Fatal("alert during startup grace")
		}
	}
	a.started = time.Now().Add(-3 * time.Hour)
	msgs, next, err = a.diff(context.Background())
	if err != nil || !next.AllQuiet {
		t.Fatalf("no quiet state: %+v %v", next, err)
	}
	found := false
	for _, m := range msgs {
		if m.Kind == "all_quiet" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing quiet alert")
	}
	a.state = next
	msgs, next, err = a.diff(context.Background())
	if err != nil || !next.AllQuiet {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Kind == "all_quiet" {
			t.Fatal("duplicate alert")
		}
	}
	store.allQuiet = false
	_, next, err = a.diff(context.Background())
	if err != nil || next.AllQuiet {
		t.Fatalf("not reset: %+v %v", next, err)
	}
}

func TestAllQuietRetriesWhenEveryWebhookFails(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusInternalServerError)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(int(status.Load())) }))
	defer srv.Close()
	store := &memAlertStore{hooks: []storage.Webhook{{ID: 1, Enabled: true, Kind: storage.WebhookKindHTTP, URL: srv.URL}}, allQuiet: true}
	a := newAlerter(store, SystemAlertsConfig{AllQuietAfter: time.Hour})
	a.started = time.Now().Add(-2 * time.Hour)
	a.seeded = true
	a.pass(context.Background())
	if a.state.AllQuiet {
		t.Fatal("failed notification must be retried")
	}
	status.Store(http.StatusOK)
	a.pass(context.Background())
	if !a.state.AllQuiet {
		t.Fatal("successful notification must be remembered")
	}
}
