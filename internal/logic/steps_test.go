// SPDX-License-Identifier: AGPL-3.0-only

// steps_test.go — the task's checklist (the steps feature, PR 1):
// agent-declared data, exactly like the risk level. The engine's law is
// the shape — a step is a non-empty text (a line, not a paragraph) plus
// a state from the closed vocabulary (pending | done | cancelled), the
// list bounded. A malformed step is a write-time refusal (BAD_REQUEST,
// naming the offending element), never silently dropped. The patch
// surface is assignee-only (the standing class with artifacts, paths,
// and risk — claims about one's own work).
package logic

import (
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// patchSteps applies a steps-only patch at the task's current version.
func (e *env) patchSteps(t *testing.T, key string, steps []model.Step, actor string) (*model.Task, error) {
	t.Helper()
	v := e.task(t, key).Version
	return e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Steps: &steps}, &v, actor)
}

func TestValidateSteps(t *testing.T) {
	// The valid shapes: nil and empty (a patch may clear the list; the
	// row's default is the empty list), and every state of the
	// vocabulary.
	if err := ValidateSteps(nil); err != nil {
		t.Fatalf("nil: %v", err)
	}
	if err := ValidateSteps([]model.Step{}); err != nil {
		t.Fatalf("empty: %v", err)
	}
	good := []model.Step{
		{Text: "write the parser", State: model.StepStatePending},
		{Text: "wire the store", State: model.StepStateDone},
		{Text: "drop the legacy path", State: model.StepStateCancelled},
	}
	if err := ValidateSteps(good); err != nil {
		t.Fatalf("vocabulary set: %v", err)
	}

	// The refusal shapes: each is a named BAD_REQUEST — never silently
	// dropped.
	bad := []struct {
		name  string
		steps []model.Step
	}{
		{"empty text", []model.Step{{Text: "", State: model.StepStatePending}}},
		{"whitespace text", []model.Step{{Text: "   ", State: model.StepStatePending}}},
		{"text too long", []model.Step{{Text: strings.Repeat("x", maxStepTextLen+1), State: model.StepStatePending}}},
		{"unknown state", []model.Step{{Text: "ok", State: "wip"}}},
		{"empty state", []model.Step{{Text: "ok", State: ""}}},
		{"second element malformed", []model.Step{
			{Text: "ok", State: model.StepStatePending},
			{Text: "ok", State: "done?"},
		}},
	}
	for _, tc := range bad {
		err := ValidateSteps(tc.steps)
		if err == nil {
			t.Errorf("%s: expected a refusal", tc.name)
			continue
		}
		ce, ok := model.As(err)
		if !ok || ce.Code != model.CodeBadRequest {
			t.Errorf("%s: got %v, want BAD_REQUEST", tc.name, err)
		}
	}

	// The list bound.
	tooMany := make([]model.Step, MaxSteps+1)
	for i := range tooMany {
		tooMany[i] = model.Step{Text: "s", State: model.StepStatePending}
	}
	if err := ValidateSteps(tooMany); err == nil {
		t.Errorf("over the bound: expected a refusal")
	}
	if err := ValidateSteps(tooMany[:MaxSteps]); err != nil {
		t.Errorf("at the bound: %v", err)
	}
}

func TestStepsCreateLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)

	// The vocabulary: no checklist (the default), and a full
	// pending/done/cancelled set — each lands.
	got := e.add(t, "steps create", nil)
	if len(got.Steps) != 0 {
		t.Fatalf("default create reads %d steps, want none", len(got.Steps))
	}
	steps := []model.Step{
		{Text: "a", State: model.StepStatePending},
		{Text: "b", State: model.StepStateDone},
		{Text: "c", State: model.StepStateCancelled},
	}
	got = e.add(t, "steps create full", func(s *model.TaskSpec) { s.Steps = steps })
	if len(got.Steps) != 3 {
		t.Fatalf("created %d steps, want 3", len(got.Steps))
	}
	if got.Steps[0].Text != "a" || got.Steps[0].State != model.StepStatePending {
		t.Fatalf("first step read %q/%q, want a/pending", got.Steps[0].Text, got.Steps[0].State)
	}
	if got.Steps[1].State != model.StepStateDone || got.Steps[2].State != model.StepStateCancelled {
		t.Fatalf("states read %q/%q, want done/cancelled", got.Steps[1].State, got.Steps[2].State)
	}

	// Malformed at creation: the named refusal, no row.
	bad := []struct {
		name  string
		steps []model.Step
	}{
		{"empty text", []model.Step{{Text: "", State: model.StepStatePending}}},
		{"unknown state", []model.Step{{Text: "ok", State: "wip"}}},
		{"empty state", []model.Step{{Text: "ok", State: ""}}},
	}
	for _, tc := range bad {
		b := tc
		if _, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
			Title: "bad steps " + b.name, Steps: b.steps,
		}, "bob"); e.code(t, err) != model.CodeBadRequest {
			t.Fatalf("create %s: got %v, want BAD_REQUEST", b.name, err)
		}
	}
}

func TestStepsPatchLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "steps law", nil).Key
	e.move(t, key, "ready", "", "dave")

	// Unclaimed: nobody may set the steps (there is no assignee to
	// declare them).
	if _, err := e.patchSteps(t, key, []model.Step{{Text: "a", State: model.StepStatePending}}, "dave"); e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("unclaimed set: got %v, want NOT_ASSIGNEE", err)
	}

	e.claim(t, "dave")

	// Non-assignee: NOT_ASSIGNEE, the row untouched.
	if _, err := e.patchSteps(t, key, []model.Step{{Text: "a", State: model.StepStatePending}}, "carol"); e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("non-assignee set: got %v, want NOT_ASSIGNEE", err)
	}
	if got := e.task(t, key); len(got.Steps) != 0 {
		t.Fatalf("row must be untouched: %d steps", len(got.Steps))
	}

	// Assignee: the list lands and survives a fresh read.
	set := []model.Step{
		{Text: "write the parser", State: model.StepStatePending},
		{Text: "wire the store", State: model.StepStatePending},
	}
	if _, err := e.patchSteps(t, key, set, "dave"); err != nil {
		t.Fatalf("assignee set: %v", err)
	}
	got := e.task(t, key)
	if len(got.Steps) != 2 || got.Steps[0].Text != "write the parser" || got.Steps[1].State != model.StepStatePending {
		t.Fatalf("after set reads %+v, want the two pending steps", got.Steps)
	}

	// Assignee: updating a step's state is a replace of the whole list
	// (read-modify-write — the client composes, the engine validates).
	upd := []model.Step{
		{Text: "write the parser", State: model.StepStateDone},
		{Text: "wire the store", State: model.StepStatePending},
	}
	if _, err := e.patchSteps(t, key, upd, "dave"); err != nil {
		t.Fatalf("assignee re-state: %v", err)
	}
	got = e.task(t, key)
	if got.Steps[0].State != model.StepStateDone || got.Steps[1].State != model.StepStatePending {
		t.Fatalf("after re-state reads %q/%q, want done/pending", got.Steps[0].State, got.Steps[1].State)
	}

	// Assignee: removing a step is the same wire (the list minus the
	// element).
	rm := []model.Step{{Text: "wire the store", State: model.StepStatePending}}
	if _, err := e.patchSteps(t, key, rm, "dave"); err != nil {
		t.Fatalf("assignee remove: %v", err)
	}
	got = e.task(t, key)
	if len(got.Steps) != 1 || got.Steps[0].Text != "wire the store" {
		t.Fatalf("after remove reads %+v, want the one remaining step", got.Steps)
	}

	// Assignee: clearing is an empty list (back to no checklist).
	if _, err := e.patchSteps(t, key, []model.Step{}, "dave"); err != nil {
		t.Fatalf("assignee clear: %v", err)
	}
	if got := e.task(t, key); len(got.Steps) != 0 {
		t.Fatalf("after clear reads %d steps, want none", len(got.Steps))
	}

	// Assignee, malformed: the named refusal, the row untouched.
	bad := []struct {
		name  string
		steps []model.Step
	}{
		{"empty text", []model.Step{{Text: "", State: model.StepStatePending}}},
		{"unknown state", []model.Step{{Text: "ok", State: "wip"}}},
		{"empty state", []model.Step{{Text: "ok", State: ""}}},
	}
	for _, tc := range bad {
		b := tc
		if _, err := e.patchSteps(t, key, b.steps, "dave"); e.code(t, err) != model.CodeBadRequest {
			t.Fatalf("%s: got %v, want BAD_REQUEST", b.name, err)
		}
	}
	if got := e.task(t, key); len(got.Steps) != 0 {
		t.Fatalf("row must be untouched after refused patches: %d steps", len(got.Steps))
	}
}
