// SPDX-License-Identifier: AGPL-3.0-only

// property_review_unclaimed_test.go — property pin for the
// review-unclaimed attention mark (LIA-594, verification convention 6,
// AGENTS.md): a seeded random walk over legal operations fails on any
// sequence that breaks the invariant
//
//	a ready [review] row is stalled-unclaimed if and only if it carries
//	the review-unclaimed mark
//
// "Stalled-unclaimed" is the row's own state: the ready role, no
// assignee (unclaimed), the "review" label, and the last row-scoped
// event (the sweep's own mark events excluded — the store's law) past
// the board's attention.review_unclaimed_min threshold. The walk's
// rows are plain — no due, no PR artifacts, no cost, no mentions — so
// review-unclaimed is the only class that can fire on a ready row
// here, and the iff is exact on the mark string, byte for byte.
//
// The second law pinned here: the attention tick never writes a move —
// after a sweep, every row keeps its status and assignee (the mark is
// the only field the sweep writes; the reaper is the sibling tick,
// pinned by TestPropertyClaimTTL).
//
// Seeded (a fixed seed: a failure reproduces) and bounded (a few
// dozen operations over a temp-dir store: the suite stays inside the
// bar's budget).
package logic

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// reviewUnclaimedWalkWindow is the walk's board threshold, in minutes:
// short enough that a bounded walk crosses it repeatedly.
const reviewUnclaimedWalkWindow = 10 // minutes

// hasTaskLabel reports whether the model.Task's labels carry name
// (the walk's rows read through model.Task, which the engine-side
// hasLabel — a store.TaskRow method — does not take).
func hasTaskLabel(labels []string, name string) bool {
	for _, l := range labels {
		if l == name {
			return true
		}
	}
	return false
}

// checkReviewUnclaimed asserts the walk's two invariants on the whole
// board after a sweep:
//
//   - (A) a row is stalled-unclaimed iff it carries the exact
//     review-unclaimed mark;
//   - (B) the sweep wrote no move: every row keeps the status and
//     assignee it had before the tick (the mark is the only field the
//     sweep writes).
//
// It returns, per key, whether the row carries the mark after the tick.
func (e *env) checkReviewUnclaimed(t *testing.T, keys []string, before map[string][2]string) map[string]bool {
	t.Helper()
	marked := make(map[string]bool, len(keys))
	for _, key := range keys {
		tk := e.task(t, key)
		if before[key][0] != tk.Status || before[key][1] != tk.Assignee {
			t.Fatalf("invariant B broken: the attention sweep moved row %s (status %q->%q, assignee %q->%q)",
				key, before[key][0], tk.Status, before[key][1], tk.Assignee)
		}
		want := ""
		stalled := false
		if tk.Status == "ready" && tk.Assignee == "" && hasTaskLabel(tk.Labels, "review") {
			since, err := store.LastEventAtForTask(e.ctx(), e.core.db, tk.ID)
			if err != nil {
				t.Fatalf("last event for %s: %v", key, err)
			}
			if since == nil {
				s := tk.CreatedAt
				since = &s // event log compacted away: the row is at least as old as itself
			}
			if e.clock.now.Sub(*since) > reviewUnclaimedWalkWindow*time.Minute {
				stalled = true
				want = fmt.Sprintf("review-unclaimed: no row events since %s (>=%dm), unclaimed in ready",
					since.UTC().Format(time.RFC3339), reviewUnclaimedWalkWindow)
			}
		}
		got := ""
		if tk.AttentionReason != nil {
			got = *tk.AttentionReason
		}
		if got != want {
			t.Fatalf("invariant A broken: row %s (status %q, assignee %q, stalled %v) carries %q, want %q",
				key, tk.Status, tk.Assignee, stalled, got, want)
		}
		marked[key] = got != ""
	}
	return marked
}

