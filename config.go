package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is read from the environment; see README.md for the full list.
type Config struct {
	Listen       string
	WebhookToken string

	BotToken        string
	APIURL          string
	ChatID          int64
	ThreadID        int
	ReceiverThreads map[string]int

	AlertmanagerURL       string
	AlertmanagerPublicURL string
	Receiver              string

	StateFile      string
	StateConfigMap string

	Language    string
	Location    *time.Location
	MorningHour int

	Silences       bool
	Summary        bool
	SummaryPin     bool
	ResolvedReply  bool
	RepostAfter    time.Duration
	ReconcileEvery time.Duration
	AllowedUsers   map[int64]bool
	MaxRows        int
}

// LoadConfig builds the configuration from getenv (os.Getenv in production).
func LoadConfig(getenv func(string) string) (*Config, error) {
	var errs []error
	str := func(name, def string) string {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			return v
		}
		return def
	}
	boolean := func(name string, def bool) bool {
		v := str(name, "")
		if v == "" {
			return def
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
		return b
	}
	integer := func(name string, def int) int {
		v := str(name, "")
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
		return n
	}
	duration := func(name string, def time.Duration) time.Duration {
		v := str(name, "")
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			errs = append(errs, fmt.Errorf("%s: invalid duration %q", name, v))
		}
		return d
	}

	c := &Config{
		Listen:                str("LISTEN_ADDRESS", ":8080"),
		WebhookToken:          str("WEBHOOK_TOKEN", ""),
		BotToken:              str("TELEGRAM_BOT_TOKEN", ""),
		APIURL:                strings.TrimRight(str("TELEGRAM_API_URL", "https://api.telegram.org"), "/"),
		ThreadID:              integer("TELEGRAM_THREAD_ID", 0),
		ReceiverThreads:       map[string]int{},
		AlertmanagerURL:       strings.TrimRight(str("ALERTMANAGER_URL", ""), "/"),
		AlertmanagerPublicURL: strings.TrimRight(str("ALERTMANAGER_PUBLIC_URL", ""), "/"),
		Receiver:              str("ALERTMANAGER_RECEIVER", ""),
		StateFile:             str("STATE_FILE", ""),
		StateConfigMap:        str("STATE_CONFIGMAP", ""),
		Language:              str("LANGUAGE", "en"),
		MorningHour:           integer("MORNING_HOUR", 9),
		Silences:              boolean("SILENCE_BUTTONS", true),
		Summary:               boolean("SUMMARY", true),
		SummaryPin:            boolean("SUMMARY_PIN", true),
		ResolvedReply:         boolean("RESOLVED_REPLY", true),
		RepostAfter:           duration("REPOST_AFTER", 6*time.Hour),
		ReconcileEvery:        duration("RECONCILE_INTERVAL", time.Minute),
		MaxRows:               integer("MAX_ROWS", 30),
		AllowedUsers:          map[int64]bool{},
	}

	if routes := str("TELEGRAM_RECEIVER_THREADS", ""); routes != "" {
		for _, route := range strings.Split(routes, ",") {
			receiver, topic, ok := strings.Cut(route, "=")
			receiver = strings.TrimSpace(receiver)
			threadID, err := strconv.Atoi(strings.TrimSpace(topic))
			if !ok || receiver == "" || err != nil || threadID <= 0 {
				errs = append(errs, fmt.Errorf("TELEGRAM_RECEIVER_THREADS: expected receiver=positive_topic_id, got %q", route))
				continue
			}
			if _, exists := c.ReceiverThreads[receiver]; exists {
				errs = append(errs, fmt.Errorf("TELEGRAM_RECEIVER_THREADS: duplicate receiver %q", receiver))
				continue
			}
			c.ReceiverThreads[receiver] = threadID
		}
	}

	if f := str("TELEGRAM_BOT_TOKEN_FILE", ""); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			errs = append(errs, fmt.Errorf("TELEGRAM_BOT_TOKEN_FILE: %w", err))
		}
		c.BotToken = strings.TrimSpace(string(b))
	}
	if c.BotToken == "" {
		errs = append(errs, errors.New("TELEGRAM_BOT_TOKEN or TELEGRAM_BOT_TOKEN_FILE is required"))
	}

	if v := str("TELEGRAM_CHAT_ID", ""); v == "" {
		errs = append(errs, errors.New("TELEGRAM_CHAT_ID is required"))
	} else if id, err := strconv.ParseInt(v, 10, 64); err != nil {
		errs = append(errs, fmt.Errorf("TELEGRAM_CHAT_ID: %w", err))
	} else {
		c.ChatID = id
	}

	loc, err := time.LoadLocation(str("TIMEZONE", "UTC"))
	if err != nil {
		errs = append(errs, fmt.Errorf("TIMEZONE: %w", err))
		loc = time.UTC
	}
	c.Location = loc

	if _, ok := languages[c.Language]; !ok {
		errs = append(errs, fmt.Errorf("LANGUAGE: unsupported %q (en, ru)", c.Language))
	}
	if c.MorningHour < 0 || c.MorningHour > 23 {
		errs = append(errs, fmt.Errorf("MORNING_HOUR: %d is not an hour", c.MorningHour))
	}
	if c.MaxRows < 1 || c.MaxRows > 100 {
		errs = append(errs, fmt.Errorf("MAX_ROWS: %d is out of 1..100", c.MaxRows))
	}
	if c.ReconcileEvery > 0 && c.ReconcileEvery < 10*time.Second {
		errs = append(errs, errors.New("RECONCILE_INTERVAL must be at least 10s"))
	}
	if c.StateFile != "" && c.StateConfigMap != "" {
		errs = append(errs, errors.New("set only one of STATE_FILE and STATE_CONFIGMAP"))
	}

	for _, s := range strings.FieldsFunc(str("ALLOWED_USERS", ""), func(r rune) bool { return r == ',' || r == ' ' }) {
		id, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			errs = append(errs, fmt.Errorf("ALLOWED_USERS: %w", err))
			continue
		}
		c.AllowedUsers[id] = true
	}

	if c.AlertmanagerURL == "" {
		// Silences, the summary and reconciliation all need the Alertmanager API.
		c.Silences, c.Summary = false, false
	}
	return c, errors.Join(errs...)
}
