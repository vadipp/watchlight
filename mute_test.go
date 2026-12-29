package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMuteTracksThresholdsHistoryAndSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	m := testMonitor()
	ctx := context.Background()
	if err := s.setMuted(ctx, m.ID, true); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < m.Failures; i++ {
		if err := s.recordAt(m, false, 12, "failed", true, time.Unix(1000+int64(i)*30, 0)); err != nil {
			t.Fatal(err)
		}
		if (s.state(m.ID).Status == "down") != (i == m.Failures-1) {
			t.Fatal("mute changed failure confirmation")
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	muted, err := s.mutesContext(ctx)
	if err != nil || !muted[m.ID] {
		t.Fatal("mute did not survive reopen", err)
	}
	for i := 0; i < m.Successes; i++ {
		if err := s.recordAt(m, true, 8, "", true, time.Unix(1100+int64(i)*30, 0)); err != nil {
			t.Fatal(err)
		}
		if (s.state(m.ID).Status == "up") != (i == m.Successes-1) {
			t.Fatal("mute changed recovery confirmation")
		}
	}
	if queueCount(t, s) != 0 {
		t.Fatal("muted transitions notified")
	}
	var points, incidents int
	if err := s.QueryRow("SELECT count(*) FROM results WHERE id=?", m.ID).Scan(&points); err != nil {
		t.Fatal(err)
	}
	if err := s.QueryRow("SELECT count(*) FROM incidents WHERE id=?", m.ID).Scan(&incidents); err != nil {
		t.Fatal(err)
	}
	if points != 5 || incidents != 2 {
		t.Fatal("muted history lost", points, incidents)
	}
	if err := s.setMuted(ctx, m.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := s.record(m, true, 0, "", true); err != nil || queueCount(t, s) != 0 {
		t.Fatal("unmute replayed a transition", err)
	}
	for i := 0; i < m.Failures; i++ {
		if err := s.record(m, false, 0, "failed", true); err != nil {
			t.Fatal(err)
		}
	}
	if queueCount(t, s) != 1 {
		t.Fatal("future transition did not notify")
	}
}

func TestMuteDiscardsOnlyItsQueuedAlerts(t *testing.T) {
	s := testStore(t)
	queueTransition(t, s, "a", false, 1000)
	queueTransition(t, s, "a", true, 1030)
	queueTransition(t, s, "b", false, 1040)
	for i := 0; i < 2; i++ {
		if err := s.setMuted(context.Background(), "a", true); err != nil {
			t.Fatal(err)
		}
	}
	b, err := s.notificationBatch(1060, false, alertClock{})
	if err != nil || len(b.Seqs) != 1 || strings.Contains(b.Body, "Service a") || !strings.Contains(b.Body, "Service b") {
		t.Fatal("mute changed another monitor's queue", b, err)
	}
	var n int
	if err := s.QueryRow("SELECT count(*) FROM outbox_events WHERE monitor_id='a'").Scan(&n); err != nil || n != 0 {
		t.Fatal("muted queue metadata not removed", n, err)
	}
}

func TestMuteWithMaintenanceAndHiddenRecovery(t *testing.T) {
	ctx := context.Background()
	t.Run("maintenance", func(t *testing.T) {
		s := testStore(t)
		m := testMonitor()
		m.Failures, m.Successes = 1, 1
		if err := s.recordAt(m, true, 0, "", true, time.Unix(1000, 0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Exec("INSERT INTO maintenance VALUES(?,?,?,?,?,?,NULL)", m.ID, "planned", "test", "test", 1001, 2000); err != nil {
			t.Fatal(err)
		}
		if err := s.setMuted(ctx, m.ID, true); err != nil {
			t.Fatal(err)
		}
		if err := s.recordAt(m, false, 0, "failed", true, time.Unix(1100, 0)); err != nil {
			t.Fatal(err)
		}
		if err := s.setMuted(ctx, m.ID, false); err != nil {
			t.Fatal(err)
		}
		if err := s.recordAt(m, false, 0, "failed", true, time.Unix(2001, 0)); err != nil || queueCount(t, s) != 0 {
			t.Fatal("unmute replayed a maintenance transition", err)
		}
		if err := s.recordAt(m, true, 0, "", true, time.Unix(2031, 0)); err != nil || queueCount(t, s) != 1 {
			t.Fatal("future recovery not delivered", err)
		}
	})
	t.Run("hidden recovery", func(t *testing.T) {
		s := testStore(t)
		m := testMonitor()
		m.Interval, m.Failures, m.Successes = "300s", 1, 1
		if err := s.recordAt(m, false, 0, "failed", false, time.Unix(1000, 0)); err != nil {
			t.Fatal(err)
		}
		if err := s.hideUntilOK(m.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.setMuted(ctx, m.ID, true); err != nil {
			t.Fatal(err)
		}
		for i := int64(0); i <= 2; i++ {
			if err := s.recordAt(m, true, 0, "", true, time.Unix(1100+i*300, 0)); err != nil {
				t.Fatal(err)
			}
		}
		var hidden bool
		if err := s.QueryRow("SELECT EXISTS(SELECT 1 FROM snoozes WHERE id=?)", m.ID).Scan(&hidden); err != nil || hidden {
			t.Fatal("mute interfered with hide-until-recovery", err)
		}
		if queueCount(t, s) != 0 {
			t.Fatal("hidden recovery bypassed mute")
		}
	})
}

func TestMuteAPIAndVisibility(t *testing.T) {
	s := testStore(t)
	m := testMonitor()
	m.Public, m.Failures = true, 1
	t.Setenv("MUTE_TEST_PASSWORD", "example-long-password")
	c := Config{OwnerUser: "owner", OwnerPasswordEnv: "MUTE_TEST_PASSWORD", Monitors: []Monitor{m}, StatusPages: []StatusPage{{Slug: "main", Monitors: []string{m.ID}}}}
	h := handler(c, s)
	for _, tc := range []struct {
		body, media, site, id string
		auth                  bool
		code                  int
	}{
		{`{"muted":true}`, "application/json", "", m.ID, false, 401},
		{`{"muted":true}`, "text/plain", "", m.ID, true, 415},
		{`{"muted":true}`, "application/json", "cross-site", m.ID, true, 415},
		{`{"muted":true}`, "application/json", "", "unknown", true, 404},
		{`{}`, "application/json", "", m.ID, true, 400},
		{`{"muted":null}`, "application/json", "", m.ID, true, 400},
		{`{"muted":"true"}`, "application/json", "", m.ID, true, 400},
		{`{"muted":true,"unknown":1}`, "application/json", "", m.ID, true, 400},
		{`{"muted":true} {}`, "application/json", "", m.ID, true, 400},
		{`{"muted":true}`, "application/json", "same-origin", m.ID, true, 200},
	} {
		r := httptest.NewRequest("PUT", "/api/mute/"+tc.id, strings.NewReader(tc.body))
		r.Header.Set("Content-Type", tc.media)
		r.Header.Set("Sec-Fetch-Site", tc.site)
		if tc.auth {
			r.SetBasicAuth("owner", "example-long-password")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Fatalf("%+v: %d", tc, w.Code)
		}
	}
	if err := s.record(m, false, 0, "failed", true); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/private", "/api/private/" + m.ID, "/api/public", "/api/public/" + m.ID, "/api/status/main", "/api/status/main/" + m.ID} {
		r := httptest.NewRequest("GET", path, nil)
		private := strings.Contains(path, "private")
		if private {
			r.SetBasicAuth("owner", "example-long-password")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"down"`) || strings.Contains(w.Body.String(), `"muted":true`) != private {
			t.Fatalf("visibility changed: %s %d %s", path, w.Code, w.Body.String())
		}
	}
	body, err := s.telegramStatus(context.Background(), c, time.Now())
	if err != nil || !strings.Contains(body, "Total: 1") || !strings.Contains(body, "Down: 1") || !strings.Contains(body, "1. "+m.Name) {
		t.Fatal("muted check missing from /status", body, err)
	}
	r := httptest.NewRequest("PUT", "/api/mute/"+m.ID, strings.NewReader(`{"muted":false}`))
	r.Header.Set("Content-Type", "application/json")
	r.SetBasicAuth("owner", "example-long-password")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var result struct{ Muted bool }
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 200 || result.Muted {
		t.Fatal("API unmute failed", err)
	}
}

func TestMuteWaitsForInFlightDelivery(t *testing.T) {
	s := testStore(t)
	queueTransition(t, s, "a", false, 1000)
	started, finish := make(chan struct{}), make(chan struct{})
	delivered, muted := make(chan error, 1), make(chan error, 1)
	w := notificationWorker{store: s, call: func(context.Context, string, url.Values) error {
		close(started)
		<-finish
		return nil
	}}
	go func() { delivered <- w.tick(context.Background(), 1020) }()
	<-started
	go func() { muted <- s.setMuted(context.Background(), "a", true) }()
	select {
	case <-muted:
		close(finish)
		t.Fatal("acknowledged mute while delivery was in flight")
	case <-time.After(20 * time.Millisecond):
	}
	close(finish)
	if err := <-delivered; err != nil {
		t.Fatal(err)
	}
	if err := <-muted; err != nil {
		t.Fatal(err)
	}
	queueTransition(t, s, "a", true, 1030)
	if queueCount(t, s) != 0 {
		t.Fatal("notification queued after mute acknowledgement")
	}
}
