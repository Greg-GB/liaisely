// SPDX-License-Identifier: AGPL-3.0-only

// ratelimit.go — the per-IP token bucket in front of the token auth
// (M12, LIA-162): a brute-force of the shared token is a burst from one
// address, and the bucket makes that burst infeasible — capacity fast
// requests pass, the next is 429 RATE_LIMITED, and the bucket refills
// at a sustained rate a real caller never reaches. A slow caller is
// never touched (the refill covers its rate), and public paths are
// exempt (health probes and the ops scrape must not 429).
//
// Hand-rolled (the repo style, plan §21: no dependency for this): a
// token bucket is two numbers and a clock, and the threat model is a
// LAN board (plan §21) — defense in depth in front of the token
// compare, not the primary boundary.
package api

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// Default bounds for the auth limiter (M12, LIA-162): a burst of 512
// fast requests per IP (per token — the per-token defaults mirror
// these) before the first 429, refilled at 600 tokens a minute (10 a
// second).
//
// The threat model is a LAN board (plan §21): the limiters are defense
// in depth in front of the token compare, not the primary boundary, and
// the callers on the trusted side are the board's own deployment — its
// agents, the UI, the owner's CLI, all one address, often one shared
// token. That population legitimately bursts in the hundreds (a page
// load, an agent wake, a human batch of approvals); the old 64-token
// burst collateral-throttled the operator's own traffic (a five-approval
// batch 429'd while the board's own agents polled), so the burst stands
// at 512.
//
// The attacker's ceiling is the REFILL, not the burst: 10 guesses a
// second against a random token keyspace is infeasible exactly as 1.67
// a second was — the raised ceiling costs a brute-force nothing. A stuck
// agent loop is throttled to the same 10 a second, which a LAN SQLite
// box absorbs easily. The 512 burst is pinned by the acceptance tests:
// the 513th fast request gets a 429.
const (
	defaultRateCapacity     = 512
	defaultRateRefillPerMin = 600
)

// RateLimit is the operator/test knob for the two rate limiters
// (M12, LIA-162: per-IP; LIA-254: per-token): both are ALWAYS on
// (security defaults, not opt-ins); Config.RateLimit only tunes them,
// and Nil = the production defaults. Zero fields individually fall
// back to the defaults.
type RateLimit struct {
	Capacity     int // burst per IP: fast requests before the first 429 (> 0)
	RefillPerMin int // sustained refill per IP, tokens a minute (> 0)

	// The per-token limiter (LIA-254): the unit is the presented
	// bearer token (hashed) — a personal token is its own bucket, the
	// shared token is its own bucket too. An authenticated caller is
	// unbounded behind the IP limiter alone; a stuck agent loop is a
	// burst from one token, and the bucket makes that burst infeasible
	// exactly as the IP limiter does for brute-forced addresses.
	TokenCapacity     int // burst per token (> 0)
	TokenRefillPerMin int // sustained refill per token, tokens a minute (> 0)
}

// keyLimiter is a per-key token bucket. The key is the client IP (the
// auth-front limiter, M12 LIA-162) or a presented bearer token, hashed
// (the authenticated-route limiter, LIA-254) — the bucket math is
// identical, only the identity differs. Entries are bounded: a flood of
// distinct throwaway keys must not grow the map without bound — on
// overflow the idle entries go first, then the oldest-touched.
type keyLimiter struct {
	mu         sync.Mutex
	capacity   float64 // burst size (tokens)
	refill     float64 // tokens per second
	now        func() time.Time
	maxEntries int           // map bound (test hook shrinks it)
	stale      time.Duration // idle before an entry is evictable
	buckets    map[string]*rateBucket
}

type rateBucket struct {
	tokens float64
	last   time.Time
}

// newKeyLimiter builds a limiter: capacity fast requests per key before
// the first refusal, refilling refillPerMin tokens a minute (both must
// be > 0; New defaults them).
func newKeyLimiter(capacity, refillPerMin int, now func() time.Time) *keyLimiter {
	return &keyLimiter{
		capacity:   float64(capacity),
		refill:     float64(refillPerMin) / 60,
		now:        now,
		maxEntries: 10_000,
		stale:      5 * time.Minute,
		buckets:    map[string]*rateBucket{},
	}
}

// allow consumes one token for key and reports whether the request may
// proceed. A fresh key starts with a FULL bucket: capacity fast requests
// pass, the (capacity+1)th is refused until refill. On refusal,
// retryAfter is the wait until the next token (always > 0).
func (l *keyLimiter) allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	if len(l.buckets) >= l.maxEntries {
		l.evict(t)
	}
	b, ok := l.buckets[key]
	if !ok {
		b = &rateBucket{tokens: l.capacity, last: t}
		l.buckets[key] = b
	} else {
		// Refill for the elapsed time, capped at the burst size: an
		// idle bucket tops back up to capacity, never beyond.
		b.tokens += t.Sub(b.last).Seconds() * l.refill
		if b.tokens > l.capacity {
			b.tokens = l.capacity
		}
		b.last = t
	}
	if b.tokens < 1 {
		wait := time.Duration(float64(time.Second) * (1 - b.tokens) / l.refill)
		return false, wait
	}
	b.tokens--
	return true, 0
}

