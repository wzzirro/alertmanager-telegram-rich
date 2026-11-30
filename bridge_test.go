package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type tgCall struct {
	Method string
	Params map[string]any
}

// fakeTelegram records Bot API calls and answers them with fresh message ids.
type fakeTelegram struct {
	mu     sync.Mutex
	calls  []tgCall
	nextID int
	fail   map[string]string // method -> error description
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	var params map[string]any
	_ = json.NewDecoder(r.Body).Decode(&params)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, tgCall{method, params})
	if d, ok := f.fail[method]; ok {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": d})
		return
	}
	var result any = true
	switch method {
	case "sendRichMessage", "sendMessage":
		f.nextID++
		result = map[string]any{"message_id": 100 + f.nextID, "chat": map[string]any{"id": -1001}}
	case "editMessageText":
		result = map[string]any{"message_id": params["message_id"]}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}

// take returns and forgets the calls made so far.
func (f *fakeTelegram) take() []tgCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

type fakeAM struct {
	mu       sync.Mutex
	alerts   []AMAlert
	silences []map[string]any
	expired  []string
}

func (f *fakeAM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v2/alerts":
		_ = json.NewEncoder(w).Encode(f.alerts)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v2/silences":
		var s map[string]any
		_ = json.NewDecoder(r.Body).Decode(&s)
		f.silences = append(f.silences, s)
		_ = json.NewEncoder(w).Encode(map[string]string{"silenceID": "0123456789abcdef"})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v2/silence/"):
		f.expired = append(f.expired, strings.TrimPrefix(r.URL.Path, "/api/v2/silence/"))
	default:
		http.NotFound(w, r)
	}
}

type testEnv struct {
	b   *Bridge
	tg  *fakeTelegram
	am  *fakeAM
	now time.Time
}

func newTestEnv(t *testing.T, tweak func(*Config)) *testEnv {
	t.Helper()
	env := &testEnv{tg: &fakeTelegram{fail: map[string]string{}}, am: &fakeAM{},
		now: time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)}
	tgSrv := httptest.NewServer(env.tg)
	amSrv := httptest.NewServer(env.am)
	t.Cleanup(tgSrv.Close)
	t.Cleanup(amSrv.Close)

	cfg, err := LoadConfig(func(k string) string {
		return map[string]string{
			"TELEGRAM_BOT_TOKEN": "123:secret",
			"TELEGRAM_API_URL":   tgSrv.URL,
			"TELEGRAM_CHAT_ID":   "-1001",
			"ALERTMANAGER_URL":   amSrv.URL,
			"TIMEZONE":           "Europe/Moscow",
		}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	if tweak != nil {
		tweak(cfg)
	}
	m := NewMetrics(prometheus.NewRegistry())
	tg := NewTelegram(cfg.APIURL, cfg.BotToken, m.observeTelegram)
	tg.limit = nil
	am := NewAlertmanager(cfg.AlertmanagerURL, m.observeAlertmanager)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	env.b = NewBridge(cfg, tg, am, MemoryStore{}, NewState(), log, m)
	env.b.now = func() time.Time { return env.now }
	return env
}

func alert(fp, status, cluster string, start time.Time) WebhookAlert {
	return WebhookAlert{
		Status:      status,
		Fingerprint: fp,
		StartsAt:    start,
		Labels: map[string]string{"alertname": "PostgresDown", "severity": "critical",
			"instance": "db01:9187", "pg_cluster": cluster},
		Annotations: map[string]string{"summary": "PostgreSQL is down", "description": "No answer for 2 minutes."},
	}
}

func notification(alerts ...WebhookAlert) *Notification {
	return &Notification{
		GroupKey:    `{}:{alertname="PostgresDown", instance="db01:9187"}`,
		GroupLabels: map[string]string{"alertname": "PostgresDown", "instance": "db01:9187"},
		Alerts:      alerts,
	}
}

func methods(calls []tgCall) []string {
	var m []string
	for _, c := range calls {
		m = append(m, c.Method)
	}
	return m
}

func richHTML(c tgCall) string {
	rm, _ := c.Params["rich_message"].(map[string]any)
	s, _ := rm["html"].(string)
	return s
}

func expectMethods(t *testing.T, calls []tgCall, want ...string) {
	t.Helper()
	if got := strings.Join(methods(calls), ","); got != strings.Join(want, ",") {
		t.Fatalf("calls = [%s], want [%s]", got, strings.Join(want, ","))
	}
}

func expectContains(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("missing %q in:\n%s", p, s)
		}
	}
}

