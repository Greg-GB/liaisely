// SPDX-License-Identifier: AGPL-3.0-only

// waiterpool_test.go — the long-poll waiter cap (LIA-254), unit level:
// the pool's admission discipline (a scope at the cap refuses; scopes are
// independent; leave releases; a zeroed scope is deleted; a shrunken cap
// still refuses at-or-over), the shutdown seam (attach registers the
// waiter's release; releaseAll fires every release, empties the registry,
// and refuses later admissions; a late attach fires at once; leave after
// the release never double-decrements) and the per-token slow-caller law
// (a dispatch poll every 55 s is never touched — the LIA-162 law extends
// to the token key). The over-HTTP behavior (the degrade to snapshot, the
// non-waiter bound) is pinned in waitercap_http_test.go; the held-waiter
// drain at shutdown is pinned in shutdown_http_test.go.
package api

import (
	"testing"
	"time"
)

// A scope fills to the cap, refuses at the cap, and another scope is
// unaffected: the cap is per board scope, not global.
func TestWaiterPoolAdmit(t *testing.T) {
	p := newWaiterPool(2)
	e1, ok1 := p.tryEnter("b")
	e2, ok2 := p.tryEnter("b")
	if !ok1 || !ok2 || e1 == nil || e2 == nil {
		t.Fatal("the first two waiters of a scope must be admitted")
	}
	if e3, ok := p.tryEnter("b"); ok {
		t.Fatalf("the third waiter of a scope at the cap must be refused (got %v)", e3)
	}
	if _, ok := p.tryEnter("other"); !ok {
		t.Fatal("a fresh scope must be unaffected by another scope at its cap")
	}
}

// leave releases an admission; the released slot is re-admittable; a
// zeroed scope is deleted from the map (board-bounded, no leak); a
// double leave is a no-op (the entry is gone — no double-decrement).
func TestWaiterPoolLeave(t *testing.T) {
	p := newWaiterPool(2)
	e1, _ := p.tryEnter("b")
	e2, _ := p.tryEnter("b")
	p.leave(e1)
	p.leave(e2)
	e3, ok := p.tryEnter("b")
	if !ok {
		t.Fatal("a released slot must be re-admittable")
	}
	p.leave(e3)
	p.leave(e3) // the entry is gone: no double-decrement, no panic
	if _, ok := p.counts["b"]; ok {
		t.Fatal("a zeroed scope must be deleted, not left at zero")
	}
}

// The cap is a live field: shrinking it below an admitted count refuses
// further admissions (a test may tighten the bound mid-flight).
func TestWaiterPoolCapShrink(t *testing.T) {
	p := newWaiterPool(5)
	e1, _ := p.tryEnter("b")
	e2, _ := p.tryEnter("b")
	p.cap = 1
	if _, ok := p.tryEnter("b"); ok {
		t.Fatal("a scope at-or-over the (shrunken) cap must refuse")
	}
	p.leave(e1)
	p.leave(e2)
}

// The shutdown seam (the SIGTERM clean-shutdown fix): releaseAll fires
// every attached release, empties the registry, and refuses later
// admissions (a new long-poll degrades to the snapshot — no hold joins
// the drain); a late attach (the pool released between the admission and
// the attach) fires the release at once; leave after releaseAll is a
// no-op; releaseAll is idempotent.
func TestWaiterPoolReleaseAll(t *testing.T) {
	p := newWaiterPool(4)
	e1, ok1 := p.tryEnter("b")
	e2, ok2 := p.tryEnter("other")
	if !ok1 || !ok2 {
		t.Fatal("both waiters must be admitted before the release")
	}
	fired := map[string]bool{}
	p.attach(e1, func() { fired["e1"] = true })
	p.attach(e2, func() { fired["e2"] = true })
	p.releaseAll()
	if !fired["e1"] || !fired["e2"] {
		t.Fatal("releaseAll must fire every attached release")
	}
	p.releaseAll() // idempotent: nothing left to fire, no panic
	if _, ok := p.tryEnter("b"); ok {
		t.Fatal("a released pool must refuse new admissions (the drain in flight)")
	}
	if len(p.counts) != 0 {
		t.Fatalf("releaseAll must empty the counts, got %v", p.counts)
	}
	// A late attach fires at once: a waiter admitted before the release
	// but attaching after it must not hold a connection into the drain.
	// (An entry the pool never admitted takes the same path.)
	late := &waiterEntry{scope: "ghost"}
	p.attach(late, func() { fired["late"] = true })
	if !fired["late"] {
		t.Fatal("attach on a released (or unknown) entry must fire the release at once")
	}
	// leave after releaseAll: the entries are gone — no double-decrement.
	p.leave(e1)
	p.leave(e2)
	if len(p.counts) != 0 {
		t.Fatalf("leave after releaseAll must not resurrect a count, got %v", p.counts)
	}
}

// The per-token slow-caller law (LIA-254 acceptance): a dispatch poller
// — one request every 55 s (the long-poll re-poll cadence) — is never
// touched by the token bucket, no matter how long it runs. Same math as
// the per-IP law (TestRateLimiterSlowCaller); the key is the hashed
// token, not an address.
func TestKeyLimiterSlowDispatchPoller(t *testing.T) {
	fc := &testClock{t: time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)}
	l := newKeyLimiter(defaultRateCapacity, defaultRateRefillPerMin, fc.Now)
	key := "hashed-token"
	for i := 0; i < 100; i++ {
		fc.add(55 * time.Second)
		if ok, _ := l.allow(key); !ok {
			t.Fatalf("poll %d: a caller under the refill rate must never be refused", i+1)
		}
	}
}
