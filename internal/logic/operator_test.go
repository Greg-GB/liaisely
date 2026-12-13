// SPDX-License-Identifier: AGPL-3.0-only

// operator_test.go — LIA-282 deterministic pins: the operator (human)
// token kind. The operator is authority, not a worker: it moves any row to
// any status (forced transitions, the workflow graph skipped), sets the
// assignee-scoped declarations (artifacts, paths) on any row, and stands
// over the review gate — while claiming is refused to it, it takes no part
// in liveness, and the evidence laws (note gates, terminal-is-final,
// start-is-an-entry) still bind it.
package logic

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// seedOperator mints an operator-kind token for the named principal. The
// logic layer keys the operator law off the agent row's kind column, so the
// token seed (hash-stored, kind-stored) is the seam the tests drive.
func seedOperator(t *testing.T, e *env, name string) {
	t.Helper()
	if _, err := store.SetAgentToken(e.ctx(), e.core.db, name, string(model.AgentKindOperator), "tok-"+name, e.clock.Now()); err != nil {
		t.Fatalf("seed operator %s: %v", name, err)
	}
}

// The LIA-233 case: a worker's row stuck in blocked — the operator forces
// it to done with the evidence note. The assignee is kept (the owner's act,
// not a re-claim), and the audit event carries the operator's name and the
// forced mark, exactly once.
func TestLIA282OperatorForcedMove(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedOperator(t, e, "boss")
	key := e.add(t, "stuck row", nil).Key
	e.move(t, key, "ready", "", "alice")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, "alice"); err != nil {
		t.Fatalf("alice claim: %v", err)
	}
	e.move(t, key, "blocked", "waiting on ops", "alice")

	before := e.lastSeq(t)
	out, err := e.core.MoveTask(e.ctx(), e.board, key, "done", "ops completed (operator)", nil, "boss")
	if err != nil {
		t.Fatalf("operator forced blocked->done: %v", err)
	}
	if out.Status != "done" || out.Assignee != "alice" {
		t.Fatalf("forced move lands done and keeps the assignee, got %+v", out)
	}
	evs := e.events(t, before)
	// The forced move writes the task-moved (the operator's act) plus the
	// delivery outcome for the terminal rung's target (the assignee, who
	// holds a channel — Ch 1+3, LIA-755).
	if len(evs) != 2 {
		t.Fatalf("the forced move writes the move + the delivery record, got %d: %+v", len(evs), evs)
	}
	ev := evs[0]
	if ev.Kind != model.EventTaskMoved || ev.Actor != "boss" {
		t.Fatalf("event kind/actor = %q/%q, want task-moved/boss: %+v", ev.Kind, ev.Actor, ev)
	}
	if ev.Task == nil || *ev.Task != key {
		t.Fatalf("event must point at the task: %+v", ev)
	}
	d, ok := ev.Data.(map[string]any)
	if !ok {
		t.Fatalf("event data is not an object: %T", ev.Data)
	}
	if d["forced"] != true || d["from"] != "blocked" || d["to"] != "done" || d["note"] != "ops completed (operator)" {
		t.Fatalf("forced event data = %v", d)
	}
}

// The evidence laws bind the operator too: the note gates are kept, not
// bypassed — the evidence record is the point of the gates.
func TestLIA282OperatorNoteGates(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedOperator(t, e, "boss")
	// done is RequiresNote: no evidence note, refused.
	key := e.add(t, "noted", nil).Key
	e.move(t, key, "ready", "", "alice")
	if code := e.mustMove(t, key, "done", "", "boss"); code != model.CodeNoteRequired {
		t.Fatalf("operator ready->done without note: %q, want NOTE_REQUIRED", code)
	}
	// blocked needs its reason, on a claimed row.
	key2 := e.add(t, "reasoned", nil).Key
	e.move(t, key2, "ready", "", "bob")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key2, "bob"); err != nil {
		t.Fatalf("bob claim: %v", err)
	}
	if code := e.mustMove(t, key2, "blocked", "", "boss"); code != model.CodeNoteRequired {
		t.Fatalf("operator in_progress->blocked without reason: %q, want NOTE_REQUIRED", code)
	}
}

