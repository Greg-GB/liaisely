// SPDX-License-Identifier: AGPL-3.0-only

// waitingmerge_test.go — the claim-TTL exemption for merge-waiting rows
// (M12, LIA-218, docs/llm-surfaces.md §5): an active-status row whose
// kind "pr" artifact's poller fact observes the open state does not lapse
// to ready when its claim TTL runs out. The exemption ends when the fact
// goes terminal (or the row leaves the active role), and the normal TTL
// applies again from the STORED expiry — a claim that already ran out
// while exempt lapses on the next sweep; one that has time left keeps it.
//
// The sync is LAZY, at the reap points (every board write transaction,
// the 60 s server-mode tick): the fact-report path does not touch the
// task (the LIA-60 law: a report never mutates the task), so these tests
// drive the mark with tick() — the same ReapAll the server-mode clock
// runs.
package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// reportOpen reports the poller's open-state observation for the row's PR.
// It does NOT set the mark (the report never mutates the task); the mark
// follows at the next reap point (tick).
func (e *env) reportOpen(t *testing.T, key, pr string) {
	t.Helper()
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, key,
		model.PRFactReport{PR: pr, State: model.PRStateOpen}); err != nil {
		t.Fatalf("report open fact (%s, pr %s): %v", key, pr, err)
	}
}

// tick drives the server-mode reap tick — the universal lazy point: the
// awaiting-merge sync runs at its start. Returns the reap count.
func (e *env) tick(t *testing.T) int {
	t.Helper()
	n, err := e.core.ReapAll(e.ctx())
	if err != nil {
		t.Fatalf("reap tick: %v", err)
	}
	return n
}

// Acceptance 1: an in_progress row carrying an open-PR artifact survives
// its claim TTL. The mark is set at the next reap point after the fact
// (lazy sync), the representation shows claim_expires_at null plus the
// mark, the reaper skips the row, and the event log records the
// exemption (actor board).
func TestAwaitingMergeSurvivesTTL(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "merge wait", nil).Key
	e.move(t, key, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != key {
		t.Fatalf("claim: %+v", r)
	}
	seq0 := e.lastSeq(t)
	if _, err := e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "7"}}, "alice"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	e.reportOpen(t, key, "7")

	// The next reap point sets the mark (lazy sync; the report itself
	// does not touch the task)...
	if n := e.tick(t); n != 0 {
		t.Fatalf("nothing is expired yet, tick reaped %d", n)
	}
	if got := e.task(t, key); got.AwaitingMergeSince == nil {
		t.Fatal("the tick must have set the mark")
	}

	// ...and the claim TTL (30 min) then runs out: the row must STAND.
	e.clock.advance(31 * time.Minute)
	if n := e.tick(t); n != 0 {
		t.Fatalf("exempt row must stand, tick reaped %d", n)
	}
	got := e.task(t, key)
	if got.Status != "in_progress" || got.Assignee != "alice" {
		t.Fatalf("exempt row must stay held: status=%s assignee=%q", got.Status, got.Assignee)
	}
	if got.ClaimExpiresAt != nil {
		t.Fatalf("exempt row renders claim_expires_at null, got %v", *got.ClaimExpiresAt)
	}
	evs := e.events(t, seq0)
	var exempted *model.Event
	for i := range evs {
		if evs[i].Kind == model.EventClaimExempted {
			exempted = &evs[i]
		}
	}
	if exempted == nil {
		t.Fatalf("no claim-exempted event: %+v", evs)
	}
	if exempted.Actor != boardActor {
		t.Fatalf("exemption actor = %q, want %q", exempted.Actor, boardActor)
	}
}

