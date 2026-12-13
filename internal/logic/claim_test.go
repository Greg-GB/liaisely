// SPDX-License-Identifier: AGPL-3.0-only

// claim_test.go — U2 (idempotent claim), U3 (best ready), U4 (claim race),
// U5 (TTL reap), U5b; U5b (LIA-9: assignee activity refreshes the claim).
// See plan §25.1.
package logic

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// U2 — claim is idempotent: the held task comes back (TTL refreshed), and an
// agent is never handed a second task while it holds one.
func TestU2ClaimIdempotent(t *testing.T) {
	e := newEnv(t, model.W1Default)
	a := e.add(t, "a", nil).Key // id 1 → best ready
	b := e.add(t, "b", nil).Key
	e.move(t, a, "ready", "", "s")
	e.move(t, b, "ready", "", "s")

	r1 := e.claim(t, "alice")
	if r1.Held || r1.Task == nil || r1.Task.Key != a || r1.Task.ClaimExpiresAt == nil {
		t.Fatalf("first claim: %+v", r1)
	}
	firstExpiry := *r1.Task.ClaimExpiresAt

	e.clock.advance(10 * time.Minute)
	r2 := e.claim(t, "alice")
	if !r2.Held || r2.Task == nil || r2.Task.Key != a {
		t.Fatalf("second claim must return the held task: %+v", r2)
	}
	if r2.Task.ClaimExpiresAt == nil || !r2.Task.ClaimExpiresAt.After(firstExpiry) {
		t.Fatalf("TTL must refresh on heartbeat: got %v want > %v", r2.Task.ClaimExpiresAt, firstExpiry)
	}

	// Another agent takes the other task; alice keeps hers.
	if r3 := e.claim(t, "bob"); r3.Held || r3.Task == nil || r3.Task.Key != b {
		t.Fatalf("bob's claim: %+v", r3)
	}
	if r4 := e.claim(t, "alice"); !r4.Held || r4.Task == nil || r4.Task.Key != a {
		t.Fatalf("alice must still hold a: %+v", r4)
	}
}

// U3 — best ready selection: priority desc, then oldest created; two agents
// get distinct tasks; an empty pool yields a null task.
func TestU3BestReady(t *testing.T) {
	t.Run("priority_beats_age", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		low := e.add(t, "low", nil).Key                                          // id 1, priority 2
		high := e.add(t, "high", func(s *model.TaskSpec) { s.Priority = 5 }).Key // id 2, priority 5
		e.move(t, low, "ready", "", "s")
		e.move(t, high, "ready", "", "s")
		if got := e.claim(t, "a"); got.Task == nil || got.Task.Key != high {
			t.Fatalf("expected the higher priority first: %+v", got)
		}
	})

	t.Run("oldest_created_first_on_tie", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		x := e.add(t, "x", nil).Key // id 1
		y := e.add(t, "y", nil).Key // id 2
		e.move(t, x, "ready", "", "s")
		e.move(t, y, "ready", "", "s")
		if got := e.claim(t, "a"); got.Task == nil || got.Task.Key != x {
			t.Fatalf("expected the oldest created first: %+v", got)
		}
	})

	t.Run("distinct_agents_distinct_tasks", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		p := e.add(t, "p", nil).Key
		q := e.add(t, "q", nil).Key
		e.move(t, p, "ready", "", "s")
		e.move(t, q, "ready", "", "s")
		if got := e.claim(t, "alice"); got.Task == nil || got.Task.Key != p {
			t.Fatalf("alice: %+v", got)
		}
		if got := e.claim(t, "bob"); got.Task == nil || got.Task.Key != q {
			t.Fatalf("bob: %+v", got)
		}
		// The pool is empty now: null task, not held.
		if got := e.claim(t, "carol"); got.Held || got.Task != nil {
			t.Fatalf("empty pool must be null: %+v", got)
		}
	})
}

