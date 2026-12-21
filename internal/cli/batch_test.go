// SPDX-License-Identifier: AGPL-3.0-only

// batch_test.go — `task batch`: the all-or-nothing batch write face
// through the CLI. The engine law is pinned at the logic layer
// (internal/logic/batch_test.go); these tests pin the FACE: the verb's
// shape (--calls JSON), the results array on stdout, and the exit-code
// ladder on the underlying refusal codes.
package cli_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestTaskBatchLocal(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "batch.db")
	const agent = "batch-agent"

	runOK(t, nil, nil, "init", "--db", db)
	var subj model.Task
	runOK(t, nil, &subj, "task", "add", "--db", db, "--agent", agent, "--title", "The subject")

	// The happy path: create + patch-by-reference + comment, one
	// all-or-nothing transaction; the results array on stdout, in order.
	var results []struct {
		Index   int    `json:"index"`
		Op      string `json:"op"`
		Key     string `json:"key"`
		TaskKey string `json:"task_key"`
		Version int    `json:"version"`
	}
	runOK(t, nil, &results, "task", "batch", "--db", db, "--agent", agent,
		"--calls", `[
			{"op":"create","spec":{"title":"The child"}},
			{"op":"patch","key":"$0.key","patch":{"labels":["batch"]},"if_version":"$0.version"},
			{"op":"comment","key":"$0.key","body":"batched note"}
		]`)
	if len(results) != 3 {
		t.Fatalf("results: %d, want 3", len(results))
	}
	childKey := results[0].TaskKey
	if childKey == "" {
		t.Fatal("create produced no key")
	}
	for i, r := range results {
		if r.Index != i {
			t.Fatalf("result %d: index %d", i, r.Index)
		}
		if r.TaskKey != childKey {
			t.Fatalf("result %d: task key %q, want %q", i, r.TaskKey, childKey)
		}
	}
	var child struct {
		Task model.Task `json:"task"`
	}
	runOK(t, nil, &child, "task", "get", "--db", db, childKey)
	if len(child.Task.Labels) != 1 || child.Task.Labels[0] != "batch" {
		t.Fatalf("batched patch did not land: %+v", child.Task.Labels)
	}
	if subj.Priority != 2 {
		t.Fatalf("single add priority: %d, want 2 (the create face's default)", subj.Priority)
	}
	if child.Task.Priority != 2 {
		t.Fatalf("batch create priority: %d, want 2 (parity with task add — the create face's default)", child.Task.Priority)
	}

	// Explicit priority passes through as-is — 0 included (the single
	// faces express "explicit 0" via *int; the batch wire must too).
	var zeroResults []struct {
		Index   int    `json:"index"`
		TaskKey string `json:"task_key"`
	}
	runOK(t, nil, &zeroResults, "task", "batch", "--db", db, "--agent", agent,
		"--calls", `[{"op":"create","spec":{"title":"The zero","priority":0}}]`)
	if len(zeroResults) != 1 || zeroResults[0].TaskKey == "" {
		t.Fatalf("zero-priority batch results: %+v", zeroResults)
	}
	var zeroChild struct {
		Task model.Task `json:"task"`
	}
	runOK(t, nil, &zeroChild, "task", "get", "--db", db, zeroResults[0].TaskKey)
	if zeroChild.Task.Priority != 0 {
		t.Fatalf("explicit priority 0 did not pass through: %d", zeroChild.Task.Priority)
	}

	// The all-or-nothing law through the face: a stale version at call 1
	// refuses the batch (exit 3, VERSION_CONFLICT), and the row call 0
	// would have created is absent afterwards.
	wantCode(t, nil, 3, model.CodeVersionConflict, "task", "batch", "--db", db, "--agent", agent,
		"--calls", `[
			{"op":"create","spec":{"title":"The ghost"}},
			{"op":"patch","key":"$0.key","patch":{"priority":5},"if_version":99999}
		]`)
	code, stdout, _ := run(t, nil, "task", "list", "--db", db)
	if code != 0 {
		t.Fatalf("list: exit %d", code)
	}
	if strings.Contains(string(stdout), "The ghost") {
		t.Fatalf("refused batch committed its first call: %s", stdout)
	}

	// Malformed call lists refuse as BAD_REQUEST (exit 1).
	wantCode(t, nil, 1, model.CodeBadRequest, "task", "batch", "--db", db, "--agent", agent,
		"--calls", `[{"op":"explode"}]`)
	wantCode(t, nil, 1, model.CodeBadRequest, "task", "batch", "--db", db, "--agent", agent,
		"--calls", `not json`)
}
