package main

import (
	"fmt"
	"html"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Renderer turns cards and the summary into Telegram Rich HTML.
type Renderer struct {
	L         *Lang
	Loc       *time.Location
	MaxRows   int
	Silences  bool
	PublicURL string // Alertmanager UI for links, optional
	ChatID    int64
}

var (
	// Labels that tell alerts of one group apart, best first.
	preferredLabels = []string{"instance", "pod", "node", "host", "target", "provider",
		"pg_cluster", "mysql_cluster", "cluster", "namespace", "job", "service"}
	// Labels never worth showing as a location.
	ignoredLabels = map[string]bool{"alertname": true, "severity": true, "prometheus": true,
		"endpoint": true, "container": true, "__name__": true}
)

func esc(s string) string { return html.EscapeString(s) }

func (r *Renderer) time(t time.Time, format string) string {
	return fmt.Sprintf(`<tg-time unix="%d" format="%s">%s</tg-time>`, t.Unix(), format, t.In(r.Loc).Format("15:04"))
}

func (r *Renderer) duration(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	if m < 1 {
		m = 1
	}
	switch {
	case m < 60:
		return fmt.Sprintf("%d %s", m, r.L.Min)
	case m < 24*60:
		if m%60 == 0 {
			return fmt.Sprintf("%d %s", m/60, r.L.Hour)
		}
		return fmt.Sprintf("%d %s %d %s", m/60, r.L.Hour, m%60, r.L.Min)
	default:
		h := m / 60
		if h%24 == 0 {
			return fmt.Sprintf("%d %s", h/24, r.L.Day)
		}
		return fmt.Sprintf("%d %s %d %s", h/24, r.L.Day, h%24, r.L.Hour)
	}
}

func mention(u *User) string {
	return fmt.Sprintf(`<a href="tg://user?id=%d">%s</a>`, u.ID, esc(u.Name))
}

func severityRank(s string) int {
	switch strings.ToLower(s) {
	case "critical", "page", "error":
		return 3
	case "warning", "warn":
		return 2
	case "info", "none":
		return 1
	}
	return 0
}

func severityIcon(s string) string {
	switch severityRank(s) {
	case 3:
		return "🔴"
	case 2:
		return "🟠"
	case 1:
		return "🔵"
	}
	return "⚪"
}

// sortedAlerts lists firing alerts first (oldest first), then resolved ones
// (latest first).
func (c *Card) sortedAlerts() []*AlertState {
	type item struct {
		fp string
		a  *AlertState
	}
	items := make([]item, 0, len(c.Alerts))
	for fp, a := range c.Alerts {
		items = append(items, item{fp, a})
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i].a, items[j].a
		if a.Resolved != b.Resolved {
			return !a.Resolved
		}
		if !a.Resolved && !a.StartsAt.Equal(b.StartsAt) {
			return a.StartsAt.Before(b.StartsAt)
		}
		if a.Resolved && !a.EndsAt.Equal(b.EndsAt) {
			return a.EndsAt.After(b.EndsAt)
		}
		return items[i].fp < items[j].fp
	})
	out := make([]*AlertState, len(items))
	for i, it := range items {
		out[i] = it.a
	}
	return out
}

func (c *Card) title() string {
	name := ""
	for _, a := range c.Alerts {
		n := a.Labels["alertname"]
		if name == "" {
			name = n
		} else if n != name {
			name = ""
			break
		}
	}
	if name != "" {
		return name
	}
	if n := c.GroupLabels["alertname"]; n != "" {
		return n
	}
	var vals []string
	for _, k := range sortedKeys(c.GroupLabels) {
		vals = append(vals, c.GroupLabels[k])
	}
	if len(vals) > 0 {
		return strings.Join(vals, " · ")
	}
	return "Alerts"
}

func (c *Card) severity() string {
	best, rank := "", -1
	for _, a := range c.Alerts {
		if a.Resolved && !c.resolved() {
			continue
		}
		s := a.Labels["severity"]
		if r := severityRank(s); r > rank || (r == rank && s < best) {
			best, rank = s, r
		}
	}
	return best
}

func (c *Card) span() (start, end time.Time) {
	for _, a := range c.Alerts {
		if !c.resolved() && a.Resolved {
			continue
		}
		if start.IsZero() || a.StartsAt.Before(start) {
			start = a.StartsAt
		}
		if a.EndsAt.After(end) {
			end = a.EndsAt
		}
	}
	if start.IsZero() {
		start = c.CreatedAt
	}
	if end.Before(start) {
		end = start
	}
	return start, end
}

// commonAnnotation returns the annotation if every alert has the same value.
func (c *Card) commonAnnotation(key string) string {
	v, first := "", true
	for _, a := range c.Alerts {
		if first {
			v, first = a.Annotations[key], false
		} else if a.Annotations[key] != v {
			return ""
		}
	}
	return v
}

