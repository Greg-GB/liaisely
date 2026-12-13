// SPDX-License-Identifier: AGPL-3.0-only

// auth_log_test.go — M13, LIA-334: the invalid-credential log line. An
// invalid/missing bearer token is rejected through writeError, which logs
// request errors at Debug only — at the default level, invalid-credential
// attempts were invisible in the log (brute force detectable only via the
// 401 metric and rate-limit 429s). These tests pin the fix: one info line
// per rejection (client IP, method, path, agent when present), the token
// value nowhere in the log, and the line gone at --log-level=warn.
package api_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
)

// newLogEnv starts a server whose logger writes JSON records into buf at
// the given level (the integration harness shape, with a capture logger).
func newLogEnv(t *testing.T, level slog.Level) (*httptest.Server, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: level}))
	srv, err := api.New(api.Config{
		RateLimit: &api.RateLimit{Capacity: 1_000_000, RefillPerMin: 1_000_000,
			TokenCapacity: 1_000_000, TokenRefillPerMin: 1_000_000},
		Database: filepath.Join(t.TempDir(), "it.db"),
		Listen:   "127.0.0.1:0", // not dialed: Handler() is served by httptest
		Token:    "log-env-token",
		Version:  "it",
		Agent:    "log-agent",
	}, log)
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return ts, &buf
}

// rejectedLines returns the log records carrying the auth-rejected msg.
func rejectedLines(t *testing.T, buf *bytes.Buffer) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, `"msg":"auth rejected"`) {
			out = append(out, line)
		}
	}
	return out
}

// TestAuthRejectedLogged — the default level (info): a missing token and
// an invalid token each emit ONE info line with the client IP and path;
// the presented token value appears NOWHERE in the log (the standing law:
// no credential in any log line). An X-Agent header, when present, rides
// the line.
func TestAuthRejectedLogged(t *testing.T) {
	ts, buf := newLogEnv(t, slog.LevelInfo)

	// Missing token (no Authorization header).
	res, err := http.Get(ts.URL + "/api/v1/boards")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token: %d, want 401", res.StatusCode)
	}
	lines := rejectedLines(t, buf)
	if len(lines) != 1 {
		t.Fatalf("missing token: %d auth-rejected lines, want exactly 1:\n%s", len(lines), buf.String())
	}
	for _, want := range []string{`"ip":"127.0.0.1"`, `"method":"GET"`, `"path":"/api/v1/boards"`} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("auth-rejected line must carry %s:\n%s", want, lines[0])
		}
	}
	if strings.Contains(lines[0], `"agent"`) {
		t.Fatalf("no X-Agent header: the line must carry no agent field:\n%s", lines[0])
	}

	// Invalid token, WITH an X-Agent header (the agent field rides the
	// line when present).
	req, _ := http.NewRequest("GET", ts.URL+"/api/v1/boards", nil)
	req.Header.Set("Authorization", "Bearer wrong-secret-tok-XYZ123")
	req.Header.Set("X-Agent", "alice")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid token: %d, want 401", res.StatusCode)
	}
	lines = rejectedLines(t, buf)
	if len(lines) != 2 {
		t.Fatalf("invalid token: %d auth-rejected lines total, want 2:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[1], `"agent":"alice"`) {
		t.Fatalf("auth-rejected line must carry the X-Agent value as the agent field:\n%s", lines[1])
	}

	// The token value appears nowhere in the log (verbatim absence).
	if strings.Contains(buf.String(), "wrong-secret-tok-XYZ123") {
		t.Fatalf("the presented token value must appear nowhere in the log:\n%s", buf.String())
	}
}

// TestAuthRejectedAbsentAtWarn — at --log-level=warn the info line is
// absent (the level is the operator's dial; the rejection itself is
// unchanged).
func TestAuthRejectedAbsentAtWarn(t *testing.T) {
	ts, buf := newLogEnv(t, slog.LevelWarn)
	res, err := http.Get(ts.URL + "/api/v1/boards")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token: %d, want 401", res.StatusCode)
	}
	if lines := rejectedLines(t, buf); len(lines) != 0 {
		t.Fatalf("at warn level the auth-rejected line must be absent:\n%s", buf.String())
	}
}
