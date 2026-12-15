package main

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestContainerReportsPersistRecoverAndStayPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	t.Setenv("REPORT_TOKEN", "test-heartbeat-token")
	t.Setenv("REPORT_PASSWORD", "test-owner-password")
	m := Monitor{ID: "stack", Name: "Example stack", Type: "heartbeat", TokenEnv: "REPORT_TOKEN", Interval: "30s", Timeout: "5s", MaxAge: "5m", Failures: 3, Successes: 1, Public: true}
	c := Config{OwnerUser: "owner", OwnerPasswordEnv: "REPORT_PASSWORD", Monitors: []Monitor{m}, StatusPages: []StatusPage{{Slug: "example", Monitors: []string{m.ID}}}}
	send := func(body, token string) int {
		r := httptest.NewRequest("POST", "/api/heartbeat/stack", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler(c, s).ServeHTTP(w, r)
		return w.Code
	}
	report := `{"failures":[{"name":"example-worker-1","status":"unhealthy"}]}`
	if send(report, "wrong") != 401 {
		t.Fatal("report accepted without authentication")
	}
	if send(report, "test-heartbeat-token") != 204 {
		t.Fatal("report rejected")
	}
	s.Close()
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if i > 0 && send(report, "test-heartbeat-token") != 204 {
			t.Fatal("distinct report rejected")
		}
		ok, lat, detail := check(context.Background(), m, s)
		if ok || !strings.Contains(detail, "example-worker-1: unhealthy") {
			t.Fatal("failure detail lost")
		}
		if err = s.record(m, ok, lat, detail, false); err != nil {
			t.Fatal(err)
		}
		if i < 2 && s.state(m.ID).Status == "down" {
			t.Fatal("threshold bypassed")
		}
	}
	if s.state(m.ID).Status != "down" {
		t.Fatal("failure not applied")
	}
	for _, route := range []string{"/api/public/stack", "/api/status/example/stack", "/api/private/stack"} {
		r := httptest.NewRequest("GET", route, nil)
		if route == "/api/private/stack" {
			r.SetBasicAuth("owner", "test-owner-password")
		}
		w := httptest.NewRecorder()
		handler(c, s).ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("route %s failed", route)
		}
		if strings.Contains(w.Body.String(), "example-worker-1") != (route == "/api/private/stack") {
			t.Fatalf("report visibility incorrect on %s", route)
		}
	}
	if _, err = s.Exec("UPDATE heartbeats SET time=? WHERE id=?", time.Now().Add(-10*time.Minute).Unix(), m.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _, _ := check(context.Background(), m, s); ok {
		t.Fatal("stale report healthy")
	}
	if send("", "test-heartbeat-token") != 204 {
		t.Fatal("legacy heartbeat rejected")
	}
	ok, lat, detail := check(context.Background(), m, s)
	if !ok || detail != "" {
		t.Fatal("recovery did not clear failure")
	}
	if err = s.record(m, ok, lat, detail, false); err != nil || s.state(m.ID).Status != "up" {
		t.Fatal("recovery failed")
	}
}