func (c *Card) commonLabels() map[string]string {
	var common map[string]string
	for _, a := range c.Alerts {
		if common == nil {
			common = map[string]string{}
			for k, v := range a.Labels {
				common[k] = v
			}
			continue
		}
		for k, v := range common {
			if a.Labels[k] != v {
				delete(common, k)
			}
		}
	}
	return common
}

func (c *Card) firstAnnotation(keys ...string) string {
	for _, a := range c.sortedAlerts() {
		for _, k := range keys {
			if v := a.Annotations[k]; v != "" {
				return v
			}
		}
	}
	return ""
}

// matchers selects the alert group: its group labels, or failing that the
// labels common to all its alerts.
func (c *Card) matchers() []Matcher {
	labels := c.GroupLabels
	if len(labels) == 0 {
		labels = c.commonLabels()
	}
	var m []Matcher
	for _, k := range sortedKeys(labels) {
		m = append(m, Matcher{Name: k, Value: labels[k], IsEqual: true})
	}
	return m
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// locations names each alert by the labels that differ between the alerts,
// or, for a single alert, by its most telling label.
func locations(alerts []*AlertState) []string {
	values := map[string]map[string]bool{}
	for _, a := range alerts {
		for k := range a.Labels {
			if !ignoredLabels[k] && values[k] == nil {
				values[k] = map[string]bool{}
			}
		}
	}
	var varying []string
	for k := range values {
		for _, a := range alerts {
			values[k][a.Labels[k]] = true
		}
		if len(values[k]) > 1 {
			varying = append(varying, k)
		}
	}
	rank := func(k string) int {
		for i, p := range preferredLabels {
			if p == k {
				return i
			}
		}
		return len(preferredLabels)
	}
	sort.Slice(varying, func(i, j int) bool {
		ri, rj := rank(varying[i]), rank(varying[j])
		if ri != rj {
			return ri < rj
		}
		return varying[i] < varying[j]
	})
	if len(varying) > 3 {
		varying = varying[:3]
	}
	out := make([]string, len(alerts))
	for i, a := range alerts {
		keys := varying
		if len(keys) == 0 {
			for _, p := range preferredLabels {
				if a.Labels[p] != "" {
					keys = []string{p}
					break
				}
			}
		}
		var parts []string
		for _, k := range keys {
			if v := a.Labels[k]; v != "" {
				parts = append(parts, v)
			}
		}
		out[i] = strings.Join(parts, " · ")
	}
	return out
}

func isWebURL(s string) bool {
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

func urlButton(text, u string) string {
	return fmt.Sprintf(`<tg-button type="url" url="%s">%s</tg-button>`, esc(u), esc(text))
}

func callbackButton(text, data, style string) string {
	if style != "" {
		style = fmt.Sprintf(` style="%s"`, style)
	}
	return fmt.Sprintf(`<tg-button type="callback_data"%s data="%s">%s</tg-button>`, style, esc(data), esc(text))
}

// alertmanagerLink opens the group in the Alertmanager UI.
func (r *Renderer) alertmanagerLink(c *Card) string {
	if r.PublicURL == "" {
		return ""
	}
	var parts []string
	for _, m := range c.matchers() {
		parts = append(parts, fmt.Sprintf("%s=%q", m.Name, m.Value))
	}
	return r.PublicURL + "/#/alerts?filter=" + url.QueryEscape("{"+strings.Join(parts, ",")+"}")
}

// Card renders the message of a card.
func (r *Renderer) Card(c *Card, now time.Time) string {
	L := r.L
	alerts := c.sortedAlerts()
	locs := locations(alerts)
	firing := c.firing()
	start, end := c.span()
	var b strings.Builder

	icon := "🟢"
	if firing > 0 {
		icon = severityIcon(c.severity())
		allSilenced := true
		for _, a := range alerts {
			if !a.Resolved && !a.Silenced {
				allSilenced = false
			}
		}
		if allSilenced {
			icon = "🔕"
		}
	}
	b.WriteString("<h3>" + icon + " " + txt(c.title()))
	if s := c.severity(); s != "" {
		b.WriteString(" · " + esc(s))
	}
	b.WriteString("</h3><p>")
	if firing > 0 {
		since := fmt.Sprintf(L.Since, r.time(start, "t"), r.time(start, "r"))
		if len(alerts) == 1 {
			b.WriteString(L.Firing + " " + since)
		} else {
			b.WriteString(fmt.Sprintf(L.FiringOf, firing, len(alerts)) + " · " + since)
		}
	} else {
		b.WriteString(fmt.Sprintf(L.ResolvedFor, r.duration(end.Sub(start))) +
			" · " + r.time(start, "t") + "–" + r.time(end, "t"))
	}
	if len(alerts) == 1 && locs[0] != "" {
		b.WriteString(" · <code>" + txt(locs[0]) + "</code>")
	}
	b.WriteString("</p>")

	if s := c.commonAnnotation("summary"); s != "" {
		b.WriteString("<p>" + txt(s) + "</p>")
	}
	if firing > 0 && c.Ack != nil {
		b.WriteString("<p>" + fmt.Sprintf(L.AckBy, mention(c.Ack), r.time(c.AckAt, "t")) + "</p>")
	}
	if firing > 0 && c.Silence != nil && c.Silence.Until.After(now) {
		b.WriteString("<p>" + fmt.Sprintf(L.SilencedBy, r.time(c.Silence.Until, "t"), mention(&c.Silence.By)) + "</p>")
	}

	if len(alerts) > 1 {
		b.WriteString("<table bordered striped compact><tr><th>" + L.Where + "</th><th>" + L.Status + "</th></tr>")
		for i, a := range alerts {
			if i == r.MaxRows {
				break
			}
			loc := locs[i]
			if loc == "" {
				loc = a.Labels["alertname"]
			}
			var status string
			switch {
			case a.Resolved:
				loc = "<s>" + txt(loc) + "</s>"
				status = fmt.Sprintf(L.RowResolved, r.duration(a.EndsAt.Sub(a.StartsAt)))
			case a.Silenced:
				loc = txt(loc)
				status = fmt.Sprintf(L.RowSilenced, r.time(a.StartsAt, "t"))
			default:
				loc = txt(loc)
				status = fmt.Sprintf(L.RowFiring, r.time(a.StartsAt, "t"))
			}
			b.WriteString("<tr><td>" + loc + "</td><td>" + status + "</td></tr>")
		}
		b.WriteString("</table>")
	}
	if hidden := len(alerts) - min(len(alerts), r.MaxRows) + c.Truncated; hidden > 0 {
		b.WriteString("<p><i>" + fmt.Sprintf(L.AndMore, hidden) + "</i></p>")
	}

	var details strings.Builder
	if d := c.firstAnnotation("description", "message"); d != "" {
		details.WriteString("<p>" + txt(d) + "</p>")
	}
	if c.commonAnnotation("summary") == "" && len(alerts) > 1 {
		details.WriteString("<ul>")
		for i, a := range alerts {
			if i == r.MaxRows {
				break
			}
			if s := a.Annotations["summary"]; s != "" {
				details.WriteString("<li>" + txt(s) + "</li>")
			}
		}
		details.WriteString("</ul>")
	}
	common := c.commonLabels()
	var labels []string
	for _, k := range sortedKeys(common) {
		if k != "alertname" && k != "severity" {
			labels = append(labels, "<code>"+esc(k)+"="+txt(common[k])+"</code>")
		}
	}
	if len(labels) > 0 {
		details.WriteString("<p><b>" + L.Labels + ":</b> " + strings.Join(labels, " ") + "</p>")
	}
	if d := strings.ReplaceAll(details.String(), "<ul></ul>", ""); d != "" {
		b.WriteString("<details><summary>" + L.Details + "</summary>" + d + "</details>")
	}

	if firing > 0 {
		var row []string
		if r.Silences {
			if c.Silence != nil && c.Silence.Until.After(now) {
				row = append(row, callbackButton(L.BtnUnsilence, "u:"+c.ID, ""))
			} else {
				row = append(row,
					callbackButton(L.BtnSilence1h, "s:"+c.ID+":1h", "primary"),
					callbackButton(L.BtnSilenceMorning, "s:"+c.ID+":am", ""),
					callbackButton(L.BtnSilenceDay, "s:"+c.ID+":1d", ""))
			}
		}
		if c.Ack == nil {
			row = append(row, callbackButton(L.BtnAck, "a:"+c.ID, "success"))
		}
		if len(row) > 0 {
			b.WriteString("<tg-button-row>" + strings.Join(row, "") + "</tg-button-row>")
		}
	}
	var links []string
	if u := c.firstAnnotation("runbook_url", "runbook"); isWebURL(u) {
		links = append(links, urlButton(L.BtnRunbook, u))
	}
	if u := c.firstAnnotation("dashboard_url", "dashboard", "grafana_url"); isWebURL(u) {
		links = append(links, urlButton(L.BtnDashboard, u))
	}
	if u := r.alertmanagerLink(c); u != "" {
		links = append(links, urlButton(L.BtnAlertmanager, u))
	}
	if len(links) > 0 {
		b.WriteString("<tg-button-row>" + strings.Join(links, "") + "</tg-button-row>")
	}
	return b.String()
}

// ResolvedReply is the short regular message posted as a reply to a card
// when it is resolved, since edits make no sound.
func (r *Renderer) ResolvedReply(c *Card) string {
	start, end := c.span()
	return fmt.Sprintf(r.L.ResolvedReply, txt(c.title()), r.duration(end.Sub(start)))
}

// Moved replaces a card that was reposted further down.
func (r *Renderer) Moved(c *Card) string {
	return "<p>" + fmt.Sprintf(r.L.Moved, txt(c.title())) + "</p>"
}
