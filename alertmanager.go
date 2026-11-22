package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Notification is the body of an Alertmanager webhook (version 4).
type Notification struct {
	Version           string            `json:"version"`
	GroupKey          string            `json:"groupKey"`
	TruncatedAlerts   int               `json:"truncatedAlerts"`
	Status            string            `json:"status"`
	Receiver          string            `json:"receiver"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	ExternalURL       string            `json:"externalURL"`
	Alerts            []WebhookAlert    `json:"alerts"`
}

type WebhookAlert struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Fingerprint  string            `json:"fingerprint"`
}

func (n *Notification) hasFiring() bool {
	for _, a := range n.Alerts {
		if a.Status != "resolved" {
			return true
		}
	}
	return false
}

// AMAlert is an alert as returned by GET /api/v2/alerts.
type AMAlert struct {
	Fingerprint string            `json:"fingerprint"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
	Status      struct {
		State       string   `json:"state"`
		SilencedBy  []string `json:"silencedBy"`
		InhibitedBy []string `json:"inhibitedBy"`
	} `json:"status"`
	Receivers []struct {
		Name string `json:"name"`
	} `json:"receivers"`
}

func (a *AMAlert) suppressed() bool {
	return len(a.Status.SilencedBy) > 0 || len(a.Status.InhibitedBy) > 0
}

func (a *AMAlert) hasReceiver(name string) bool {
	if name == "" {
		return true
	}
	for _, r := range a.Receivers {
		if r.Name == name {
			return true
		}
	}
	return false
}

type Matcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex bool   `json:"isRegex"`
	IsEqual bool   `json:"isEqual"`
}

// Alertmanager is a client for the parts of the Alertmanager API v2 the bridge needs.
// It talks to Alertmanager directly, never through HTTP(S)_PROXY.
type Alertmanager struct {
	base    string
	http    *http.Client
	observe func(op string, err error)
}

func NewAlertmanager(base string, observe func(string, error)) *Alertmanager {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if observe == nil {
		observe = func(string, error) {}
	}
	return &Alertmanager{base: base, http: &http.Client{Transport: transport, Timeout: 15 * time.Second}, observe: observe}
}

func (a *Alertmanager) do(ctx context.Context, op, method, path string, in, out any) error {
	err := func() error {
		var body io.Reader
		if in != nil {
			b, err := json.Marshal(in)
			if err != nil {
				return err
			}
			body = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, a.base+path, body)
		if err != nil {
			return err
		}
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := a.http.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
		}
		if out != nil {
			return json.NewDecoder(resp.Body).Decode(out)
		}
		return nil
	}()
	a.observe(op, err)
	if err != nil {
		return fmt.Errorf("alertmanager %s: %w", op, err)
	}
	return nil
}

// Alerts returns every alert Alertmanager knows, including silenced,
// inhibited and not yet processed ones.
func (a *Alertmanager) Alerts(ctx context.Context) ([]AMAlert, error) {
	q := url.Values{
		"active":      {"true"},
		"silenced":    {"true"},
		"inhibited":   {"true"},
		"unprocessed": {"true"},
	}
	var alerts []AMAlert
	err := a.do(ctx, "alerts", http.MethodGet, "/api/v2/alerts?"+q.Encode(), nil, &alerts)
	return alerts, err
}

// CreateSilence creates a silence and returns its id.
func (a *Alertmanager) CreateSilence(ctx context.Context, matchers []Matcher, start, end time.Time, createdBy, comment string) (string, error) {
	var out struct {
		SilenceID string `json:"silenceID"`
	}
	err := a.do(ctx, "create_silence", http.MethodPost, "/api/v2/silences", struct {
		Matchers  []Matcher `json:"matchers"`
		StartsAt  time.Time `json:"startsAt"`
		EndsAt    time.Time `json:"endsAt"`
		CreatedBy string    `json:"createdBy"`
		Comment   string    `json:"comment"`
	}{matchers, start, end, createdBy, comment}, &out)
	return out.SilenceID, err
}

// ExpireSilence ends a silence now.
func (a *Alertmanager) ExpireSilence(ctx context.Context, id string) error {
	return a.do(ctx, "expire_silence", http.MethodDelete, "/api/v2/silence/"+url.PathEscape(id), nil, nil)
}