// U4 — atomicity: eight agents race for ONE ready task; exactly one wins.
// Safe under -race: the store serializes writers on a single connection.
func TestU4ClaimRace(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "solo", nil).Key
	e.move(t, key, "ready", "", "s")

	const n = 8
	var wg sync.WaitGroup
	results := make(chan *model.ClaimResult, n)
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := e.core.Claim(e.ctx(), e.board, fmt.Sprintf("agent%d", i), "", nil)
			if err != nil {
				errs <- err
				return
			}
			results <- res
		}(i)
	}
	wg.Wait()
	close(results)
	close(errs)

	claims := 0
	for err := range errs {
		t.Errorf("claim error: %v", err)
	}
	for res := range results {
		if res.Held {
			t.Errorf("unexpected held in a race: %+v", res)
		}
		if res.Task != nil {
			claims++
			if res.Task.Key != key {
				t.Errorf("wrong task won: %+v", res.Task)
			}
		}
	}
	if claims != 1 {
		t.Fatalf("expected exactly one winner, got %d", claims)
	}
	if got := e.task(t, key); got.Status != "in_progress" || got.Assignee == "" {
		t.Fatalf("final state must be a single claim: %+v", got)
	}
}

// U5 — TTL reap: an expired claim returns to ready with a claim-expired
// event (actor "board") and is claimable again. Reaping is lazy: it runs
// inside the next write transaction on the board (plan §5 claim contract).
// U5b (LIA-9): assignee activity refreshes the claim TTL; non-assignee
// activity and comments outside the active role do not. Exact-value
// assertions: a refreshed expiry equals now+30m (the W1Default claim TTL),
// an untouched expiry is identical to the value before the comment, and the
// task version never moves (version-neutral store write).
func TestU5bTTLRefresh(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "ttl", func(s *model.TaskSpec) { s.Reviewer = "bob" }).Key
	e.move(t, key, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != key {
		t.Fatalf("claim: %+v", r)
	}
	before := e.task(t, key)
	v0 := before.Version
	if before.ClaimExpiresAt == nil {
		t.Fatalf("claimed task has no claim expiry: %+v", before)
	}
	same := func(a, b *time.Time) bool {
		if (a == nil) != (b == nil) {
			return false
		}
		return a == nil || a.Equal(*b)
	}

	// Assignee comment in the active role: TTL refreshed to now+30m.
	e.clock.advance(10 * time.Minute)
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "still working", "", "alice"); err != nil {
		t.Fatalf("assignee comment: %v", err)
	}
	want := e.clock.now.Add(30 * time.Minute)
	after := e.task(t, key)
	if !same(after.ClaimExpiresAt, &want) {
		t.Fatalf("refreshed expiry = %v, want %v", after.ClaimExpiresAt, want)
	}
	if after.Version != v0 {
		t.Fatalf("comment bumped version %d -> %d", v0, after.Version)
	}

	// Non-assignee comment: the refresh is never visible.
	e.clock.advance(10 * time.Minute)
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "watching", "", "bob"); err != nil {
		t.Fatalf("non-assignee comment: %v", err)
	}
	after = e.task(t, key)
	if !same(after.ClaimExpiresAt, &want) {
		t.Fatalf("non-assignee comment changed expiry to %v, want %v", after.ClaimExpiresAt, want)
	}
	if after.Version != v0 {
		t.Fatalf("non-assignee comment bumped version %d -> %d", v0, after.Version)
	}

	// Assignee comment outside the active role: no claim TTL to refresh.
	e.move(t, key, "review", "evidence", "alice")
	before = e.task(t, key)
	e.clock.advance(10 * time.Minute)
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "waiting on review", "", "alice"); err != nil {
		t.Fatalf("comment in review: %v", err)
	}
	after = e.task(t, key)
	if !same(after.ClaimExpiresAt, before.ClaimExpiresAt) {
		t.Fatalf("review comment changed expiry: before=%v after=%v", before.ClaimExpiresAt, after.ClaimExpiresAt)
	}
}

func TestU5TTLReap(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "exp", nil).Key
	e.move(t, key, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != key {
		t.Fatalf("claim: %+v", r)
	}
	seq0 := e.lastSeq(t)

	e.clock.advance(31 * time.Minute) // TTL is 30 min

	// Bob's claim triggers the lazy reap, then claims the re-armed task.
	r := e.claim(t, "bob")
	if r.Held || r.Task == nil || r.Task.Key != key {
		t.Fatalf("bob should claim the reaped task: %+v", r)
	}
	if got := e.task(t, key); got.Status != "in_progress" || got.Assignee != "bob" {
		t.Fatalf("final: %+v", got)
	}

	evs := e.events(t, seq0)
	var expired *model.Event
	for i := range evs {
		if evs[i].Kind == model.EventClaimExpired {
			expired = &evs[i]
		}
	}
	if expired == nil {
		t.Fatalf("no claim-expired event: %+v", evs)
	}
	if expired.Actor != "board" {
		t.Fatalf("reap actor: %q", expired.Actor)
	}
	if d, ok := expired.Data.(map[string]any); !ok || d["assignee"] != "alice" {
		t.Fatalf("reap event data: %+v", expired.Data)
	}
}

