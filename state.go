package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// State is everything the bridge must remember across restarts: which
// Telegram message shows which alert group.
type State struct {
	Seq     int64             `json:"seq"`
	Cards   map[string]*Card  `json:"cards"` // by card id
	Open    map[string]string `json:"open"`  // group key -> id of its open card
	Summary SummaryState      `json:"summary"`
}

// Card is one Telegram message for one firing episode of an alert group.
// It is closed when every alert in it is resolved; the next firing of the
// same group gets a new card.
type Card struct {
	ID          string                 `json:"id"`
	GroupKey    string                 `json:"groupKey"`
	GroupLabels map[string]string      `json:"groupLabels"`
	Alerts      map[string]*AlertState `json:"alerts"` // by fingerprint
	Truncated   int                    `json:"truncated,omitempty"`
	MessageID   int                    `json:"messageId"`
	ThreadID    *int                   `json:"threadId,omitempty"`
	PostedAt    time.Time              `json:"postedAt"`
	CreatedAt   time.Time              `json:"createdAt"`
	ResolvedAt  time.Time              `json:"resolvedAt,omitzero"`
	Ack         *User                  `json:"ack,omitempty"`
	AckAt       time.Time              `json:"ackAt,omitzero"`
	Silence     *SilenceState          `json:"silence,omitempty"`
	LastHTML    string                 `json:"lastHtml"`
}

type AlertState struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt,omitzero"`
	Resolved    bool              `json:"resolved,omitempty"`
	Silenced    bool              `json:"silenced,omitempty"`
	Missing     int               `json:"missing,omitempty"` // reconciliations in a row the alert was not in Alertmanager
}

type User struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username,omitempty"`
}

type SilenceState struct {
	ID    string    `json:"id"`
	Until time.Time `json:"until"`
	By    User      `json:"by"`
}

type SummaryState struct {
	MessageID int    `json:"messageId"`
	LastBody  string `json:"lastBody"`
}

func NewState() *State {
	return &State{Cards: map[string]*Card{}, Open: map[string]string{}}
}

func (s *State) normalize() {
	if s.Cards == nil {
		s.Cards = map[string]*Card{}
	}
	if s.Open == nil {
		s.Open = map[string]string{}
	}
	for _, c := range s.Cards {
		if c.Alerts == nil {
			c.Alerts = map[string]*AlertState{}
		}
	}
}

func (s *State) newCard(groupKey string, now time.Time) *Card {
	s.Seq++
	c := &Card{
		ID:        strconv.FormatInt(s.Seq, 36),
		GroupKey:  groupKey,
		Alerts:    map[string]*AlertState{},
		CreatedAt: now,
	}
	s.Cards[c.ID] = c
	s.Open[groupKey] = c.ID
	return c
}

func (s *State) dropCard(c *Card) {
	delete(s.Cards, c.ID)
	if s.Open[c.GroupKey] == c.ID {
		delete(s.Open, c.GroupKey)
	}
}

// openCards returns open cards ordered by creation.
func (s *State) openCards() []*Card {
	var cards []*Card
	for _, id := range s.Open {
		if c := s.Cards[id]; c != nil {
			cards = append(cards, c)
		}
	}
	sort.Slice(cards, func(i, j int) bool { return cards[i].CreatedAt.Before(cards[j].CreatedAt) })
	return cards
}

// prune forgets closed cards resolved more than keep ago; their buttons stop working.
func (s *State) prune(now time.Time, keep time.Duration) {
	for id, c := range s.Cards {
		if !c.ResolvedAt.IsZero() && now.Sub(c.ResolvedAt) > keep && s.Open[c.GroupKey] != id {
			delete(s.Cards, id)
		}
	}
}

func (c *Card) firing() int {
	n := 0
	for _, a := range c.Alerts {
		if !a.Resolved {
			n++
		}
	}
	return n
}

func (c *Card) resolved() bool { return len(c.Alerts) > 0 && c.firing() == 0 }

// Store persists the state.
type Store interface {
	Load(ctx context.Context) (*State, error)
	Save(ctx context.Context, s *State) error
}

func decodeState(b []byte) (*State, error) {
	s := NewState()
	if len(bytes.TrimSpace(b)) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("decode state: %w", err)
	}
	s.normalize()
	return s, nil
}

// MemoryStore keeps nothing across restarts.
type MemoryStore struct{}

func (MemoryStore) Load(context.Context) (*State, error) { return NewState(), nil }
func (MemoryStore) Save(context.Context, *State) error   { return nil }

// FileStore keeps the state in a JSON file, replaced atomically.
type FileStore struct{ Path string }

func (f FileStore) Load(context.Context) (*State, error) {
	b, err := os.ReadFile(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return NewState(), nil
	}
	if err != nil {
		return nil, err
	}
	return decodeState(b)
}

