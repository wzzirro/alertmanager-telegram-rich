package main

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func testRenderer(lang string) *Renderer {
	return &Renderer{L: languages[lang], Loc: time.UTC, MaxRows: 2, Silences: true}
}

func TestDuration(t *testing.T) {
	r := testRenderer("ru")
	for d, want := range map[time.Duration]string{
		10 * time.Second:                "1 мин",
		14 * time.Minute:                "14 мин",
		2 * time.Hour:                   "2 ч",
		2*time.Hour + 5*time.Minute:     "2 ч 5 мин",
		50 * time.Hour:                  "2 д 2 ч",
		72 * time.Hour:                  "3 д",
		59*time.Minute + 50*time.Second: "1 ч",
	} {
		if got := r.duration(d); got != want {
			t.Errorf("duration(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestLocations(t *testing.T) {
	a := &AlertState{Labels: map[string]string{"alertname": "X", "instance": "db01", "pg_cluster": "main", "job": "pg"}}
	b := &AlertState{Labels: map[string]string{"alertname": "X", "instance": "db02", "pg_cluster": "main", "job": "pg"}}
	if got := locations([]*AlertState{a, b}); got[0] != "db01" || got[1] != "db02" {
		t.Errorf("varying = %v", got)
	}
	if got := locations([]*AlertState{a}); got[0] != "db01" {
		t.Errorf("single = %v", got)
	}
	c := &AlertState{Labels: map[string]string{"alertname": "Y"}}
	if got := locations([]*AlertState{c}); got[0] != "" {
		t.Errorf("no labels = %v", got)
	}
}

func TestCardEscapesAndTruncates(t *testing.T) {
	r := testRenderer("en")
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	c := &Card{ID: "7", CreatedAt: now, Alerts: map[string]*AlertState{}, Truncated: 3}
	for _, inst := range []string{"<b>a</b>", "b", "c"} {
		c.Alerts[inst] = &AlertState{StartsAt: now, Labels: map[string]string{"alertname": "Site&Down", "instance": inst},
			Annotations: map[string]string{"summary": "down: " + inst, "runbook_url": "javascript:alert(1)", "dashboard_url": "https://grafana.example/d/1"}}
	}
	out := r.Card(c, now)
	if strings.Contains(out, "<b>a</b>") || strings.Contains(out, "Site&Down") {
		t.Errorf("not escaped:\n%s", out)
	}
	expectContains(t, out, "&lt;b&gt;a&lt;/b&gt;", "Site&amp;Down", "… and 4 more",
		`<tg-button type="url" url="https://grafana.example/d/1">📈 Dashboard</tg-button>`, "<li>down: b</li>")
	if strings.Contains(out, "javascript:") {
		t.Error("a non-web runbook URL became a button")
	}
}

func TestAlertmanagerLink(t *testing.T) {
	r := testRenderer("en")
	r.PublicURL = "https://am.example"
	c := &Card{GroupLabels: map[string]string{"alertname": "X", "instance": "a:1"}}
	want := "https://am.example/#/alerts?filter=%7Balertname%3D%22X%22%2Cinstance%3D%22a%3A1%22%7D"
	if got := r.alertmanagerLink(c); got != want {
		t.Errorf("link = %s", got)
	}
}

func TestSummaryRows(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	mk := func(name, sev, inst string, age time.Duration, receiver string, silenced bool) AMAlert {
		a := AMAlert{StartsAt: now.Add(-age), Fingerprint: inst,
			Labels:      map[string]string{"alertname": name, "severity": sev, "instance": inst},
			Annotations: map[string]string{"summary": "down: " + inst}}
		a.Receivers = append(a.Receivers, struct {
			Name string `json:"name"`
		}{receiver})
		if silenced {
			a.Status.SilencedBy = []string{"s"}
		}
		return a
	}
	rows, suppressed := summaryRows([]AMAlert{
		mk("SiteDown", "warning", "https://xn----8sbiwom.xn--p1ai/", time.Hour, "tg", false),
		mk("PostgresDown", "critical", "db02", time.Minute, "tg", false),
		mk("PostgresDown", "critical", "db01", 2*time.Minute, "tg", false),
		mk("Other", "critical", "x", time.Minute, "email", false),
		mk("SiteDown", "warning", "site-b", time.Minute, "tg", true),
	}, "tg")
	if suppressed != 1 || len(rows) != 2 {
		t.Fatalf("rows = %+v, suppressed = %d", rows, suppressed)
	}
	if rows[0].name != "PostgresDown" || len(rows[0].items) != 2 || rows[0].items[0].where != "db01" {
		t.Errorf("first row = %+v", rows[0])
	}
	rows[0].links = []string{"https://t.me/c/1/2"}
	rows[1].links = []string{"https://t.me/c/1/3", "https://t.me/c/1/4"}
	r := testRenderer("ru")
	body, full := r.Summary(rows, suppressed, now)
	expectContains(t, body, "📌 Сейчас горит",
		"<details><summary>🔴 <b>PostgresDown</b> · 2 · <tg-time",
		"<li>down: db01 · <tg-time", // the location is already in the summary text
		"<li>down: https://мой-га.рф/ · ",
		`<a href="https://t.me/c/1/2">Открыть карточку →</a>`,
		`Карточки: <a href="https://t.me/c/1/3">1</a> · <a href="https://t.me/c/1/4">2</a>`,
		"Заглушено или подавлено: 1")
	if !strings.HasPrefix(full, body) || !strings.Contains(full, "<footer>Обновлено") {
		t.Errorf("full = %s", full)
	}
}

func TestSummaryBudget(t *testing.T) {
	now := time.Now()
	var alerts []AMAlert
	for i := range 400 {
		alerts = append(alerts, AMAlert{StartsAt: now, Fingerprint: strconv.Itoa(i),
			Labels: map[string]string{"alertname": "A" + strconv.Itoa(i%20), "instance": strconv.Itoa(i)}})
	}
	rows, _ := summaryRows(alerts, "")
	r := testRenderer("en")
	r.MaxRows = 30
	body, _ := r.Summary(rows, 0, now)
	if n := strings.Count(body, "<li>"); n > summaryItemBudget {
		t.Errorf("%d items listed, budget %d", n, summaryItemBudget)
	}
	expectContains(t, body, "… and ")
}

func TestHuman(t *testing.T) {
	for in, want := range map[string]string{
		"xn----8sbiwom.xn--p1ai":                           "мой-га.рф",
		"https://xn--80aakjl0acdcevnag8nmbf.xn--p1ai/path": "https://одноэтажнаяроссия.рф/path",
		"Домен xn----8sbiwom.xn--p1ai истекает":            "Домен мой-га.рф истекает",
		"xn----8sbiwom.xn--p1ai:443":                       "мой-га.рф:443",
		"db01:9187":                                        "db01:9187",
		"xn--zz":                                           "xn--zz",
	} {
		if got := human(in); got != want {
			t.Errorf("human(%q) = %q, want %q", in, got, want)
		}
	}
	t.Logf("screenshot domain: %s", human("xn----8sbiirjjqys.xn--p1ai"))
}

func TestCardDecodesIDN(t *testing.T) {
	r := testRenderer("ru")
	now := time.Now()
	c := &Card{CreatedAt: now, Alerts: map[string]*AlertState{
		"a": {StartsAt: now, Labels: map[string]string{"alertname": "DomainExpiringSoon", "domain": "xn----8sbiwom.xn--p1ai", "instance": "xn----8sbiwom.xn--p1ai"}},
	}}
	out := r.Card(c, now)
	expectContains(t, out, "<code>мой-га.рф</code>", "<code>domain=мой-га.рф</code>")
	if strings.Contains(out, "xn--") {
		t.Errorf("punycode left:\n%s", out)
	}
}

func TestMessageLink(t *testing.T) {
	if got := messageLink(-1002338918833, 55); got != "https://t.me/c/2338918833/55" {
		t.Errorf("link = %s", got)
	}
	if got := messageLink(-12345, 55); got != "" {
		t.Errorf("basic group link = %s", got)
	}
}