// addAs creates a task under an explicit creator (add always uses
// "setup"); the no-self-review law is keyed on created_by.
func (e *env) addAs(t *testing.T, title, creator string, mutate func(*model.TaskSpec)) *model.Task {
	t.Helper()
	spec := model.TaskSpec{Title: title, Priority: 2}
	if mutate != nil {
		mutate(&spec)
	}
	tau, err := e.core.CreateTask(e.ctx(), e.board, spec, creator)
	if err != nil {
		t.Fatalf("create task %q as %s: %v", title, creator, err)
	}
	return tau
}

var reviewSpec = func() func(*model.TaskSpec) {
	return func(s *model.TaskSpec) { s.Labels = []string{"review"} }
}

// The no-self-review law: Claim never hands an agent their own review
// row (the M9 LIA-68/LIA-70 incident: the plain claim loop returned the
// author's own review row and the agent had to park it).
func TestClaimSkipsOwnReviewRow(t *testing.T) {
	e := newEnv(t, model.W1Default)
	// The review row is created first, so it sorts BEST — without the
	// skip, alice's claim would take it.
	rev := e.addAs(t, "cross-review", "alice", reviewSpec()).Key
	plain := e.addAs(t, "plain work", "alice", nil).Key
	e.move(t, rev, "ready", "", "s")
	e.move(t, plain, "ready", "", "s")

	r := e.claim(t, "alice")
	if r.Held || r.Task == nil || r.Task.Key != plain {
		t.Fatalf("author's claim must take the plain row: %+v", r)
	}
	if got := e.task(t, rev); got.Status != "ready" || got.Assignee != "" {
		t.Fatalf("own review row must stay ready and unclaimed: %+v", got)
	}
}

// The cross-review path: a review row filed by the author is the OTHER
// agent's to claim (the hermes-claims-LIA-76 shape).
func TestOtherAgentClaimsReviewRow(t *testing.T) {
	e := newEnv(t, model.W1Default)
	rev := e.addAs(t, "cross-review", "alice", reviewSpec()).Key
	e.move(t, rev, "ready", "", "s")

	r := e.claim(t, "bob")
	if r.Held || r.Task == nil || r.Task.Key != rev {
		t.Fatalf("other agent must claim the review row: %+v", r)
	}
	if got := e.task(t, rev); got.Assignee != "bob" {
		t.Fatalf("review row assignee: %+v", got)
	}
}

// The explicit path: ClaimTask on the author's own review row is refused
// with FORBIDDEN and an actionable message — an explicit self-claim is
// an act, not a loop artifact.
func TestClaimTaskRefusesOwnReviewRow(t *testing.T) {
	e := newEnv(t, model.W1Default)
	rev := e.addAs(t, "cross-review", "alice", reviewSpec()).Key
	e.move(t, rev, "ready", "", "s")

	_, err := e.core.ClaimTask(e.ctx(), e.board, rev, "alice")
	code := e.code(t, err)
	if code != model.CodeForbidden {
		t.Fatalf("want FORBIDDEN, got %s", code)
	}
	if got := e.task(t, rev); got.Status != "ready" || got.Assignee != "" {
		t.Fatalf("refused self-claim must leave the row untouched: %+v", got)
	}
	// The refusal is author-scoped: bob claims the same row.
	if r := e.claim(t, "bob"); r.Task == nil || r.Task.Key != rev {
		t.Fatalf("bob must claim the row after alice's refusal: %+v", r)
	}
}

// Law is author-scoped, part two: a review-labeled row created by
// someone else (here the "setup" creator, as every other agent's rows
// are in practice) is claimable by anyone, including a named agent.
func TestReviewRowCreatedByOtherClaimableByAnyone(t *testing.T) {
	e := newEnv(t, model.W1Default)
	rev := e.add(t, "cross-review", reviewSpec()).Key // creator "setup"
	e.move(t, rev, "ready", "", "s")

	r := e.claim(t, "alice")
	if r.Held || r.Task == nil || r.Task.Key != rev {
		t.Fatalf("non-author must claim the review row: %+v", r)
	}
}