func TestCardLifecycle(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	start := env.now.Add(-10 * time.Minute)

	// Two alerts fire: one card.
	if err := env.b.handleNotification(ctx, notification(alert("a", "firing", "main", start), alert("b", "firing", "billing", start))); err != nil {
		t.Fatal(err)
	}
	calls := env.tg.take()
	expectMethods(t, calls, "sendRichMessage")
	expectContains(t, richHTML(calls[0]), "🔴 PostgresDown · critical", "Firing <b>2 of 2</b>", "<td>main</td>", "<td>billing</td>",
		`data="s:1:1h"`, `data="a:1"`, "PostgreSQL is down", "<code>instance=db01:9187</code>")
	cardMsg := 101

	// One resolves: the same message is edited.
	env.now = env.now.Add(5 * time.Minute)
	resolvedB := alert("b", "resolved", "billing", start)
	resolvedB.EndsAt = env.now
	n := notification(alert("a", "firing", "main", start), resolvedB)
	if err := env.b.handleNotification(ctx, n); err != nil {
		t.Fatal(err)
	}
	calls = env.tg.take()
	expectMethods(t, calls, "editMessageText")
	if calls[0].Params["message_id"].(float64) != float64(cardMsg) {
		t.Fatalf("edited %v, want %d", calls[0].Params["message_id"], cardMsg)
	}
	expectContains(t, richHTML(calls[0]), "Firing <b>1 of 2</b>", "<s>billing</s>", "✅ after 15 min")

	// The same notification again (a repeat) changes nothing.
	if err := env.b.handleNotification(ctx, n); err != nil {
		t.Fatal(err)
	}
	expectMethods(t, env.tg.take())

	// All resolved: final edit and a reply that makes a sound.
	env.now = env.now.Add(5 * time.Minute)
	resolvedA := alert("a", "resolved", "main", start)
	resolvedA.EndsAt = env.now
	if err := env.b.handleNotification(ctx, notification(resolvedA, resolvedB)); err != nil {
		t.Fatal(err)
	}
	calls = env.tg.take()
	expectMethods(t, calls, "editMessageText", "sendMessage")
	expectContains(t, richHTML(calls[0]), "🟢 PostgresDown", "Resolved · lasted <b>20 min</b>")
	if strings.Contains(richHTML(calls[0]), "tg-button-row><tg-button type=\"callback_data\"") {
		t.Error("resolved card still has action buttons")
	}
	rp := calls[1].Params["reply_parameters"].(map[string]any)
	if rp["message_id"].(float64) != float64(cardMsg) {
		t.Errorf("reply to %v, want %d", rp["message_id"], cardMsg)
	}
	expectContains(t, calls[1].Params["text"].(string), "<b>PostgresDown</b> resolved · lasted 20 min")
	if len(env.b.st.Open) != 0 {
		t.Errorf("open cards = %v", env.b.st.Open)
	}

	// A late resolved notification for a closed group is ignored.
	if err := env.b.handleNotification(ctx, notification(resolvedA)); err != nil {
		t.Fatal(err)
	}
	expectMethods(t, env.tg.take())

	// It fires again: a new card.
	if err := env.b.handleNotification(ctx, notification(alert("a", "firing", "main", env.now))); err != nil {
		t.Fatal(err)
	}
	calls = env.tg.take()
	expectMethods(t, calls, "sendRichMessage")
	expectContains(t, richHTML(calls[0]), "Firing since", "<code>db01:9187</code>", "<code>pg_cluster=main</code>", `data="s:2:1h"`)
}

