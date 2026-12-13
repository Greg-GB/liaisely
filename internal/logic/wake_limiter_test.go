// SPDX-License-Identifier: AGPL-3.0-only

// wake_limiter_test.go — the case tests for the mass-flood guard
// (docs/dispatcher-engagement.md §12): a per-agent, per-window hard cap on
// DELIVERED wakes. allow() is the unit (the cap, the window reset, the
// disabled forms, the (board, agent) keying); the delivery seam is the
// integration (a held channel over the cap records wake-limited, not
// delivered — and the work is never lost: the row stays claimable). The
// property walk (property_wakelimit_test.go) covers the reachable-state
// space the cases cannot name.
package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// TestWakeLimiterAllow is the unit: the cap, the window reset, the
// disabled forms, and the (board, agent) keying.
func TestWakeLimiterAllow(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	t.Run("cap", func(t *testing.T) {
		l := newWakeLimiter(60*time.Second, 2)
		if !l.allow("b", "a", t0) || !l.allow("b", "a", t0) {
			t.Fatal("the first two wakes of the window must be allowed")
		}
		if l.allow("b", "a", t0) {
			t.Fatal("the third wake of the window is over the cap — it must be refused")
		}
	})

	t.Run("window reset", func(t *testing.T) {
		l := newWakeLimiter(60*time.Second, 2)
		l.allow("b", "a", t0)
		l.allow("b", "a", t0)
		// Inside the window: the cap still holds.
		if l.allow("b", "a", t0.Add(59*time.Second)) {
			t.Fatal("59s into the 60s window the cap still holds")
		}
		// At the window boundary (elapsed >= window): the window
		// re-opens and the next wake is allowed.
		if !l.allow("b", "a", t0.Add(60*time.Second)) {
			t.Fatal("at the 60s boundary the window has reset — the wake must be allowed")
		}
	})

	t.Run("disabled", func(t *testing.T) {
		forms := []*wakeLimiter{
			nil,
			newWakeLimiter(0, 2),
			newWakeLimiter(60*time.Second, 0),
			newWakeLimiter(-60*time.Second, 2),
			newWakeLimiter(60*time.Second, -1),
		}
		for i, l := range forms {
			for n := 0; n < 5; n++ {
				if !l.allow("b", "a", t0) {
					t.Fatalf("form %d (disabled): wake %d must be allowed", i, n)
				}
			}
		}
	})

	t.Run("per agent", func(t *testing.T) {
		l := newWakeLimiter(60*time.Second, 2)
		if !l.allow("b", "a", t0) || !l.allow("b", "a", t0) {
			t.Fatal("agent a's first two wakes are within its cap")
		}
		if l.allow("b", "a", t0) {
			t.Fatal("agent a is capped; the cap never leaks to agent c")
		}
		if !l.allow("b", "c", t0) || !l.allow("b", "c", t0) {
			t.Fatal("agent c gets its own full allowance, independent of agent a's spent one")
		}
		if l.allow("b", "c", t0) {
			t.Fatal("agent c is capped after its own two wakes")
		}
	})

	t.Run("per board", func(t *testing.T) {
		l := newWakeLimiter(60*time.Second, 1)
		if !l.allow("b1", "a", t0) || !l.allow("b2", "a", t0) {
			t.Fatal("the cap is keyed (board, agent): the same agent on two boards is two keys")
		}
		if l.allow("b1", "a", t0) {
			t.Fatal("board b1's allowance is spent; board b2's is independent")
		}
	})
}

// TestDeliveryOutcomeWakeLimited is the integration: a target with a
// held channel gets its first MAX wakes delivered, and the rest of the
// window records wake-limited (board-visible, never a silent drop). The
// window reset re-opens delivery. And the work is never lost: a capped
// wake never costs the row — it stays claimable by the woken agent.
func TestDeliveryOutcomeWakeLimited(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.core.SetWakeLimit(60*time.Second, 2)
	e.touchBoard(t, "w")     // the wake target: registered + alive
	e.holdChannel(t, "w")    // the target holds a long-poll channel
	e.touchBoard(t, "setup") // the mention's actor (a different agent)
	key := e.add(t, "flood row", nil).Key

	// mention fires one wake at "w" (a comment mentioning w, by
	// setup) and returns the step's events.
	mention := func() []model.Event {
		last := e.lastSeq(t)
		if _, err := e.core.AddComment(e.ctx(), e.board, key, "nudge", "w", "setup"); err != nil {
			t.Fatalf("mention: %v", err)
		}
		evs := e.events(t, last)
		if len(evs) != 3 {
			t.Fatalf("a mention writes the comment, the mention, and one record: got %d: %+v", len(evs), evs)
		}
		return evs
	}

	// The first two wakes of the window are delivered.
	for n := 1; n <= 2; n++ {
		evs := mention()
		rec := evs[2]
		if rec.Kind != model.EventDelivered {
			t.Fatalf("wake %d: want delivered, got %s: %+v", n, rec.Kind, rec)
		}
		if m, _ := rec.Data.(map[string]any); m["target"] != "w" {
			t.Fatalf("wake %d: the record targets %v, want w", n, m["target"])
		}
	}

	// The rest of the window is suppressed: wake-limited, board-visible.
	for n := 3; n <= 4; n++ {
		evs := mention()
		rec := evs[2]
		if rec.Kind != model.EventWakeLimited {
			t.Fatalf("wake %d: over the cap the record must be wake-limited, got %s: %+v", n, rec.Kind, rec)
		}
		// The wake-limited record carries the same shape as the ack
		// (target, source, route) — the owner's queue can read why.
		m, _ := rec.Data.(map[string]any)
		if m["target"] != "w" {
			t.Fatalf("wake %d: the wake-limited record targets %v, want w", n, m["target"])
		}
		if src, _ := m["source"].(float64); int64(src) != evs[1].Seq {
			t.Fatalf("wake %d: the wake-limited record cites source %v, want the mention's %d", n, m["source"], evs[1].Seq)
		}
	}

	// The window reset re-opens delivery.
	e.clock.advance(61 * time.Second)
	evs := mention()
	if rec := evs[2]; rec.Kind != model.EventDelivered {
		t.Fatalf("after the window reset the wake is delivered again, got %s: %+v", rec.Kind, rec)
	}

	// The work is never lost: capping the nudge never caps the work.
	// The row the capped wakes pointed at is still claimable — move it
	// to the claimable role and claim it.
	e.move(t, key, "ready", "", "setup")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, "w"); err != nil {
		t.Fatalf("the capped row must stay claimable (the claim path is independent of the wake): %v", err)
	}
}

