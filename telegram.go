package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Telegram is a minimal Bot API client: just the methods the bridge uses.
// It goes through HTTP(S)_PROXY from the environment, since in some networks
// the Bot API is reachable only through a proxy.
type Telegram struct {
	base    string // <api>/bot<token>/
	http    *http.Client
	poll    *http.Client
	limit   *limiter
	observe func(method string, err error)
}

func NewTelegram(apiURL, token string, observe func(string, error)) *Telegram {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyFromEnvironment
	if observe == nil {
		observe = func(string, error) {}
	}
	return &Telegram{
		base: apiURL + "/bot" + token + "/",
		http: &http.Client{Transport: transport, Timeout: 30 * time.Second},
		poll: &http.Client{Transport: transport, Timeout: 90 * time.Second},
		// Telegram allows about 20 messages a minute in a group, edits included.
		limit:   newLimiter(19, time.Minute, time.Second),
		observe: observe,
	}
}

// APIError is an error returned by the Bot API itself.
type APIError struct {
	Method      string
	Code        int
	Description string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram %s: %d %s", e.Method, e.Code, e.Description)
}

func apiErrorContains(err error, substrings ...string) bool {
	var e *APIError
	if !errors.As(err, &e) {
		return false
	}
	d := strings.ToLower(e.Description)
	for _, s := range substrings {
		if strings.Contains(d, s) {
			return true
		}
	}
	return false
}

// IsNotModified reports an edit that changed nothing, which is not a failure.
func IsNotModified(err error) bool { return apiErrorContains(err, "message is not modified") }

// IsMessageGone reports that the message to edit or delete no longer exists.
func IsMessageGone(err error) bool {
	return apiErrorContains(err, "message to edit not found", "message to delete not found",
		"message_id_invalid", "message can't be edited", "message can't be deleted")
}

type tgResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
	Parameters  *struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

// Call invokes a Bot API method with JSON parameters and decodes the result into out.
func (t *Telegram) Call(ctx context.Context, method string, params, out any) error {
	err := t.call(ctx, method, params, out)
	t.observe(method, err)
	return err
}

func (t *Telegram) call(ctx context.Context, method string, params, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	client := t.http
	if method == "getUpdates" {
		client = t.poll
	}
	for attempt := 0; ; attempt++ {
		if method != "getUpdates" && method != "answerCallbackQuery" {
			if err := t.limit.wait(ctx); err != nil {
				return err
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base+method, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			// *url.Error prints the URL, and the URL holds the bot token.
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			return fmt.Errorf("telegram %s: %w", method, err)
		}
		var r tgResponse
		err = json.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("telegram %s: HTTP %d: %w", method, resp.StatusCode, err)
		}
		if r.OK {
			if out != nil && len(r.Result) > 0 {
				return json.Unmarshal(r.Result, out)
			}
			return nil
		}
		if r.ErrorCode == http.StatusTooManyRequests && r.Parameters != nil && r.Parameters.RetryAfter > 0 && attempt < 3 {
			if err := sleep(ctx, time.Duration(r.Parameters.RetryAfter)*time.Second); err != nil {
				return err
			}
			continue
		}
		return &APIError{Method: method, Code: r.ErrorCode, Description: r.Description}
	}
}

type tgMessage struct {
	MessageID int `json:"message_id"`
	Chat      struct {
		ID int64 `json:"id"`
	} `json:"chat"`
}

type TgUser struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

type CallbackQuery struct {
	ID      string     `json:"id"`
	From    TgUser     `json:"from"`
	Message *tgMessage `json:"message"`
	Data    string     `json:"data"`
}

