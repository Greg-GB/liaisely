// SPDX-License-Identifier: AGPL-3.0-only

// ratelimit_http_test.go — the per-IP auth limiter over real HTTP
// (M12, LIA-162): the 429 arrives through the canonical error envelope
// (code RATE_LIMITED, Retry-After header) BEFORE any token work, the
// burst is 512 (the 513th fast request is refused), a slow caller is
// unaffected, public paths are exempt, and the limiter never sees a
// public path at all.
package api_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// rlClock is a deterministic server clock (the logic.Clock shape): the
// slow-caller test advances it instead of sleeping.
type rlClock struct{ t time.Time }

func (c *rlClock) Now() time.Time      { return c.t }
func (c *rlClock) add(d time.Duration) { c.t = c.t.Add(d) }

// newRateLimitedServer boots a token-auth server with the PRODUCTION
// limiter bounds (no Config.RateLimit) — the 429 behavior under test
// is the shipped behavior.
func newRateLimitedServer(t *testing.T, clock *rlClock) *httptest.Server {
	t.Helper()
	cfg := api.Config{
		Database: filepath.Join(t.TempDir(), "rl.db"),
		Listen:   "127.0.0.1:0", // not dialed: Handler() is served by httptest
		Token:    "rl-token",
		Version:  "rl-test",
		Agent:    "rl",
	}
	if clock != nil {
		cfg.Clock = clock
	}
	srv, err := api.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	return ts
}

func rlGet(t *testing.T, ts *httptest.Server, path string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer rl-token")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("%s: read: %v", path, err)
	}
	return res.StatusCode, body, res.Header
}

// LIA-162 acceptance over HTTP: 512 fast requests from one address pass
// (the token is checked — a valid one gets the normal response), the
// 513th is 429 RATE_LIMITED with the canonical envelope + Retry-After.
// The clock is FROZEN: a 512-request burst takes real time, and at the
// 10-a-second refill the bucket would top itself back up mid-burst —
// the law under test is the (capacity+1)th request WITH NO REFILL.
func TestRateLimitHTTP_BurstThen429(t *testing.T) {
	fc := &rlClock{t: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
	ts := newRateLimitedServer(t, fc)
	for i := 0; i < 512; i++ {
		status, body, _ := rlGet(t, ts, "/api/v1/boards")
		if status == http.StatusTooManyRequests {
			t.Fatalf("request %d: 429 before the burst is spent: %s", i+1, body)
		}
		if status != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200\n%s", i+1, status, body)
		}
	}
	status, body, hdr := rlGet(t, ts, "/api/v1/boards")
	if status != http.StatusTooManyRequests {
		t.Fatalf("the 513th fast request: status %d, want 429\n%s", status, body)
	}
	var env struct {
		Error model.ErrorBody
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("429 body is not the error envelope: %v\n%s", err, body)
	}
	if env.Error.Code != model.CodeRateLimited {
		t.Fatalf("code = %q, want RATE_LIMITED\n%s", env.Error.Code, body)
	}
	if env.Error.Message == "" {
		t.Fatal("the envelope must carry a message")
	}
	if hdr.Get("Retry-After") == "" {
		t.Fatal("the 429 must carry a Retry-After header")
	}
	// The refusal is the LIMITER's, not the token's: the same valid
	// token is refused again (a brute-force gets no token feedback at
	// all while the burst is spent).
	status, _, _ = rlGet(t, ts, "/api/v1/boards")
	if status != http.StatusTooManyRequests {
		t.Fatalf("still over the burst: status %d, want 429", status)
	}
}

// LIA-162 acceptance over HTTP, the other direction: a slow caller is
// unaffected. The burst is spent; the clock advances past one refill
// token (600/min = 100ms); the next request passes again.
func TestRateLimitHTTP_SlowCallerUnaffected(t *testing.T) {
	fc := &rlClock{t: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
	ts := newRateLimitedServer(t, fc)
	for i := 0; i < 512; i++ {
		if status, _, _ := rlGet(t, ts, "/api/v1/boards"); status != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i+1, status)
		}
	}
	if status, _, _ := rlGet(t, ts, "/api/v1/boards"); status != http.StatusTooManyRequests {
		t.Fatalf("the 513th fast request: status %d, want 429", status)
	}
	// The caller slows down: one refill token of quiet, then a request.
	fc.add(100 * time.Millisecond)
	if status, body, _ := rlGet(t, ts, "/api/v1/boards"); status != http.StatusOK {
		t.Fatalf("a slow caller after one refill token: status %d, want 200\n%s", status, body)
	}
}

// Public paths are exempt: the limiter never sees them, so a flood of
// health probes does not 429 (container probes and the ops scrape must
// work regardless of the auth traffic).
func TestRateLimitHTTP_PublicPathsExempt(t *testing.T) {
	ts := newRateLimitedServer(t, nil)
	for i := 0; i < 100; i++ {
		status, _, _ := rlGet(t, ts, "/healthz")
		if status == http.StatusTooManyRequests {
			t.Fatalf("health probe %d: 429 — public paths are exempt", i+1)
		}
		if status != http.StatusOK {
			t.Fatalf("health probe %d: status %d, want 200", i+1, status)
		}
	}
	// And the exempt flood spent nothing: the first authed request
	// still passes.
	if status, _, _ := rlGet(t, ts, "/api/v1/boards"); status != http.StatusOK {
		t.Fatalf("the exempt flood must spend no burst: status %d, want 200", status)
	}
}

// The limiter bounds are operator-tunable: a small configured burst
// refuses early (the production default is what the other two tests
// pin; this one pins the knob).
func TestRateLimitHTTP_TunableBurst(t *testing.T) {
	cfg := api.Config{
		Database:  filepath.Join(t.TempDir(), "rl2.db"),
		Listen:    "127.0.0.1:0",
		Token:     "rl-token",
		Version:   "rl-test",
		Agent:     "rl",
		RateLimit: &api.RateLimit{Capacity: 3, RefillPerMin: 100},
	}
	srv, err := api.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	for i := 0; i < 3; i++ {
		if status, _, _ := rlGet(t, ts, "/api/v1/boards"); status != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i+1, status)
		}
	}
	if status, _, _ := rlGet(t, ts, "/api/v1/boards"); status != http.StatusTooManyRequests {
		t.Fatalf("the 4th request with a burst of 3: status %d, want 429", status)
	}
}
