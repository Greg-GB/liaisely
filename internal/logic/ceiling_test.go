// SPDX-License-Identifier: AGPL-3.0-only

// ceiling_test.go — the attempt ceiling (M11, LIA-121,
// docs/llm-surfaces.md §4a): an un-doable row that flaps — claim,
// lapse, re-claim — forever becomes a human decision after N attempts.
//
// The law, pinned here:
//   - the counter is the task's claim-grant events in the durable log
//     (heartbeats and re-arms do not count);
//   - once the counter reaches the board's max_attempts, the NEXT claim
//     attempt — explicit or the loop's — force-blocks the row [ops] with
//     a reason naming the count, as a reflex move by the system actor;
//   - under the cap claims proceed; unset (0) is off;
//   - the count is monotonic WITHIN ITS EPOCH: an unblocked row keeps it
//     (the re-arm semantics — the human decision on a ceiling row is to
//     end it), and the operator's ceiling-reset verb starts the next
//     epoch (the human "resume" decision, LIA-449).
//
// The clock starts at 2026-01-01T12:00:00Z (the fake clock); the default
// 30m claim TTL lapses on a 31m advance, and the lazy reaper fires inside
// the next engine write — the lapse primitive below.
package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// ceilingWorkflow is W1 with the attempt ceiling set.
func ceilingWorkflow(max int) model.Workflow {
	wf := model.W1Default
	wf.Claim.MaxAttempts = max
	return wf
}

// mustClaim claims a specific task, failing the test on error or an
// unexpected held result.
func (e *env) mustClaim(t *testing.T, key, actor string) *model.Task {
	t.Helper()
	res, err := e.core.ClaimTask(e.ctx(), e.board, key, actor)
	if err != nil {
		t.Fatalf("claim %s (%s): %v", key, actor, err)
	}
	if res.Held {
		t.Fatalf("claim %s (%s): held=true, want a fresh claim", key, actor)
	}
	return res.Task
}

// lapse advances the clock past the claim TTL so the next write reaps the
// claim back to ready.
func (e *env) lapse(t *testing.T) {
	t.Helper()
	e.clock.advance(31 * time.Minute)
}

// forceBlocked checks the row is blocked [ops] with the count reason.
func (e *env) forceBlocked(t *testing.T, key string, wantReason string) *model.Task {
	t.Helper()
	task := e.task(t, key)
	if task.Status != "blocked" {
		t.Fatalf("row %s status = %s, want blocked", key, task.Status)
	}
	if task.BlockedReason == nil || *task.BlockedReason != wantReason {
		t.Fatalf("row %s reason = %v, want %q", key, task.BlockedReason, wantReason)
	}
	if task.BlockedStatus == nil || *task.BlockedStatus != "ready" {
		t.Fatalf("row %s blocked_status = %v, want ready", key, task.BlockedStatus)
	}
	hasOps := false
	for _, l := range task.Labels {
		if l == OpsLabel {
			hasOps = true
		}
	}
	if !hasOps {
		t.Fatalf("row %s labels = %v, want the [ops] label", key, task.Labels)
	}
	return task
}

