// SPDX-License-Identifier: AGPL-3.0-only

// subtree_test.go — the subtree bulk move (LIA-251) at the CLI face:
// `task move --subtree` emits the per-row report on stdout, exits 0 when
// every row moved, exits 1 when any row was refused (no silent partial
// success), and maps the engine's NOT_FOUND to exit 2 for a missing root.
// In-package, like verbmatrix_test.go: it rides the in-process verbApp
// harness.
package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestTaskMoveSubtreeAllSucceed(t *testing.T) {
	v := newVerbApp(t, "default")

	// A flat two-row tree the owner holds: root (in_progress, tester) +
	// child (backlog). Flat on purpose: the owner's claim cap (max_held=1)
	// leaves the leaves unassigned, and a non-active parent would roll up
	// itself when its last child goes terminal (the engine law, pinned in
	// internal/logic).
	v.call(t, "task", "add", "--title", "root")
	v.call(t, "task", "add", "--title", "child", "--parent", "LIA-1")
	v.call(t, "task", "move", "--agent", "tester", "LIA-1", "--to", "ready")
	v.call(t, "task", "move", "--agent", "tester", "LIA-1", "--to", "in_progress")

	// All rows legal → exit 0; the report decodes to the model type,
	// post-order (child, root), counts 2/0.
	c := v.call(t, "task", "move", "--agent", "tester", "LIA-1", "--to", "cancelled", "--subtree")
	if c.code != 0 {
		t.Fatalf("subtree move: exit %d, want 0\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	var rep model.SubtreeMoveReport
	if err := json.Unmarshal([]byte(c.stdout), &rep); err != nil {
		t.Fatalf("stdout is not the report: %v\nstdout: %s", err, c.stdout)
	}
	if rep.Succeeded != 2 || rep.Refused != 0 || len(rep.Rows) != 2 {
		t.Fatalf("report: %+v", rep)
	}
	if rep.Rows[0].Key != "LIA-2" || !rep.Rows[0].OK || rep.Rows[0].From != "backlog" {
		t.Fatalf("row 0: %+v, want LIA-2 ok from backlog", rep.Rows[0])
	}
	if rep.Rows[1].Key != "LIA-1" || !rep.Rows[1].OK || rep.Rows[1].From != "in_progress" {
		t.Fatalf("row 1: %+v, want LIA-1 ok from in_progress", rep.Rows[1])
	}
}

func TestTaskMoveSubtreeRefusalExitsNonZero(t *testing.T) {
	v := newVerbApp(t, "default")

	// Root held by tester; c1 (LIA-2) terminal pre-run, c2 (LIA-3) legal.
	v.call(t, "task", "add", "--title", "root")
	v.call(t, "task", "add", "--title", "c1", "--parent", "LIA-1")
	v.call(t, "task", "add", "--title", "c2", "--parent", "LIA-1")
	v.call(t, "task", "move", "--agent", "tester", "LIA-1", "--to", "ready")
	v.call(t, "task", "move", "--agent", "tester", "LIA-1", "--to", "in_progress")
	v.call(t, "task", "move", "--agent", "tester", "LIA-2", "--to", "done", "--note", "evidence")

	// One row refused → exit 1 (no silent partial success), the report
	// still on stdout with the split: c1 refused FORBIDDEN_TRANSITION
	// (terminal is final), c2 and the active root move.
	c := v.call(t, "task", "move", "--agent", "tester", "LIA-1", "--to", "cancelled", "--subtree")
	if c.code != 1 {
		t.Fatalf("subtree move: exit %d, want 1\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	var rep model.SubtreeMoveReport
	if err := json.Unmarshal([]byte(c.stdout), &rep); err != nil {
		t.Fatalf("stdout is not the report: %v\nstdout: %s", err, c.stdout)
	}
	if rep.Succeeded != 2 || rep.Refused != 1 || len(rep.Rows) != 3 {
		t.Fatalf("report: %+v", rep)
	}
	if rep.Rows[0].Key != "LIA-2" || rep.Rows[0].OK || rep.Rows[0].Code != model.CodeForbiddenTransition {
		t.Fatalf("row 0: %+v, want LIA-2 refused FORBIDDEN_TRANSITION", rep.Rows[0])
	}
	if rep.Rows[1].Key != "LIA-3" || !rep.Rows[1].OK {
		t.Fatalf("row 1: %+v, want LIA-3 ok", rep.Rows[1])
	}
	if rep.Rows[2].Key != "LIA-1" || !rep.Rows[2].OK || rep.Rows[2].From != "in_progress" {
		t.Fatalf("row 2: %+v, want LIA-1 ok from in_progress", rep.Rows[2])
	}
}

func TestTaskMoveSubtreeUnknownRoot(t *testing.T) {
	v := newVerbApp(t, "default")
	c := v.call(t, "task", "move", "--agent", "tester", "NOPE-1", "--to", "cancelled", "--subtree")
	if c.code != 2 {
		t.Fatalf("subtree move unknown root: exit %d, want 2\nstderr: %s", c.code, c.stderr)
	}
	if !strings.Contains(c.stderr, model.CodeNotFound) {
		t.Fatalf("stderr must carry NOT_FOUND: %s", c.stderr)
	}
}