// The forced law is not "anything at all": terminal is final, start is an
// entry, a same-status move is the assignee's heartbeat act, and the active
// role is held — a forced entry to it needs an existing assignee.
func TestLIA282OperatorForbiddenTransitions(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedOperator(t, e, "boss")

	// Terminal is final (checked above the forced branch, like for everyone).
	key := e.add(t, "terminal", nil).Key
	e.move(t, key, "done", "shipped", "alice")
	if code := e.mustMove(t, key, "ready", "re-open", "boss"); code != model.CodeForbiddenTransition {
		t.Fatalf("operator done->ready: %q, want FORBIDDEN_TRANSITION", code)
	}

	// Start is an entry: nothing enters it.
	key2 := e.add(t, "start entry", nil).Key
	e.move(t, key2, "ready", "", "alice")
	if code := e.mustMove(t, key2, "backlog", "undo", "boss"); code != model.CodeForbiddenTransition {
		t.Fatalf("operator ready->backlog: %q, want FORBIDDEN_TRANSITION", code)
	}

	// Same-status is the assignee's heartbeat: the operator has no claim to
	// refresh, so a no-move is a refusal.
	key3 := e.add(t, "held", nil).Key
	e.move(t, key3, "ready", "", "alice")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key3, "alice"); err != nil {
		t.Fatalf("alice claim: %v", err)
	}
	if code := e.mustMove(t, key3, "in_progress", "no-op", "boss"); code != model.CodeForbiddenTransition {
		t.Fatalf("operator same-status: %q, want FORBIDDEN_TRANSITION", code)
	}

	// The active role is held: forced entry on an unassigned row is refused
	// (the operator cannot create a claim).
	key4 := e.add(t, "unassigned active", nil).Key
	e.move(t, key4, "ready", "", "alice")
	if code := e.mustMove(t, key4, "in_progress", "", "boss"); code != model.CodeForbiddenTransition {
		t.Fatalf("operator ready->in_progress on an unassigned row: %q, want FORBIDDEN_TRANSITION", code)
	}
}

// Claim bookkeeping for forced entries and exits: a forced entry to the
// held role keeps the row's existing assignee and re-arms the TTL; a forced
// entry to the open pool clears both; leaving blocked clears the block
// state; and the operator acts on unassigned rows freely (ready->cancelled
// is a plain forced move).
func TestLIA282OperatorClaimBookkeeping(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedOperator(t, e, "boss")
	key := e.add(t, "bookkeeping", nil).Key
	e.move(t, key, "ready", "", "alice")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, "alice"); err != nil {
		t.Fatalf("alice claim: %v", err)
	}
	e.move(t, key, "blocked", "waiting", "alice")

	// Forced entry to the held role: assignee kept, TTL re-armed (30 min).
	now := e.clock.Now()
	out, err := e.core.MoveTask(e.ctx(), e.board, key, "in_progress", "", nil, "boss")
	if err != nil {
		t.Fatalf("operator forced blocked->in_progress: %v", err)
	}
	if out.Assignee != "alice" || out.ClaimExpiresAt == nil {
		t.Fatalf("forced active entry keeps the assignee and re-arms the TTL: %+v", out)
	}
	if want := now.Add(30 * time.Minute); !out.ClaimExpiresAt.Equal(want) {
		t.Fatalf("re-armed TTL = %v, want %v", *out.ClaimExpiresAt, want)
	}
	if fresh := e.task(t, key); fresh.BlockedStatus != nil || fresh.BlockedReason != nil {
		t.Fatalf("leaving blocked must clear the block state: %+v", fresh)
	}

	// Forced entry to the open pool: both cleared.
	out, err = e.core.MoveTask(e.ctx(), e.board, key, "ready", "", nil, "boss")
	if err != nil {
		t.Fatalf("operator forced in_progress->ready: %v", err)
	}
	if out.Assignee != "" || out.ClaimExpiresAt != nil {
		t.Fatalf("ready entry clears assignee and TTL: %+v", out)
	}

	// Unassigned rows act freely.
	key2 := e.add(t, "unassigned end", nil).Key
	e.move(t, key2, "ready", "", "alice")
	out, err = e.core.MoveTask(e.ctx(), e.board, key2, "cancelled", "", nil, "boss")
	if err != nil {
		t.Fatalf("operator ready->cancelled on an unassigned row: %v", err)
	}
	if out.Status != "cancelled" {
		t.Fatalf("cancelled move: %+v", out)
	}
}