// A row without an open-PR artifact lapses exactly as before (the
// exemption is the PR, not the wait): the TTL runs out, the claim
// returns to the pool, and the mark is never set.
func TestTTLUnaffectedWithoutPRArtifact(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "plain work", nil).Key
	e.move(t, key, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != key {
		t.Fatalf("claim: %+v", r)
	}
	e.clock.advance(31 * time.Minute)
	if n := e.tick(t); n != 1 {
		t.Fatalf("reap count = %d, want 1", n)
	}
	got := e.task(t, key)
	if got.Status != "ready" || got.Assignee != "" {
		t.Fatalf("row must return to the pool: status=%s assignee=%q", got.Status, got.Assignee)
	}
	if got.AwaitingMergeSince != nil {
		t.Fatalf("unmarked row must never carry the mark: %v", *got.AwaitingMergeSince)
	}
}

// The exemption ends when the fact goes terminal — and a claim that
// already ran out while exempt lapses on the NEXT sweep, from its stored
// (original) expiry. The stored expiry is never nulled: the merge does
// not re-arm the TTL, it ends the pause. (Lazy sync: the merge report
// itself does not clear the mark; the next reap pass clears it AND, in
// the same pass, reaps the already-expired claim.)
func TestAwaitingMergeEndsOnTerminalFact(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "merged under the nose", nil).Key
	e.move(t, key, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != key {
		t.Fatalf("claim: %+v", r)
	}
	if _, err := e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "8"}}, "alice"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	e.reportOpen(t, key, "8")
	if n := e.tick(t); n != 0 {
		t.Fatalf("nothing is expired yet, tick reaped %d", n)
	}
	if got := e.task(t, key); got.AwaitingMergeSince == nil {
		t.Fatal("row should be marked before the merge")
	}

	// The TTL runs out while exempt: the row stands...
	e.clock.advance(31 * time.Minute)
	if n := e.tick(t); n != 0 {
		t.Fatalf("exempt row must stand, tick reaped %d", n)
	}
	seq0 := e.lastSeq(t)

	// ...until the poller observes the merge. The report does not touch
	// the task (LIA-60 law); the NEXT reap pass clears the mark
	// (claim-exemption-ended, actor board) and, in the same pass, the
	// stored expiry — already past — applies at once.
	ts := e.clock.now
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, key,
		model.PRFactReport{PR: "8", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "c1"}); err != nil {
		t.Fatalf("report merged fact: %v", err)
	}
	if n := e.tick(t); n != 1 {
		t.Fatalf("the expired claim must lapse on the pass after the merge, tick reaped %d", n)
	}
	got := e.task(t, key)
	if got.Status != "ready" || got.Assignee != "" {
		t.Fatalf("row must be back in the pool: status=%s assignee=%q", got.Status, got.Assignee)
	}
	if got.AwaitingMergeSince != nil {
		t.Fatalf("mark must clear on the terminal fact: %v", *got.AwaitingMergeSince)
	}
	evs := e.events(t, seq0)
	var ended, expired *model.Event
	for i := range evs {
		switch evs[i].Kind {
		case model.EventClaimExemptionEnded:
			ended = &evs[i]
		case model.EventClaimExpired:
			expired = &evs[i]
		}
	}
	if ended == nil || ended.Actor != boardActor {
		t.Fatalf("want claim-exemption-ended (board) after the merge, got: %+v", evs)
	}
	if expired == nil {
		t.Fatalf("want claim-expired after the exemption ended, got: %+v", evs)
	}
}

