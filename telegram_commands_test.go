package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func commandUpdate(id, chat, date int64, text, kind string) telegramUpdate {
	raw := fmt.Sprintf(`{"update_id":%d,"message":{"date":%d,"text":%q,"chat":{"id":%d,"type":%q}}}`, id, date, text, chat, kind)
	var u telegramUpdate
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		panic(err)
	}
	return u
}

func TestStatusCommandAuthorization(t *testing.T) {
	for _, tc := range []struct {
		text, kind string
		chat, date int64
		want       bool
	}{
		{"/status", "private", 42, 1000, true},
		{"/status@example_bot", "private", 42, 1000, true},
		{"/status@other_bot", "private", 42, 1000, false},
		{"/status", "private", 43, 1000, false},
		{"/status", "group", 42, 1000, false},
		{"/status", "channel", 42, 1000, false},
		{"/status", "private", 42, 699, false},
		{"/status", "private", 42, 1031, false},
		{"/status extra", "private", 42, 1000, false},
		{"hello /status", "private", 42, 1000, false},
	} {
		if got := statusRequested(commandUpdate(1, tc.chat, tc.date, tc.text, tc.kind), "42", "example_bot", 1000); got != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
	}
	if statusRequested(telegramUpdate{}, "42", "example_bot", 1000) {
		t.Fatal("accepted nonmessage")
	}
}

func TestTelegramStatusSnapshot(t *testing.T) {
	s := testStore(t)
	c := Config{Telegram: Telegram{Timezone: "UTC"}}
	for i := 0; i < 9; i++ {
		m := testMonitor()
		m.ID = fmt.Sprint(i)
		m.Name = "Check " + m.ID
		m.Failures = 1
		m.Successes = 1
		c.Monitors = append(c.Monitors, m)
		if i < 8 {
			if err := s.recordAt(m, i == 7, 0, "failed", false, time.Unix(1000+int64(i), 0)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s.Exec(`INSERT INTO maintenance VALUES('6','test','planned','test',1000,3000,NULL)`); err != nil {
		t.Fatal(err)
	}
	// Historical state for a removed monitor must not affect the summary.
	m := testMonitor()
	m.ID = "removed"
	m.Failures = 1
	if err := s.recordAt(m, false, 0, "failed", false, time.Unix(2000, 0)); err != nil {
		t.Fatal(err)
	}
	body, err := s.telegramStatus(context.Background(), c, time.Unix(2000, 0))
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"Total: 9", "Up: 1", "Down: 6", "Unknown: 1", "Maintenance: 1", "01.01.1970", "1. Check 5", "5. Check 1"} {
		if !strings.Contains(body, part) {
			t.Errorf("missing %q in %s", part, body)
		}
	}
	for _, part := range []string{"Check 0", "Check 6", "removed"} {
		if strings.Contains(body, part) {
			t.Errorf("unexpected %q", part)
		}
	}
	if telegramLength(body) > 3500 {
		t.Fatal("reply too large")
	}
	empty, err := s.telegramStatus(context.Background(), Config{}, time.Now())
	if err != nil || !strings.Contains(empty, "No checks are currently down") {
		t.Fatalf("%q %v", empty, err)
	}
}

func TestTelegramCommandsDurableReplyAndDelivery(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	now := time.Unix(1000, 0)
	updates := []telegramUpdate{commandUpdate(10, 43, 1000, "/status", "private"), commandUpdate(11, 42, 1000, "/status", "private")}
	if err := s.acceptTelegramUpdates(ctx, Config{}, updates, "42", "example_bot", now); err != nil {
		t.Fatal(err)
	}
	// Duplicate updates must not replace a pending snapshot after a restart.
	if _, err := s.Exec("UPDATE metadata SET value='original reply' WHERE key='telegram_status_reply'"); err != nil {
		t.Fatal(err)
	}
	if err := s.acceptTelegramUpdates(ctx, Config{}, updates, "42", "example_bot", now); err != nil {
		t.Fatal(err)
	}
	var calls int
	w := notificationWorker{store: s, chat: "42", call: func(_ context.Context, method string, form url.Values) error {
		calls++
		if method != "sendMessage" || form.Get("text") != "original reply" || form.Get("chat_id") != "42" {
			t.Fatalf("%s %v", method, form)
		}
		if calls == 1 {
			return &telegramError{RateLimited: true, RetryAfter: 120}
		}
		return nil
	}}
	if err := w.tick(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	if err := w.tick(ctx, 1001); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("ignored cooldown")
	}
	var next deliveryState
	s.getMeta("telegram_delivery", &next)
	if err := w.tick(ctx, next.Next); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatal("reply not retried")
	}
	var count int
	s.QueryRow("SELECT count(*) FROM metadata WHERE key='telegram_status_reply'").Scan(&count)
	if count != 0 {
		t.Fatal("reply not acknowledged")
	}
	var offset string
	if err := s.QueryRow("SELECT value FROM metadata WHERE key='telegram_update_offset'").Scan(&offset); err != nil || offset != "12" {
		t.Fatalf("%q %v", offset, err)
	}
}

func TestTelegramUpdateTransport(t *testing.T) {
	client := &http.Client{Transport: telegramTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("offset") != "12" || !strings.HasSuffix(r.URL.Path, "/getUpdates") {
			t.Fatal("wrong request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":[{"update_id":12}]}`)), Header: make(http.Header)}, nil
	})}
	var updates []telegramUpdate
	if err := telegramResultUsing(context.Background(), client, "synthetic-token", "getUpdates", url.Values{"offset": {"12"}}, &updates); err != nil {
		t.Fatal(err)
	}
	if len(updates) != 1 || updates[0].ID != 12 {
		t.Fatal(updates)
	}
}