func TestHeartbeatDistinctSamplesPersistAndExpire(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	m := Monitor{ID: "worker", Type: "heartbeat", Interval: "30s", Timeout: "5s", MaxAge: "5m", Failures: 3, Successes: 2}
	now := time.Now()
	record := func(offset time.Duration) {
		t.Helper()
		if err := s.recordAt(m, false, 0, "", true, now.Add(offset)); err != nil {
			t.Fatal(err)
		}
	}
	send := func(detail string) {
		t.Helper()
		if err := s.heartbeat(m.ID, detail); err != nil {
			t.Fatal(err)
		}
	}
	send("probe failed: timeout")
	for i := 0; i < 4; i++ {
		record(time.Duration(i) * 30 * time.Second)
	}
	if v := s.state(m.ID); v.Fail != 1 || v.Status == "down" {
		t.Fatalf("one report counted repeatedly: %+v", v)
	}
	s.Close()
	s, err = openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	record(2 * time.Minute)
	if s.state(m.ID).Fail != 1 {
		t.Fatal("restart recounted the same report")
	}
	// Identical reports within one timestamp second are separate attempts.
	for i := 0; i < 2; i++ {
		send("probe failed: timeout")
		record(0)
	}
	if s.state(m.ID).Status != "down" {
		t.Fatal("three distinct failures did not go down")
	}
	send("")
	for i := 0; i < 3; i++ {
		record(time.Duration(i) * 30 * time.Second)
	}
	if v := s.state(m.ID); v.Pass != 1 || v.Status != "down" {
		t.Fatalf("one recovery report counted repeatedly: %+v", v)
	}
	send("")
	record(0)
	if s.state(m.ID).Status != "up" {
		t.Fatal("distinct recovery reports did not recover")
	}
	for i := 0; i < 3; i++ {
		record(6*time.Minute + time.Duration(i)*30*time.Second)
	}
	if v := s.state(m.ID); v.Status != "down" || v.Error != "heartbeat overdue" {
		t.Fatalf("missing collector did not go down: %+v", v)
	}
	var alerts int
	s.QueryRow("SELECT count(*) FROM outbox").Scan(&alerts)
	if alerts != 3 {
		t.Fatalf("want down, recovery, missing-collector alerts; got %d", alerts)
	}
}

func TestHeartbeatUpgradeResetsUnconfirmedEvaluationStreak(t *testing.T) {
	s := testStore(t)
	m := Monitor{ID: "worker", Type: "heartbeat", MaxAge: "5m", Failures: 3, Successes: 1}
	if err := s.heartbeat(m.ID, "probe failed: timeout"); err != nil {
		t.Fatal(err)
	}
	if err := s.record(m, false, 0, "", false); err != nil {
		t.Fatal(err)
	}
	// Model the additive migration of a pre-upgrade heartbeat/streak.
	s.Exec("UPDATE states SET fail=2 WHERE id=?", m.ID)
	s.Exec("UPDATE heartbeat_samples SET version=0,consumed=-1 WHERE id=?", m.ID)
	if err := s.heartbeat(m.ID, "probe failed: timeout"); err != nil {
		t.Fatal(err)
	}
	if err := s.record(m, false, 0, "", false); err != nil {
		t.Fatal(err)
	}
	if v := s.state(m.ID); v.Fail != 1 || v.Status == "down" {
		t.Fatalf("upgrade inherited repeated evaluation streak: %+v", v)
	}
}

func TestHeartbeatOneFailureThenSuccessDoesNotAlert(t *testing.T) {
	s := testStore(t)
	m := Monitor{ID: "worker", Type: "heartbeat", MaxAge: "5m", Failures: 3, Successes: 1}
	for _, detail := range []string{"", "probe failed: timeout", ""} {
		if err := s.heartbeat(m.ID, detail); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 4; i++ {
			// Simulate repeated evaluations, including a stale check result.
			if err := s.recordAt(m, false, 0, "stale result", true, time.Now().Add(time.Duration(i)*30*time.Second)); err != nil {
				t.Fatal(err)
			}
			if s.state(m.ID).Status != "up" {
				t.Fatal("one failed sample caused an outage")
			}
		}
	}
	var alerts int
	if err := s.QueryRow("SELECT count(*) FROM outbox").Scan(&alerts); err != nil || alerts != 0 {
		t.Fatalf("unexpected alerts: %d (%v)", alerts, err)
	}
}

