package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// keepClosed is how long resolved cards are remembered, so that late button
// presses get a sensible answer.
const keepClosed = 48 * time.Hour

// Bridge owns the state. Notifications, button presses and reconciliation
// are handled one at a time by Run, so no locking is needed.
type Bridge struct {
	cfg     *Config
	tg      *Telegram
	am      *Alertmanager // nil without ALERTMANAGER_URL
	store   Store
	st      *State
	r       *Renderer
	log     *slog.Logger
	metrics *Metrics
	now     func() time.Time

	events chan event
	done   chan struct{}
	dirty  bool
}

type event struct {
	notification *Notification
	callback     *CallbackQuery
	reconcile    bool
	result       chan error
}

func NewBridge(cfg *Config, tg *Telegram, am *Alertmanager, store Store, st *State, log *slog.Logger, m *Metrics) *Bridge {
	return &Bridge{
		cfg: cfg, tg: tg, am: am, store: store, st: st, log: log, metrics: m,
		r: &Renderer{
			L: languages[cfg.Language], Loc: cfg.Location, MaxRows: cfg.MaxRows,
			Silences: cfg.Silences && am != nil, PublicURL: cfg.AlertmanagerPublicURL, ChatID: cfg.ChatID,
		},
		now:    time.Now,
		events: make(chan event, 64),
		done:   make(chan struct{}),
	}
}

// Run handles events until ctx is done, then saves the state.
func (b *Bridge) Run(ctx context.Context) {
	defer close(b.done)
	var tick <-chan time.Time
	if b.am != nil && b.cfg.ReconcileEvery > 0 {
		t := time.NewTicker(b.cfg.ReconcileEvery)
		defer t.Stop()
		tick = t.C
		b.reconcile(ctx)
		b.save(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			b.dirty = true
			b.save(context.Background())
			return
		case ev := <-b.events:
			var err error
			switch {
			case ev.notification != nil:
				err = b.handleNotification(ctx, ev.notification)
			case ev.callback != nil:
				b.handleCallback(ctx, ev.callback)
			case ev.reconcile:
				b.reconcile(ctx)
			}
			b.save(ctx)
			if ev.result != nil {
				ev.result <- err
			}
		case <-tick:
			b.reconcile(ctx)
			b.save(ctx)
		}
	}
}

// Done is closed when Run has returned.
func (b *Bridge) Done() <-chan struct{} { return b.done }