// The operator sets the assignee-scoped declarations (artifacts, paths) on
// any row — the owner's record of a dead assignee's work — where a stranger
// gets NOT_ASSIGNEE (the U-law pin, unchanged). Labels are a plain field on
// the same patch. A status patch rides the same forced law, with the audit
// mark on the task-moved event.
func TestLIA282OperatorPatch(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedOperator(t, e, "boss")
	arts := []model.Artifact{{Kind: "pr", Ref: "176", URL: "https://github.com/example/repo/pull/176"}}
	paths := []string{"internal/logic/*"}
	labels := []string{"ops"}

	// Unclaimed row: a stranger may not declare; the operator may.
	key := e.add(t, "unclaimed", nil).Key
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Artifacts: &arts, Paths: &paths, Labels: &labels}, &v, "carol"); err == nil {
		t.Fatal("stranger patch on an unclaimed row must be NOT_ASSIGNEE")
	} else if code := e.code(t, err); code != model.CodeNotAssignee {
		t.Fatalf("stranger patch code = %q, want NOT_ASSIGNEE", code)
	}
	// The refusal left the row untouched (the U-law: no partial write).
	if fresh := e.task(t, key); len(fresh.Artifacts) != 0 || len(fresh.Paths) != 0 {
		t.Fatalf("refused patch must leave the row untouched: %+v", fresh)
	}
	v = e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Artifacts: &arts, Paths: &paths, Labels: &labels}, &v, "boss"); err != nil {
		t.Fatalf("operator patch on an unclaimed row: %v", err)
	}
	fresh := e.task(t, key)
	if len(fresh.Artifacts) != 1 || fresh.Artifacts[0].Ref != "176" ||
		len(fresh.Paths) != 1 || fresh.Paths[0] != paths[0] ||
		len(fresh.Labels) != 1 || fresh.Labels[0] != "ops" {
		t.Fatalf("operator patch must land the declarations: %+v", fresh)
	}

	// Assigned row: the same law — the stranger is refused, the operator may.
	key2 := e.add(t, "assigned", nil).Key
	e.move(t, key2, "ready", "", "alice")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key2, "alice"); err != nil {
		t.Fatalf("alice claim: %v", err)
	}
	v2 := e.task(t, key2).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key2, TaskPatch{Artifacts: &arts}, &v2, "carol"); err == nil {
		t.Fatal("stranger patch on an assigned row must be NOT_ASSIGNEE")
	} else if code := e.code(t, err); code != model.CodeNotAssignee {
		t.Fatalf("stranger patch on an assigned row: %q, want NOT_ASSIGNEE", code)
	}
	v2 = e.task(t, key2).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key2, TaskPatch{Artifacts: &arts}, &v2, "boss"); err != nil {
		t.Fatalf("operator patch on an assigned row: %v", err)
	}

	// A status patch rides the forced law: the task-moved event carries the
	// operator's name and the forced mark.
	v2 = e.task(t, key2).Version
	before := e.lastSeq(t)
	if _, err := e.core.PatchTask(e.ctx(), e.board, key2, TaskPatch{Status: "blocked", Note: "ops hold"}, &v2, "boss"); err != nil {
		t.Fatalf("operator status patch: %v", err)
	}
	evs := e.events(t, before)
	// The status patch writes the forced task-moved (the operator's act)
	// plus the delivery outcome for the claim rung's target (the
	// assignee, who holds a channel — Ch 1+3, LIA-755).
	if len(evs) != 2 {
		t.Fatalf("the status patch writes the move + the delivery record, got %d: %+v", len(evs), evs)
	}
	ev := evs[0]
	if ev.Kind != model.EventTaskMoved || ev.Actor != "boss" {
		t.Fatalf("status-patch event kind/actor = %q/%q, want task-moved/boss: %+v", ev.Kind, ev.Actor, ev)
	}
	if d, ok := ev.Data.(map[string]any); !ok || d["forced"] != true || d["from"] != "in_progress" || d["to"] != "blocked" {
		t.Fatalf("status-patch event data = %v", ev.Data)
	}
}

