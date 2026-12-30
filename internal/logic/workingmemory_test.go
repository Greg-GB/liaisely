// SPDX-License-Identifier: AGPL-3.0-only

// workingmemory_test.go — the task's working-memory field (LIA-1425):
// the row's living current-state note (the agent's mid-work progress,
// carried across sessions so a re-claimed row is not a cold start).
// The patch surface is assignee-only (the standing class with artifacts,
// paths, risk, and steps — the assignee keeps the row's mid-work state);
// the engine bounds the length on every write (over the board's
// free-text cap is a named BAD_REQUEST, no row written). The field is
// NOT create-settable (it is mid-work state — there is nothing to keep
// at filing); it arrives by the assignee's patch. The whole point is
// survival: the note rides the row through a release or a lapse, so the
// next claimer reads the thread instead of re-deriving the world — and
// it rides the task into the wake payload (the briefing carries the
// whole task, and the row is never shed).
package logic

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// patchWorkingMemory applies a working-memory-only patch at the task's
// current version.
func (e *env) patchWorkingMemory(t *testing.T, key string, wm *string, actor string) (*model.Task, error) {
	t.Helper()
	v := e.task(t, key).Version
	return e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{WorkingMemory: wm}, &v, actor)
}

func TestWorkingMemoryPatchLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "working memory law", nil).Key
	e.move(t, key, "ready", "", "dave")

	// Unclaimed: nobody may set it (there is no assignee to keep the
	// row's state — the same class as artifacts, paths, risk, steps).
	if _, err := e.patchWorkingMemory(t, key, str("tried X"), "dave"); e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("unclaimed set: got %v, want NOT_ASSIGNEE", err)
	}

	e.claim(t, "dave")

	// Non-assignee: NOT_ASSIGNEE, the row untouched.
	if _, err := e.patchWorkingMemory(t, key, str("tried X"), "carol"); e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("non-assignee set: got %v, want NOT_ASSIGNEE", err)
	}
	if got := e.task(t, key); got.WorkingMemory != nil {
		t.Fatalf("row must be untouched: working memory %q", *got.WorkingMemory)
	}

	// Assignee: the note lands and survives a fresh read.
	if _, err := e.patchWorkingMemory(t, key, str("wired the store; parser next"), "dave"); err != nil {
		t.Fatalf("assignee set: %v", err)
	}
	if got := e.task(t, key); got.WorkingMemory == nil || *got.WorkingMemory != "wired the store; parser next" {
		t.Fatalf("after set reads working memory %v, want the note", got.WorkingMemory)
	}

	// Assignee: the clear rides the same wire (empty string = absent).
	if _, err := e.patchWorkingMemory(t, key, str(""), "dave"); err != nil {
		t.Fatalf("assignee clear: %v", err)
	}
	if got := e.task(t, key); got.WorkingMemory != nil {
		t.Fatalf("after clear reads working memory %v, want nil", got.WorkingMemory)
	}

	// Assignee, over the board's free-text cap: the named refusal, the
	// row untouched.
	if _, err := e.patchWorkingMemory(t, key, str(strings.Repeat("x", MaxInputLen+1)), "dave"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("assignee over-cap: got %v, want BAD_REQUEST", err)
	}
	if got := e.task(t, key); got.WorkingMemory != nil {
		t.Fatalf("row must be untouched after a refused note: %v", got.WorkingMemory)
	}
}

func TestWorkingMemorySurvivesRelease(t *testing.T) {
	// The voluntary release: the note rides the row back to the pool and
	// the next claimer reads it — the handover case.
	e := newEnv(t, model.W1Default)
	key := e.add(t, "wm release", nil).Key
	e.move(t, key, "ready", "", "dave")
	e.mustClaim(t, key, "dave")
	if _, err := e.patchWorkingMemory(t, key, str("half-wired the parser"), "dave"); err != nil {
		t.Fatalf("set: %v", err)
	}
	v := e.task(t, key).Version
	if _, err := e.core.Release(e.ctx(), e.board, key, "handing off", &v, "dave"); err != nil {
		t.Fatalf("release: %v", err)
	}
	got := e.mustClaim(t, key, "carol")
	if got.WorkingMemory == nil || *got.WorkingMemory != "half-wired the parser" {
		t.Fatalf("after release+re-claim reads working memory %v, want the note", got.WorkingMemory)
	}
}

func TestWorkingMemorySurvivesLapse(t *testing.T) {
	// The lapse (the agent died mid-work): the reaper returns the row to
	// the pool, the note rides, and the next claimer reads it. This is
	// the exact cold-start case the field exists to kill.
	e := newEnv(t, model.W1Default)
	key := e.add(t, "wm lapse", nil).Key
	e.move(t, key, "ready", "", "dave")
	e.mustClaim(t, key, "dave")
	if _, err := e.patchWorkingMemory(t, key, str("found the bug in X"), "dave"); err != nil {
		t.Fatalf("set: %v", err)
	}
	e.lapse(t) // the claim expires; the next write reaps it
	got := e.mustClaim(t, key, "carol")
	if got.WorkingMemory == nil || *got.WorkingMemory != "found the bug in X" {
		t.Fatalf("after lapse+re-claim reads working memory %v, want the note", got.WorkingMemory)
	}
}

func TestWorkingMemoryOnTheWire(t *testing.T) {
	// The wire carries the field (so the wake payload — which serializes
	// the whole task — carries it too): present when set, omitted when
	// nil (the absent-is-omitted convention).
	e := newEnv(t, model.W1Default)
	key := e.add(t, "wm wire", nil).Key
	e.move(t, key, "ready", "", "dave")
	e.mustClaim(t, key, "dave")

	bare, err := json.Marshal(e.task(t, key))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(bare), "working_memory") {
		t.Fatalf("unset task carries working_memory on the wire: %s", bare)
	}

	if _, err := e.patchWorkingMemory(t, key, str("wired it"), "dave"); err != nil {
		t.Fatalf("set: %v", err)
	}
	set, err := json.Marshal(e.task(t, key))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(set), `"working_memory":"wired it"`) {
		t.Fatalf("set task omits working_memory on the wire: %s", set)
	}
}
