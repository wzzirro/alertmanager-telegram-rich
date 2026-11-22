package main

// Lang holds every user-visible string. Values are HTML for rich messages;
// %s / %d are filled with already escaped values.
type Lang struct {
	Where, Status, Details, Labels string

	Firing      string // "Firing" before "since …" for a single alert
	FiringOf    string // %d of %d
	Since       string // since %s (%s)
	ResolvedFor string // lasted %s
	RowFiring   string // %s = time
	RowSilenced string // %s = time
	RowResolved string // %s = duration
	AckBy       string // %s = user, %s = time
	SilencedBy  string // %s = time, %s = user
	AndMore     string // %d

	BtnSilence1h, BtnSilenceMorning, BtnSilenceDay string
	BtnAck, BtnUnsilence                           string
	BtnRunbook, BtnDashboard, BtnAlertmanager      string

	ResolvedReply string // %s = alert, %s = duration
	Moved         string // %s = alert

	SummaryTitle, SummaryEmpty    string
	SummaryOpenCard, SummaryCards string
	SummarySilenced               string // %d
	SummaryUpdated                string // %s = time

	EphSilenced   string // %s = time, %s = silence id
	EphUnsilenced string
	EphAcked      string
	EphResolved   string
	EphStale      string
	EphDenied     string
	EphFailed     string // %s = error

	Min, Hour, Day string
}

var languages = map[string]*Lang{
	"en": {
		Where: "Where", Status: "Status", Details: "Details", Labels: "Labels",

		Firing:      "Firing",
		FiringOf:    "Firing <b>%d of %d</b>",
		Since:       "since %s (%s)",
		ResolvedFor: "Resolved · lasted <b>%s</b>",
		RowFiring:   "🔴 since %s",
		RowSilenced: "🔕 since %s",
		RowResolved: "✅ after %s",
		AckBy:       "👀 Taken by %s at %s",
		SilencedBy:  "🔕 Silenced until %s by %s",
		AndMore:     "… and %d more",

		BtnSilence1h: "🔕 1 h", BtnSilenceMorning: "🔕 Until morning", BtnSilenceDay: "🔕 1 day",
		BtnAck: "👀 On it", BtnUnsilence: "🔔 Unsilence",
		BtnRunbook: "📖 Runbook", BtnDashboard: "📈 Dashboard", BtnAlertmanager: "🔔 Alertmanager",

		ResolvedReply: "✅ <b>%s</b> resolved · lasted %s",
		Moved:         "↪️ <b>%s</b>: still firing, the card moved below",

		SummaryTitle: "📌 Firing now", SummaryEmpty: "✅ Nothing is firing",
		SummaryOpenCard: "Open the card →", SummaryCards: "Cards:",
		SummarySilenced: "🔕 Silenced or inhibited: %d",
		SummaryUpdated:  "Updated %s",

		EphSilenced:   "🔕 Silenced until %s.\nSilence <code>%s</code> in Alertmanager.",
		EphUnsilenced: "🔔 The silence has ended.",
		EphAcked:      "👀 You took the alert.",
		EphResolved:   "✅ This alert is already resolved.",
		EphStale:      "This card is out of date.",
		EphDenied:     "You are not allowed to do this.",
		EphFailed:     "⚠️ Failed: %s",

		Min: "min", Hour: "h", Day: "d",
	},
	"ru": {
		Where: "Где", Status: "Статус", Details: "Подробности", Labels: "Метки",

		Firing:      "Горит",
		FiringOf:    "Горит <b>%d из %d</b>",
		Since:       "с %s (%s)",
		ResolvedFor: "Решено · длилось <b>%s</b>",
		RowFiring:   "🔴 с %s",
		RowSilenced: "🔕 с %s",
		RowResolved: "✅ за %s",
		AckBy:       "👀 Взял %s в %s",
		SilencedBy:  "🔕 Заглушено до %s — %s",
		AndMore:     "… и ещё %d",

		BtnSilence1h: "🔕 1 ч", BtnSilenceMorning: "🔕 До утра", BtnSilenceDay: "🔕 Сутки",
		BtnAck: "👀 Беру", BtnUnsilence: "🔔 Снять заглушку",
		BtnRunbook: "📖 Ранбук", BtnDashboard: "📈 Дашборд", BtnAlertmanager: "🔔 Alertmanager",

		ResolvedReply: "✅ <b>%s</b> решено · длилось %s",
		Moved:         "↪️ <b>%s</b>: всё ещё горит, карточка ниже",

		SummaryTitle: "📌 Сейчас горит", SummaryEmpty: "✅ Ничего не горит",
		SummaryOpenCard: "Открыть карточку →", SummaryCards: "Карточки:",
		SummarySilenced: "🔕 Заглушено или подавлено: %d",
		SummaryUpdated:  "Обновлено %s",

		EphSilenced:   "🔕 Заглушено до %s.\nSilence <code>%s</code> в Alertmanager.",
		EphUnsilenced: "🔔 Заглушка снята.",
		EphAcked:      "👀 Ты взял алерт.",
		EphResolved:   "✅ Алерт уже решён.",
		EphStale:      "Карточка устарела.",
		EphDenied:     "Тебе это нельзя.",
		EphFailed:     "⚠️ Не вышло: %s",

		Min: "мин", Hour: "ч", Day: "д",
	},
}