// TestAttemptCeilingForceBlocks — the explicit path: a row that has
// accumulated max_attempts claim grants force-blocks on the next claim
// attempt; the heartbeat in between does not count; the force-block is a
// reflex task-moved by the system actor with the count reason.
func TestAttemptCeilingForceBlocks(t *testing.T) {
	e := newEnv(t, ceilingWorkflow(2))
	key := e.add(t, "the flapper", nil).Key
	e.move(t, key, "ready", "", "setup")

	// Attempt 1 — plus a heartbeat, which must not count as an attempt.
	if task := e.mustClaim(t, key, "a1"); task.Status != "in_progress" {
		t.Fatalf("claim 1: status = %s, want in_progress", task.Status)
	}
	res, err := e.core.ClaimTask(e.ctx(), e.board, key, "a1")
	if err != nil || !res.Held {
		t.Fatalf("heartbeat: err=%v held=%v, want held=true", err, res.Held)
	}
	e.lapse(t)

	// Attempt 2 — the reaper returns the row to ready inside this claim.
	if task := e.mustClaim(t, key, "a1"); task.Status != "in_progress" {
		t.Fatalf("claim 2: status = %s, want in_progress", task.Status)
	}
	e.lapse(t)

	// Attempt 3 — at the ceiling: the engine force-blocks the row and
	// returns its new state; the claim did not happen.
	since := e.lastSeq(t)
	res, err = e.core.ClaimTask(e.ctx(), e.board, key, "a1")
	if err != nil {
		t.Fatalf("claim 3: %v", err)
	}
	if res.Held {
		t.Fatalf("claim 3: held=true, want the force-blocked row")
	}
	want := "attempt ceiling: 2 claims on this row (max_attempts 2); force-blocked by the engine (autonomy §4a) — a human decision is required; the count is monotonic within its epoch: unblocking does not reset it (the operator's ceiling-reset verb starts a new one)"
	if res.Task.Status != "blocked" {
		t.Fatalf("claim 3: status = %s, want blocked", res.Task.Status)
	}
	e.forceBlocked(t, key, want)

	// The force-block is a reflex move by the system actor, with the
	// count reason as the note.
	found := false
	for _, ev := range e.events(t, since) {
		if ev.Kind == model.EventTaskMoved && ev.Actor == boardActor && ev.Task != nil && *ev.Task == key {
			found = true
			data, _ := ev.Data.(map[string]any)
			if data["reflex"] != boardActor || data["from"] != "ready" || data["to"] != "blocked" || data["note"] != want {
				t.Fatalf("force-block event = %v, want reflex=board ready→blocked with the count reason", ev.Data)
			}
		}
	}
	if !found {
		t.Fatalf("no %s task-moved event after the ceiling force-block", boardActor)
	}
}

// TestAttemptCeilingUnderCap — under the cap, claims proceed: the third
// claim of a max_attempts=3 board succeeds.
func TestAttemptCeilingUnderCap(t *testing.T) {
	e := newEnv(t, ceilingWorkflow(3))
	key := e.add(t, "under the cap", nil).Key
	e.move(t, key, "ready", "", "setup")

	for i := 1; i <= 3; i++ {
		if task := e.mustClaim(t, key, "a1"); task.Status != "in_progress" {
			t.Fatalf("claim %d: status = %s, want in_progress", i, task.Status)
		}
		if i < 3 {
			e.lapse(t)
		}
	}
}

// TestAttemptCeilingUnset — max_attempts unset (the default workflow) is
// off: repeated flapping never force-blocks.
func TestAttemptCeilingUnset(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "unbounded flapping", nil).Key
	e.move(t, key, "ready", "", "setup")

	for i := 1; i <= 4; i++ {
		if task := e.mustClaim(t, key, "a1"); task.Status != "in_progress" {
			t.Fatalf("claim %d: status = %s, want in_progress", i, task.Status)
		}
		if i < 4 {
			e.lapse(t)
		}
	}
}

// TestAttemptCeilingMonotonic — the pinned re-arm semantics: an unblocked
// (re-armed) row keeps its count WITHIN ITS EPOCH, so its next claim
// force-blocks again with the same count. (The epoch's end is the
// operator's ceiling-reset verb — TestAttemptCeilingReset.)
func TestAttemptCeilingMonotonic(t *testing.T) {
	e := newEnv(t, ceilingWorkflow(1))
	key := e.add(t, "the re-arm", nil).Key
	e.move(t, key, "ready", "", "setup")

	// Attempt 1, lapse, attempt 2 → force-block.
	e.mustClaim(t, key, "a1")
	e.lapse(t)
	res, err := e.core.ClaimTask(e.ctx(), e.board, key, "a1")
	if err != nil {
		t.Fatalf("claim 2: %v", err)
	}
	want := "attempt ceiling: 1 claims on this row (max_attempts 1); force-blocked by the engine (autonomy §4a) — a human decision is required; the count is monotonic within its epoch: unblocking does not reset it (the operator's ceiling-reset verb starts a new one)"
	e.forceBlocked(t, key, want)

	// The owner unblocks: the row returns to the open pool.
	v := e.task(t, key).Version
	if _, err := e.core.MoveTask(e.ctx(), e.board, key, "ready", "", &v, "owner"); err != nil {
		t.Fatalf("unblock: %v", err)
	}
	if task := e.task(t, key); task.Status != "ready" {
		t.Fatalf("after unblock: status = %s, want ready", task.Status)
	}

	// The re-armed row keeps its count: the next claim force-blocks
	// again, same reason.
	res, err = e.core.ClaimTask(e.ctx(), e.board, key, "a2")
	if err != nil {
		t.Fatalf("claim after re-arm: %v", err)
	}
	if res.Held || res.Task.Status != "blocked" {
		t.Fatalf("claim after re-arm: held=%v status=%s, want the force-blocked row", res.Held, res.Task.Status)
	}
	e.forceBlocked(t, key, want)
}

