// Command alertmanager-telegram-rich receives Alertmanager webhooks and keeps
// one Telegram rich message per alert group up to date: it is edited as alerts
// fire and resolve, has buttons to silence or take the alert, and a pinned
// message summarizes what is firing now.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // TIMEZONE must work in a distroless image

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		log.Error("invalid configuration", "err", err)
		os.Exit(2)
	}

	var store Store = MemoryStore{}
	switch {
	case cfg.StateConfigMap != "":
		s, err := NewInClusterConfigMapStore(cfg.StateConfigMap)
		if err != nil {
			log.Error("state configmap", "err", err)
			os.Exit(2)
		}
		store = s
	case cfg.StateFile != "":
		store = FileStore{Path: cfg.StateFile}
	default:
		log.Warn("no STATE_FILE or STATE_CONFIGMAP: cards are forgotten on restart")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	loadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	st, err := store.Load(loadCtx)
	cancel()
	if err != nil {
		// Never start with an empty state over an unreadable one.
		log.Error("load state", "err", err)
		os.Exit(1)
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metrics := NewMetrics(reg)
	metrics.openCards.Set(float64(len(st.Open)))

	tg := NewTelegram(cfg.APIURL, cfg.BotToken, metrics.observeTelegram)
	var am *Alertmanager
	if cfg.AlertmanagerURL != "" {
		am = NewAlertmanager(cfg.AlertmanagerURL, metrics.observeAlertmanager)
	}
	bridge := NewBridge(cfg, tg, am, store, st, log, metrics)
	go bridge.Run(ctx)
	go bridge.Poll(ctx)

	mux := http.NewServeMux()
	mux.Handle("POST /alert", webhookHandler(cfg, bridge, log))
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	srv := &http.Server{Addr: cfg.Listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Info("listening", "address", cfg.Listen, "chat", cfg.ChatID, "language", cfg.Language)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	select {
	case <-bridge.Done():
	case <-shutdown.Done():
	}
}

func webhookHandler(cfg *Config, b *Bridge, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfg.WebhookToken != "" {
			got := r.Header.Get("Authorization")
			if subtle.ConstantTimeCompare([]byte(got), []byte("Bearer "+cfg.WebhookToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		var n Notification
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&n); err != nil {
			http.Error(w, "bad notification: "+err.Error(), http.StatusBadRequest)
			return
		}
		if n.GroupKey == "" {
			http.Error(w, "bad notification: no groupKey", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		if err := b.Notify(ctx, &n); err != nil {
			log.Error("notification", "group", n.GroupKey, "status", n.Status, "err", err)
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}
