// SPDX-License-Identifier: AGPL-3.0-only

// property_wakelimit_test.go — the property test for the mass-flood
// guard (docs/dispatcher-engagement.md §12): for any (event, registry)
// state the walk reaches, the law holds, re-derived from the DURABLE
// EVENT LOG ALONE (the observable — the log is the only surface a
// reader has, so the law must be verifiable from it):
//
//  1. the cap — no agent receives more than MAX delivered wakes in any
//     window the limiter opens (a window re-derives from the log: it
//     opens at the first delivery after the previous one closed and
//     covers [anchor, anchor+window));
//  2. the registry match — a delivered or wake-limited record's target
//     held a channel at write time; a not-reached record's did not
//     (the walk is single-threaded, so the registry at check time is
//     the registry at write time);
//  3. the closed vocabulary — an event carrying the record shape
//     (target + source + route) is one of the four record kinds
//     (fallback-fired, delivered, not-reached, wake-limited) — never a
//     guess.
//
// The walk drives the public surface (the mention — the named-target
// rung; the registry's set/clear seams; the release — the fallback
// rung; the clock advance — the window reset) over a small board, and
// after EVERY step it re-derives the law from the log and asserts it.
// The setup (the pre-claim) runs BEFORE the stamp, with the guard
// disabled: the stamp is the serve's startup — a fresh counter — so
// the walk's log view IS the limiter's full history, and the
// re-derivation is exact (not the straddle bound a mid-history subset
// would need).
//
// The case pins (wake_limiter_test.go) cover the shapes already
// thought of; the property covers the reachable-state space a bounded
// random walk explores, and it FAILs on any sequence that breaks the
// law, whatever the shape.
//
// Seeded (a failure reproduces) and bounded (60 steps over a temp-dir
// store: inside the bar's budget).
package logic

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestPropertyWakeLimit(t *testing.T) {
	const seed int64 = 20261208
	const (
		maxPerWin = 2
		window    = 60 * time.Second
	)
	e := newEnv(t, model.W1Default)
	// The guard starts DISABLED: the setup's fallback wakes (the
	// pre-claim's move-to-ready) run pre-stamp, and the stamp is the
	// serve's startup — a fresh counter — so the walk's log view is
	// the limiter's full history (the re-derivation is exact).
	e.core.SetWakeLimit(0, 0)
	rng := rand.New(rand.NewSource(seed))

	agents := []string{"a", "b", "c"}
	// The walk's agents: registered + touched (alive for the
	// fallback roster) and holding a channel (their wakes are
	// deliverable — the capped surface).
	for _, a := range agents {
		e.touchBoard(t, a)
		e.holdChannel(t, a)
	}
	// Three rows, each pre-claimed by one agent (a claim is a
	// self-wake: suppressed, no record).
	keys := make([]string, 0, 3)
	heldRow := map[string]string{} // agent -> the row it holds
	for i, a := range agents {
		k := e.add(t, fmt.Sprintf("walk %d", i), nil).Key
		e.move(t, k, "ready", "", a)
		if _, err := e.core.ClaimTask(e.ctx(), e.board, k, a); err != nil {
			t.Fatalf("setup claim %s: %v", a, err)
		}
		heldRow[a] = k
		keys = append(keys, k)
	}

	// THE STAMP (the serve's startup): the guard comes on with a
	// fresh counter. From here, the walk's log view is the
	// limiter's full history.
	e.core.SetWakeLimit(window, maxPerWin)
	lastSeq := e.lastSeq(t)

	// delivered[agent] is the log's view of the agent's delivered
	// timestamps (the cap re-derives from it).
	delivered := map[string][]time.Time{}
	// held[agent] is the walk's view of the registry (single-threaded:
	// check time == write time).
	held := map[string]bool{}
	for _, a := range agents {
		held[a] = true
	}

	// checkWindow re-derives the limiter's windows from the log's
	// delivered timestamps and asserts the cap on each: a window
	// opens at the first delivery after the previous one closed and
	// covers [anchor, anchor+window); the limiter allows at most
	// maxPerWin inside it (the §12 law).
	checkWindow := func(agent string) {
		ts := delivered[agent]
		for i := 0; i < len(ts); {
			anchor := ts[i]
			j := i
			for j < len(ts) && ts[j].Sub(anchor) < window {
				j++
			}
			if j-i > maxPerWin {
				t.Fatalf("agent %q: %d delivered wakes in the window anchored %v (cap %d) — the mass-flood guard law",
					agent, j-i, anchor.Format(time.RFC3339), maxPerWin)
			}
			i = j
		}
	}

	// record asserts one new engagement record: the closed
	// vocabulary (the record shape ⇒ one of the four kinds), the
	// registry match, and folds a delivered into the log's view.
	record := func(ev model.Event) {
		m, _ := ev.Data.(map[string]any)
		tgt, _ := m["target"].(string)
		switch ev.Kind {
		case model.EventDelivered:
			if !held[tgt] {
				t.Fatalf("a delivered record targets %q with no held channel (the registry match): %+v", tgt, ev)
			}
			delivered[tgt] = append(delivered[tgt], ev.At)
		case model.EventWakeLimited:
			if !held[tgt] {
				t.Fatalf("a wake-limited record targets %q with no held channel (the cap engages only on a held channel): %+v", tgt, ev)
			}
		case model.EventNotReached:
			if held[tgt] {
				t.Fatalf("a not-reached record targets %q with a held channel (the registry match): %+v", tgt, ev)
			}
		case model.EventFallbackFired:
			// the pick record: no registry constraint (the
			// outcome record that follows carries it)
		default:
			t.Fatalf("the record shape (target + source + route) on a kind outside the closed vocabulary (%s) — a record is never a guess", ev.Kind)
		}
	}

	// check asserts the step's new events (every record against the
	// walk's registry view) and the cap on every agent's log view.
	check := func() {
		for _, ev := range e.events(t, lastSeq) {
			m, ok := ev.Data.(map[string]any)
			if !ok {
				continue
			}
			_, hasT := m["target"]
			_, hasS := m["source"]
			_, hasR := m["route"]
			if hasT && hasS && hasR {
				record(ev)
			}
		}
		lastSeq = e.lastSeq(t)
		for _, a := range agents {
			checkWindow(a)
		}
	}

	for stepN := 0; stepN < 60; stepN++ {
		switch rng.Intn(10) {
		case 0, 1, 2, 3, 4: // a mention: the named-target rung (the
			// cap's main surface). The actor is a DIFFERENT agent
			// (a self-mention is a suppressed self-wake: no record).
			target := agents[rng.Intn(len(agents))]
			actor := agents[rng.Intn(len(agents))]
			for actor == target {
				actor = agents[rng.Intn(len(agents))]
			}
			k := keys[rng.Intn(len(keys))]
			if _, err := e.core.AddComment(e.ctx(), e.board, k, "walk note", target, actor); err != nil {
				t.Fatalf("step %d: mention: %v", stepN, err)
			}

		case 5, 6: // the registry's seams (no events of any kind —
			// the registry is ephemeral by law; the walk's view
			// tracks it).
			a := agents[rng.Intn(len(agents))]
			if held[a] {
				e.core.UnregisterChannel(e.board, a)
				held[a] = false
			} else {
				e.core.RegisterChannel(e.board, a)
				held[a] = true
			}

		case 7: // a release: the row returns to the pool — the
			// post-state has no assignee, so the decision takes
			// the fallback rung (a wake to the pick). A no-op when
			// the picked agent holds nothing.
			a := agents[rng.Intn(len(agents))]
			if k := heldRow[a]; k != "" {
				v := e.task(t, k).Version
				if _, err := e.core.Release(e.ctx(), e.board, k, "walk release", &v, a); err != nil {
					t.Fatalf("step %d: release: %v", stepN, err)
				}
				heldRow[a] = ""
			}

		case 8, 9: // a clock advance (0–90s: sometimes inside the
			// window, sometimes past it — the reset). The re-touch
			// keeps the agents alive for the fallback roster (a
			// roster touch writes no events).
			e.clock.advance(time.Duration(rng.Intn(91)) * time.Second)
			for _, a := range agents {
				e.touchBoard(t, a)
			}
			// The redelivery beat (LIA-1005): a page read gives the
			// capped-wake queue its drain — the redeliveries land in
			// the log, and check() re-derives the cap over them (a
			// redelivery spends the limiter's budget at write time,
			// so the law extends by construction).
			if _, err := e.core.WaitEvents(e.ctx(), e.board, 0, 0); err != nil {
				t.Fatalf("step %d: drain beat: %v", stepN, err)
			}
		}
		check()
	}
}