// TestAttemptCeilingLoopPath — the loop's claim: an at-ceiling candidate
// is force-blocked by the engine and the loop moves on to the next
// candidate, which is claimed.
func TestAttemptCeilingLoopPath(t *testing.T) {
	e := newEnv(t, ceilingWorkflow(1))
	a := e.add(t, "flap first", func(s *model.TaskSpec) { s.Priority = 3 }).Key
	e.move(t, a, "ready", "", "setup")
	b := e.add(t, "steady work", func(s *model.TaskSpec) { s.Priority = 2 }).Key
	e.move(t, b, "ready", "", "setup")

	// The flapper flaps once: claim + lapse.
	if task := e.mustClaim(t, a, "a1"); task.Status != "in_progress" {
		t.Fatalf("flapper claim: status = %s, want in_progress", task.Status)
	}
	e.lapse(t)

	// The loop claim: the engine force-blocks the at-ceiling flapper and
	// moves on to the next candidate.
	since := e.lastSeq(t)
	res, err := e.core.Claim(e.ctx(), e.board, "a1", "", nil)
	if err != nil {
		t.Fatalf("loop claim: %v", err)
	}
	if res.Task == nil || res.Task.Key != b {
		t.Fatalf("loop claimed %v, want %s (the flapper is force-blocked, not claimed)", res.Task, b)
	}
	want := "attempt ceiling: 1 claims on this row (max_attempts 1); force-blocked by the engine (autonomy §4a) — a human decision is required; the count is monotonic within its epoch: unblocking does not reset it (the operator's ceiling-reset verb starts a new one)"
	e.forceBlocked(t, a, want)

	// The reflex force-block and the next claim are both recorded.
	kinds := map[string]int{}
	for _, ev := range e.events(t, since) {
		kinds[string(ev.Kind)]++
	}
	if kinds[string(model.EventTaskMoved)] < 1 || kinds[string(model.EventClaimed)] != 1 {
		t.Fatalf("events after the loop claim = %v, want the reflex force-block and the claim of %s", kinds, b)
	}
}

// TestAttemptCeilingReset — the operator's ceiling-reset (LIA-449): the
// human "resume" decision. The reset is a durable ceiling-reset event
// (actor + required reason note) that starts a new counting epoch — a
// reset row is re-armed and claims again at a FRESH count, and the epoch
// law holds after the reset (the row ceilings again at the fresh count,
// not the accumulated one). The verb changes no status: the reset row
// stays blocked until the unblock re-arms it.
func TestAttemptCeilingReset(t *testing.T) {
	e := newEnv(t, ceilingWorkflow(1))
	key := e.add(t, "the resume", nil).Key
	e.move(t, key, "ready", "", "setup")

	// Flap to the ceiling: claim, lapse, claim → force-block.
	e.mustClaim(t, key, "a1")
	e.lapse(t)
	res, err := e.core.ClaimTask(e.ctx(), e.board, key, "a1")
	if err != nil {
		t.Fatalf("claim 2: %v", err)
	}
	if res.Held || res.Task.Status != "blocked" {
		t.Fatalf("claim 2: held=%v status=%s, want the force-blocked row", res.Held, res.Task.Status)
	}
	since := e.lastSeq(t)

	// The operator's resume: one ceiling-reset event, actor + reason.
	got, err := e.core.ResetAttemptCeiling(e.ctx(), e.board, key, "root-caused offline; retrying with the fix", "owner", model.CallerOperator)
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	// The verb changes no status: the row is still blocked (the re-arm is
	// the unblock verb's job).
	if got.Status != "blocked" {
		t.Fatalf("after reset: status = %s, want blocked (reset touches no status)", got.Status)
	}
	var resetEv *model.Event
	for _, ev := range e.events(t, since) {
		if ev.Kind == model.EventCeilingReset {
			resetEv = &ev
		}
	}
	if resetEv == nil {
		t.Fatalf("no ceiling-reset event after the reset")
	}
	if resetEv.Actor != "owner" || resetEv.Task == nil || *resetEv.Task != key {
		t.Fatalf("reset event = actor %s task %v, want owner on %s", resetEv.Actor, resetEv.Task, key)
	}
	data, _ := resetEv.Data.(map[string]any)
	if data["note"] != "root-caused offline; retrying with the fix" {
		t.Fatalf("reset event note = %v, want the reason", data["note"])
	}

	// The re-arm: the row returns to the open pool, and the next claim
	// succeeds — the fresh epoch counts zero.
	v := e.task(t, key).Version
	if _, err := e.core.MoveTask(e.ctx(), e.board, key, "ready", "", &v, "owner"); err != nil {
		t.Fatalf("unblock: %v", err)
	}
	if task := e.mustClaim(t, key, "a2"); task.Status != "in_progress" {
		t.Fatalf("claim after reset: status = %s, want in_progress", task.Status)
	}

	// The epoch law holds after the reset: flap the fresh epoch to the
	// ceiling and the row force-blocks again at the FRESH count (1), not
	// the accumulated 2.
	e.lapse(t)
	res, err = e.core.ClaimTask(e.ctx(), e.board, key, "a2")
	if err != nil {
		t.Fatalf("claim 3 (fresh epoch): %v", err)
	}
	if res.Held || res.Task.Status != "blocked" {
		t.Fatalf("claim 3: held=%v status=%s, want the force-blocked row", res.Held, res.Task.Status)
	}
	e.forceBlocked(t, key, "attempt ceiling: 1 claims on this row (max_attempts 1); force-blocked by the engine (autonomy §4a) — a human decision is required; the count is monotonic within its epoch: unblocking does not reset it (the operator's ceiling-reset verb starts a new one)")
}