// TestPropertyReviewUnclaimedStall pins the review-unclaimed mark law
// (attention.go, LIA-594) on the whole reachable state the generator
// explores: a seeded walk of named claims (including the creator's
// refused self-review claim), releases, comments, block/unblock moves
// and clock advances; after EVERY step the iff invariant holds on
// every row, and no sweep ever moves one. Both sides are forced to be
// observed (a mark appears, and a mark clears again), whatever the
// seed does.
func TestPropertyReviewUnclaimedStall(t *testing.T) {
	const seed int64 = 5941127
	wf := model.W1Default
	wf.Attention = model.AttentionConf{ReviewUnclaimedMin: reviewUnclaimedWalkWindow}
	e := newEnv(t, wf)
	rng := rand.New(rand.NewSource(seed))

	creators := []string{"a", "b"}
	claimers := []string{"w1", "w2"}
	keys := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		// Rows 0-2 are [review] rows (the class under test); row 3 is
		// a plain ready row (the label side of the law: it never
		// marks, whatever the clock does).
		var mutate func(*model.TaskSpec)
		if i < 3 {
			mutate = reviewSpec()
		}
		creator := creators[i%len(creators)]
		k := e.addAs(t, fmt.Sprintf("walk %d", i), creator, mutate).Key
		e.move(t, k, "ready", "", "s")
		keys = append(keys, k)
	}

	// The walk drives MoveTask/ClaimTask directly (not the env helpers),
	// so model the whole cast as connected: every engagement is a
	// delivered ack, never a not-reached (this walk pins the
	// review-unclaimed mark, not the delivery outcome).
	for _, a := range []string{"setup", "s", "a", "b", "w1", "w2"} {
		e.holdChannel(t, a)
	}

	markTicks := 0
	clearObserved := 0
	prev := make(map[string]bool, len(keys))
	for step := 0; step < 40; step++ {
		switch rng.Intn(5) {
		case 0: // a named claim: a refusal (the self-review law,
			// NOT_READY) is a legal outcome, not a walk failure.
			agent := claimers[rng.Intn(len(claimers))]
			if rng.Intn(2) == 0 {
				agent = creators[rng.Intn(len(creators))]
			}
			_, _ = e.core.ClaimTask(e.ctx(), e.board, keys[rng.Intn(len(keys))], agent)
		case 1: // release the agent's held row (a no-op when it holds none)
			agent := claimers[rng.Intn(len(claimers))]
			if hk, err := store.HeldTaskOf(e.ctx(), e.core.db, e.board, agent, "in_progress", e.clock.now); err == nil && hk != "" {
				v := e.task(t, hk).Version
				_, _ = e.core.Release(e.ctx(), e.board, hk, "walk release", &v, agent)
			}
		case 2: // row activity: a comment restarts the stall clock
			key := keys[rng.Intn(len(keys))]
			if _, err := e.core.AddComment(e.ctx(), e.board, key, fmt.Sprintf("walk step %d", step), "", "w1"); err != nil {
				t.Fatalf("comment on %s: %v", key, err)
			}
		case 3: // park and pull back a held row (blocked/ready churn;
			// legal only from the right status, refusals included)
			key := keys[rng.Intn(len(keys))]
			tk := e.task(t, key)
			switch tk.Status {
			case "in_progress":
				_, _ = e.core.MoveTask(e.ctx(), e.board, key, "blocked", fmt.Sprintf("walk park %d", step), nil, tk.Assignee)
			case "blocked":
				_, _ = e.core.MoveTask(e.ctx(), e.board, key, "ready", fmt.Sprintf("walk unpark %d", step), nil, tk.Assignee)
			}
		case 4: // let the clock run
			e.clock.advance(time.Duration(5+rng.Intn(41)) * time.Minute)
		}
		// The tick, then the invariants on the whole board.
		before := make(map[string][2]string, len(keys))
		for _, k := range keys {
			tk := e.task(t, k)
			before[k] = [2]string{tk.Status, tk.Assignee}
		}
		e.sweep(t)
		marked := e.checkReviewUnclaimed(t, keys, before)
		for _, k := range keys {
			if marked[k] {
				markTicks++
			}
			if prev[k] && !marked[k] {
				clearObserved++
			}
			prev[k] = marked[k]
		}
	}
	if markTicks == 0 {
		t.Fatalf("the walk never produced a mark: the mark side of the invariant is unpinned (change the seed)")
	}
	if clearObserved == 0 {
		t.Fatalf("the walk never cleared a mark: the clear side of the invariant is unpinned (change the seed)")
	}
}