// Law is label-scoped: a non-review row authored by A is claimable by A
// (the law must not generalize to "agents cannot claim their own rows").
func TestAuthorClaimsOwnNonReviewRow(t *testing.T) {
	e := newEnv(t, model.W1Default)
	a := e.addAs(t, "own work", "alice", nil).Key
	e.move(t, a, "ready", "", "s")

	r := e.claim(t, "alice")
	if r.Held || r.Task == nil || r.Task.Key != a {
		t.Fatalf("author must claim their own non-review row: %+v", r)
	}
}

// Peek/claim agreement: NextTask skips the same rows Claim does. The
// review row sorts best (created first), so without the skip the peek
// would point at a row the claim would never take.
func TestNextTaskSkipsOwnReviewRow(t *testing.T) {
	e := newEnv(t, model.W1Default)
	rev := e.addAs(t, "cross-review", "alice", reviewSpec()).Key
	plain := e.addAs(t, "plain work", "alice", nil).Key
	e.move(t, rev, "ready", "", "s")
	e.move(t, plain, "ready", "", "s")

	nxt, err := e.core.NextTask(e.ctx(), e.board, "alice")
	if err != nil || nxt == nil || nxt.Key != plain {
		t.Fatalf("peek must skip the own review row: %v %+v", err, nxt)
	}
	nb, err := e.core.NextTask(e.ctx(), e.board, "bob")
	if err != nil || nb == nil || nb.Key != rev {
		t.Fatalf("bob's peek must still see the review row: %v %+v", err, nb)
	}
}

// --- LIA-246: the optional label filter on claim (self-selection) ---
//
// The law: a label narrows the SELECTION — only ready rows carrying it
// are candidates — and is not a new claim kind: every claim law (TTL,
// max_held, no-self-review, attempt ceiling, blockers) applies to the
// filtered path, and an empty label is byte-for-byte today's behavior
// (pinned by the U2–U5 tests above, all unlabelled).

// The filtered claim takes the best LABELLED ready row; an unlabelled
// ready row that would win the unfiltered ordering is invisible to it
// (not claimed, not mutated), and the unfiltered claim still takes it
// afterwards.
func TestClaimLabelFilterSelectsLabelledRow(t *testing.T) {
	e := newEnv(t, model.W1Default)
	// The unlabelled row is created first, so it is BEST in the
	// unfiltered ordering — a filtered claim must still pass over it.
	unlabeled := e.add(t, "unlabeled", nil).Key
	labeled := e.add(t, "labeled", func(s *model.TaskSpec) { s.Labels = []string{"ops"} }).Key
	e.move(t, unlabeled, "ready", "", "s")
	e.move(t, labeled, "ready", "", "s")

	res, err := e.core.Claim(e.ctx(), e.board, "a1", "ops", nil)
	if err != nil {
		t.Fatalf("filtered claim: %v", err)
	}
	if res.Held || res.Task == nil || res.Task.Key != labeled {
		t.Fatalf("filtered claim must take the labelled row: %+v", res)
	}
	// The claim law rides the filtered path: a fresh TTL is set.
	if res.Task.ClaimExpiresAt == nil {
		t.Fatalf("filtered claim must set a claim TTL: %+v", res.Task)
	}
	want := e.clock.now.Add(30 * time.Minute)
	if !res.Task.ClaimExpiresAt.Equal(want) {
		t.Fatalf("TTL = %v, want now+30m (%v)", *res.Task.ClaimExpiresAt, want)
	}
	// The unlabelled row is untouched: still ready, unassigned.
	if got := e.task(t, unlabeled); got.Status != "ready" || got.Assignee != "" {
		t.Fatalf("unlabelled row must stay ready and unassigned: %+v", got)
	}

	// The unfiltered claim is unchanged: it still takes the best ready
	// row, whatever its labels.
	if r2 := e.claim(t, "a2"); r2.Held || r2.Task == nil || r2.Task.Key != unlabeled {
		t.Fatalf("unfiltered claim must take the unlabelled row: %+v", r2)
	}
}

