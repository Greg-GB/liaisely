// SPDX-License-Identifier: AGPL-3.0-only

// property_invariants_test.go — property tests for the engine's
// claim/version invariants (M13, LIA-509). Case pins (U2-U5,
// U-264.1) cover the shapes that were
// already thought of; the properties here cover the reachable-state
// space a bounded random walk explores, and they FAIL on any sequence
// that breaks the invariant, whatever the shape.
//
// The invariants pinned (each test cites the engine law it pins):
//
//  1. One active row per agent — the idempotent claim contract
//     (claim.go header: an agent is never handed a second task while
//     it holds one; U2).
//  2. The claim TTL — a claim (or its heartbeat refresh) always
//     stamps now + 30 minutes (claim.go header: claim doubles as the
//     heartbeat; U5; the 30 is the engine's — the heartbeat law's
//     15-minute re-claim guidance is agent behavior, not pinned
//     here), and a lapsed claim returns to ready with the assignee
//     cleared (reapClaimsTx inside every write transaction).
//  3. The optimistic version law — a mutation with a stale version
//     never succeeds silently (it conflicts or hits an earlier
//     status refusal); a mutation with the current version is never
//     a VERSION_CONFLICT (patch.go's *ifVersion check; U-264.1 pins
//     the event side).
//  4. The no-self-review law — a ready row carrying the "review"
//     label is refused to its own creator (isOwnReviewRow, claim.go)
//     and claimable to every other agent, with the refusal condition
//     matching the law exactly on the whole reachable state the
//     generator explores (the approve-side twin is LIA-429).
//  5. The no-self-review law, REVIEW side (LIA-807 — the LIA-806
//     incident): no legal sequence ever leaves a row whose reviewer is
//     its creator, and the creator's own approve on a review row is
//     refused. The doors walked: the create surface's creator door
//     (task.go, LIA-836), the reflex's creator exclusion
//     (review_reflex.go), the fallback pool's creator exclusion
//     (engage.go), the patch surface's creator door (patch.go), the
//     approve gate's creator arm (task.go), and the claim side
//     (invariant 4 above).
//
// Seeded (a fixed seed per test: a failure reproduces) and bounded
// (a few dozen operations per test over a temp-dir store: the suite
// stays inside the bar's budget).
package logic

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// isCode reports whether err is an engine error of the given code.
func isCode(err error, code string) bool {
	me, ok := model.As(err)
	return ok && me.Code == code
}

// checkClaimInvariants walks every row of the test board and asserts
// the claim-side invariants on the whole reachable state (not just
// the row the last operation touched):
//
//   - one active row per agent (invariant 1);
//   - an active row with an assignee carries a live claim expiry
//     (invariant 2's standing form: a lapsed claim is reaped inside
//     every write transaction, so a state in which an expired claim
//     still sits active+assigned is the bug; the merge-wait
//     exemption is out of reach in this fixture — no PR fact is ever
//     reported, so no row is ever awaiting a merge).
func (e *env) checkClaimInvariants(t *testing.T, keys []string) {
	t.Helper()
	seen := map[string]bool{}
	for _, k := range keys {
		tk := e.task(t, k)
		if tk.Status != "in_progress" {
			continue
		}
		if tk.Assignee == "" {
			continue // a release between the list and this read is legal
		}
		if seen[tk.Assignee] {
			t.Fatalf("invariant 1 broken: agent %q holds two active rows (one is %s)", tk.Assignee, k)
		}
		seen[tk.Assignee] = true
		if tk.ClaimExpiresAt == nil || !tk.ClaimExpiresAt.After(e.clock.now) {
			t.Fatalf("invariant 2 broken: active row %s (assignee %q) has a lapsed claim (expiry %v, now %v)",
				k, tk.Assignee, tk.ClaimExpiresAt, e.clock.now)
		}
	}
}

