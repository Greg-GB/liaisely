// SPDX-License-Identifier: AGPL-3.0-only

// maxheld_test.go — LIA-46: the per-agent cap (max_held) on held tasks,
// enforced at planMove's ready→active case — the single choke point the
// claim primitive and the raw move path (task move / REST PATCH /
// task_move) share.
package logic

import (
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// heldTask parks actor on a fresh task via the raw move path (the path the
// cap binds) and returns its key.
func heldTask(t *testing.T, e *env, actor string) string {
	t.Helper()
	key := e.add(t, "task", nil).Key
	e.move(t, key, "ready", "", actor)
	e.move(t, key, "in_progress", "", actor)
	return key
}

// forbiddenMsg moves key to in_progress for actor and returns the canonical
// refusal message, failing the test when the move succeeded or was refused
// for another reason.
func forbiddenMsg(t *testing.T, e *env, key, actor string) string {
	t.Helper()
	_, err := e.core.MoveTask(e.ctx(), e.board, key, "in_progress", "", nil, actor)
	ce, ok := model.As(err)
	if !ok || ce.Code != model.CodeForbiddenTransition {
		t.Fatalf("expected FORBIDDEN_TRANSITION, got %v", err)
	}
	return ce.Message
}

// The default cap (W1 carries 1 explicitly): an agent already holding one
// active task on the board cannot enter the active role with a second. The
// refusal is FORBIDDEN_TRANSITION-class, names the held task and the cap,
// and leaves the target row exactly as it was.
func TestMaxHeldDefaultOne(t *testing.T) {
	e := newEnv(t, model.W1Default)
	t1 := heldTask(t, e, "a")

	t2 := e.add(t, "task", nil).Key
	e.move(t, t2, "ready", "", "a")
	before := e.task(t, t2)

	msg := forbiddenMsg(t, e, t2, "a")
	if !strings.Contains(msg, t1) || !strings.Contains(msg, "max_held=1") {
		t.Fatalf("refusal must name the held task and the cap, got: %s", msg)
	}
	e.unchanged(t, t2, before)
}

// The claim primitive is unaffected: its held-check runs first, so an agent
// AT the cap keeps getting its held task back (heartbeat), and a fresh
// agent claims freely — the cap binds the raw move path, not the loop.
func TestMaxHeldClaimUnaffected(t *testing.T) {
	e := newEnv(t, model.W1Default)
	t1 := heldTask(t, e, "a")

	res := e.claim(t, "a")
	if !res.Held || res.Task == nil || res.Task.Key != t1 {
		t.Fatalf("claim at the cap must return the held task, got held=%v task=%v", res.Held, res.Task)
	}

	t2 := e.add(t, "task", nil).Key
	e.move(t, t2, "ready", "", "a")
	resB := e.claim(t, "b")
	if resB.Task == nil || resB.Task.Key != t2 {
		t.Fatalf("fresh agent's claim must take the ready task, got %v", resB.Task)
	}
}

// A cap of 2: two raw claims go through, the third is refused naming BOTH
// held tasks and the cap.
func TestMaxHeldTwo(t *testing.T) {
	wf := model.W1Default
	wf.Claim.MaxHeld = 2
	e := newEnv(t, wf)
	t1 := heldTask(t, e, "a")
	t2 := heldTask(t, e, "a")

	t3 := e.add(t, "task", nil).Key
	e.move(t, t3, "ready", "", "a")
	before := e.task(t, t3)

	msg := forbiddenMsg(t, e, t3, "a")
	if !strings.Contains(msg, t1) || !strings.Contains(msg, t2) || !strings.Contains(msg, "max_held=2") {
		t.Fatalf("refusal must name both held tasks and the cap, got: %s", msg)
	}
	e.unchanged(t, t3, before)
}

// Absent max_held (zero value) means the engine default of 1 — a workflow
// saved before the field existed behaves one-at-a-time.
func TestMaxHeldAbsentIsOne(t *testing.T) {
	wf := model.W1Default
	wf.Claim.MaxHeld = 0
	e := newEnv(t, wf)
	t1 := heldTask(t, e, "a")

	t2 := e.add(t, "task", nil).Key
	e.move(t, t2, "ready", "", "a")
	msg := forbiddenMsg(t, e, t2, "a")
	if !strings.Contains(msg, t1) || !strings.Contains(msg, "max_held=1") {
		t.Fatalf("absent max_held must behave as the default cap of 1, got: %s", msg)
	}
}