// No labelled match: the filtered claim returns the same empty result
// as an empty pool (task=null — NO_READY at the faces, never a 4xx),
// and no row is touched.
func TestClaimLabelFilterNoMatch(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "unlabeled", nil).Key
	e.move(t, key, "ready", "", "s")

	res, err := e.core.Claim(e.ctx(), e.board, "a1", "review", nil)
	if err != nil {
		t.Fatalf("no-match claim must not error: %v", err)
	}
	if res.Held || res.Task != nil {
		t.Fatalf("no labelled ready row: want task=null, got %+v", res)
	}
	if got := e.task(t, key); got.Status != "ready" || got.Assignee != "" {
		t.Fatalf("the unlabelled row must be untouched: %+v", got)
	}
}

// The claim laws bind the filtered path. No-self-review: within the
// labelled set, the author's own review row is skipped and the other
// labelled row is claimed.
func TestClaimLabelFilterSkipsOwnReviewRow(t *testing.T) {
	e := newEnv(t, model.W1Default)
	own := e.addAs(t, "my review row", "alice", reviewSpec()).Key // best: created first
	other := e.addAs(t, "their review row", "bob", reviewSpec()).Key
	e.move(t, own, "ready", "", "s")
	e.move(t, other, "ready", "", "s")

	res, err := e.core.Claim(e.ctx(), e.board, "alice", "review", nil)
	if err != nil {
		t.Fatalf("filtered claim: %v", err)
	}
	if res.Held || res.Task == nil || res.Task.Key != other {
		t.Fatalf("filtered claim must skip the own review row: %+v", res)
	}
	if got := e.task(t, own); got.Status != "ready" || got.Assignee != "" {
		t.Fatalf("own review row must stay ready and unclaimed: %+v", got)
	}
}

// Max-held: a filtered claim while holding returns the held row (the
// heartbeat path is selection-agnostic — the label only narrows the
// pick when a pick is needed), and the labelled candidate stays ready.
func TestClaimLabelFilterWhileHeld(t *testing.T) {
	e := newEnv(t, model.W1Default)
	held := e.add(t, "held", nil).Key
	cand := e.add(t, "labelled candidate", func(s *model.TaskSpec) { s.Labels = []string{"ops"} }).Key
	e.move(t, held, "ready", "", "s")
	e.move(t, cand, "ready", "", "s")

	if r := e.claim(t, "a1"); r.Task == nil || r.Task.Key != held {
		t.Fatalf("first claim: %+v", r)
	}
	res, err := e.core.Claim(e.ctx(), e.board, "a1", "ops", nil)
	if err != nil {
		t.Fatalf("filtered claim while holding: %v", err)
	}
	if !res.Held || res.Task == nil || res.Task.Key != held {
		t.Fatalf("must return the held row: %+v", res)
	}
	if got := e.task(t, cand); got.Status != "ready" || got.Assignee != "" {
		t.Fatalf("the labelled candidate must stay ready and unassigned: %+v", got)
	}
}

// The attempt ceiling force-blocks a labelled row exactly as on the
// unfiltered path: a flapped row at max_attempts is force-blocked [ops]
// by the filtered claim's reflex, and the claim does not happen.
func TestClaimLabelFilterAttemptCeiling(t *testing.T) {
	e := newEnv(t, ceilingWorkflow(1))
	key := e.add(t, "the flapper", func(s *model.TaskSpec) { s.Labels = []string{"ops"} }).Key
	e.move(t, key, "ready", "", "setup")

	// Attempt 1.
	if task := e.mustClaim(t, key, "a1"); task.Status != "in_progress" {
		t.Fatalf("claim 1: status = %s, want in_progress", task.Status)
	}
	e.lapse(t)

	// Attempt 2 — at the ceiling (max_attempts=1): the filtered claim
	// force-blocks the row and claims nothing.
	res, err := e.core.Claim(e.ctx(), e.board, "a2", "ops", nil)
	if err != nil {
		t.Fatalf("filtered claim at the ceiling: %v", err)
	}
	if res.Held || res.Task != nil {
		t.Fatalf("ceiling row must not be claimed: %+v", res)
	}
	e.forceBlocked(t, key, "attempt ceiling: 1 claims on this row (max_attempts 1); force-blocked by the engine (autonomy §4a) — a human decision is required; the count is monotonic within its epoch: unblocking does not reset it (the operator's ceiling-reset verb starts a new one)")
}