func TestHeartbeatConsumptionRollsBackWithEvaluation(t *testing.T) {
	s := testStore(t)
	m := Monitor{ID: "worker", Type: "heartbeat", MaxAge: "5m", Failures: 3, Successes: 1}
	if err := s.heartbeat(m.ID, "probe failed: timeout"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec("CREATE TRIGGER reject_result BEFORE INSERT ON results BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	if err := s.record(m, false, 0, "", false); err == nil {
		t.Fatal("expected failed transaction")
	}
	var consumed int
	if err := s.QueryRow("SELECT consumed FROM heartbeat_samples WHERE id=?", m.ID).Scan(&consumed); err != nil || consumed != 0 {
		t.Fatalf("failed transaction consumed sample: %d (%v)", consumed, err)
	}
	if _, err := s.Exec("DROP TRIGGER reject_result"); err != nil {
		t.Fatal(err)
	}
	if err := s.record(m, false, 0, "", false); err != nil || s.state(m.ID).Fail != 1 {
		t.Fatalf("retry lost sample: %v", err)
	}
}

func TestHeartbeatReportsRejectUnsafePayloads(t *testing.T) {
	s := testStore(t)
	t.Setenv("REPORT_TOKEN", "test-token")
	c := Config{Monitors: []Monitor{{ID: "stack", Type: "heartbeat", TokenEnv: "REPORT_TOKEN"}}}
	for _, body := range []string{
		`{"error":{"code":"secret"}}`, `{"error":{"code":"http_status","http_status":999}}`,
		`{"error":{"code":"dns","http_status":500}}`, `{"error":{"code":"http_status"}}`,
		`{"error":{"code":"tls","message":"secret"}}`,
		`{"error":{"code":"backup_failed","message":"secret"}}`,
		`{"error":{"code":"backup_stale","http_status":500}}`,
		`{"error":{"code":"tls"},"failures":[{"name":"worker","status":"exited"}]}`,
		`{"failures":[{"name":"<script>","status":"exited"}]}`,
		`{"failures":[{"name":"worker","status":"secret raw output"}]}`,
		`{"failures":[],"output":"secret"}`, `{"failures":[]} {}`, strings.Repeat("x", 9000),
	} {
		r := httptest.NewRequest("POST", "/api/heartbeat/stack", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		handler(c, s).ServeHTTP(w, r)
		if w.Code != 400 {
			t.Fatalf("unsafe report returned %d", w.Code)
		}
	}
	var n int
	s.QueryRow("SELECT count(*) FROM heartbeats").Scan(&n)
	if n != 0 {
		t.Fatal("invalid reports changed arrival")
	}
}

func TestGeneralProbeReportRecoveryAndMissingCollector(t *testing.T) {
	s := testStore(t)
	t.Setenv("PROBE_TOKEN", "test-token")
	m := Monitor{ID: "probe", Type: "heartbeat", TokenEnv: "PROBE_TOKEN", MaxAge: "5m", Timeout: "5s"}
	c := Config{Monitors: []Monitor{m}}
	send := func(body string) int {
		r := httptest.NewRequest("POST", "/api/heartbeat/probe", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		handler(c, s).ServeHTTP(w, r)
		return w.Code
	}
	for _, tc := range []struct{ body, detail string }{
		{`{"error":{"code":"http_status","http_status":500}}`, "HTTP 500"},
		{`{"error":{"code":"dns"}}`, "probe failed: dns"},
		{`{"error":{"code":"tls"}}`, "probe failed: tls"},
		{`{"error":{"code":"timeout"}}`, "probe failed: timeout"},
		{`{"error":{"code":"backup_failed"}}`, "Latest backup attempt failed"},
		{`{"error":{"code":"capture_incomplete"}}`, "Incomplete backup capture requires review"},
		{`{"error":{"code":"upload_missing"}}`, "No completed off-server upload evidence"},
		{`{"error":{"code":"backup_stale"}}`, "Backup capture exceeds its maximum age"},
		{`{"error":{"code":"backup_evidence_invalid"}}`, "Backup evidence is invalid or unreadable"},
	} {
		if send(tc.body) != 204 {
			t.Fatal("report rejected")
		}
		ok, _, detail := check(context.Background(), m, s)
		if ok || detail != tc.detail {
			t.Fatalf("lost diagnostic: %q", detail)
		}
		if _, err := s.Exec("UPDATE heartbeats SET time=? WHERE id=?", time.Now().Add(-10*time.Minute).Unix(), m.ID); err != nil {
			t.Fatal(err)
		}
		if ok, _, detail = check(context.Background(), m, s); ok || !strings.Contains(detail, "heartbeat overdue") {
			t.Fatal("missing report not distinguished")
		}
	}
	if send("") != 204 {
		t.Fatal("recovery rejected")
	}
	if ok, _, detail := check(context.Background(), m, s); !ok || detail != "" {
		t.Fatal("recovery failed")
	}
}