func TestMissingAlertIsResolved(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	start := env.now
	_ = env.b.handleNotification(ctx, notification(alert("a", "firing", "main", start), alert("b", "firing", "billing", start)))
	env.tg.take()
	// "b" was resolved and flushed without a notification we saw.
	if err := env.b.handleNotification(ctx, notification(alert("a", "firing", "main", start))); err != nil {
		t.Fatal(err)
	}
	calls := env.tg.take()
	expectMethods(t, calls, "editMessageText")
	expectContains(t, richHTML(calls[0]), "<s>billing</s>")
}

func TestTelegramFailureIsReturned(t *testing.T) {
	env := newTestEnv(t, nil)
	env.tg.fail["sendRichMessage"] = "Bad Request: chat not found"
	err := env.b.handleNotification(context.Background(), notification(alert("a", "firing", "main", env.now)))
	if err == nil {
		t.Fatal("want an error so that Alertmanager retries")
	}
	if len(env.b.st.Cards) != 0 {
		t.Errorf("a card without a message was kept: %v", env.b.st.Cards)
	}
}

func TestRepost(t *testing.T) {
	env := newTestEnv(t, func(c *Config) { c.RepostAfter = time.Hour })
	ctx := context.Background()
	n := notification(alert("a", "firing", "main", env.now))
	_ = env.b.handleNotification(ctx, n)
	env.tg.take()

	env.now = env.now.Add(30 * time.Minute)
	_ = env.b.handleNotification(ctx, n)
	expectMethods(t, env.tg.take())

	env.now = env.now.Add(time.Hour)
	_ = env.b.handleNotification(ctx, n)
	calls := env.tg.take()
	expectMethods(t, calls, "sendRichMessage", "deleteMessage")
	if calls[1].Params["message_id"].(float64) != 101 {
		t.Errorf("deleted %v, want the old card 101", calls[1].Params["message_id"])
	}
	if env.b.st.Cards["1"].MessageID != 102 {
		t.Errorf("card message = %d, want 102", env.b.st.Cards["1"].MessageID)
	}

	// Too old to delete: the old message gets a pointer instead.
	env.tg.fail["deleteMessage"] = "Bad Request: message can't be deleted"
	env.now = env.now.Add(2 * time.Hour)
	_ = env.b.handleNotification(ctx, n)
	calls = env.tg.take()
	expectMethods(t, calls, "sendRichMessage", "deleteMessage", "editMessageText")
	expectContains(t, richHTML(calls[2]), "the card moved below")
}

func callback(data string) *CallbackQuery {
	return &CallbackQuery{
		ID:   "cb1",
		From: TgUser{ID: 42, FirstName: "Philip", Username: "phil"},
		Message: &tgMessage{MessageID: 101, Chat: struct {
			ID int64 `json:"id"`
		}{-1001}},
		Data: data,
	}
}