// A merge BEFORE the TTL runs out ends the exemption without lapsing the
// claim: the remaining TTL continues from the ORIGINAL expiry (the stored
// value, not a fresh one), and the row lapses only when that value is
// reached.
func TestAwaitingMergeEndsBeforeExpiry(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "quick merge", nil).Key
	e.move(t, key, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != key {
		t.Fatalf("claim: %+v", r)
	}
	if _, err := e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "9"}}, "alice"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	e.reportOpen(t, key, "9")
	claimStart := e.clock.now
	if n := e.tick(t); n != 0 {
		t.Fatalf("nothing is expired yet, tick reaped %d", n)
	}

	// Ten minutes in: the TTL has 20 minutes left when the merge lands.
	e.clock.advance(10 * time.Minute)
	ts := e.clock.now
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, key,
		model.PRFactReport{PR: "9", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "c1"}); err != nil {
		t.Fatalf("report merged fact: %v", err)
	}

	// The next reap pass clears the mark; the claim is not yet expired:
	// the row is held again, unmarked, on its remaining (original) TTL.
	e.clock.advance(10 * time.Minute)
	if n := e.tick(t); n != 0 {
		t.Fatalf("claim is not yet expired, tick reaped %d", n)
	}
	got := e.task(t, key)
	if got.AwaitingMergeSince != nil {
		t.Fatalf("mark must clear on the terminal fact: %v", *got.AwaitingMergeSince)
	}
	if got.ClaimExpiresAt == nil || !got.ClaimExpiresAt.Equal(claimStart.Add(30*time.Minute)) {
		t.Fatalf("claim must keep its ORIGINAL expiry, got %v want %v", got.ClaimExpiresAt, claimStart.Add(30*time.Minute))
	}
	if got.Status != "in_progress" || got.Assignee != "alice" {
		t.Fatalf("row must stay held until the original expiry: status=%s assignee=%q", got.Status, got.Assignee)
	}

	// Past the original expiry: it lapses.
	e.clock.advance(11 * time.Minute)
	if n := e.tick(t); n != 1 {
		t.Fatalf("claim must lapse at its original expiry, tick reaped %d", n)
	}
	if got := e.task(t, key); got.Status != "ready" {
		t.Fatalf("row must be back in the pool: %+v", got)
	}
}

// Patching the PR artifact off ends the exemption at the NEXT reap point
// (the sync runs at the top of the patch's write transaction — BEFORE
// the patch lands — so the mark lags the patch by one pass; any write
// transaction on the board, or the 60 s tick, clears it). The safety
// property is that the clear and the reap decision happen in the SAME
// pass: the sync runs before the reap's skip check, so a lapsed,
// unwaiting row is reaped even on the pass that clears its mark.
func TestAwaitingMergeEndsOnArtifactPatchOff(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "pr went away", nil).Key
	e.move(t, key, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != key {
		t.Fatalf("claim: %+v", r)
	}
	if _, err := e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "12"}}, "alice"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	e.reportOpen(t, key, "12")
	if n := e.tick(t); n != 0 {
		t.Fatalf("nothing is expired yet, tick reaped %d", n)
	}
	if got := e.task(t, key); got.AwaitingMergeSince == nil {
		t.Fatal("row should be marked before the artifact is patched off")
	}
	if _, err := e.patchArtifacts(t, key, []model.Artifact{}, "alice"); err != nil {
		t.Fatalf("patch artifacts off: %v", err)
	}
	// The patch's own sync ran before the patch landed: the mark still
	// stands here. The next reap point clears it...
	if got := e.task(t, key); got.AwaitingMergeSince == nil {
		t.Fatal("the mark must lag the patch by one pass")
	}
	if n := e.tick(t); n != 0 {
		t.Fatalf("claim is not yet expired, tick reaped %d", n)
	}
	if got := e.task(t, key); got.AwaitingMergeSince != nil {
		t.Fatalf("mark must clear on the next sync point: %v", *got.AwaitingMergeSince)
	}
	// The claim is back on its normal TTL: after expiry the row lapses
	// on the pass that sees the unmarked row.
	e.clock.advance(31 * time.Minute)
	if n := e.tick(t); n != 1 {
		t.Fatalf("claim must run its normal TTL again, tick reaped %d", n)
	}
	if got := e.task(t, key); got.Status != "ready" {
		t.Fatalf("row must be back in the pool: %+v", got)
	}
}