// The review gate still stands: a row in review with a reviewer is
// completed by the reviewer's approval, and a stranger is refused — but the
// operator's verdict stands over the gate, and the event carries the
// operator's name.
func TestLIA282OperatorReviewGate(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedOperator(t, e, "boss")
	key := e.add(t, "in review", nil).Key
	e.move(t, key, "ready", "", "alice")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, "alice"); err != nil {
		t.Fatalf("alice claim: %v", err)
	}
	rv := "carol"
	qualifyReviewer(t, e, rv) // LIA-441: the qualification law
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Reviewer: &rv}, &v, "alice"); err != nil {
		t.Fatalf("set reviewer: %v", err)
	}
	e.move(t, key, "review", "", "alice")

	// A stranger's approval is refused (the gate, unchanged for workers).
	if _, err := e.core.Approve(e.ctx(), e.board, key, "lgtm", nil, "dave"); err == nil {
		t.Fatal("stranger approve must be NOT_ASSIGNEE")
	} else if code := e.code(t, err); code != model.CodeNotAssignee {
		t.Fatalf("stranger approve: %q, want NOT_ASSIGNEE", code)
	}

	// The operator's approval stands over the gate: the row completes.
	before := e.lastSeq(t)
	out, err := e.core.Approve(e.ctx(), e.board, key, "looks good (operator)", nil, "boss")
	if err != nil {
		t.Fatalf("operator approve: %v", err)
	}
	if out.Status != "done" {
		t.Fatalf("operator approve must complete the row: %+v", out)
	}
	evs := e.events(t, before)
	if len(evs) != 1 {
		t.Fatalf("the approve writes exactly one event, got %d: %+v", len(evs), evs)
	}
	ev := evs[0]
	if ev.Kind != model.EventApproved || ev.Actor != "boss" {
		t.Fatalf("approve event kind/actor = %q/%q, want approved/boss: %+v", ev.Kind, ev.Actor, ev)
	}
}

// W2 (review-gated workflow): the direct active->done path is refused for
// the worker who carries a reviewer — but the operator's forced transition
// stands over the gate (the owner's verdict).
func TestLIA282OperatorW2ForcedDone(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	seedOperator(t, e, "boss")
	key := e.add(t, "w2 row", nil).Key
	e.move(t, key, "ready", "", "alice")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, "alice"); err != nil {
		t.Fatalf("alice claim: %v", err)
	}
	rv := "carol"
	qualifyReviewer(t, e, rv) // LIA-441: the qualification law
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Reviewer: &rv}, &v, "alice"); err != nil {
		t.Fatalf("set reviewer: %v", err)
	}
	if code := e.mustMove(t, key, "done", "worker tries direct", "alice"); code != model.CodeReviewGate {
		t.Fatalf("worker direct done under W2: %q, want REVIEW_GATE", code)
	}
	out, err := e.core.MoveTask(e.ctx(), e.board, key, "done", "operator override", nil, "boss")
	if err != nil {
		t.Fatalf("operator forced done under W2: %v", err)
	}
	if out.Status != "done" || out.Assignee != "alice" {
		t.Fatalf("forced W2 done keeps the assignee: %+v", out)
	}
}

