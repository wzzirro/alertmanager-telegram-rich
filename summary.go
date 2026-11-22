package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// summaryItemBudget caps the alerts listed in the summary: a rich message
// may have at most 500 blocks, and every list item is one.
const summaryItemBudget = 250

type summaryItem struct {
	where, summary string
	since          time.Time
}

// summaryRow is one alert name in the summary, with every active alert of it.
type summaryRow struct {
	name, severity string
	since          time.Time
	items          []summaryItem
	links          []string // cards of the alert
}

// summaryRows groups the active alerts going to the receiver by alert name.
// Silenced and inhibited alerts are only counted.
func summaryRows(alerts []AMAlert, receiver string) ([]summaryRow, int) {
	byName := map[string][]*AMAlert{}
	suppressed := 0
	for i := range alerts {
		a := &alerts[i]
		if !a.hasReceiver(receiver) {
			continue
		}
		if a.suppressed() {
			suppressed++
			continue
		}
		name := a.Labels["alertname"]
		byName[name] = append(byName[name], a)
	}
	rows := make([]summaryRow, 0, len(byName))
	for name, list := range byName {
		sort.Slice(list, func(i, j int) bool {
			if !list[i].StartsAt.Equal(list[j].StartsAt) {
				return list[i].StartsAt.Before(list[j].StartsAt)
			}
			return list[i].Fingerprint < list[j].Fingerprint
		})
		states := make([]*AlertState, len(list))
		for i, a := range list {
			states[i] = &AlertState{Labels: a.Labels}
		}
		locs := locations(states)
		row := summaryRow{name: name, since: list[0].StartsAt}
		for i, a := range list {
			if s := a.Labels["severity"]; severityRank(s) > severityRank(row.severity) {
				row.severity = s
			}
			row.items = append(row.items, summaryItem{where: locs[i], summary: a.Annotations["summary"], since: a.StartsAt})
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		ri, rj := severityRank(rows[i].severity), severityRank(rows[j].severity)
		if ri != rj {
			return ri > rj
		}
		if !rows[i].since.Equal(rows[j].since) {
			return rows[i].since.Before(rows[j].since)
		}
		return rows[i].name < rows[j].name
	})
	return rows, suppressed
}

// messageLink links to a message of a supergroup; members can open it.
func messageLink(chat int64, id int) string {
	const prefix = 1_000_000_000_000
	if chat > -prefix || id == 0 {
		return ""
	}
	return fmt.Sprintf("https://t.me/c/%d/%d", -chat-prefix, id)
}

func (r *Renderer) summaryItem(it summaryItem) string {
	where, sum := human(it.where), human(it.summary)
	var s string
	switch {
	case where != "" && sum != "" && strings.Contains(sum, where):
		s = esc(sum)
	case where != "" && sum != "":
		s = "<code>" + esc(where) + "</code> — " + esc(sum)
	case where != "":
		s = "<code>" + esc(where) + "</code>"
	case sum != "":
		s = esc(sum)
	default:
		s = "—"
	}
	return s + " · " + r.time(it.since, "r")
}

// Summary renders the pinned summary: one collapsed block per alert name,
// which opens to the list of everything firing under it. body is the part
// without the update time, to tell whether anything changed.
func (r *Renderer) Summary(rows []summaryRow, suppressed int, now time.Time) (body, full string) {
	L := r.L
	var b strings.Builder
	b.WriteString("<h4>" + L.SummaryTitle + "</h4>")
	if len(rows) == 0 {
		b.WriteString("<p>" + L.SummaryEmpty + "</p>")
	}
	budget := summaryItemBudget
	for i, row := range rows {
		if i == r.MaxRows {
			b.WriteString("<p><i>" + fmt.Sprintf(L.AndMore, len(rows)-r.MaxRows) + "</i></p>")
			break
		}
		b.WriteString("<details><summary>" + severityIcon(row.severity) + " <b>" + txt(row.name) + "</b> · " +
			strconv.Itoa(len(row.items)) + " · " + r.time(row.since, "r") + "</summary>")
		n := min(len(row.items), r.MaxRows, budget)
		if n > 0 {
			b.WriteString("<ul>")
			for _, it := range row.items[:n] {
				b.WriteString("<li>" + r.summaryItem(it) + "</li>")
			}
			b.WriteString("</ul>")
		}
		budget -= n
		if hidden := len(row.items) - n; hidden > 0 {
			b.WriteString("<p><i>" + fmt.Sprintf(L.AndMore, hidden) + "</i></p>")
		}
		switch len(row.links) {
		case 0:
		case 1:
			b.WriteString(`<p><a href="` + esc(row.links[0]) + `">` + L.SummaryOpenCard + "</a></p>")
		default:
			var links []string
			for j, l := range row.links {
				links = append(links, fmt.Sprintf(`<a href="%s">%d</a>`, esc(l), j+1))
			}
			b.WriteString("<p>" + L.SummaryCards + " " + strings.Join(links, " · ") + "</p>")
		}
		b.WriteString("</details>")
	}
	if suppressed > 0 {
		b.WriteString("<p>" + fmt.Sprintf(L.SummarySilenced, suppressed) + "</p>")
	}
	body = b.String()
	full = body + "<footer>" + fmt.Sprintf(L.SummaryUpdated, r.time(now, "t")) + "</footer>"
	return body, full
}