// A late claim landing AFTER the stored expiry (the agent was busy) must
// still stand the merge-wait row AND leave the agent able to take new
// work: the slot law — the merge-wait row occupies no claim
// slot, so the late claim takes the other ready task, and the claim
// transaction RE-ARMS the merge-wait row's stored expiry (the claim IS
// the liveness signal). The re-arm is what keeps the close-flow
// guarantee: when the merge lands and the mark clears, the row lapses at
// the re-armed expiry, not the original one — the agent can close it on
// the merged wake.
func TestAwaitingMergeLateHeartbeat(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "late heartbeat", nil).Key
	other := e.add(t, "other work", nil).Key
	e.move(t, key, "ready", "", "s")
	e.move(t, other, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != key {
		t.Fatalf("claim: %+v", r)
	}
	if _, err := e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "14"}}, "alice"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	e.reportOpen(t, key, "14")
	if n := e.tick(t); n != 0 {
		t.Fatalf("nothing is expired yet, tick reaped %d", n)
	}
	if got := e.task(t, key); got.AwaitingMergeSince == nil {
		t.Fatal("row should be marked before the expiry")
	}

	// The TTL runs out; the row stands (exempt)...
	e.clock.advance(31 * time.Minute)
	if n := e.tick(t); n != 0 {
		t.Fatalf("exempt row must stand, tick reaped %d", n)
	}
	// ...and the LATE claim (after the stored expiry) takes the OTHER
	// ready task — the merge-wait row occupies no slot (the slot law), so it
	// never answers a claim.
	r := e.claim(t, "alice")
	if r.Held || r.Task == nil || r.Task.Key != other {
		t.Fatalf("late claim must take the other ready task: held=%v key=%v", r.Held, r.Task)
	}
	// Free the late-claimed row so the test's tail pins the merge-wait
	// row alone (a second live hold would lapse beside it and muddy the
	// reap count).
	if _, err := e.core.Release(e.ctx(), e.board, other, "test tail — release the late-claimed row", nil, "alice"); err != nil {
		t.Fatalf("release other: %v", err)
	}
	// The mark still stands (the fact is still open), so the
	// representation renders the expiry null — the re-arm is in the
	// STORED expiry. Prove it behaviorally: the merge lands, the mark
	// clears on the next pass, and the row then lapses at the RE-ARMED
	// expiry (claim + 30 min), not the original one (already past).
	heartbeat := e.clock.now
	ts := heartbeat
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, key,
		model.PRFactReport{PR: "14", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "c1"}); err != nil {
		t.Fatalf("report merged fact: %v", err)
	}
	if n := e.tick(t); n != 0 {
		t.Fatalf("re-armed expiry is in the future, tick reaped %d", n)
	}
	got := e.task(t, key)
	if got.AwaitingMergeSince != nil {
		t.Fatalf("mark must clear on the terminal fact: %v", *got.AwaitingMergeSince)
	}
	if got.ClaimExpiresAt == nil || !got.ClaimExpiresAt.Equal(heartbeat.Add(30*time.Minute)) {
		t.Fatalf("heartbeat must re-arm the stored expiry: got %v want %v", got.ClaimExpiresAt, heartbeat.Add(30*time.Minute))
	}

	// Past the re-armed expiry (heartbeat + 30 min): it lapses. The
	// original expiry (claim + 30 min) is already past — the row stood
	// on the re-arm, and lapses here, not before.
	e.clock.advance(31 * time.Minute)
	if n := e.tick(t); n != 1 {
		t.Fatalf("claim must lapse at the re-armed expiry, tick reaped %d", n)
	}
	if got := e.task(t, key); got.Status != "ready" {
		t.Fatalf("row must be back in the pool: %+v", got)
	}
}