// TestSetWakeLimitDisabled: a zero (or negative) stamp on the guard
// disables it — every wake flows, no suppression, no wake-limited record.
func TestSetWakeLimitDisabled(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.core.SetWakeLimit(0, 0) // disabled: all wakes flow
	e.touchBoard(t, "w")
	e.holdChannel(t, "w")
	e.touchBoard(t, "setup")
	key := e.add(t, "open row", nil).Key

	for n := 1; n <= 5; n++ {
		last := e.lastSeq(t)
		if _, err := e.core.AddComment(e.ctx(), e.board, key, "nudge", "w", "setup"); err != nil {
			t.Fatalf("mention: %v", err)
		}
		evs := e.events(t, last)
		if len(evs) != 3 {
			t.Fatalf("wake %d: got %d events, want 3: %+v", n, len(evs), evs)
		}
		if rec := evs[2]; rec.Kind != model.EventDelivered {
			t.Fatalf("wake %d: a disabled limiter never suppresses, got %s: %+v", n, rec.Kind, rec)
		}
	}
}

// TestNewCoreWakeLimiterDisabled is the engine default: a Core built by
// New carries the guard DISABLED (the engine is transport-agnostic and
// reads no env) — every wake flows until the serve layer stamps a cap.
func TestNewCoreWakeLimiterDisabled(t *testing.T) {
	e := newEnv(t, model.W1Default)
	// No SetWakeLimit call: the engine default stands.
	e.touchBoard(t, "w")
	e.holdChannel(t, "w")
	e.touchBoard(t, "setup")
	key := e.add(t, "default row", nil).Key

	for n := 1; n <= 5; n++ {
		last := e.lastSeq(t)
		if _, err := e.core.AddComment(e.ctx(), e.board, key, "nudge", "w", "setup"); err != nil {
			t.Fatalf("mention: %v", err)
		}
		evs := e.events(t, last)
		if len(evs) != 3 {
			t.Fatalf("wake %d: got %d events, want 3: %+v", n, len(evs), evs)
		}
		if rec := evs[2]; rec.Kind != model.EventDelivered {
			t.Fatalf("wake %d: the engine default is disabled — every wake flows, got %s: %+v", n, rec.Kind, rec)
		}
	}
}

// TestWakeLimitedNoBriefing is the composition-layer pin for the
// mass-flood guard (docs/dispatcher-engagement.md §12): a wake the delivery
// seam capped (wake-limited) must carry NO briefing in the long-poll
// page's wakes map. The watcher (opencode-plugin/watcher.ts) spawns a
// session per wakes[seq] entry, so the cap only suppresses the session if
// the briefing is withheld at composition — the record kind alone
// (delivered vs wake-limited) is not what the watcher reads. A delivered
// wake in the same batch still carries its briefing: the cap throttles
// attention, never the work the delivered wakes name.
func TestWakeLimitedNoBriefing(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.core.SetWakeLimit(60*time.Second, 2)
	e.touchBoard(t, "w")
	e.holdChannel(t, "w")
	e.touchBoard(t, "setup")
	key := e.add(t, "flood row", nil).Key

	mentionSeqs := make([]int64, 0, 4)
	for n := 1; n <= 4; n++ {
		last := e.lastSeq(t)
		if _, err := e.core.AddComment(e.ctx(), e.board, key, "nudge", "w", "setup"); err != nil {
			t.Fatalf("mention %d: %v", n, err)
		}
		evs := e.events(t, last)
		if len(evs) != 3 {
			t.Fatalf("mention %d: got %d events, want 3: %+v", n, len(evs), evs)
		}
		// evs[1] is the mention (the trigger the payload composes for);
		// evs[2] is the delivery record.
		mentionSeqs = append(mentionSeqs, evs[1].Seq)
		want := model.EventDelivered
		if n > 2 {
			want = model.EventWakeLimited
		}
		if rec := evs[2]; rec.Kind != want {
			t.Fatalf("mention %d: want %s, got %s: %+v", n, want, rec.Kind, rec)
		}
	}

	// Read the page the way the watcher does (a snapshot long-poll).
	page, err := e.core.WaitEvents(e.ctx(), e.board, 0, 0)
	if err != nil {
		t.Fatalf("wait events: %v", err)
	}

	for i, seq := range mentionSeqs {
		_, has := page.Wakes[seqStr(seq)]
		if i < 2 {
			if !has {
				t.Fatalf("delivered trigger %d (seq %d) must carry a briefing", i+1, seq)
			}
		} else if has {
			t.Fatalf("capped trigger %d (seq %d) must carry NO briefing — the watcher spawns a session per wakes entry: %v", i+1, seq, wakeKeys(page))
		}
	}
}
