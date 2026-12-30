// SPDX-License-Identifier: AGPL-3.0-only

// property_keyedclaim_test.go — property pin for the keyed-claim laws
// (a keyed claim never substitutes the held row) and the slot
// law (an awaiting-merge row occupies no claim slot; the claim
// transaction re-arms its stored expiry). Verification convention 6
// (AGENTS.md): a seeded random walk over legal operations fails on any
// sequence that breaks the invariants
//
//	(1) KEYED LAW: a keyed claim's result always names the row it named —
//	    on success Task.Key == the named key; on failure no row is
//	    returned. A keyed claim never returns another row.
//	(2) POOL LAW: a pool claim never returns a merge-wait row (the
//	    held-check excludes marked rows; the ready pool holds no active
//	    row) — a marked row comes back only from a keyed claim that
//	    names it (its own-hold heartbeat, held=true).
//	(3) RE-ARM LAW: after a successful claim by an actor at time T, every
//	    active-status row assigned to the actor carries the stored
//	    expiry T + ttl (the heartbeat refresh, the new-claim stamp, and
//	    the re-arm all write the same value — the claim IS the
//	    liveness signal).
//
// The walk's clock advances in bounded jumps (the claim TTL's own scale),
// so the reaper's passes run inside the walk's transactions and the
// merge-wait corner (stored expiry past, mark standing) is reached
// naturally. Seeded (a fixed seed: a failure reproduces) and bounded
// (dozens of operations over a temp-dir store: the suite stays inside
// the bar's budget).
package logic

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// TestPropertyKeyedClaim pins the keyed-claim + slot laws on the whole
// reachable state the generator explores: a seeded walk of pool claims,
// keyed claims (including nonsense keys), releases, park/unpark churn,
// PR-fact reports that drive the merge-wait mark on and off, and bounded
// clock advances. Every claim is checked against (1)-(3) at its call
// site; the walk must observe both sides of every law (a keyed refusal
// at cap pressure, a keyed claim beside a merge-wait hold, a pool claim
// beside a merge-wait hold, a keyed heartbeat of a merge-wait row).
func TestPropertyKeyedClaim(t *testing.T) {
	const seed int64 = 1324001
	e := newEnv(t, model.W1Default)
	rng := rand.New(rand.NewSource(seed))
	wf := model.W1Default
	ttl := time.Duration(wf.Claim.TTLMin) * time.Minute

	for _, a := range []string{"setup", "alice", "bob"} {
		e.holdChannel(t, a)
	}

	// The anchor row: claimed by alice, carrying the pr artifact whose
	// fact drives the merge-wait mark through the walk.
	anchor := e.add(t, "anchor row", nil).Key
	e.move(t, anchor, "ready", "", "s")
	if r, err := e.core.ClaimTask(e.ctx(), e.board, anchor, "alice"); err != nil || r.Task == nil || r.Task.Key != anchor {
		t.Fatalf("claim anchor: %v %+v", err, r)
	}
	if _, err := e.patchArtifacts(t, anchor, []model.Artifact{{Kind: "pr", Ref: "5"}}, "alice"); err != nil {
		t.Fatalf("patch anchor artifact: %v", err)
	}
	reportFact := func(state string) {
		t.Helper()
		rep := model.PRFactReport{PR: "5", State: state}
		if state == model.PRStateMerged {
			ts := e.clock.now
			rep.MergedAt = &ts
			rep.MergeCommit = "deadbeef"
		}
		if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, anchor, rep); err != nil {
			t.Fatalf("report fact %s: %v", state, err)
		}
	}
	reportFact(model.PRStateOpen)
	if n := e.tick(t); n != 0 {
		t.Fatalf("nothing is expired yet, tick reaped %d", n)
	}
	if got := e.task(t, anchor); got.AwaitingMergeSince == nil {
		t.Fatalf("anchor must be marked before the walk: %+v", got)
	}

	// The work rows: ordinary ready rows for the claim churn.
	keys := []string{anchor}
	for i := 1; i <= 5; i++ {
		k := e.add(t, fmt.Sprintf("work row %d", i), nil).Key
		e.move(t, k, "ready", "", "s")
		keys = append(keys, k)
	}
	agents := []string{"alice", "bob"}

	// Observation counters — both sides of every law must be seen.
	var capRefusals, keyedSuccess, keyedMarked, slotKeyed, slotPool int

	// markedKeyOf returns the key of a merge-wait row the actor holds
	// (the slot law's precondition: the claim goes through BESIDE a
	// board-owned hold), or "" when the actor holds no marked row.
	markedKeyOf := func(actor string) string {
		rows, err := store.ActiveClaimedRows(e.ctx(), e.core.db, e.board, wf.Claim.To)
		if err != nil {
			t.Fatalf("active rows: %v", err)
		}
		for _, row := range rows {
			if row.Assignee == actor && row.AwaitingMergeSince != nil {
				return row.Key
			}
		}
		return ""
	}

	checkClaim := func(face, named, actor string, r *model.ClaimResult, err error, claimAt time.Time) {
		t.Helper()
		// (1) KEYED LAW: the result names the row the call named.
		if face == "keyed" {
			if err != nil {
				if ce, ok := model.As(err); ok && ce.Code == model.CodeForbiddenTransition {
					capRefusals++
				}
				return // a refusal returns no row — by construction
			}
			if r == nil || r.Task == nil || r.Task.Key != named {
				t.Fatalf("KEYED LAW broken: keyed claim for %s returned %+v (held=%v)", named, r, r != nil && r.Held)
			}
			keyedSuccess++
			if r.Task.AwaitingMergeSince != nil {
				if !r.Held {
					t.Fatalf("KEYED LAW broken: a merge-wait row came back held=%v (must be the own-hold heartbeat)", r.Held)
				}
				keyedMarked++
			}
		}
		// (2) POOL LAW: a pool claim never returns a merge-wait row.
		if face == "pool" {
			if err != nil {
				t.Fatalf("pool claim: %v", err)
			}
			if r == nil || r.Task == nil {
				return
			}
			if r.Task.AwaitingMergeSince != nil {
				t.Fatalf("POOL LAW broken: pool claim returned the merge-wait row %s", r.Task.Key)
			}
		}
		// (3) RE-ARM LAW: after a successful claim at T, every
		// active-status row the actor holds carries the stored expiry
		// T + ttl (heartbeat refresh, new-claim stamp, re-arm — the same
		// write). Read the STORED expiries: the representation renders a
		// marked row's claim expiring-never. The check runs even when
		// the claim returned no row (an empty pool still re-arms).
		if err != nil {
			return
		}
		rows, err := store.ActiveClaimedRows(e.ctx(), e.core.db, e.board, wf.Claim.To)
		if err != nil {
			t.Fatalf("active rows: %v", err)
		}
		for _, row := range rows {
			if row.Assignee != actor {
				continue
			}
			if row.ClaimExpiresAt == nil || !row.ClaimExpiresAt.Equal(claimAt.Add(ttl)) {
				t.Fatalf("RE-ARM LAW broken: actor %s, row %s (marked=%v): stored expiry %v, want %v",
					actor, row.Key, row.AwaitingMergeSince != nil, row.ClaimExpiresAt, claimAt.Add(ttl))
			}
		}
	}

	keyedClaim := func(actor, named string) {
		t.Helper()
		claimAt := e.clock.now
		marked := markedKeyOf(actor) // the slot law's precondition, read
		// BEFORE the claim (the claim transaction may clear it)
		r, err := e.core.ClaimTask(e.ctx(), e.board, named, actor)
		if err == nil && marked != "" && named != marked {
			slotKeyed++ // a keyed claim went through beside a merge-wait hold
		}
		checkClaim("keyed", named, actor, r, err, claimAt)
	}

	poolClaim := func(actor string) {
		t.Helper()
		claimAt := e.clock.now
		marked := markedKeyOf(actor)
		r, err := e.core.Claim(e.ctx(), e.board, actor, "", nil)
		if err == nil && marked != "" {
			slotPool++ // a pool claim went through beside a merge-wait hold
		}
		checkClaim("pool", "", actor, r, err, claimAt)
	}

	claimFace := func(face, actor string) {
		if face == "keyed" {
			named := keys[rng.Intn(len(keys))]
			if rng.Intn(8) == 0 {
				named = "T-9999" // the nonsense key: NOT_FOUND, never a substitution
			}
			keyedClaim(actor, named)
			return
		}
		poolClaim(actor)
	}

	for step := 0; step < 80; step++ {
		switch rng.Intn(9) {
		case 0, 1, 2: // a keyed claim
			claimFace("keyed", agents[rng.Intn(len(agents))])
		case 3: // a pool claim
			claimFace("pool", agents[rng.Intn(len(agents))])
		case 4: // release the actor's UNMARKED held row (frees the slot;
			// the marked one is board-owned — the walk's merge-wait
			// corner stands)
			actor := agents[rng.Intn(len(agents))]
			rows, err := store.ActiveClaimedRows(e.ctx(), e.core.db, e.board, "in_progress")
			if err != nil {
				t.Fatalf("active rows: %v", err)
			}
			for _, row := range rows {
				// The anchor is the walk's merge-wait fixture: the
				// release churn never takes it (the corner stands for
				// the slot-law observations).
				if row.Key == anchor {
					continue
				}
				// The read does not reap: a lapsed unmarked row is
				// reclaimed by the release's own transaction first, and
				// the release then refuses (can only release a held
				// task) — a legal outcome, so the walk skips the lapse
				// and releases a LIVE hold instead.
				lapsed := row.ClaimExpiresAt != nil && !row.ClaimExpiresAt.After(e.clock.now)
				if row.Assignee == actor && row.AwaitingMergeSince == nil && !lapsed {
					vv := row.Version
					if _, err := e.core.Release(e.ctx(), e.board, row.Key, "walk release", &vv, actor); err != nil {
						t.Fatalf("release %s: %v", row.Key, err)
					}
					break
				}
			}
		case 5: // park / unpark churn (the ready pool's shape moves)
			key := keys[rng.Intn(len(keys))]
			tk := e.task(t, key)
			switch tk.Status {
			case "ready":
				_, _ = e.core.MoveTask(e.ctx(), e.board, key, "blocked", fmt.Sprintf("walk park %d", step), nil, "setup")
			case "blocked":
				_, _ = e.core.MoveTask(e.ctx(), e.board, key, "ready", fmt.Sprintf("walk unpark %d", step), nil, "setup")
			}
		case 6: // the fact churn: the mark rides the fact (open marks, a
			// terminal fact clears, a later open re-marks — the sync is
			// bidirectional). Biased toward open: the merge-wait corner
			// is the walk's subject, and the terminal passes are the
			// churn that proves the re-mark.
			state := model.PRStateOpen
			if rng.Intn(3) == 0 {
				state = []string{model.PRStateMerged, model.PRStateClosed}[rng.Intn(2)]
			}
			reportFact(state)
			e.tick(t)
		case 7: // the clock runs — bounded at the TTL's own scale, so the
			// reaper's passes run inside the walk and the late-claim
			// corner (stored expiry past, mark standing) is reached
			e.clock.advance(time.Duration(1+rng.Intn(35)) * time.Minute)
		case 8: // the explicit re-arm: a keyed claim on the actor's OWN
			// merge-wait row — the heartbeat branch of the keyed law
			actor := agents[rng.Intn(len(agents))]
			if mk := markedKeyOf(actor); mk != "" {
				keyedClaim(actor, mk)
			}
		}
	}

	// Both sides of every law, observed.
	if capRefusals == 0 {
		t.Fatal("the walk never hit a cap refusal: the keyed law's loud-failure side is unpinned (change the seed)")
	}
	if keyedSuccess == 0 {
		t.Fatal("the walk never landed a keyed claim: the keyed law's success side is unpinned (change the seed)")
	}
	if keyedMarked == 0 {
		t.Fatal("the walk never heartbeated a merge-wait row by key: the explicit re-arm side is unpinned (change the seed)")
	}
	if slotKeyed == 0 {
		t.Fatal("the walk never made a keyed claim beside a merge-wait hold: the slot law is unpinned (change the seed)")
	}
	if slotPool == 0 {
		t.Fatal("the walk never made a pool claim beside a merge-wait hold: the slot law (pool face) is unpinned (change the seed)")
	}
}
