package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func TestFileStore(t *testing.T) {
	ctx := context.Background()
	f := FileStore{Path: filepath.Join(t.TempDir(), "state.json")}
	s, err := f.Load(ctx)
	if err != nil || len(s.Cards) != 0 {
		t.Fatalf("empty load: %v %v", s, err)
	}
	s.newCard("g", time.Now())
	if err := f.Save(ctx, s); err != nil {
		t.Fatal(err)
	}
	s2, err := f.Load(ctx)
	if err != nil || s2.Open["g"] != "1" || s2.Cards["1"].Alerts == nil {
		t.Fatalf("round trip: %+v %v", s2, err)
	}
}

// fakeKube serves one ConfigMap like the API server, with resource versions.
type fakeKube struct {
	mu      sync.Mutex
	cm      *configMap
	version int
	auth    []string
}

func (k *fakeKube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.auth = append(k.auth, r.Header.Get("Authorization"))
	const coll = "/api/v1/namespaces/monitoring/configmaps"
	write := func(code int) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(k.cm)
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == coll+"/state":
		if k.cm == nil {
			http.Error(w, "{}", http.StatusNotFound)
			return
		}
		write(http.StatusOK)
	case r.Method == http.MethodPost && r.URL.Path == coll:
		if k.cm != nil {
			http.Error(w, "{}", http.StatusConflict)
			return
		}
		var cm configMap
		_ = json.NewDecoder(r.Body).Decode(&cm)
		k.version++
		cm.Metadata.ResourceVersion = string(rune('0' + k.version))
		k.cm = &cm
		write(http.StatusCreated)
	case r.Method == http.MethodPut && r.URL.Path == coll+"/state":
		var cm configMap
		_ = json.NewDecoder(r.Body).Decode(&cm)
		if k.cm == nil || cm.Metadata.ResourceVersion != k.cm.Metadata.ResourceVersion {
			http.Error(w, "{}", http.StatusConflict)
			return
		}
		k.version++
		cm.Metadata.ResourceVersion = string(rune('0' + k.version))
		k.cm = &cm
		write(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

func TestConfigMapStore(t *testing.T) {
	ctx := context.Background()
	kube := &fakeKube{}
	srv := httptest.NewServer(kube)
	defer srv.Close()
	newStore := func() *ConfigMapStore {
		return &ConfigMapStore{API: srv.URL, Namespace: "monitoring", Name: "state", HTTP: srv.Client(),
			Token: func() (string, error) { return "tok", nil }}
	}

	a := newStore()
	s, err := a.Load(ctx)
	if err != nil || len(s.Cards) != 0 {
		t.Fatalf("load missing: %v", err)
	}
	s.newCard("g1", time.Now())
	if err := a.Save(ctx, s); err != nil { // creates
		t.Fatal(err)
	}
	s.newCard("g2", time.Now())
	if err := a.Save(ctx, s); err != nil { // updates
		t.Fatal(err)
	}

	// Another instance wrote meanwhile: the conflict is resolved by overwriting.
	b := newStore()
	sb, _ := b.Load(ctx)
	sb.newCard("g3", time.Now())
	if err := b.Save(ctx, sb); err != nil {
		t.Fatal(err)
	}
	if err := a.Save(ctx, s); err != nil {
		t.Fatalf("save after conflict: %v", err)
	}
	got, err := newStore().Load(ctx)
	if err != nil || len(got.Open) != 2 || got.Open["g2"] == "" {
		t.Fatalf("final state: %+v %v", got.Open, err)
	}
	for _, h := range kube.auth {
		if h != "Bearer tok" {
			t.Fatalf("authorization = %q", h)
		}
	}
}

func TestPrune(t *testing.T) {
	s := NewState()
	now := time.Now()
	old := s.newCard("g", now.Add(-72*time.Hour))
	old.ResolvedAt = now.Add(-50 * time.Hour)
	delete(s.Open, "g")
	fresh := s.newCard("g", now)
	s.prune(now, keepClosed)
	if s.Cards[old.ID] != nil || s.Cards[fresh.ID] == nil {
		t.Errorf("cards after prune: %v", s.Cards)
	}
}

func TestLoadConfig(t *testing.T) {
	env := map[string]string{"TELEGRAM_BOT_TOKEN": "t", "TELEGRAM_CHAT_ID": "-100", "LANGUAGE": "ru"}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Silences || cfg.Summary {
		t.Error("silences and summary need ALERTMANAGER_URL")
	}
	env["TELEGRAM_CHAT_ID"] = "x"
	env["LANGUAGE"] = "de"
	env["REPOST_AFTER"] = "soon"
	_, err = LoadConfig(func(k string) string { return env[k] })
	for _, want := range []string{"TELEGRAM_CHAT_ID", "LANGUAGE", "REPOST_AFTER"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v does not mention %s", err, want)
		}
	}
}

func TestLoadReceiverTopics(t *testing.T) {
	env := map[string]string{
		"TELEGRAM_BOT_TOKEN":        "t",
		"TELEGRAM_CHAT_ID":          "-100",
		"TELEGRAM_RECEIVER_THREADS": " telegram-db=42, telegram-ci = 43 ",
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ReceiverThreads["telegram-db"] != 42 || cfg.ReceiverThreads["telegram-ci"] != 43 {
		t.Fatalf("unexpected receiver topics: %v", cfg.ReceiverThreads)
	}
	for _, invalid := range []string{"broken", "=42", "ci=0", "ci=42,ci=43"} {
		env["TELEGRAM_RECEIVER_THREADS"] = invalid
		_, err := LoadConfig(func(k string) string { return env[k] })
		if err == nil || !strings.Contains(err.Error(), "TELEGRAM_RECEIVER_THREADS") {
			t.Errorf("accepted invalid receiver topics %q: %v", invalid, err)
		}
	}
}

func TestWebhookHandler(t *testing.T) {
	cfg := &Config{WebhookToken: "s3cret"}
	b := &Bridge{events: make(chan event, 1)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := webhookHandler(cfg, b, log)

	post := func(body, auth string) int {
		r := httptest.NewRequest(http.MethodPost, "/alert", strings.NewReader(body))
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := post(`{"groupKey":"g"}`, ""); c != http.StatusUnauthorized {
		t.Errorf("no token: %d", c)
	}
	if c := post(`{`, "Bearer s3cret"); c != http.StatusBadRequest {
		t.Errorf("bad json: %d", c)
	}
	if c := post(`{"alerts":[]}`, "Bearer s3cret"); c != http.StatusBadRequest {
		t.Errorf("no group key: %d", c)
	}

	// A valid notification is handed to the bridge and its result returned.
	go func() {
		ev := <-b.events
		ev.result <- nil
	}()
	if c := post(`{"groupKey":"g","alerts":[]}`, "Bearer s3cret"); c != http.StatusOK {
		t.Errorf("valid: %d", c)
	}
}

func TestTelegramErrorsHideToken(t *testing.T) {
	m := NewMetrics(prometheus.NewRegistry())
	tg := NewTelegram("http://127.0.0.1:1", "123:very-secret", m.observeTelegram)
	tg.limit = nil
	_, err := tg.SendText(context.Background(), 1, 0, "x", false, 0)
	if err == nil || strings.Contains(err.Error(), "very-secret") {
		t.Fatalf("error leaks the token or is nil: %v", err)
	}
}

func TestTelegramRetryAfter(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			_, _ = io.WriteString(w, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":1}}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":5}}`)
	}))
	defer srv.Close()
	tg := NewTelegram(srv.URL, "t", nil)
	tg.limit = nil
	id, err := tg.SendText(context.Background(), 1, 0, "x", false, 0)
	if err != nil || id != 5 || calls != 2 {
		t.Fatalf("id=%d err=%v calls=%d", id, err, calls)
	}
}
