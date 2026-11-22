package main

import "github.com/prometheus/client_golang/prometheus"

type Metrics struct {
	notifications *prometheus.CounterVec
	callbacks     *prometheus.CounterVec
	telegram      *prometheus.CounterVec
	alertmanager  *prometheus.CounterVec
	stateErrors   prometheus.Counter
	openCards     prometheus.Gauge
	lastReconcile prometheus.Gauge
}

func NewMetrics(reg prometheus.Registerer) *Metrics {
	const ns = "alertmanager_telegram"
	m := &Metrics{
		notifications: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns, Name: "notifications_total",
			Help: "Webhook notifications handled, by group status and result.",
		}, []string{"status", "result"}),
		callbacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns, Name: "callbacks_total",
			Help: "Button presses handled, by action and result.",
		}, []string{"action", "result"}),
		telegram: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns, Name: "telegram_requests_total",
			Help: "Bot API requests, by method and result.",
		}, []string{"method", "result"}),
		alertmanager: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns, Name: "alertmanager_requests_total",
			Help: "Alertmanager API requests, by operation and result.",
		}, []string{"op", "result"}),
		stateErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: ns, Name: "state_save_errors_total",
			Help: "Failed attempts to save the state.",
		}),
		openCards: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: ns, Name: "open_cards",
			Help: "Alert groups with a firing card.",
		}),
		lastReconcile: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: ns, Name: "last_reconcile_timestamp_seconds",
			Help: "When the cards were last compared with Alertmanager.",
		}),
	}
	reg.MustRegister(m.notifications, m.callbacks, m.telegram, m.alertmanager, m.stateErrors, m.openCards, m.lastReconcile)
	return m
}

func result(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}

func (m *Metrics) notification(status string, err error) {
	m.notifications.WithLabelValues(status, result(err)).Inc()
}

func (m *Metrics) callback(action string, err error) {
	m.callbacks.WithLabelValues(action, result(err)).Inc()
}

func (m *Metrics) observeTelegram(method string, err error) {
	if IsNotModified(err) {
		err = nil
	}
	m.telegram.WithLabelValues(method, result(err)).Inc()
}

func (m *Metrics) observeAlertmanager(op string, err error) {
	m.alertmanager.WithLabelValues(op, result(err)).Inc()
}
