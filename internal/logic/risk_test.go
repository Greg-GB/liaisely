// SPDX-License-Identifier: AGPL-3.0-only

// risk_test.go — the task risk level (M13, LIA-575): the declared field
// rides the create and patch surfaces; the patch surface is
// assignee-only (the standing class with artifacts and paths — claims
// about one's own work; an unclaimed task has no assignee to declare);
// the engine validates the level on every write (anything outside the
// vocabulary is a named BAD_REQUEST, no row written).
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// patchRisk applies a risk-only patch at the task's current version.
func (e *env) patchRisk(t *testing.T, key string, risk *string, actor string) (*model.Task, error) {
	t.Helper()
	v := e.task(t, key).Version
	return e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Risk: risk}, &v, actor)
}

func TestRiskCreateLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)

	// The vocabulary: absent, low, medium, high — each lands.
	for _, want := range []string{"", "low", "medium", "high"} {
		w := want
		got := e.add(t, "risk create "+want, func(s *model.TaskSpec) { s.Risk = w })
		if got.Risk != w {
			t.Fatalf("create risk %q reads %q", w, got.Risk)
		}
	}

	// Outside the vocabulary: the named refusal, no row.
	for _, bad := range []string{"urgent", "LOW", " medium", "" + "\u00a0"} {
		b := bad
		if _, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{Title: "bad risk " + b, Risk: b}, "bob"); e.code(t, err) != model.CodeBadRequest {
			t.Fatalf("create risk %q: got %v, want BAD_REQUEST", b, err)
		}
	}
}

func TestRiskPatchLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "risk law", nil).Key
	e.move(t, key, "ready", "", "dave")

	str := func(v string) *string { s := v; return &s }

	// Unclaimed: nobody may set the risk (there is no assignee to
	// declare it).
	if _, err := e.patchRisk(t, key, str("high"), "dave"); e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("unclaimed set: got %v, want NOT_ASSIGNEE", err)
	}

	e.claim(t, "dave")

	// Non-assignee: NOT_ASSIGNEE, the row untouched.
	if _, err := e.patchRisk(t, key, str("high"), "carol"); e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("non-assignee set: got %v, want NOT_ASSIGNEE", err)
	}
	if got := e.task(t, key); got.Risk != "" {
		t.Fatalf("row must be untouched: risk %q", got.Risk)
	}

	// Assignee: the level lands and survives a fresh read.
	if _, err := e.patchRisk(t, key, str("high"), "dave"); err != nil {
		t.Fatalf("assignee set: %v", err)
	}
	if got := e.task(t, key); got.Risk != "high" {
		t.Fatalf("after set reads risk %q, want high", got.Risk)
	}

	// Assignee: the clear rides the same wire (back to absent — the
	// low behavior).
	if _, err := e.patchRisk(t, key, str(""), "dave"); err != nil {
		t.Fatalf("assignee clear: %v", err)
	}
	if got := e.task(t, key); got.Risk != "" {
		t.Fatalf("after clear reads risk %q, want absent", got.Risk)
	}

	// Assignee, outside the vocabulary: the named refusal, the row
	// untouched.
	if _, err := e.patchRisk(t, key, str("urgent"), "dave"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("assignee bad level: got %v, want BAD_REQUEST", err)
	}
	if got := e.task(t, key); got.Risk != "" {
		t.Fatalf("row must be untouched after a refused level: risk %q", got.Risk)
	}
}