// TestPropertyClaimVersionInvariants pins invariants 1-3: a seeded
// random walk of claims, named claims, releases and versioned moves
// over a small board and two agents; after EVERY step the claim
// invariants hold on the whole board, and the version law holds on
// every versioned move (a stale version never succeeds silently, a
// current version never conflicts).
func TestPropertyClaimVersionInvariants(t *testing.T) {
	const seed int64 = 20261124
	e := newEnv(t, model.W1Default)
	rng := rand.New(rand.NewSource(seed))

	agents := []string{"p", "q"}
	keys := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		k := e.add(t, fmt.Sprintf("walk %d", i), nil).Key
		e.move(t, k, "ready", "", "s")
		keys = append(keys, k)
	}

	conflictOnStale := 0
	for step := 0; step < 30; step++ {
		wrote := false
		switch rng.Intn(4) {
		case 0: // loop claim (always a write transaction: it reaps
			// inside its tx whatever the outcome)
			wrote = true
			e.claim(t, agents[rng.Intn(len(agents))])
		case 1: // named claim (may refuse: NOT_READY, held, self-review — all legal)
			agent := agents[rng.Intn(len(agents))]
			_, err := e.core.ClaimTask(e.ctx(), e.board, keys[rng.Intn(len(keys))], agent)
			wrote = err == nil // a refused claim rolls back its reap
		case 2: // release the agent's held row (a no-op when it holds none)
			agent := agents[rng.Intn(len(agents))]
			if hk, err := store.HeldTaskOf(e.ctx(), e.core.db, e.board, agent, "in_progress", e.clock.now); err == nil && hk != "" {
				v := e.task(t, hk).Version
				if _, err := e.core.Release(e.ctx(), e.board, hk, "walk release", &v, agent); err != nil {
					if isCode(err, model.CodeVersionConflict) {
						t.Fatalf("release of %s at its own current version conflicted (invariant 3)", hk)
					}
				} else {
					wrote = true
				}
			}
		case 3: // a versioned move: fresh or stale on purpose
			k := keys[rng.Intn(len(keys))]
			cur := e.task(t, k).Version
			stale := rng.Intn(2) == 0
			v := cur
			if stale {
				v = cur - 1
			}
			// A different-status target: a same-status move is a
			// no-op refusal before the version check, which would
			// leave the stale side unexercised.
			to := "review"
			if e.task(t, k).Status == "in_progress" {
				to = "ready"
			}
			_, err := e.core.MoveTask(e.ctx(), e.board, k, to, fmt.Sprintf("walk step %d", step), &v, "s")
			wrote = err == nil
			if stale {
				// Invariant 3, stale side: never a silent success.
				// The conflict, or an earlier refusal (a permission
				// law, a no-op), is the only outcome.
				if err == nil {
					t.Fatalf("invariant 3 broken: a stale-version move of %s (v%d vs current v%d) SUCCEEDED", k, v, cur)
				}
				if isCode(err, model.CodeVersionConflict) {
					conflictOnStale++
				}
			} else {
				// Invariant 3, fresh side: never a VERSION_CONFLICT
				// (the single-threaded walk has no interleaving
				// between the read and the write).
				if err != nil && isCode(err, model.CodeVersionConflict) {
					t.Fatalf("invariant 3 broken: a current-version move of %s (v%d) got VERSION_CONFLICT", k, v)
				}
			}
		}
		// The invariants are checked only after a SUCCESSFUL write
		// transaction: a lapsed claim is legal between transactions (reapClaimsTx runs
		// inside a write, and a refused operation rolls its reap
		// back), so a check between the advance and the next
		// successful write could see a legal lapsed claim.
		if wrote {
			e.checkClaimInvariants(t, keys)
		}
		// Let the clock run.
		e.clock.advance(time.Duration(5+rng.Intn(35)) * time.Minute)
	}
	if conflictOnStale == 0 {
		t.Fatalf("the walk never produced a stale-version conflict: the stale side of invariant 3 is unpinned (change the seed)")
	}
}