// Notify hands a webhook notification to Run and waits for the result, so
// that Alertmanager retries when Telegram is unavailable.
func (b *Bridge) Notify(ctx context.Context, n *Notification) error {
	result := make(chan error, 1)
	select {
	case b.events <- event{notification: n, result: result}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Bridge) save(ctx context.Context) {
	if !b.dirty {
		return
	}
	b.st.prune(b.now(), keepClosed)
	if err := b.store.Save(ctx, b.st); err != nil {
		b.log.Error("save state", "err", err)
		b.metrics.stateErrors.Inc()
		return
	}
	b.dirty = false
	b.metrics.openCards.Set(float64(len(b.st.Open)))
}

func (b *Bridge) handleNotification(ctx context.Context, n *Notification) (err error) {
	defer func() { b.metrics.notification(n.Status, err) }()
	now := b.now()
	groupKey, threadID := n.GroupKey, b.cfg.ThreadID
	if topic, ok := b.cfg.ReceiverThreads[n.Receiver]; ok {
		// Alertmanager can send the same group key to multiple receivers.
		groupKey, threadID = n.Receiver+"\x00"+groupKey, topic
	}
	var c *Card
	if id, ok := b.st.Open[groupKey]; ok {
		c = b.st.Cards[id]
	}
	if c == nil {
		if !n.hasFiring() {
			b.log.Info("resolved notification for a group without an open card", "group", n.GroupKey)
			return nil
		}
		c = b.st.newCard(groupKey, now)
		c.ThreadID = &threadID
	}
	b.dirty = true
	merge(c, n, now)

	html := b.r.Card(c, now)
	switch {
	case c.MessageID == 0:
		id, err := b.tg.SendRich(ctx, b.cfg.ChatID, b.cardThread(c), html, false, 0)
		if err != nil {
			b.st.dropCard(c)
			return err
		}
		c.MessageID, c.PostedAt, c.LastHTML = id, now, html
	case html != c.LastHTML:
		if err := b.editCard(ctx, c, html); err != nil {
			return err
		}
	case !c.resolved() && b.cfg.RepostAfter > 0 && now.Sub(c.PostedAt) >= b.cfg.RepostAfter:
		// An unchanged notification is Alertmanager's repeat: bring the
		// card back to the bottom of the chat so it is not forgotten.
		if err := b.repost(ctx, c, html, now); err != nil {
			return err
		}
	}
	if c.resolved() {
		b.close(ctx, c, now)
	}
	return nil
}

// merge applies a notification to a card. Alertmanager sends every alert of
// the group each time, so a firing alert missing from a complete
// notification has been resolved and flushed.
func merge(c *Card, n *Notification, now time.Time) {
	c.GroupLabels = n.GroupLabels
	c.Truncated = n.TruncatedAlerts
	seen := map[string]bool{}
	for _, a := range n.Alerts {
		fp := a.Fingerprint
		if fp == "" {
			continue
		}
		seen[fp] = true
		s := c.Alerts[fp]
		if s == nil {
			s = &AlertState{}
			c.Alerts[fp] = s
		}
		s.Labels, s.Annotations, s.StartsAt, s.Missing = a.Labels, a.Annotations, a.StartsAt, 0
		if a.Status == "resolved" {
			if !s.Resolved {
				s.Resolved, s.EndsAt = true, a.EndsAt
				if s.EndsAt.IsZero() || s.EndsAt.After(now) {
					s.EndsAt = now
				}
			}
		} else {
			s.Resolved, s.EndsAt = false, time.Time{}
		}
	}
	if n.TruncatedAlerts == 0 {
		for fp, s := range c.Alerts {
			if !seen[fp] && !s.Resolved {
				s.Resolved, s.EndsAt = true, now
			}
		}
	}
}

func (b *Bridge) cardThread(c *Card) int {
	if c.ThreadID != nil {
		return *c.ThreadID
	}
	return b.cfg.ThreadID // Cards persisted before receiver routing.
}

func (b *Bridge) editCard(ctx context.Context, c *Card, html string) error {
	err := b.tg.EditRich(ctx, b.cfg.ChatID, c.MessageID, html)
	switch {
	case err == nil || IsNotModified(err):
	case IsMessageGone(err):
		// Someone deleted the card: post it again.
		id, err := b.tg.SendRich(ctx, b.cfg.ChatID, b.cardThread(c), html, true, 0)
		if err != nil {
			return err
		}
		c.MessageID, c.PostedAt = id, b.now()
	default:
		return err
	}
	c.LastHTML = html
	b.dirty = true
	return nil
}

func (b *Bridge) repost(ctx context.Context, c *Card, html string, now time.Time) error {
	old := c.MessageID
	id, err := b.tg.SendRich(ctx, b.cfg.ChatID, b.cardThread(c), html, false, 0)
	if err != nil {
		return err
	}
	c.MessageID, c.PostedAt, c.LastHTML = id, now, html
	if err := b.tg.Delete(ctx, b.cfg.ChatID, old); err != nil {
		// Bots can delete their messages only for 48 hours: leave a pointer.
		if err := b.tg.EditRich(ctx, b.cfg.ChatID, old, b.r.Moved(c)); err != nil && !IsMessageGone(err) {
			b.log.Warn("replace moved card", "card", c.ID, "err", err)
		}
	}
	return nil
}

// close marks a card resolved and posts a short reply that makes a sound.
func (b *Bridge) close(ctx context.Context, c *Card, now time.Time) {
	c.ResolvedAt = now
	if b.st.Open[c.GroupKey] == c.ID {
		delete(b.st.Open, c.GroupKey)
	}
	// A closed card is never edited again: keep the state small.
	c.LastHTML = ""
	b.dirty = true
	if b.cfg.ResolvedReply {
		if _, err := b.tg.SendText(ctx, b.cfg.ChatID, b.cardThread(c), b.r.ResolvedReply(c), false, c.MessageID); err != nil {
			b.log.Warn("resolved reply", "card", c.ID, "err", err)
		}
	}
}

// reconcile compares open cards with Alertmanager, to catch resolutions
// that were never notified (silenced alerts, restarts), and updates the summary.
func (b *Bridge) reconcile(ctx context.Context) {
	if b.am == nil {
		return
	}
	alerts, err := b.am.Alerts(ctx)
	if err != nil {
		b.log.Warn("reconcile", "err", err)
		return
	}
	now := b.now()
	byFP := make(map[string]*AMAlert, len(alerts))
	for i := range alerts {
		byFP[alerts[i].Fingerprint] = &alerts[i]
	}
	for _, c := range b.st.openCards() {
		changed := false
		for fp, s := range c.Alerts {
			if s.Resolved {
				continue
			}
			a, ok := byFP[fp]
			if !ok {
				// Missing twice in a row, to ride over a restart of Alertmanager.
				s.Missing++
				changed = true
				if s.Missing >= 2 {
					s.Resolved, s.EndsAt = true, now
				}
				continue
			}
			if s.Missing != 0 {
				s.Missing, changed = 0, true
			}
			if sil := len(a.Status.SilencedBy) > 0; sil != s.Silenced {
				s.Silenced, changed = sil, true
			}
		}
		if c.Silence != nil && !c.Silence.Until.After(now) {
			c.Silence, changed = nil, true
		}
		if !changed {
			continue
		}
		b.dirty = true
		if html := b.r.Card(c, now); html != c.LastHTML {
			if err := b.editCard(ctx, c, html); err != nil {
				b.log.Warn("update card", "card", c.ID, "err", err)
				continue
			}
		}
		if c.resolved() {
			b.close(ctx, c, now)
		}
	}
	b.metrics.lastReconcile.SetToCurrentTime()
	if b.cfg.Summary {
		b.updateSummary(ctx, alerts, now)
	}
}

func (b *Bridge) updateSummary(ctx context.Context, alerts []AMAlert, now time.Time) {
	rows, suppressed := summaryRows(alerts, b.cfg.Receiver)
	byTitle := map[string][]string{}
	for _, c := range b.st.openCards() {
		if b.cardThread(c) != b.cfg.ThreadID {
			continue
		}
		if l := messageLink(b.cfg.ChatID, c.MessageID); l != "" {
			byTitle[c.title()] = append(byTitle[c.title()], l)
		}
	}
	for i := range rows {
		rows[i].links = byTitle[rows[i].name]
	}
	body, full := b.r.Summary(rows, suppressed, now)
	s := &b.st.Summary
	if s.MessageID != 0 && body == s.LastBody {
		return
	}
	if s.MessageID != 0 {
		err := b.tg.EditRich(ctx, b.cfg.ChatID, s.MessageID, full)
		if err == nil || IsNotModified(err) {
			s.LastBody, b.dirty = body, true
			return
		}
		if !IsMessageGone(err) {
			b.log.Warn("update summary", "err", err)
			return
		}
	}
	id, err := b.tg.SendRich(ctx, b.cfg.ChatID, b.cfg.ThreadID, full, true, 0)
	if err != nil {
		b.log.Warn("send summary", "err", err)
		return
	}
	s.MessageID, s.LastBody, b.dirty = id, body, true
	if b.cfg.SummaryPin {
		if err := b.tg.Pin(ctx, b.cfg.ChatID, id); err != nil {
			b.log.Warn("pin summary: give the bot the right to pin messages", "err", err)
		}
	}
}

func userOf(u TgUser) User {
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name == "" {
		name = u.Username
	}
	return User{ID: u.ID, Name: name, Username: u.Username}
}

// untilFor turns a silence button into its end time.
func (b *Bridge) untilFor(code string, now time.Time) (time.Time, bool) {
	switch code {
	case "1h":
		return now.Add(time.Hour), true
	case "1d":
		return now.Add(24 * time.Hour), true
	case "am":
		local := now.In(b.cfg.Location)
		t := time.Date(local.Year(), local.Month(), local.Day(), b.cfg.MorningHour, 0, 0, 0, b.cfg.Location)
		if !t.After(local) {
			t = t.AddDate(0, 0, 1)
		}
		return t, true
	}
	return time.Time{}, false
}

func (b *Bridge) handleCallback(ctx context.Context, q *CallbackQuery) {
	L := b.r.L
	action, _, _ := strings.Cut(q.Data, ":")
	answer := func(text string, err error) {
		b.metrics.callback(action, err)
		if err := b.tg.Ephemeral(ctx, q.ID, text); err != nil {
			b.log.Warn("ephemeral reply", "err", err)
			plain := strings.NewReplacer("<code>", "", "</code>", "").Replace(text)
			_ = b.tg.AnswerCallback(ctx, q.ID, truncate(plain, 200))
			return
		}
		_ = b.tg.AnswerCallback(ctx, q.ID, "")
	}

	if q.Message == nil || q.Message.Chat.ID != b.cfg.ChatID {
		answer(L.EphStale, errors.New("foreign chat"))
		return
	}
	if len(b.cfg.AllowedUsers) > 0 && !b.cfg.AllowedUsers[q.From.ID] {
		answer(L.EphDenied, errors.New("not allowed"))
		return
	}
	parts := strings.Split(q.Data, ":")
	if len(parts) < 2 {
		answer(L.EphStale, errors.New("bad data"))
		return
	}
	c := b.st.Cards[parts[1]]
	if c == nil {
		answer(L.EphStale, errors.New("unknown card"))
		return
	}
	if c.resolved() {
		answer(L.EphResolved, nil)
		return
	}
	now := b.now()
	user := userOf(q.From)

	switch action {
	case "s":
		until, ok := time.Time{}, false
		if len(parts) == 3 {
			until, ok = b.untilFor(parts[2], now)
		}
		matchers := c.matchers()
		if !ok || b.am == nil || len(matchers) == 0 {
			answer(L.EphStale, errors.New("cannot silence"))
			return
		}
		who := user.Name
		if user.Username != "" {
			who += " (@" + user.Username + ")"
		}
		id, err := b.am.CreateSilence(ctx, matchers, now, until, who,
			fmt.Sprintf("Silenced from Telegram by %s (tg:%d)", who, user.ID))
		if err != nil {
			b.log.Error("create silence", "card", c.ID, "err", err)
			answer(fmt.Sprintf(L.EphFailed, esc(err.Error())), err)
			return
		}
		c.Silence = &SilenceState{ID: id, Until: until, By: user}
		for _, a := range c.Alerts {
			if !a.Resolved {
				a.Silenced = true
			}
		}
		b.dirty = true
		b.refresh(ctx, c, now)
		short := id
		if len(short) > 8 {
			short = short[:8]
		}
		answer(fmt.Sprintf(L.EphSilenced, b.r.time(until, "t"), esc(short)), nil)
	case "u":
		if c.Silence == nil {
			answer(L.EphStale, errors.New("no silence"))
			return
		}
		if err := b.am.ExpireSilence(ctx, c.Silence.ID); err != nil {
			b.log.Error("expire silence", "card", c.ID, "err", err)
			answer(fmt.Sprintf(L.EphFailed, esc(err.Error())), err)
			return
		}
		c.Silence = nil
		for _, a := range c.Alerts {
			a.Silenced = false
		}
		b.dirty = true
		b.refresh(ctx, c, now)
		answer(L.EphUnsilenced, nil)
	case "a":
		c.Ack, c.AckAt = &user, now
		b.dirty = true
		b.refresh(ctx, c, now)
		answer(L.EphAcked, nil)
	default:
		answer(L.EphStale, errors.New("unknown action"))
	}
}

func (b *Bridge) refresh(ctx context.Context, c *Card, now time.Time) {
	if err := b.editCard(ctx, c, b.r.Card(c, now)); err != nil {
		b.log.Warn("update card", "card", c.ID, "err", err)
	}
}

// Poll receives button presses with long polling and hands them to Run.
func (b *Bridge) Poll(ctx context.Context) {
	offset := 0
	for ctx.Err() == nil {
		updates, err := b.tg.GetUpdates(ctx, offset, 50)
		if err != nil {
			if ctx.Err() == nil {
				b.log.Warn("get updates", "err", err)
				_ = sleep(ctx, 5*time.Second)
			}
			continue
		}
		for _, u := range updates {
			offset = u.UpdateID + 1
			if u.CallbackQuery == nil {
				continue
			}
			select {
			case b.events <- event{callback: u.CallbackQuery}:
			case <-ctx.Done():
				return
			}
		}
	}
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