type Update struct {
	UpdateID      int            `json:"update_id"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
}

type richMessage struct {
	HTML string `json:"html"`
}

type replyParameters struct {
	MessageID                int  `json:"message_id"`
	AllowSendingWithoutReply bool `json:"allow_sending_without_reply"`
}

func reply(id int) *replyParameters {
	if id == 0 {
		return nil
	}
	return &replyParameters{MessageID: id, AllowSendingWithoutReply: true}
}

// SendRich sends a rich message and returns its id.
func (t *Telegram) SendRich(ctx context.Context, chat int64, thread int, html string, silent bool, replyTo int) (int, error) {
	var m tgMessage
	err := t.Call(ctx, "sendRichMessage", struct {
		ChatID              int64            `json:"chat_id"`
		ThreadID            int              `json:"message_thread_id,omitempty"`
		RichMessage         richMessage      `json:"rich_message"`
		DisableNotification bool             `json:"disable_notification,omitempty"`
		ReplyParameters     *replyParameters `json:"reply_parameters,omitempty"`
	}{chat, thread, richMessage{html}, silent, reply(replyTo)}, &m)
	return m.MessageID, err
}

// EditRich replaces the content of a rich message.
func (t *Telegram) EditRich(ctx context.Context, chat int64, id int, html string) error {
	return t.Call(ctx, "editMessageText", struct {
		ChatID      int64       `json:"chat_id"`
		MessageID   int         `json:"message_id"`
		RichMessage richMessage `json:"rich_message"`
	}{chat, id, richMessage{html}}, nil)
}

// SendText sends a regular HTML message and returns its id.
func (t *Telegram) SendText(ctx context.Context, chat int64, thread int, html string, silent bool, replyTo int) (int, error) {
	var m tgMessage
	err := t.Call(ctx, "sendMessage", struct {
		ChatID              int64            `json:"chat_id"`
		ThreadID            int              `json:"message_thread_id,omitempty"`
		Text                string           `json:"text"`
		ParseMode           string           `json:"parse_mode"`
		DisableNotification bool             `json:"disable_notification,omitempty"`
		ReplyParameters     *replyParameters `json:"reply_parameters,omitempty"`
	}{chat, thread, html, "HTML", silent, reply(replyTo)}, &m)
	return m.MessageID, err
}

// Ephemeral shows a message only to the user who pressed the button.
func (t *Telegram) Ephemeral(ctx context.Context, callbackID, html string) error {
	type ephemeral struct {
		CallbackQueryID string `json:"callback_query_id"`
	}
	return t.Call(ctx, "sendMessage", struct {
		Text      string    `json:"text"`
		ParseMode string    `json:"parse_mode"`
		Ephemeral ephemeral `json:"ephemeral_message_parameters"`
	}{html, "HTML", ephemeral{callbackID}}, nil)
}

func (t *Telegram) AnswerCallback(ctx context.Context, id, text string) error {
	return t.Call(ctx, "answerCallbackQuery", struct {
		ID   string `json:"callback_query_id"`
		Text string `json:"text,omitempty"`
	}{id, text}, nil)
}

func (t *Telegram) Pin(ctx context.Context, chat int64, id int) error {
	return t.Call(ctx, "pinChatMessage", struct {
		ChatID              int64 `json:"chat_id"`
		MessageID           int   `json:"message_id"`
		DisableNotification bool  `json:"disable_notification"`
	}{chat, id, true}, nil)
}

func (t *Telegram) Delete(ctx context.Context, chat int64, id int) error {
	return t.Call(ctx, "deleteMessage", struct {
		ChatID    int64 `json:"chat_id"`
		MessageID int   `json:"message_id"`
	}{chat, id}, nil)
}

func (t *Telegram) GetUpdates(ctx context.Context, offset, timeout int) ([]Update, error) {
	var u []Update
	err := t.Call(ctx, "getUpdates", struct {
		Offset         int      `json:"offset,omitempty"`
		Timeout        int      `json:"timeout"`
		AllowedUpdates []string `json:"allowed_updates"`
	}{offset, timeout, []string{"callback_query"}}, &u)
	return u, err
}

// limiter allows at most n calls per period and keeps a gap between calls.
// n == 0 disables it.
type limiter struct {
	mu    sync.Mutex
	calls []time.Time
	n     int
	per   time.Duration
	gap   time.Duration
}

func newLimiter(n int, per, gap time.Duration) *limiter {
	return &limiter{n: n, per: per, gap: gap}
}

func (l *limiter) wait(ctx context.Context) error {
	if l == nil || l.n == 0 {
		return nil
	}
	for {
		l.mu.Lock()
		now := time.Now()
		i := 0
		for i < len(l.calls) && now.Sub(l.calls[i]) >= l.per {
			i++
		}
		l.calls = l.calls[i:]
		var d time.Duration
		if k := len(l.calls); k > 0 {
			d = l.gap - now.Sub(l.calls[k-1])
		}
		if len(l.calls) >= l.n {
			d = max(d, l.per-now.Sub(l.calls[0]))
		}
		if d <= 0 {
			l.calls = append(l.calls, now)
			l.mu.Unlock()
			return nil
		}
		l.mu.Unlock()
		if err := sleep(ctx, d); err != nil {
			return err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
