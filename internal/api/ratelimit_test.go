// SPDX-License-Identifier: AGPL-3.0-only

// ratelimit.go — the per-IP auth limiter (M12, LIA-162): the token
// bucket's burst/refill discipline (the 513th fast request is refused;
// a refilled token allows one request; refill caps at the burst size),
// per-IP independence, the Retry-After bound, and the entry bound
// (a flood of distinct IPs must not grow the map without bound).
// The over-HTTP behavior (the 429 envelope, the public-path exemption)
// is pinned in ratelimit_http_test.go.
package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// testClock is a deterministic clock (the logic.Clock shape).
type testClock struct{ t time.Time }

func (c *testClock) Now() time.Time      { return c.t }
func (c *testClock) add(d time.Duration) { c.t = c.t.Add(d) }

// LIA-162 acceptance, unit level, production bounds: 512 fast requests
// pass, the 513th is refused with a positive Retry-After, and one token
// of refill (600/min = one per 100ms) allows exactly one request.
func TestRateLimiterBurst(t *testing.T) {
	fc := &testClock{t: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
	l := newKeyLimiter(defaultRateCapacity, defaultRateRefillPerMin, fc.Now)
	for i := 0; i < defaultRateCapacity; i++ {
		if ok, _ := l.allow("1.2.3.4"); !ok {
			t.Fatalf("request %d refused before the burst is spent", i+1)
		}
	}
	ok, wait := l.allow("1.2.3.4")
	if ok {
		t.Fatal("the 513th fast request must be refused")
	}
	if wait <= 0 {
		t.Fatalf("a refusal must carry a positive Retry-After: %v", wait)
	}
	// 600/min = one token per 100ms: one refilled token allows one
	// request, and nothing is left for the immediate next one.
	fc.add(100 * time.Millisecond)
	if ok, _ := l.allow("1.2.3.4"); !ok {
		t.Fatal("one refilled token must allow one request")
	}
	if ok, _ := l.allow("1.2.3.4"); ok {
		t.Fatal("the immediate next request must still be refused")
	}
}

// A slow caller never touches the ceiling: sustained under the refill
// rate, every request passes no matter how long it runs.
func TestRateLimiterSlowCaller(t *testing.T) {
	fc := &testClock{t: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
	l := newKeyLimiter(defaultRateCapacity, defaultRateRefillPerMin, fc.Now)
	// 600/min = one token per 100ms: a request every second, for five
	// minutes — the caller stays far under the ceiling.
	for i := 0; i < 300; i++ {
		fc.add(time.Second)
		if ok, _ := l.allow("1.2.3.4"); !ok {
			t.Fatalf("request %d: a slow caller must never be refused", i+1)
		}
	}
}

// Per-IP independence: one address spending its burst does not throttle
// another.
func TestRateLimiterPerIP(t *testing.T) {
	fc := &testClock{t: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
	l := newKeyLimiter(4, 100, fc.Now)
	for i := 0; ; i++ {
		if i == 4 {
			break
		}
		if ok, _ := l.allow("1.2.3.4"); !ok {
			t.Fatalf("1.2.3.4 request %d: burst not spent", i+1)
		}
	}
	if ok, _ := l.allow("1.2.3.4"); ok {
		t.Fatal("1.2.3.4 must now be refused")
	}
	if ok, _ := l.allow("5.6.7.8"); !ok {
		t.Fatal("a fresh IP must be unaffected by another's burst")
	}
}

// Refill caps at the burst size: an idle bucket tops back up to
// capacity, never beyond (an hour idle = still exactly capacity
// requests).
func TestRateLimiterRefillCap(t *testing.T) {
	fc := &testClock{t: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
	l := newKeyLimiter(4, 100, fc.Now)
	for i := 0; i < 4; i++ {
		if ok, _ := l.allow("1.2.3.4"); !ok {
			t.Fatalf("request %d: burst not spent", i+1)
		}
	}
	fc.add(time.Hour)
	for i := 0; i < 4; i++ {
		if ok, _ := l.allow("1.2.3.4"); !ok {
			t.Fatalf("post-idle request %d: the cap is %d, not less", i+1, 4)
		}
	}
	if ok, _ := l.allow("1.2.3.4"); ok {
		t.Fatal("refill must cap at the burst size")
	}
}

// The entry bound: with the map at its bound, a fresh IP evicts idle
// entries first (stale takes priority), then — every entry active — the
// oldest-touched, and is admitted with a fresh bucket either way.
func TestRateLimiterEntryBound(t *testing.T) {
	fc := &testClock{t: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
	l := newKeyLimiter(4, 100, fc.Now)
	l.maxEntries = 3
	l.stale = time.Minute
	l.allow("a")
	fc.add(time.Minute + time.Second) // "a" is now stale
	l.allow("b")                      // at the bound: evicts the stale "a"; {b}
	fc.add(time.Second)
	l.allow("c") // {b,c}
	fc.add(time.Second)
	// Still at the bound: "a" would be stale again — but the map is
	// under the bound now, so nothing evicts until the next admission.
	l.allow("d") // {b,c,d} — full
	if _, ok := l.buckets["a"]; ok {
		t.Fatal("the stale entry must evict before any active one")
	}
	// All entries active: widen the stale window past the entries'
	// spread so only the active-flood path (oldest-touched = "b") can
	// fire.
	l.stale = 10 * time.Minute
	fc.add(time.Second)
	l.allow("e")
	if _, ok := l.buckets["b"]; ok {
		t.Fatal("an active flood evicts the oldest-touched entry")
	}
	if len(l.buckets) > l.maxEntries {
		t.Fatalf("map over the bound: %d", len(l.buckets))
	}
	// The admitted IP got a fresh full bucket: the admission was the
	// first request of the burst, three more must pass, and the fifth
	// is refused (no refill — the clock never moved).
	for i := 0; i < 3; i++ {
		if ok, _ := l.allow("e"); !ok {
			t.Fatalf("fresh IP 'e' request %d: admission must carry a full bucket", i+2)
		}
	}
	if ok, _ := l.allow("e"); ok {
		t.Fatal("the full burst must be spent")
	}
}

// clientIP takes the transport peer, not headers: the port is stripped
// (all connections from one host share one bucket), and a forged
// X-Forwarded-For changes nothing.
func TestClientIP(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/boards", nil)
	r.RemoteAddr = "10.0.0.7:53211"
	r.Header.Set("X-Forwarded-For", "8.8.8.8")
	if got := clientIP(r); got != "10.0.0.7" {
		t.Fatalf("clientIP = %q, want the transport peer 10.0.0.7", got)
	}
	// No port in RemoteAddr (a proxy that rewrites the peer): the raw
	// peer string is the bucket key — still the transport peer, never a
	// header.
	r2 := httptest.NewRequest(http.MethodGet, "/api/v1/boards", nil)
	r2.RemoteAddr = "10.0.0.7"
	if got := clientIP(r2); got != "10.0.0.7" {
		t.Fatalf("clientIP (no port) = %q, want 10.0.0.7", got)
	}
}