// TestPropertyClaimTTL pins invariant 2 on the stamping and reap
// sides: every successful claim and every heartbeat refresh stamps
// exactly now + 30 minutes (the engine's TTL — the expiry is a
// function of the clock alone), and a lapsed claim is reaped by the
// next write transaction (rows return to ready; a lapsed claim never
// survives a write).
func TestPropertyClaimTTL(t *testing.T) {
	const seed int64 = 4902026
	e := newEnv(t, model.W1Default)
	rng := rand.New(rand.NewSource(seed))

	agents := []string{"t1", "t2", "t3"}
	keys := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		k := e.add(t, fmt.Sprintf("ttl %d", i), nil).Key
		e.move(t, k, "ready", "", "s")
		keys = append(keys, k)
	}
	want := func() time.Time { return e.clock.now.Add(30 * time.Minute) }

	claimed := 0
	for step := 0; step < 20; step++ {
		agent := agents[rng.Intn(len(agents))]
		res := e.claim(t, agent)
		if res.Task == nil {
			continue // the pool ran dry: a legal claim outcome
		}
		// Every claim and every heartbeat stamps now + 30m
		// (invariant 2, the stamping side).
		if res.Task.ClaimExpiresAt == nil || !res.Task.ClaimExpiresAt.Equal(want()) {
			t.Fatalf("invariant 2 broken: claim step %d (held=%v) stamped %v, want %v",
				step, res.Held, res.Task.ClaimExpiresAt, want())
		}
		if !res.Held {
			claimed++
		}
		// A random drift, under the TTL: no reap is due yet, the
		// stamps stand.
		e.clock.advance(time.Duration(1+rng.Intn(20)) * time.Minute)
	}
	if claimed == 0 {
		t.Fatalf("the walk never claimed: the stamping side of invariant 2 is unpinned (change the seed)")
	}

	// The reap side: push the clock past every live TTL, then run a
	// write transaction (a claim attempt reaps inside its own
	// transaction before it selects).
	e.clock.advance(40 * time.Minute)
	e.claim(t, "fresh")
	for _, k := range keys {
		tk := e.task(t, k)
		if tk.Status != "in_progress" {
			continue
		}
		// The only legal active row now is the one the fresh claim
		// just took, with a live stamp.
		if tk.Assignee != "fresh" || tk.ClaimExpiresAt == nil || !tk.ClaimExpiresAt.After(e.clock.now) {
			t.Fatalf("invariant 2 broken: row %s survived a lapsed TTL (assignee %q, expiry %v, now %v)",
				k, tk.Assignee, tk.ClaimExpiresAt, e.clock.now)
		}
	}
}

// TestPropertySelfReviewUnconditional pins invariant 4 on the whole
// reachable state the generator explores: a ready row carrying the
// "review" label is refused to its own creator (the self-review
// refusal, naming the fix) and claimable to every other agent — the
// refusal condition matches the law exactly (no false refusal, no
// missed refusal) under random creator/label assignment. Rows 0 and 1
// fix the label mix (one review row, one plain row) so BOTH sides of
// the law are pinned regardless of the seed; rows 2+ are fully random.
func TestPropertySelfReviewUnconditional(t *testing.T) {
	const seed int64 = 4931124
	e := newEnv(t, model.W1Default)
	rng := rand.New(rand.NewSource(seed))

	creators := []string{"a", "b"}
	type row struct {
		key     string
		creator string
		review  bool
	}
	rows := make([]row, 0, 6)
	for i := 0; i < 6; i++ {
		review := rng.Intn(2) == 0
		if i == 0 {
			review = true // the refusal side is pinned
		}
		if i == 1 {
			review = false // the claimable side is pinned
		}
		var mutate func(*model.TaskSpec)
		if review {
			mutate = func(s *model.TaskSpec) { s.Labels = []string{"review"} }
		}
		creator := creators[rng.Intn(len(creators))]
		tk := e.addAs(t, fmt.Sprintf("sr %d", i), creator, mutate)
		e.move(t, tk.Key, "ready", "", "s")
		rows = append(rows, row{key: tk.Key, creator: creator, review: review})
	}

	refusals, claims := 0, 0
	for _, r := range rows {
		other := "b"
		if r.creator == "b" {
			other = "a"
		}
		// The creator FIRST: the own case must be observed while the
		// row is still ready (an earlier claim by the other agent
		// would park the row and leave the own case unexercised).
		for _, agent := range []string{r.creator, other} {
			// The claimer IS the agent under test (the law is keyed
			// on created_by == actor). Release any held row first:
			// the idempotent heartbeat would short-circuit before
			// the self-review check and shadow the law under test.
			if hk, err := store.HeldTaskOf(e.ctx(), e.core.db, e.board, agent, "in_progress", e.clock.now); err == nil && hk != "" {
				v := e.task(t, hk).Version
				if _, err := e.core.Release(e.ctx(), e.board, hk, "prop release", &v, agent); err != nil {
					t.Fatalf("release of %s for %s: %v", hk, agent, err)
				}
			}
			res, err := e.core.ClaimTask(e.ctx(), e.board, r.key, agent)
			own := r.review && r.creator == agent
			switch {
			case own:
				if err == nil || !isCode(err, model.CodeForbidden) {
					t.Fatalf("invariant 4 broken: creator %q CLAIMED its own review row %s (err=%v, res=%+v)", agent, r.key, err, res)
				}
				refusals++
			default:
				if err != nil && isCode(err, model.CodeForbidden) {
					t.Fatalf("invariant 4 broken: agent %q was refused a NON-own row %s (creator %s, review %v): %v",
						agent, r.key, r.creator, r.review, err)
				}
				// A success, or a NOT_READY from a row an earlier
				// claimer already took, is legal; a self-review
				// refusal here would be a false refusal (caught above).
				if err == nil {
					claims++
				}
			}
		}
	}
	if refusals == 0 {
		t.Fatalf("the walk produced no own-review refusal: the refusal side of invariant 4 is unpinned")
	}
	if claims == 0 {
		t.Fatalf("the walk produced no non-own claim: the claimable side of invariant 4 is unpinned")
	}
}