// TestAttemptCeilingResetAgentRefused — the class law (the pre-end gate
// field's): an agent-class caller is refused with FORBIDDEN before any
// write — no event, no state change.
func TestAttemptCeilingResetAgentRefused(t *testing.T) {
	e := newEnv(t, ceilingWorkflow(2))
	key := e.add(t, "the refusal", nil).Key
	e.move(t, key, "ready", "", "setup")
	since := e.lastSeq(t)
	before := e.task(t, key).Version

	_, err := e.core.ResetAttemptCeiling(e.ctx(), e.board, key, "an agent trying to resume itself", "a1", model.CallerAgent)
	if e.code(t, err) != model.CodeForbidden {
		t.Fatalf("agent reset: code = %v, want FORBIDDEN", err)
	}
	if evs := e.events(t, since); len(evs) != 0 {
		t.Fatalf("refusal left %d events, want none (no trace but the refusal)", len(evs))
	}
	if got := e.task(t, key).Version; got != before {
		t.Fatalf("refused reset changed the task version %d → %d, want unchanged", before, got)
	}
}

// TestAttemptCeilingResetRequiresNote — the reset event carries the
// reason: an empty note is a BAD_REQUEST before any write, and the
// whitespace-only note is refused too (the event must carry a reason).
func TestAttemptCeilingResetRequiresNote(t *testing.T) {
	e := newEnv(t, ceilingWorkflow(2))
	key := e.add(t, "the reason", nil).Key
	e.move(t, key, "ready", "", "setup")
	since := e.lastSeq(t)

	for _, note := range []string{"", "   "} {
		_, err := e.core.ResetAttemptCeiling(e.ctx(), e.board, key, note, "owner", model.CallerOperator)
		if e.code(t, err) != model.CodeBadRequest {
			t.Fatalf("reset with note %q: code = %v, want BAD_REQUEST", note, err)
		}
	}
	if evs := e.events(t, since); len(evs) != 0 {
		t.Fatalf("refused notes left %d events, want none", len(evs))
	}
}

// TestAttemptCeilingResetUnknownTask — the named row must exist on the
// named board: unknown task → NOT_FOUND before any write.
func TestAttemptCeilingResetUnknownTask(t *testing.T) {
	e := newEnv(t, ceilingWorkflow(2))
	since := e.lastSeq(t)

	_, err := e.core.ResetAttemptCeiling(e.ctx(), e.board, "LIA-99999", "missing", "owner", model.CallerOperator)
	if e.code(t, err) != model.CodeNotFound {
		t.Fatalf("reset of unknown task: code = %v, want NOT_FOUND", err)
	}
	if evs := e.events(t, since); len(evs) != 0 {
		t.Fatalf("reset of unknown task left %d events, want none", len(evs))
	}
}