// The exemption is a claim-TTL matter: only an active-status row WITH a
// claim and an open-PR fact is marked. A ready row (no claim to lapse)
// with an open-PR fact is never marked.
func TestAwaitingMergePredicate(t *testing.T) {
	e := newEnv(t, model.W1Default)
	// Active + open-PR artifact + the poller's open fact: the marking case.
	k1 := e.add(t, "predicate in", nil).Key
	e.move(t, k1, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != k1 {
		t.Fatalf("claim: %+v", r)
	}
	if _, err := e.patchArtifacts(t, k1, []model.Artifact{{Kind: "pr", Ref: "21"}}, "alice"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	e.reportOpen(t, k1, "21")
	if n := e.tick(t); n != 0 {
		t.Fatalf("nothing is expired yet, tick reaped %d", n)
	}
	if got := e.task(t, k1); got.AwaitingMergeSince == nil {
		t.Fatalf("active row with an open-PR fact must be marked: %+v", got)
	}

	// Ready (no claim) with an open-PR fact: the pool is not a hold —
	// never marked. A ready row cannot carry a fresh artifact (the
	// patch is assignee-gated), so the row is claimed, marked by the
	// open fact, and RELEASED: the release is the active→ready move and
	// its mark-clear rule fires in the same pass (the release's own sync
	// marks it first, still active — then the move clears it).
	k2 := e.add(t, "predicate pool", nil).Key
	e.move(t, k2, "ready", "", "s")
	if r, err := e.core.ClaimTask(e.ctx(), e.board, k2, "bob"); err != nil || r.Task == nil || r.Task.Key != k2 {
		t.Fatalf("claim k2: %+v", r)
	}
	if _, err := e.patchArtifacts(t, k2, []model.Artifact{{Kind: "pr", Ref: "22"}}, "bob"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	e.reportOpen(t, k2, "22")
	if _, err := e.core.Release(e.ctx(), e.board, k2, "", nil, "bob"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got := e.task(t, k2); got.AwaitingMergeSince != nil {
		t.Fatalf("a ready row must never carry the mark: %+v", got)
	}
}

// LIA-527 — a write must not conflict against its own sync pass. The
// awaiting-merge sync is LAZY at the reap points; the fact-report path
// does not run it (the LIA-60 law). In a quiet environment (no tick, no
// other writes), the assignee's next patch on the row that just got its
// fact reported carries the board's own sync pass: the mark set
// in-transaction used to bump the row's version before the ifVersion
// check, the check failed, and the rollback erased the mark — every
// attempt conflicted again (the livelock observed live during the
// LIA-521 fixture build). The write is now validated against the
// pre-reap version and the side effect rides on top of it.
func TestPatchOwnSyncPassNoSelfConflict(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "quiet livelock", nil).Key
	e.move(t, key, "ready", "", "s")
	if r := e.claim(t, "alice"); r.Task == nil || r.Task.Key != key {
		t.Fatalf("claim: %+v", r)
	}
	if _, err := e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "7"}}, "alice"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	// The fact lands; the mark follows only at a reap point — and the
	// report never mutates the task, so the caller's version stands.
	e.reportOpen(t, key, "7")
	pre := e.task(t, key).Version

	// Quiet environment: the next patch's own sync pass sets the mark
	// in-transaction. The write must not conflict against its own side
	// effect (the LIA-521 livelock).
	p := 3
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Priority: &p}, &pre, "alice"); err != nil {
		t.Fatalf("patch must not conflict against its own sync pass: %v", err)
	}
	got := e.task(t, key)
	if got.AwaitingMergeSince == nil {
		t.Fatalf("the sync's mark must ride the write: %+v", got)
	}
	if got.Priority != 3 {
		t.Fatalf("patch must apply on top of the side effect: %+v", got)
	}

	// Convergence: a second patch (the mark is committed, the sync is
	// idempotent) succeeds against the fresh version.
	q := 2
	v := got.Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Priority: &q}, &v, "alice"); err != nil {
		t.Fatalf("second patch must converge: %v", err)
	}

	// The plain conflict still stands: a stale ifVersion that matches
	// neither the pre- nor the post-reap version is refused.
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Priority: &q}, &pre, "alice"); err == nil {
		t.Fatal("stale ifVersion must still conflict")
	}
}