// TestPropertySelfReviewReviewSide pins invariant 5 (the review side
// of the no-self-review law, LIA-807 — the LIA-806 incident) on the
// whole reachable state the generator explores: no legal sequence of
// writes ever leaves a row whose reviewer is its creator, and the
// creator's own approve on a review row is refused. Pre-fix, the
// dead-reviewer reflex could re-pick the row's creator (the only live
// qualified agent) into an unresolvable self-review loop; the walk
// reproduces exactly that shape (a dead named reviewer, the creator as
// the plausible pick) and fails on any sequence that recreates it.
//
// The walk: a and b are live, reviewer-role agents (the creator pool);
// d is DEAD (never touched), reviewer-role — the reflex's trigger. The
// steps: create (random creator), move to ready, claim, patch the
// reviewer (naming the creator is refused; naming d arms the reflex),
// submit to review, sweep (the reflex runs), approve (the creator's is
// refused), create naming the creator (refused — the LIA-836 create
// door). After every step, EVERY row is checked: reviewer != creator.
// The walk must produce at least one reflex re-pick (the path under
// test) — a seed that never fires it is reported, not passed silently
// (the conflictOnStale precedent).
func TestPropertySelfReviewReviewSide(t *testing.T) {
	const seed int64 = 8072026
	e := newEnv(t, model.W2ReviewGated)
	rng := rand.New(rand.NewSource(seed))

	// a and b: live, reviewer role. d: dead (never touched), reviewer
	// role — naming d arms the dead-reviewer reflex. "setup" (the
	// fixture actor) carries no role.
	for _, name := range []string{"a", "b", "d"} {
		if _, err := store.SetAgentToken(e.ctx(), e.core.db, name, string(model.AgentKindAgent), "tok-"+name, e.clock.now); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
		if err := store.SetAgentRoles(e.ctx(), e.core.db, name, []string{model.RoleReviewer}, e.clock.now); err != nil {
			t.Fatalf("roles %s: %v", name, err)
		}
	}
	for _, name := range []string{"a", "b"} {
		if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, name, e.clock.now); err != nil {
			t.Fatalf("touch %s: %v", name, err)
		}
	}

	creators := []string{"a", "b"}
	type prow struct{ key, creator string }
	rows := make([]prow, 0, 6)
	// Rows 0 and 1 fix the creator mix (both creators are pinned as
	// row-creators regardless of the seed); rows 2+ are random.
	for i := 0; i < 5; i++ {
		creator := creators[rng.Intn(len(creators))]
		if i == 0 {
			creator = "a"
		}
		if i == 1 {
			creator = "b"
		}
		tk := e.addAs(t, fmt.Sprintf("sr5 %d", i), creator, nil)
		rows = append(rows, prow{key: tk.Key, creator: creator})
	}

	// The trigger shape, pinned deterministically (the fixed-rows
	// idiom above — the path under test must be exercised regardless
	// of the seed): a row whose creator is a live qualified agent, the
	// fixture actor's claim, submitted to review with the DEAD d named.
	// The sweep's re-pick must exclude the creator: b (the other
	// qualified live idle agent) is the pick, never a.
	trig := e.addAs(t, "trigger row", "a", nil)
	rows = append(rows, prow{key: trig.Key, creator: "a"})
	e.move(t, trig.Key, "ready", "", "setup")
	e.claim(t, "setup")
	st := e.task(t, trig.Key)
	dd := "d"
	if _, err := e.core.PatchTask(e.ctx(), e.board, trig.Key, TaskPatch{Reviewer: &dd}, &st.Version, "setup"); err != nil {
		t.Fatalf("arm trigger: %v", err)
	}
	st = e.task(t, trig.Key)
	if _, err := e.core.MoveTask(e.ctx(), e.board, trig.Key, "review", "submit", &st.Version, "setup"); err != nil {
		t.Fatalf("trigger to review: %v", err)
	}
	if _, err := e.core.AttentionAll(e.ctx()); err != nil {
		t.Fatalf("trigger sweep: %v", err)
	}
	if got := e.task(t, trig.Key).Reviewer; got != "b" {
		t.Fatalf("trigger re-pick = %q, want b (the creator a is excluded; b is the other qualified live agent)", got)
	}

	check := func(stage string) {
		t.Helper()
		for _, r := range rows {
			tk := e.task(t, r.key)
			if tk.Reviewer != "" && tk.Reviewer == r.creator {
				t.Fatalf("invariant 5 broken at %s: %s carries reviewer == creator (%s)", stage, r.key, r.creator)
			}
		}
	}

	for step := 0; step < 30; step++ {
		r := rows[rng.Intn(len(rows))]
		switch rng.Intn(8) {
		case 0: // a new row by a random creator, into the pool
			creator := creators[rng.Intn(len(creators))]
			tk := e.addAs(t, fmt.Sprintf("sr5 new %d", step), creator, nil)
			rows = append(rows, prow{key: tk.Key, creator: creator})
			e.move(t, tk.Key, "ready", "", "setup")
		case 1: // a backlog row into the pool (a row already past the start
			// role: the move is a legal refusal — skipped, not fatal)
			if e.task(t, r.key).Status == "backlog" {
				e.move(t, r.key, "ready", "", "setup")
			}
		case 2: // claim by a random live agent (a held claim is liveness;
			// it also makes the claimer busy for the reflex's idle law)
			e.claim(t, creators[rng.Intn(len(creators))])
		case 3: // patch the reviewer: a, b, the dead d, or the CREATOR —
			// naming the creator is refused (the patch door); naming d
			// arms the reflex.
			targets := []string{"a", "b", "d", "d", r.creator}
			target := targets[rng.Intn(len(targets))]
			st := e.task(t, r.key)
			_, err := e.core.PatchTask(e.ctx(), e.board, r.key,
				TaskPatch{Reviewer: &target}, &st.Version, "setup")
			if target == r.creator && err == nil {
				t.Fatalf("invariant 5 broken: the patch named the creator (%s) as reviewer of %s", r.creator, r.key)
			}
		case 4: // submit to review (the entry law may refuse — legal)
			st := e.task(t, r.key)
			if st.Status == "in_progress" {
				_, _ = e.core.MoveTask(e.ctx(), e.board, r.key, "review", "submit", &st.Version, st.Assignee)
			}
		case 5: // sweep: the dead-reviewer reflex re-picks (the LIA-806
			// path) — the re-pick must never name the creator
			if _, err := e.core.AttentionAll(e.ctx()); err != nil {
				t.Fatalf("sweep: %v", err)
			}
		case 6: // approve by a random live agent: the creator's own
			// approve on their review row is refused (the gate's creator
			// arm); another agent's (as the named reviewer) may pass.
			actor := creators[rng.Intn(len(creators))]
			_, err := e.core.Approve(e.ctx(), e.board, r.key, "lgtm", nil, actor)
			if actor == r.creator && err == nil {
				t.Fatalf("invariant 5 broken: %s self-approved their own row %s", actor, r.key)
			}
		case 7: // the create door (LIA-836 — the fifth naming surface):
			// a spec naming the creator as reviewer is refused at create
			// (FORBIDDEN) — the LIA-806 shape must not be fivable.
			creator := creators[rng.Intn(len(creators))]
			_, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
				Title: fmt.Sprintf("sr5 denied %d", step), Reviewer: creator,
			}, creator)
			if !isCode(err, model.CodeForbidden) {
				t.Fatalf("invariant 5 broken: create naming the creator (%s) got %v, want FORBIDDEN", creator, err)
			}
		}
		check(fmt.Sprintf("step %d", step))
		e.clock.advance(time.Duration(1+rng.Intn(10)) * time.Minute)
	}
	check("final")

	// The path under test must have been exercised: at least one
	// dead-reviewer re-pick fired (the reflex wrote its reviewer field).
	reflexes := 0
	for _, ev := range e.events(t, 0) {
		if ev.Kind != model.EventTaskPatched {
			continue
		}
		if m, ok := ev.Data.(map[string]any); ok {
			if s, _ := m["reflex"].(string); s == "reflex:dead-reviewer" {
				reflexes++
			}
		}
	}
	if reflexes == 0 {
		t.Fatalf("the walk never fired the dead-reviewer reflex: the re-pick side of invariant 5 is unpinned (change the seed)")
	}
}
