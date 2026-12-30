// SPDX-License-Identifier: AGPL-3.0-only

// keyedclaim_test.go — the keyed-claim laws (a keyed claim
// never substitutes the held row; it heartbeats the NAMED row when it is
// the caller's own hold, or fails loudly through the move law's cap
// refusal) and the slot law (an awaiting-merge row is
// board-owned — it occupies no claim slot, and the claim transaction
// re-arms its stored expiry).
package logic

import (
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// mergeWaitSeed wires the awaiting-merge shape: actor claims key, the row
// carries a kind-"pr" artifact, the poller's open fact marks it, and the
// test advances the clock past the stored expiry (the mark stands). The
// returned time is the expiry the row stood past.
func mergeWaitSeed(t *testing.T, e *env, key string, actor string) {
	t.Helper()
	e.move(t, key, "ready", "", "s")
	if r, err := e.core.ClaimTask(e.ctx(), e.board, key, actor); err != nil || r.Task == nil || r.Task.Key != key {
		t.Fatalf("claim %s: %v %+v", key, err, r)
	}
	if _, err := e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "31"}}, actor); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	e.reportOpen(t, key, "31")
	if n := e.tick(t); n != 0 {
		t.Fatalf("nothing is expired yet, tick reaped %d", n)
	}
	if got := e.task(t, key); got.AwaitingMergeSince == nil {
		t.Fatalf("row should be marked: %+v", got)
	}
}