// Claiming is the worker's primitive: the operator holds no row, so both
// claim faces refuse it (before any liveness touch), and the row is
// untouched.
func TestLIA282OperatorNoClaim(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedOperator(t, e, "boss")
	key := e.add(t, "ready row", nil).Key
	e.move(t, key, "ready", "", "alice")

	if _, err := e.core.Claim(e.ctx(), e.board, "boss", "", nil); err == nil {
		t.Fatal("operator claim must be FORBIDDEN")
	} else if code := e.code(t, err); code != model.CodeForbidden {
		t.Fatalf("operator claim: %q, want FORBIDDEN", code)
	}
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, "boss"); err == nil {
		t.Fatal("operator named claim must be FORBIDDEN")
	} else if code := e.code(t, err); code != model.CodeForbidden {
		t.Fatalf("operator named claim: %q, want FORBIDDEN", code)
	}
	fresh := e.task(t, key)
	if fresh.Status != "ready" || fresh.Assignee != "" {
		t.Fatalf("the refused claim must leave the row untouched: %+v", fresh)
	}
}

// The operator takes no part in liveness: the roster is the worker surface,
// so Who and WhoBoard exclude it, TouchAgent is a no-op for it, and the
// seeded worker is still there.
func TestLIA282OperatorLivenessExcluded(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedOperator(t, e, "boss")
	key := e.add(t, "worker row", nil).Key
	e.move(t, key, "ready", "", "alice")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, "alice"); err != nil {
		t.Fatalf("alice claim: %v", err)
	}
	// TouchAgent: a no-op for the operator (no error, no row).
	if err := e.core.TouchAgent(e.ctx(), e.board, "boss"); err != nil {
		t.Fatalf("TouchAgent for the operator must be a no-op: %v", err)
	}
	agents, err := e.core.Who(e.ctx())
	if err != nil {
		t.Fatalf("who: %v", err)
	}
	global := map[string]bool{}
	for _, a := range agents {
		global[a.Name] = true
	}
	if global["boss"] {
		t.Fatalf("Who must exclude the operator: %+v", agents)
	}
	if !global["alice"] {
		t.Fatalf("Who must include the seeded worker: %+v", agents)
	}
	// The defensive filter stands on its own: stamp the operator into
	// board_agents directly (the touch paths skip operators, but the kind
	// filter is the law, not the touch discipline) and re-check the roster.
	if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, "boss", e.clock.Now()); err != nil {
		t.Fatalf("stamp board touch: %v", err)
	}
	boardAgents, err := e.core.WhoBoard(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("who board: %v", err)
	}
	boardSet := map[string]bool{}
	for _, a := range boardAgents {
		boardSet[a.Name] = true
	}
	if boardSet["boss"] {
		t.Fatalf("WhoBoard must exclude the operator: %+v", boardAgents)
	}
	if !boardSet["alice"] {
		t.Fatalf("WhoBoard must include the seeded worker: %+v", boardAgents)
	}
}

// isOperatorActor is the operator-law seam: the bypass is keyed on the
// agent row's kind column, and every failure mode is agent-class — an
// empty actor, an unknown row, and an unreadable store all fail closed to
// the full engine law. Unit-pinned on the helper (in-package): the read
// failure needs a broken Queryer, which only this package can supply.
func TestLIA282IsOperatorActor(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedOperator(t, e, "boss")
	key := e.add(t, "worker row", nil).Key
	e.move(t, key, "ready", "", "alice") // registers the worker row

	if !e.core.isOperatorActor(e.ctx(), e.core.db, "boss") {
		t.Fatal("an operator row must be operator-class")
	}
	if e.core.isOperatorActor(e.ctx(), e.core.db, "alice") {
		t.Fatal("a worker row must be agent-class")
	}
	if e.core.isOperatorActor(e.ctx(), e.core.db, "ghost") {
		t.Fatal("an unknown row must be agent-class (fail-closed)")
	}
	if e.core.isOperatorActor(e.ctx(), e.core.db, "") {
		t.Fatal("an empty actor must be agent-class (fail-closed)")
	}
	// An unreadable store cannot prove the operator class.
	closed, err := store.Open(filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	closed.Close()
	if e.core.isOperatorActor(e.ctx(), closed, "boss") {
		t.Fatal("an unreadable actor must be agent-class (fail-closed)")
	}
}