func TestReceiverTopics(t *testing.T) {
	env := newTestEnv(t, func(c *Config) {
		c.ReceiverThreads = map[string]int{"telegram-db": 42, "telegram-ci": 43}
		c.RepostAfter = time.Hour
	})
	ctx := context.Background()
	sameGroup := alert("a", "firing", "main", env.now)
	db, ci, general := notification(sameGroup), notification(sameGroup), notification(sameGroup)
	db.Receiver, ci.Receiver, general.Receiver = "telegram-db", "telegram-ci", "telegram-rich"
	notify := func(n *Notification) {
		t.Helper()
		if err := env.b.handleNotification(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	expectThread := func(call tgCall, thread any) {
		t.Helper()
		if got := call.Params["message_thread_id"]; got != thread {
			t.Errorf("%s thread = %v, want %v", call.Method, got, thread)
		}
	}
	notify(db)
	notify(ci)
	notify(general)
	calls := env.tg.take()
	expectMethods(t, calls, "sendRichMessage", "sendRichMessage", "sendRichMessage")
	expectThread(calls[0], float64(42))
	expectThread(calls[1], float64(43))
	expectThread(calls[2], nil)

	raw, err := json.Marshal(env.b.st)
	if err != nil {
		t.Fatal(err)
	}
	env.b.st, err = decodeState(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "2"} {
		card := env.b.st.Cards[id]
		button := callback("a:" + id)
		button.Message.MessageID = card.MessageID
		env.b.handleCallback(ctx, button)
		calls := env.tg.take()
		expectMethods(t, calls, "editMessageText", "sendMessage", "answerCallbackQuery")
		if card.Ack == nil || calls[0].Params["message_id"] != float64(card.MessageID) {
			t.Fatalf("acknowledgement did not update card %s", id)
		}
	}

	env.now = env.now.Add(2 * time.Hour)
	notify(ci)
	calls = env.tg.take()
	expectMethods(t, calls, "sendRichMessage", "deleteMessage")
	expectThread(calls[0], float64(43))

	env.tg.fail["editMessageText"] = "Bad Request: message to edit not found"
	db.Alerts[0].Status = "resolved"
	notify(db)
	calls = env.tg.take()
	expectMethods(t, calls, "editMessageText", "sendRichMessage", "sendMessage")
	expectThread(calls[1], float64(42))
	expectThread(calls[2], float64(42))
}

func TestSilenceButtons(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	_ = env.b.handleNotification(ctx, notification(alert("a", "firing", "main", env.now)))
	env.tg.take()

	env.b.handleCallback(ctx, callback("s:1:1h"))
	if len(env.am.silences) != 1 {
		t.Fatalf("silences = %v", env.am.silences)
	}
	s := env.am.silences[0]
	m, _ := json.Marshal(s["matchers"])
	if string(m) != `[{"isEqual":true,"isRegex":false,"name":"alertname","value":"PostgresDown"},{"isEqual":true,"isRegex":false,"name":"instance","value":"db01:9187"}]` {
		t.Errorf("matchers = %s", m)
	}
	if s["endsAt"] != env.now.Add(time.Hour).Format(time.RFC3339) {
		t.Errorf("endsAt = %v", s["endsAt"])
	}
	expectContains(t, s["createdBy"].(string), "Philip (@phil)")

	calls := env.tg.take()
	expectMethods(t, calls, "editMessageText", "sendMessage", "answerCallbackQuery")
	expectContains(t, richHTML(calls[0]), "🔕 PostgresDown", "Silenced until", "tg://user?id=42", `data="u:1"`)
	eph := calls[1].Params["ephemeral_message_parameters"].(map[string]any)
	if eph["callback_query_id"] != "cb1" {
		t.Errorf("ephemeral params = %v", eph)
	}
	expectContains(t, calls[1].Params["text"].(string), "<code>01234567</code>")

	env.b.handleCallback(ctx, callback("u:1"))
	if len(env.am.expired) != 1 || env.am.expired[0] != "0123456789abcdef" {
		t.Errorf("expired = %v", env.am.expired)
	}
	calls = env.tg.take()
	expectMethods(t, calls, "editMessageText", "sendMessage", "answerCallbackQuery")
	expectContains(t, richHTML(calls[0]), `data="s:1:1h"`)
}

func TestAckAndStaleButtons(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	_ = env.b.handleNotification(ctx, notification(alert("a", "firing", "main", env.now)))
	env.tg.take()

	env.b.handleCallback(ctx, callback("a:1"))
	calls := env.tg.take()
	expectMethods(t, calls, "editMessageText", "sendMessage", "answerCallbackQuery")
	expectContains(t, richHTML(calls[0]), "👀 Taken by")
	if strings.Contains(richHTML(calls[0]), `data="a:1"`) {
		t.Error("the ack button is still there")
	}

	env.b.handleCallback(ctx, callback("a:zz"))
	calls = env.tg.take()
	expectMethods(t, calls, "sendMessage", "answerCallbackQuery")
	expectContains(t, calls[0].Params["text"].(string), "out of date")

	// Ephemeral replies unavailable: fall back to a toast.
	env.tg.fail["sendMessage"] = "Bad Request: not supported"
	env.b.handleCallback(ctx, callback("a:zz"))
	calls = env.tg.take()
	expectMethods(t, calls, "sendMessage", "answerCallbackQuery")
	expectContains(t, calls[1].Params["text"].(string), "out of date")
}

func TestAllowedUsers(t *testing.T) {
	env := newTestEnv(t, func(c *Config) { c.AllowedUsers = map[int64]bool{7: true} })
	ctx := context.Background()
	_ = env.b.handleNotification(ctx, notification(alert("a", "firing", "main", env.now)))
	env.tg.take()
	env.b.handleCallback(ctx, callback("s:1:1h"))
	if len(env.am.silences) != 0 {
		t.Error("a user not in ALLOWED_USERS silenced the group")
	}
}

func TestReconcile(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	_ = env.b.handleNotification(ctx, notification(alert("a", "firing", "main", env.now)))
	env.tg.take()

	// Alertmanager still has it, silenced: the card shows that; the summary is posted and pinned.
	am := AMAlert{Fingerprint: "a", StartsAt: env.now,
		Labels: map[string]string{"alertname": "PostgresDown", "severity": "critical", "instance": "db01:9187"}}
	am.Status.SilencedBy = []string{"x"}
	env.am.alerts = []AMAlert{am}
	env.b.reconcile(ctx)
	calls := env.tg.take()
	expectMethods(t, calls, "editMessageText", "sendRichMessage", "pinChatMessage")
	expectContains(t, richHTML(calls[0]), "🔕 PostgresDown")
	expectContains(t, richHTML(calls[1]), "📌 Firing now", "✅ Nothing is firing", "Silenced or inhibited: 1")

	// Gone from Alertmanager: the summary changes at once, the card is
	// resolved only after the second reconciliation.
	env.am.alerts = nil
	env.b.reconcile(ctx)
	calls = env.tg.take()
	expectMethods(t, calls, "editMessageText")
	if h := richHTML(calls[0]); !strings.Contains(h, "📌") || strings.Contains(h, "Silenced") {
		t.Errorf("want the summary without the silenced alert, got:\n%s", h)
	}
	env.now = env.now.Add(time.Minute)
	env.b.reconcile(ctx)
	calls = env.tg.take()
	expectMethods(t, calls, "editMessageText", "sendMessage")
	expectContains(t, richHTML(calls[0]), "🟢 PostgresDown")

	// Nothing changed: no requests at all.
	env.b.reconcile(ctx)
	expectMethods(t, env.tg.take())
}

func TestUntilMorning(t *testing.T) {
	env := newTestEnv(t, nil)
	msk := env.b.cfg.Location
	for _, tc := range []struct{ now, want string }{
		{"2026-11-22T23:00:00", "2026-11-23T09:00:00"},
		{"2026-11-22T08:00:00", "2026-11-22T09:00:00"},
		{"2026-11-22T09:00:00", "2026-11-23T09:00:00"},
	} {
		now, _ := time.ParseInLocation("2006-01-02T15:04:05", tc.now, msk)
		got, ok := env.b.untilFor("am", now)
		if !ok || got.In(msk).Format("2006-01-02T15:04:05") != tc.want {
			t.Errorf("until morning at %s = %s, want %s", tc.now, got.In(msk), tc.want)
		}
	}
}