// The keyed core: a keyed claim under cap pressure fails LOUDLY —
// FORBIDDEN_TRANSITION naming the held row and the cap — and never
// returns the held row in place of the named one. The named row and the
// held row are both exactly as they were.
func TestKeyedClaimNeverSubstitutes(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ha := e.add(t, "held row", nil).Key
	heldB := e.add(t, "keyed row", nil).Key
	e.move(t, ha, "ready", "", "s")
	e.move(t, heldB, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != ha {
		t.Fatalf("claim: %+v", r)
	}
	beforeHeld := e.task(t, ha)
	beforeKeyed := e.task(t, heldB)

	_, err := e.core.ClaimTask(e.ctx(), e.board, heldB, "alice")
	ce, ok := model.As(err)
	if !ok || ce.Code != model.CodeForbiddenTransition {
		t.Fatalf("keyed claim at the cap must refuse FORBIDDEN_TRANSITION, got %v", err)
	}
	if !strings.Contains(ce.Message, ha) || !strings.Contains(ce.Message, "max_held=1") {
		t.Fatalf("refusal must name the held row and the cap, got: %s", ce.Message)
	}
	// The substitution is gone: the held row was NOT returned, and the
	// named row was not claimed (it stays ready, unassigned).
	e.unchanged(t, ha, beforeHeld)
	e.unchanged(t, heldB, beforeKeyed)
	if got := e.task(t, heldB); got.Status != "ready" || got.Assignee != "" {
		t.Fatalf("the named row must stay in the pool: %+v", got)
	}
}

// The keyed idempotence survives, on the named row alone: a keyed claim
// for the caller's OWN hold heartbeats it (held=true, TTL refreshed).
func TestKeyedClaimOwnHoldHeartbeats(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "own hold", nil).Key
	e.move(t, key, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != key {
		t.Fatalf("claim: %+v", r)
	}
	e.clock.advance(10 * time.Minute)
	r, err := e.core.ClaimTask(e.ctx(), e.board, key, "alice")
	if err != nil {
		t.Fatalf("keyed heartbeat: %v", err)
	}
	if !r.Held || r.Task == nil || r.Task.Key != key {
		t.Fatalf("keyed claim on own hold must heartbeat it: held=%v task=%+v", r.Held, r.Task)
	}
	want := e.clock.now.Add(30 * time.Minute)
	if r.Task.ClaimExpiresAt == nil || !r.Task.ClaimExpiresAt.Equal(want) {
		t.Fatalf("heartbeat must refresh the TTL: got %v want %v", r.Task.ClaimExpiresAt, want)
	}
}

// A keyed claim for a row that does not exist fails NOT_FOUND — it never
// falls back to the caller's held row (the old held-gate shape answered
// ANY keyed call, even a nonsense key).
func TestKeyedClaimNotFoundNoSubstitution(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "held row", nil).Key
	e.move(t, key, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != key {
		t.Fatalf("claim: %+v", r)
	}
	_, err := e.core.ClaimTask(e.ctx(), e.board, "T-9999", "alice")
	ce, ok := model.As(err)
	if !ok || ce.Code != model.CodeNotFound {
		t.Fatalf("nonsense key must refuse NOT_FOUND, got %v", err)
	}
}

// A keyed claim for a row in another role fails NOT_READY (naming the
// status) — it never substitutes the held row.
func TestKeyedClaimNotReadyNoSubstitution(t *testing.T) {
	e := newEnv(t, model.W1Default)
	held := e.add(t, "held row", nil).Key
	blocked := e.add(t, "blocked row", nil).Key
	e.move(t, held, "ready", "", "s")
	e.move(t, blocked, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != held {
		t.Fatalf("claim: %+v", r)
	}
	if _, err := e.core.MoveTask(e.ctx(), e.board, blocked, "blocked", "waiting on the owner", nil, "s"); err != nil {
		t.Fatalf("block: %v", err)
	}
	_, err := e.core.ClaimTask(e.ctx(), e.board, blocked, "alice")
	ce, ok := model.As(err)
	if !ok || ce.Code != model.CodeNotReady {
		t.Fatalf("a blocked row must refuse NOT_READY, got %v", err)
	}
	if !strings.Contains(ce.Message, "blocked") {
		t.Fatalf("the refusal must name the status, got: %s", ce.Message)
	}
}

// The slot law, keyed face: an agent holding a merge-wait row
// can claim new work — the keyed claim for a ready row goes through, the
// merge-wait row stands (mark intact) with its stored expiry RE-ARMED by
// the claim transaction.
func TestKeyedClaimSlotLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)
	x := e.add(t, "merge wait", nil).Key
	y := e.add(t, "new work", nil).Key
	e.move(t, y, "ready", "", "s")
	mergeWaitSeed(t, e, x, "alice")
	// Run the stored expiry out: the row stands on the mark alone.
	e.clock.advance(31 * time.Minute)
	if n := e.tick(t); n != 0 {
		t.Fatalf("exempt row must stand, tick reaped %d", n)
	}

	claimAt := e.clock.now
	r, err := e.core.ClaimTask(e.ctx(), e.board, y, "alice")
	if err != nil {
		t.Fatalf("keyed claim beside a merge-wait hold must go through: %v", err)
	}
	if r.Held || r.Task == nil || r.Task.Key != y {
		t.Fatalf("the keyed row must be claimed: held=%v task=%+v", r.Held, r.Task)
	}
	// The merge-wait row: mark intact, stored expiry re-armed.
	got := e.task(t, x)
	if got.AwaitingMergeSince == nil {
		t.Fatalf("the mark must stand through the claim: %+v", got)
	}
	// The re-arm is in the STORED expiry — the representation renders the
	// claim expiring-never while the mark stands.
	row, err := store.GetTaskByBoardKey(e.ctx(), e.core.db, e.board, x)
	if err != nil || row == nil {
		t.Fatalf("stored row: %v", err)
	}
	want := claimAt.Add(30 * time.Minute)
	if row.ClaimExpiresAt == nil || !row.ClaimExpiresAt.Equal(want) {
		t.Fatalf("the claim must re-arm the merge-wait row's stored expiry: got %v want %v", row.ClaimExpiresAt, want)
	}
}

