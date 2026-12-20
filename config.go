package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"gopkg.in/yaml.v3"
)

type StatusPage struct {
	Slug         string            `yaml:"slug"`
	Name         string            `yaml:"name"`
	Monitors     []string          `yaml:"monitors"`
	MonitorNames map[string]string `yaml:"monitor_names"`
}
type Config struct {
	APITokens         []APIToken   `yaml:"api_tokens"`
	StatusPages       []StatusPage `yaml:"status_pages"`
	DefaultStatusPage string       `yaml:"default_status_page"`
	Listen            string       `yaml:"listen"`
	Database          string       `yaml:"database"`
	OwnerUser         string       `yaml:"owner_user"`
	OwnerPasswordEnv  string       `yaml:"owner_password_env"`
	RetentionDays     int          `yaml:"retention_days"`
	Monitors          []Monitor    `yaml:"monitors"`
	Telegram          Telegram     `yaml:"telegram"`
	Watchdog          *Watchdog    `yaml:"watchdog"`
}
type Monitor struct {
	ConnectAddress   string `yaml:"connect_address" json:"connect_address,omitempty"`
	DisableRedirects bool   `yaml:"disable_redirects" json:"disable_redirects,omitempty"`
	DisableKeepAlive bool   `yaml:"disable_keep_alive" json:"-"`
	RecordLatency    *bool  `yaml:"record_latency" json:"-"`
	Description      string `yaml:"description" json:"-"`
	Group            string `yaml:"group" json:"-"`
	ID               string `yaml:"id"`
	Name             string `yaml:"name"`
	Type             string `yaml:"type"`
	Target           string `yaml:"target"`
	Public           bool   `yaml:"public"`
	Interval         string `yaml:"interval"`
	Timeout          string `yaml:"timeout"`
	Failures         int    `yaml:"failures"`
	Successes        int    `yaml:"successes"`
	ExpectedStatus   int    `yaml:"expected_status"`
	BodyContains     string `yaml:"body_contains"`
	TokenEnv         string `yaml:"token_env"`
	MaxAge           string `yaml:"max_age"`
}
type Telegram struct {
	Timezone      string `yaml:"timezone"`
	TimezoneLabel string `yaml:"timezone_label"`
	RelayAddress  string `yaml:"relay_address"`
	TokenEnv      string `yaml:"token_env"`
	ChatIDEnv     string `yaml:"chat_id_env"`
}
type Watchdog struct {
	HeartbeatURL      string `yaml:"heartbeat_url"`
	HeartbeatTokenEnv string `yaml:"heartbeat_token_env"`
	URL               string `yaml:"url"`
	PasswordEnv       string `yaml:"password_env"`
	User              string `yaml:"user"`
	TelegramTokenEnv  string `yaml:"telegram_token_env"`
	Interval          string `yaml:"interval"`
	MaxAge            string `yaml:"max_age"`
	SMTP              SMTP   `yaml:"smtp"`
}
type SMTP struct {
	Address     string `yaml:"address"`
	User        string `yaml:"user"`
	PasswordEnv string `yaml:"password_env"`
	From        string `yaml:"from"`
	To          string `yaml:"to"`
}

func duration(s string) time.Duration { d, _ := time.ParseDuration(s); return d }