func (f FileStore) Save(_ context.Context, s *State) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.Path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), f.Path)
}

// ConfigMapStore keeps the state in a Kubernetes ConfigMap, so the bridge
// needs no volume. It creates the ConfigMap on the first save.
type ConfigMapStore struct {
	API       string // https://host:port
	Namespace string
	Name      string
	Token     func() (string, error)
	HTTP      *http.Client

	resourceVersion string
}

const (
	saDir    = "/var/run/secrets/kubernetes.io/serviceaccount"
	stateKey = "state.json"
)

// NewInClusterConfigMapStore uses the pod's service account.
func NewInClusterConfigMapStore(name string) (*ConfigMapStore, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("STATE_CONFIGMAP works only inside Kubernetes")
	}
	ns := os.Getenv("POD_NAMESPACE")
	if ns == "" {
		b, err := os.ReadFile(saDir + "/namespace")
		if err != nil {
			return nil, err
		}
		ns = strings.TrimSpace(string(b))
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("no certificates in the service account ca.crt")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &ConfigMapStore{
		API:       "https://" + strings.Trim(host, "[]") + ":" + port,
		Namespace: ns,
		Name:      name,
		Token: func() (string, error) {
			// Re-read every time: bound service account tokens are rotated.
			b, err := os.ReadFile(saDir + "/token")
			return strings.TrimSpace(string(b)), err
		},
		HTTP: &http.Client{Transport: transport, Timeout: 15 * time.Second},
	}, nil
}

type configMap struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name            string            `json:"name"`
		Namespace       string            `json:"namespace"`
		ResourceVersion string            `json:"resourceVersion,omitempty"`
		Labels          map[string]string `json:"labels,omitempty"`
	} `json:"metadata"`
	Data map[string]string `json:"data"`
}

func (k *ConfigMapStore) request(ctx context.Context, method, path string, in any) (int, []byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.API+path, body)
	if err != nil {
		return 0, nil, err
	}
	token, err := k.Token()
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, b, err
}

func (k *ConfigMapStore) path(named bool) string {
	p := "/api/v1/namespaces/" + k.Namespace + "/configmaps"
	if named {
		p += "/" + k.Name
	}
	return p
}

func (k *ConfigMapStore) get(ctx context.Context) (*configMap, error) {
	code, b, err := k.request(ctx, http.MethodGet, k.path(true), nil)
	if err != nil {
		return nil, fmt.Errorf("get configmap: %w", err)
	}
	if code == http.StatusNotFound {
		return nil, nil
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("get configmap: HTTP %d: %s", code, bytes.TrimSpace(b))
	}
	var cm configMap
	if err := json.Unmarshal(b, &cm); err != nil {
		return nil, fmt.Errorf("get configmap: %w", err)
	}
	return &cm, nil
}

func (k *ConfigMapStore) Load(ctx context.Context) (*State, error) {
	cm, err := k.get(ctx)
	if err != nil || cm == nil {
		k.resourceVersion = ""
		if err != nil {
			return nil, err
		}
		return NewState(), nil
	}
	k.resourceVersion = cm.Metadata.ResourceVersion
	return decodeState([]byte(cm.Data[stateKey]))
}

func (k *ConfigMapStore) Save(ctx context.Context, s *State) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		var cm configMap
		cm.APIVersion, cm.Kind = "v1", "ConfigMap"
		cm.Metadata.Name, cm.Metadata.Namespace = k.Name, k.Namespace
		cm.Metadata.ResourceVersion = k.resourceVersion
		cm.Metadata.Labels = map[string]string{"app.kubernetes.io/name": "alertmanager-telegram-rich"}
		cm.Data = map[string]string{stateKey: string(b)}

		method, path := http.MethodPut, k.path(true)
		if k.resourceVersion == "" {
			method, path = http.MethodPost, k.path(false)
		}
		code, body, err := k.request(ctx, method, path, cm)
		if err != nil {
			return fmt.Errorf("save configmap: %w", err)
		}
		if code == http.StatusOK || code == http.StatusCreated {
			var saved configMap
			if err := json.Unmarshal(body, &saved); err == nil {
				k.resourceVersion = saved.Metadata.ResourceVersion
			}
			return nil
		}
		if code != http.StatusConflict || attempt > 0 {
			return fmt.Errorf("save configmap: HTTP %d: %s", code, bytes.TrimSpace(body))
		}
		// Someone else changed it (or it already exists): take the current
		// version and overwrite, the bridge is the only writer.
		cur, err := k.get(ctx)
		if err != nil {
			return err
		}
		k.resourceVersion = ""
		if cur != nil {
			k.resourceVersion = cur.Metadata.ResourceVersion
		}
	}
	return nil
}