// The slot law, explicit re-arm face: a keyed claim for the caller's OWN
// merge-wait row heartbeats it (held=true) — the stored expiry refreshes
// and the mark stands. This is the path an agent takes to re-assert the
// row it is parked on.
func TestKeyedClaimMergeWaitHeartbeat(t *testing.T) {
	e := newEnv(t, model.W1Default)
	x := e.add(t, "merge wait", nil).Key
	mergeWaitSeed(t, e, x, "alice")
	e.clock.advance(31 * time.Minute)
	if n := e.tick(t); n != 0 {
		t.Fatalf("exempt row must stand, tick reaped %d", n)
	}
	claimAt := e.clock.now
	r, err := e.core.ClaimTask(e.ctx(), e.board, x, "alice")
	if err != nil {
		t.Fatalf("keyed claim on own merge-wait row: %v", err)
	}
	if !r.Held || r.Task == nil || r.Task.Key != x {
		t.Fatalf("it must heartbeat the named merge-wait row: held=%v task=%+v", r.Held, r.Task)
	}
	got := e.task(t, x)
	if got.AwaitingMergeSince == nil {
		t.Fatalf("the mark must stand: %+v", got)
	}
	// The stored expiry is the re-armed one (the representation renders
	// it expiring-never while the mark stands).
	row, err := store.GetTaskByBoardKey(e.ctx(), e.core.db, e.board, x)
	if err != nil || row == nil {
		t.Fatalf("stored row: %v", err)
	}
	want := claimAt.Add(30 * time.Minute)
	if row.ClaimExpiresAt == nil || !row.ClaimExpiresAt.Equal(want) {
		t.Fatalf("the stored expiry must refresh: got %v want %v", row.ClaimExpiresAt, want)
	}
}

// The slot law, cap face: a merge-wait hold occupies no cap slot. With
// max_held=2, an agent holding a merge-wait row + one normal hold claims
// a second normal row; at the cap the refusal names the NORMAL holds
// only (the merge-wait row is board-owned, not a hold).
func TestKeyedClaimCapExcludesMergeWait(t *testing.T) {
	wf := model.W1Default
	wf.Claim.MaxHeld = 2
	e := newEnv(t, wf)
	x := e.add(t, "merge wait", nil).Key
	y := e.add(t, "normal hold", nil).Key
	z := e.add(t, "second hold", nil).Key
	w := e.add(t, "capped row", nil).Key
	e.move(t, y, "ready", "", "s")
	e.move(t, z, "ready", "", "s")
	e.move(t, w, "ready", "", "s")
	mergeWaitSeed(t, e, x, "alice")
	// The merge-wait row occupies no slot: y and z both go through.
	if _, err := e.core.ClaimTask(e.ctx(), e.board, y, "alice"); err != nil {
		t.Fatalf("claim y beside the merge-wait hold: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx(), e.board, z, "alice"); err != nil {
		t.Fatalf("claim z at the cap (merge-wait excluded): %v", err)
	}
	// Now at the cap with the NORMAL holds alone: the refusal names y and
	// z, and NOT x.
	_, err := e.core.ClaimTask(e.ctx(), e.board, w, "alice")
	ce, ok := model.As(err)
	if !ok || ce.Code != model.CodeForbiddenTransition {
		t.Fatalf("the third normal hold must refuse, got %v", err)
	}
	if !strings.Contains(ce.Message, y) || !strings.Contains(ce.Message, z) || !strings.Contains(ce.Message, "max_held=2") {
		t.Fatalf("refusal must name the normal holds and the cap, got: %s", ce.Message)
	}
	if strings.Contains(ce.Message, x) {
		t.Fatalf("the merge-wait row must not be named as a hold: %s", ce.Message)
	}
}

// The slot law, raw-move face: the cap choke point (planMove's
// ready→active case) excludes merge-wait holds — the raw move path takes
// the new row while the merge-wait row stands.
func TestRawMoveSlotLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)
	x := e.add(t, "merge wait", nil).Key
	y := e.add(t, "raw move", nil).Key
	e.move(t, y, "ready", "", "s")
	mergeWaitSeed(t, e, x, "alice")
	// The raw move (the path the cap binds): no substitution, no
	// held-gate — the cap check is the only hold law, and the merge-wait
	// row occupies no slot.
	if _, err := e.core.MoveTask(e.ctx(), e.board, y, "in_progress", "", nil, "alice"); err != nil {
		t.Fatalf("raw move beside a merge-wait hold must go through: %v", err)
	}
	if got := e.task(t, y); got.Status != "in_progress" || got.Assignee != "alice" {
		t.Fatalf("the raw move must land: %+v", got)
	}
	if got := e.task(t, x); got.AwaitingMergeSince == nil {
		t.Fatalf("the merge-wait mark must stand: %+v", got)
	}
}