var monitorID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func loadConfig(path string) (Config, error) {
	var c Config
	b, e := os.ReadFile(path)
	if e != nil {
		return c, e
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if e = dec.Decode(&c); e != nil {
		return c, e
	}
	var extra any
	if e = dec.Decode(&extra); e != io.EOF {
		return c, errors.New("configuration must contain exactly one YAML document")
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8080"
	}
	if c.Database == "" {
		c.Database = "data/watchlight.db"
	}
	if c.OwnerUser == "" {
		c.OwnerUser = "owner"
	}
	if c.RetentionDays == 0 {
		c.RetentionDays = 7
	}
	if c.RetentionDays < 1 || c.RetentionDays > 365 {
		return c, errors.New("retention_days must be 1..365")
	}
	if c.OwnerPasswordEnv == "" {
		return c, errors.New("owner_password_env is required")
	}
	seen := map[string]bool{}
	for i := range c.Monitors {
		m := &c.Monitors[i]
		m.Group = strings.TrimSpace(m.Group)
		if len(m.Group) > 64 {
			return c, errors.New("monitor group must be at most 64 bytes")
		}
		if !monitorID.MatchString(m.ID) || seen[m.ID] {
			return c, errors.New("monitor IDs must be unique, 1..64 letters/digits/underscores/hyphens, starting with a letter or digit")
		}
		seen[m.ID] = true
		if m.Name == "" {
			m.Name = m.ID
		}
		if m.ConnectAddress != "" {
			host, port, err := net.SplitHostPort(m.ConnectAddress)
			n, portErr := strconv.Atoi(port)
			if m.Type != "http" || err != nil || net.ParseIP(host) == nil || portErr != nil || n < 1 || n > 65535 {
				return c, errors.New("connect_address requires an HTTP monitor and an IP:port address")
			}
		}
		if m.Interval == "" {
			m.Interval = "30s"
		}
		if m.Timeout == "" {
			m.Timeout = "10s"
		}
		if m.Failures == 0 {
			m.Failures = 3
		}
		if m.Successes == 0 {
			m.Successes = 1
		}
		if m.ExpectedStatus == 0 {
			m.ExpectedStatus = 200
		}
		if duration(m.Interval) < time.Second || duration(m.Timeout) <= 0 || duration(m.Timeout) > duration(m.Interval) || m.Failures < 1 || m.Successes < 1 {
			return c, fmt.Errorf("%s: invalid timing or thresholds", m.ID)
		}
		if m.DisableRedirects && m.Type != "http" {
			return c, fmt.Errorf("%s: disable_redirects is only supported for HTTP checks", m.ID)
		}
		if m.DisableKeepAlive && m.Type != "http" {
			return c, fmt.Errorf("%s: disable_keep_alive is only supported for HTTP checks", m.ID)
		}
		if m.RecordLatency != nil && m.Type != "http" {
			return c, fmt.Errorf("%s: record_latency is only supported for HTTP checks", m.ID)
		}
		switch m.Type {
		case "http":
			if m.ExpectedStatus < 100 || m.ExpectedStatus > 599 {
				return c, fmt.Errorf("%s: invalid expected_status", m.ID)
			}
			u, err := url.Parse(m.Target)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
				return c, fmt.Errorf("%s: invalid HTTP target", m.ID)
			}
		case "tcp":
			if _, _, err := net.SplitHostPort(m.Target); err != nil {
				return c, fmt.Errorf("%s: invalid TCP target", m.ID)
			}
		case "heartbeat":
			if m.MaxAge == "" {
				m.MaxAge = "2m"
			}
			if duration(m.MaxAge) < duration(m.Interval) {
				return c, fmt.Errorf("%s: max_age must be at least interval", m.ID)
			}
			if m.TokenEnv == "" {
				return c, fmt.Errorf("%s: token_env required", m.ID)
			}
		default:
			return c, fmt.Errorf("%s: unsupported type", m.ID)
		}
	}
	if err := validateAPITokens(c, seen); err != nil {
		return c, err
	}
	pages := map[string]bool{}
	for _, p := range c.StatusPages {
		if !monitorID.MatchString(p.Slug) || pages[p.Slug] || strings.TrimSpace(p.Name) == "" {
			return c, errors.New("status pages require unique valid slugs and nonempty names")
		}
		pages[p.Slug] = true
		members := map[string]bool{}
		for _, id := range p.Monitors {
			if !seen[id] || members[id] {
				return c, fmt.Errorf("status page %s: unknown or duplicate monitor %s", p.Slug, id)
			}
			members[id] = true
			for _, m := range c.Monitors {
				if m.ID == id && !m.Public {
					return c, fmt.Errorf("status page %s: monitor %s must be public", p.Slug, id)
				}
			}
		}
		for id, name := range p.MonitorNames {
			if !members[id] || strings.TrimSpace(name) == "" {
				return c, fmt.Errorf("status page %s: monitor_names require page members and nonempty names", p.Slug)
			}
		}
	}
	if c.DefaultStatusPage != "" && !pages[c.DefaultStatusPage] {
		return c, errors.New("default_status_page must reference a configured page")
	}
	if _, err := c.Telegram.alertClock(); err != nil {
		return c, err
	}
	if c.Telegram.RelayAddress != "" {
		if _, _, e := net.SplitHostPort(c.Telegram.RelayAddress); e != nil {
			return c, errors.New("invalid Telegram relay_address")
		}
	}
	if (c.Telegram.TokenEnv == "") != (c.Telegram.ChatIDEnv == "") {
		return c, errors.New("Telegram requires token_env and chat_id_env")
	}
	if w := c.Watchdog; w != nil {
		if (w.HeartbeatURL == "") != (w.HeartbeatTokenEnv == "") {
			return c, errors.New("watchdog heartbeat requires URL and token_env")
		}
		if w.HeartbeatURL != "" {
			u, err := url.Parse(w.HeartbeatURL)
			if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return c, errors.New("watchdog heartbeat requires HTTPS URL without credentials, query or fragment")
			}
		}
		if w.Interval == "" {
			w.Interval = "30s"
		}
		if w.MaxAge == "" {
			w.MaxAge = "2m"
		}
		u, e := url.Parse(w.URL)
		if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || duration(w.Interval) < time.Second || duration(w.MaxAge) <= 0 {
			return c, errors.New("invalid watchdog URL/timing")
		}
		if w.PasswordEnv == "" {
			return c, errors.New("watchdog needs primary authentication")
		}
		smtpSet := w.SMTP.Address != "" || w.SMTP.From != "" || w.SMTP.To != "" || w.SMTP.User != "" || w.SMTP.PasswordEnv != ""
		if smtpSet && (w.SMTP.Address == "" || w.SMTP.From == "" || w.SMTP.To == "") {
			return c, errors.New("incomplete SMTP fallback configuration")
		}
		if w.SMTP.User != "" && w.SMTP.PasswordEnv == "" {
			return c, errors.New("SMTP password_env is required when user is set")
		}
		if _, _, e := net.SplitHostPort(w.SMTP.Address); w.SMTP.Address != "" && e != nil {
			return c, e
		}
	}
	if w := c.Watchdog; w != nil {
		for _, v := range []string{w.SMTP.From, w.SMTP.To, w.SMTP.User} {
			if strings.ContainsAny(v, "\r\n") {
				return c, errors.New("invalid SMTP header")
			}
		}
	}
	return c, nil
}
func secret(name string) (string, error) {
	v := os.Getenv(name)
	if strings.TrimSpace(v) == "" {
		return "", fmt.Errorf("required environment variable %s is empty", name)
	}
	return v, nil
}
func fingerprint(m Monitor) string {
	// Visibility does not affect check semantics or incident thresholds.
	m.Public = false
	m.Group = ""
	b, _ := json.Marshal(m)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (m Monitor) recordsLatency() bool {
	return m.Type != "heartbeat" && (m.RecordLatency == nil || *m.RecordLatency)
}

func (t Telegram) alertClock() (alertClock, error) {
	zone := t.Timezone
	if zone == "" {
		zone = "UTC"
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return alertClock{}, errors.New("invalid Telegram timezone")
	}
	if t.TimezoneLabel != "" && !regexp.MustCompile(`^[A-Za-z0-9_+:-]{1,16}$`).MatchString(t.TimezoneLabel) {
		return alertClock{}, errors.New("invalid Telegram timezone_label")
	}
	return alertClock{Location: location, Label: t.TimezoneLabel}, nil
}
