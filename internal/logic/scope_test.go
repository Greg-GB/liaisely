// SPDX-License-Identifier: AGPL-3.0-only

// scope_test.go — M11 (LIA-127): the declared scope (task paths).
//
// The declaration is written at creation or through the patch surface,
// assignee-gated on the patch (the standing U6 class: the declaration is
// a claim about one's own work): a non-assignee gets NOT_ASSIGNEE and
// the row is untouched. The glob shape is validated on write
// (internal/scope.Validate) — the protected trio is in no task's scope.
package logic

import (
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// patchPaths applies a paths-only patch at the task's current version
// (the engine requires the optimistic-concurrency token).
func (e *env) patchPaths(t *testing.T, key string, paths []string, actor string) (*model.Task, error) {
	t.Helper()
	v := e.task(t, key).Version
	return e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Paths: &paths}, &v, actor)
}

func TestValidatePathsEngine(t *testing.T) {
	// The engine's write gate wraps the scope law as the canonical
	// BAD_REQUEST error; legal shapes pass.
	if err := ValidatePaths(nil); err != nil {
		t.Fatalf("nil (the default scope) refused: %v", err)
	}
	if err := ValidatePaths([]string{"internal/logic/*.go", "docs/llm-surfaces.md"}); err != nil {
		t.Fatalf("legal declaration refused: %v", err)
	}
	bad := []string{"", "/abs", "a b", "internal/logic/**/../*"}
	for _, g := range bad {
		if err := ValidatePaths([]string{g}); err == nil {
			t.Errorf("ValidatePaths(%q) accepted", g)
		} else if !strings.Contains(err.Error(), "paths") {
			t.Errorf("ValidatePaths(%q) error not the paths law: %v", g, err)
		}
	}
	// The protected trio is refused (the law: in no task's scope).
	for _, g := range []string{"go.mod", "*.mod", "*", "openapi.json"} {
		if err := ValidatePaths([]string{g}); err == nil {
			t.Errorf("ValidatePaths(%q) accepted a trio-matching glob", g)
		}
	}
}

func TestScopeCreateAndPatchLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)

	// Creation carries the declaration (any creator: the task's scope is
	// declared with the task).
	k1 := e.add(t, "scoped create", func(s *model.TaskSpec) {
		s.Paths = []string{"internal/logic/*.go"}
	}).Key
	if got := e.task(t, k1); len(got.Paths) != 1 || got.Paths[0] != "internal/logic/*.go" {
		t.Fatalf("create paths: %+v", got.Paths)
	}

	// Creation refuses a trio-matching glob (BAD_REQUEST, no row).
	_, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
		Title: "bad scope", Priority: 2, Paths: []string{"go.mod"},
	}, "setup")
	if e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("trio glob at create: got %v", err)
	}

	// The patch law: assignee-only (mirroring the artifact law).
	key := e.add(t, "paths law", nil).Key
	e.move(t, key, "ready", "", "dave")

	// Unclaimed task: nobody may set paths.
	if _, err := e.patchPaths(t, key, []string{"internal/logic/*.go"}, "dave"); e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("unclaimed set: got %v", err)
	}
	e.claim(t, "dave")

	// Non-assignee: NOT_ASSIGNEE, the row is untouched.
	if _, err := e.patchPaths(t, key, []string{"internal/store/*.go"}, "carol"); e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("non-assignee set: got %v", err)
	}
	if got := e.task(t, key); len(got.Paths) != 0 {
		t.Fatalf("row must be untouched: %+v", got.Paths)
	}

	// Assignee: the declaration lands and survives a fresh read.
	got, err := e.patchPaths(t, key, []string{"internal/logic/*.go", "docs/*.md"}, "dave")
	if err != nil {
		t.Fatalf("assignee set: %v", err)
	}
	if len(got.Paths) != 2 || got.Paths[0] != "internal/logic/*.go" {
		t.Fatalf("set result: %+v", got.Paths)
	}
	if again := e.task(t, key); len(again.Paths) != 2 {
		t.Fatalf("fresh read: %+v", again.Paths)
	}

	// The fields-only patch records its own event carrying the fields.
	evs := e.events(t, 0)
	ev := evs[len(evs)-1]
	if ev.Kind != model.EventTaskPatched {
		t.Fatalf("last event: %s", ev.Kind)
	}
	fields, _ := ev.Data.(map[string]any)["fields"].(map[string]any)
	if _, ok := fields["paths"]; !ok {
		t.Fatalf("event data must carry paths: %v", ev.Data)
	}

	// Malformed glob by the assignee: BAD_REQUEST, row keeps the old value.
	if _, err := e.patchPaths(t, key, []string{"go.sum"}, "dave"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("trio glob set: got %v", err)
	}
	if _, err := e.patchPaths(t, key, []string{"/abs"}, "dave"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("absolute glob set: got %v", err)
	}
	if again := e.task(t, key); len(again.Paths) != 2 {
		t.Fatalf("row must keep the old declaration: %+v", again.Paths)
	}

	// The assignee clears with an empty list (back to the default scope).
	empty := []string{}
	if got, err := e.patchPaths(t, key, empty, "dave"); err != nil {
		t.Fatalf("clear: %v", err)
	} else if len(got.Paths) != 0 {
		t.Fatalf("clear result: %+v", got.Paths)
	}
}
