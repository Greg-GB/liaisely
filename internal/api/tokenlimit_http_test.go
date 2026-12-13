// SPDX-License-Identifier: AGPL-3.0-only

// tokenlimit_http_test.go — the per-token rate limit (LIA-254) over the
// wire: the unit is the PRESENTED bearer token (hashed) — a personal
// token at its cap gets 429 RATE_LIMITED (the same class as the per-IP
// refusal, with the Retry-After header) while every other token is
// unaffected, including the shared token (its own bucket). The per-IP
// capacity goes large so only the token bucket can fire; its unit math
// is pinned in ratelimit_test.go.
package api_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// newItEnvTuned starts a live server with a LARGE per-IP capacity (the
// IP limiter must not fire in these tests) and tunable per-token bounds
// and waiter cap. tokenCapacity/tokenRefillPerMin <= 0 leave the
// production defaults; waiterCap <= 0 leaves the default cap.
func newItEnvTuned(t *testing.T, tokenCapacity, tokenRefillPerMin, waiterCap int) *itEnv {
	t.Helper()
	srv, err := api.New(api.Config{
		RateLimit: &api.RateLimit{
			Capacity:          1_000_000,
			RefillPerMin:      1_000_000,
			TokenCapacity:     tokenCapacity,
			TokenRefillPerMin: tokenRefillPerMin,
		},
		WaiterCap: waiterCap,
		Database:  filepath.Join(t.TempDir(), "it.db"),
		Listen:    "127.0.0.1:0", // not dialed: Handler() is served by httptest
		Token:     itToken,
		Version:   "it",
		Agent:     itAgent,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	return &itEnv{srv: srv, ts: ts}
}

// doGetHeader is e.do for a bodyless GET plus the full response header
// (the 429 refusal's Retry-After is the header the test asserts on).
func (e *itEnv) doGetHeader(t *testing.T, path string, headers map[string]string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.ts.URL+path, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("%s: read body: %v", path, err)
	}
	return res.StatusCode, data, res.Header
}

// TestTokenLimitPerToken429 — the LIA-254 acceptance: one token at its
// cap gets 429 RATE_LIMITED (the same class as the per-IP refusal) with
// the Retry-After header, while the other tokens are unaffected — a
// personal token keeps its own bucket, and the shared token keeps its
// own too.
func TestTokenLimitPerToken429(t *testing.T) {
	// Token burst 8, refill 1/min: no refill lands inside the test's
	// millisecond window, so the 9th fast request is deterministically
	// refused.
	e := newItEnvTuned(t, 8, 1, 0)
	makeBoardTask(t, e)                // 2 shared-token requests (board + task)
	tokA := issueToken(t, e, "rate-a") // shared request 3
	tokB := issueToken(t, e, "rate-b") // shared request 4
	hA := map[string]string{"Authorization": "Bearer " + tokA}
	hB := map[string]string{"Authorization": "Bearer " + tokB}

	// tokA spends its own 8-burst: every request passes...
	for i := 0; i < 8; i++ {
		if st, data := e.do(t, "GET", "/api/v1/boards", hA, nil); st != http.StatusOK {
			t.Fatalf("tokA request %d: %d %s", i+1, st, data)
		}
	}
	// ...the 9th is refused: 429 RATE_LIMITED, the canonical envelope,
	// and a Retry-After header (seconds until the next token).
	st, data, hdr := e.doGetHeader(t, "/api/v1/boards", hA)
	wantEnv(t, st, data, http.StatusTooManyRequests, model.CodeRateLimited)
	if hdr.Get("Retry-After") == "" {
		t.Fatal("a token refusal must carry a Retry-After header")
	}
	// tokB is unaffected: its own bucket is fresh.
	if st, data := e.do(t, "GET", "/api/v1/boards", hB, nil); st != http.StatusOK {
		t.Fatalf("tokB must be unaffected by tokA's burst: %d %s", st, data)
	}
	// The shared token is unaffected too: its OWN bucket (5 requests so
	// far: 2 + 2 + this one, under the 8-burst).
	if st, data := e.do(t, "GET", "/api/v1/boards", itHeaders("rate-probe"), nil); st != http.StatusOK {
		t.Fatalf("the shared token must keep its own bucket: %d %s", st, data)
	}
	// tokA is still refused immediately after (no refill in the window).
	st, data = e.do(t, "GET", "/api/v1/boards", hA, nil)
	wantEnv(t, st, data, http.StatusTooManyRequests, model.CodeRateLimited)
}

// TestTokenLimitSharedTokenOwnBucket — the shared token's bucket is
// separate from personal tokens: the shared token can spend its whole
// burst while a personal token still passes.
func TestTokenLimitSharedTokenOwnBucket(t *testing.T) {
	e := newItEnvTuned(t, 8, 1, 0)
	tokA := issueToken(t, e, "rate-shared") // the shared token's request 1
	hA := map[string]string{"Authorization": "Bearer " + tokA}
	// The shared token spends the rest of its burst (requests 2..8)...
	for i := 0; i < 7; i++ {
		if st, data := e.do(t, "GET", "/api/v1/boards", itHeaders("rate-s"), nil); st != http.StatusOK {
			t.Fatalf("shared request %d: %d %s", i+2, st, data)
		}
	}
	// ...and is refused on the 9th.
	if st, data := e.do(t, "GET", "/api/v1/boards", itHeaders("rate-s"), nil); st != http.StatusTooManyRequests {
		t.Fatalf("shared request 9: %d %s, want 429", st, data)
	}
	// The personal token is untouched: a fresh bucket of its own.
	if st, data := e.do(t, "GET", "/api/v1/boards", hA, nil); st != http.StatusOK {
		t.Fatalf("the personal token must be unaffected by the shared burst: %d %s", st, data)
	}
}