// evict drops idle entries, then (if the map is still at the bound —
// every entry actively flooding) the oldest-touched. Called with l.mu
// held; O(len(buckets)) worst case, bounded by maxEntries.
func (l *keyLimiter) evict(t time.Time) {
	stale := t.Add(-l.stale)
	for key, b := range l.buckets {
		if b.last.Before(stale) {
			delete(l.buckets, key)
		}
	}
	for len(l.buckets) >= l.maxEntries {
		var oldest string
		var ot time.Time
		for key, b := range l.buckets {
			if oldest == "" || b.last.Before(ot) {
				oldest, ot = key, b.last
			}
		}
		delete(l.buckets, oldest)
	}
}

// clientIP is the request's peer address for rate limiting: the
// TRANSPORT peer (RemoteAddr), not any header. The board's own listener
// sees the honest peer (LAN trust, plan §21); honoring X-Forwarded-For
// would let a caller choose its own identity.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr // no port: the raw peer string
	}
	return host
}

// defaultWaiterCap bounds the concurrent long-poll waiters of one board
// scope (LIA-254): a stuck agent loop can pin its connections on
// 55-second holds, and enough of them starve the board (including the
// owner's browser). Past the cap, a new waiter degrades to an immediate
// snapshot — a waiter becomes a poller, never a queue.
const defaultWaiterCap = 32

// waiterPool counts the concurrent long-poll waiters of each board scope
// (the events route's ?board= value; "" = the global scope gets its own
// pool). tryEnter admits a waiter while the scope is under the cap;
// leave releases it. Scopes are bounded (they are board keys), and
// leave deletes a zeroed scope, so the map never grows past the board
// count plus the global one.
//
// The shutdown seam (the SIGTERM clean-shutdown fix): an admitted waiter
// ATTACHES a release function — the cancel func of its wait context.
// releaseAll calls every attached release and empties the registry, and
// admissions refuse once it has fired: the held long-polls wake (the
// wait loop returns the committed snapshot as a SUCCESS — the wait
// contract's own exit), so a graceful shutdown DRAINS them instead of
// waiting out holds that outlive the container's grace period. The
// defect this fixes: every redeploy ended in SIGKILL because a 55 s
// hold outlived the 10 s stop-signal window.
type waiterPool struct {
	mu       sync.Mutex
	cap      int
	counts   map[string]int
	entries  map[*waiterEntry]struct{}
	released bool
}

// waiterEntry is one admitted long-poll. The release function is
// registered by attach (the pool's lock guards it) and called only by
// releaseAll — a waiter that leaves normally is simply removed; its own
// deferred cancel handles its context.
type waiterEntry struct {
	scope   string
	release func()
}

func newWaiterPool(cap int) *waiterPool {
	return &waiterPool{cap: cap, counts: map[string]int{}, entries: map[*waiterEntry]struct{}{}}
}

// tryEnter admits one waiter for scope and reports whether it may hold
// a connection. A scope at the cap (or over — a test may shrink the cap
// after admission) refuses, and so does a released pool (a shutdown in
// flight: a new long-poll degrades to the snapshot branch, the same
// path a full cap takes). The entry is the waiter's leave handle.
func (p *waiterPool) tryEnter(scope string) (*waiterEntry, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released || p.counts[scope] >= p.cap {
		return nil, false
	}
	p.counts[scope]++
	e := &waiterEntry{scope: scope}
	p.entries[e] = struct{}{}
	return e, true
}

// attach registers the waiter's release function under the pool's lock.
// If the pool was already released (a shutdown fired between the
// admission and this call), the release fires at once: the waiter must
// not hold a connection into the drain.
func (p *waiterPool) attach(e *waiterEntry, release func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.entries[e]; !ok || p.released {
		release()
		return
	}
	e.release = release
}

// leave releases the admission; a zeroed scope is deleted (the map stays
// board-bounded). Releasing an entry the pool already cleared (a
// releaseAll raced the waiter's return) is a no-op — no double-decrement.
func (p *waiterPool) leave(e *waiterEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.entries[e]; !ok {
		return
	}
	delete(p.entries, e)
	e.release = nil
	if p.counts[e.scope] <= 1 {
		delete(p.counts, e.scope)
	} else {
		p.counts[e.scope]--
	}
}

// releaseAll wakes every held waiter: each attached release (the wait
// context's cancel func) is called and the registry is emptied; later
// admissions refuse (tryEnter) so no new hold joins the drain. Called on
// shutdown, before the graceful drain. Safe to call twice. The releases
// fire OUTSIDE the lock — a cancel func signals a context, but holding
// the pool's mutex through a callback is the lock-ordering trap this
// codebase does not carry.
func (p *waiterPool) releaseAll() {
	p.mu.Lock()
	releases := make([]func(), 0, len(p.entries))
	for e := range p.entries {
		if e.release != nil {
			releases = append(releases, e.release)
		}
		e.release = nil
	}
	p.entries = map[*waiterEntry]struct{}{}
	p.counts = map[string]int{}
	p.released = true
	p.mu.Unlock()
	for _, release := range releases {
		release()
	}
}
