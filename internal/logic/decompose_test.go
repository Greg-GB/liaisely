// SPDX-License-Identifier: AGPL-3.0-only

// decompose_test.go — the atomic multi-row create (LIA-450): the tree
// is a shape of the create spec (TaskSpec.Children), not a new
// operation — one verb, one route, one event kind.
//
// The law pinned here:
//   - all-or-nothing: the whole tree is one transaction; a refused node
//     refuses the whole create (rows, edges, events roll back);
//   - the refusal envelope names the failing row (its path in the tree
//     plus its title) and keeps the underlying code; the ROOT's error
//     is untouched (a single create stays byte-for-byte);
//   - a child's parent is its CONTAINING NODE — the tree position is
//     the parent; a child naming a different parent is a refusal;
//   - keys are assigned depth-first (the root, then each node's
//     children in array order);
//   - blocked_by is validated UNCHANGED: existing board tasks only —
//     a sibling's key does not exist until the commit;
//   - the rollup law holds on the finished tree (each parent's
//     children_total counts its own children).
package logic

import (
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// countTasks counts the board's rows.
func (e *env) countTasks(t *testing.T) int {
	t.Helper()
	page, err := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{}, 200, 0)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	return len(page.Items)
}

// createdEvents counts the task-created events.
func (e *env) createdEvents(t *testing.T) int {
	t.Helper()
	n := 0
	for _, ev := range e.events(t, 0) {
		if ev.Kind == model.EventTaskCreated {
			n++
		}
	}
	return n
}

// TestTreeCreateBasic — the tree lands: rows, parent links, depth-first
// keys, and the container rollup on the finished tree.
func TestTreeCreateBasic(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	root, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
		Title: "root task",
		Children: []model.TaskSpec{
			{
				Title: "child one",
				Children: []model.TaskSpec{
					{Title: "grandchild"},
				},
			},
			{Title: "child two"},
		},
	}, "ag1")
	if err != nil {
		t.Fatalf("create tree: %v", err)
	}
	if got := e.countTasks(t); got != 4 {
		t.Fatalf("task count = %d, want 4", got)
	}
	if got := e.createdEvents(t); got != 4 {
		t.Fatalf("created events = %d, want 4", got)
	}
	// Depth-first key order: root < child one < grandchild < child two.
	if root.Key != "T-1" {
		t.Fatalf("root key = %s, want T-1", root.Key)
	}
	c1 := e.task(t, "T-2")
	gc := e.task(t, "T-3")
	c2 := e.task(t, "T-4")
	if c1.Title != "child one" || gc.Title != "grandchild" || c2.Title != "child two" {
		t.Fatalf("depth-first order broken: %s=%q %s=%q %s=%q", c1.Key, c1.Title, gc.Key, gc.Title, c2.Key, c2.Title)
	}
	if c1.Parent == nil || *c1.Parent != root.Key {
		t.Fatalf("child one parent = %v, want %s", c1.Parent, root.Key)
	}
	if gc.Parent == nil || *gc.Parent != c1.Key {
		t.Fatalf("grandchild parent = %v, want %s", gc.Parent, c1.Key)
	}
	if c2.Parent == nil || *c2.Parent != root.Key {
		t.Fatalf("child two parent = %v, want %s", c2.Parent, root.Key)
	}
	// The container rollup: each parent counts its OWN children (the
	// rollup rides the single-task read — taskToModel leaves it nil).
	rootB := e.task(t, root.Key)
	if rootB.ChildrenTotal == nil || *rootB.ChildrenTotal != 2 {
		t.Fatalf("root children_total = %v, want 2", rootB.ChildrenTotal)
	}
	if c1.ChildrenTotal == nil || *c1.ChildrenTotal != 1 {
		t.Fatalf("child one children_total = %v, want 1", c1.ChildrenTotal)
	}
	// The rollup law on the finished tree: a closed child counts as
	// closed (done or cancelled).
	endSt, err := e.endStatus()
	if err != nil {
		t.Fatal(err)
	}
	e.move(t, gc.Key, endSt.Key, "done evidence", "ag1")
	c1b := e.task(t, c1.Key)
	if c1b.ChildrenTotal == nil || *c1b.ChildrenTotal != 1 || c1b.ChildrenClosed == nil || *c1b.ChildrenClosed != 1 {
		t.Fatalf("child one rollup after close: total=%v closed=%v, want 1/1", c1b.ChildrenTotal, c1b.ChildrenClosed)
	}
}

// TestTreeCreateAtomicRefusal — a refused child refuses the WHOLE
// create: no rows, no events, no edges; the error names the failing
// row and keeps the code.
func TestTreeCreateAtomicRefusal(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	_, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
		Title: "root task",
		Children: []model.TaskSpec{
			{Title: "good child"},
			{Title: "bad child", Status: "no-such-status"},
		},
	}, "ag1")
	if err == nil {
		t.Fatal("a refused child must refuse the whole create")
	}
	if got := e.countTasks(t); got != 0 {
		t.Fatalf("task count = %d, want 0 (all-or-nothing)", got)
	}
	if got := e.createdEvents(t); got != 0 {
		t.Fatalf("created events = %d, want 0 (all-or-nothing)", got)
	}
	// The refusal envelope names the failing row (path + title) and
	// keeps the code.
	if got := e.code(t, err); got != model.CodeBadRequest {
		t.Fatalf("code = %s, want %s", got, model.CodeBadRequest)
	}
	if !strings.Contains(err.Error(), "children[1]") || !strings.Contains(err.Error(), "bad child") {
		t.Fatalf("error does not name the failing row: %v", err)
	}
}

// TestTreeCreateChildParentOverride — a child naming a parent other
// than its containing node is a refusal (the tree is the structure),
// and the whole create rolls back.
func TestTreeCreateChildParentOverride(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	other := e.add(t, "other parent", nil)
	_, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
		Title: "root task",
		Children: []model.TaskSpec{
			{Title: "good child"},
			{Title: "loyal child", Parent: other.Key},
		},
	}, "ag1")
	if err == nil {
		t.Fatal("a child naming an out-of-tree parent must be refused")
	}
	if got := e.countTasks(t); got != 1 {
		t.Fatalf("task count = %d, want 1 (only the pre-existing row)", got)
	}
	// Exactly the pre-existing row's create event — nothing from the
	// refused tree.
	if got := e.createdEvents(t); got != 1 {
		t.Fatalf("created events = %d, want 1 (only the pre-existing row)", got)
	}
	if !strings.Contains(err.Error(), "children[1]") || !strings.Contains(err.Error(), "loyal child") {
		t.Fatalf("error does not name the failing row: %v", err)
	}
}

// TestTreeCreateInTreeBlocker — blocked_by validation is UNCHANGED
// (the key must exist on this board), and a sibling's row EXISTS in the
// create transaction: an in-tree blocker is legal, so the tree can
// express its own run order (children[1] blocked on children[0]) —
// after the commit the edge stands, and the child waits for its
// in-tree blocker like any other blocked task. A blocker OUTSIDE the
// tree that does not exist is still the usual "blocker task not found"
// refusal.
func TestTreeCreateInTreeBlocker(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	_, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
		Title: "root task",
		Children: []model.TaskSpec{
			{Title: "first"},
			{Title: "second", BlockedBy: []string{"T-2"}}, // first's key, created moments earlier IN the transaction
		},
	}, "ag1")
	if err != nil {
		t.Fatalf("an in-tree blocker must be legal (the sibling exists in the transaction): %v", err)
	}
	if got := e.countTasks(t); got != 3 {
		t.Fatalf("task count = %d, want 3", got)
	}
	c2 := e.task(t, "T-3")
	if len(c2.BlockedBy) != 1 || c2.BlockedBy[0] != "T-2" {
		t.Fatalf("child two blocked_by = %v, want [T-2]", c2.BlockedBy)
	}
	// And the out-of-tree law is unchanged: a missing blocker refuses
	// the whole create.
	e2 := newEnv(t, longTTLWorkflow())
	_, err = e2.core.CreateTask(e2.ctx(), e2.board, model.TaskSpec{
		Title: "root task",
		Children: []model.TaskSpec{
			{Title: "first"},
			{Title: "second", BlockedBy: []string{"T-99"}}, // no such task, in or out of the tree
		},
	}, "ag1")
	if err == nil {
		t.Fatal("a missing out-of-tree blocker must refuse the create")
	}
	if got := e2.countTasks(t); got != 0 {
		t.Fatalf("task count = %d, want 0 (all-or-nothing)", got)
	}
	if !strings.Contains(err.Error(), "blocker task T-99") {
		t.Fatalf("error does not name the missing blocker: %v", err)
	}
}

// TestTreeCreateRootErrorByteForByte — the ROOT's error is untouched by
// the tree machinery: a single create's refusal strings are exactly
// today's (no path or title wrapping).
func TestTreeCreateRootErrorByteForByte(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	_, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{}, "ag1")
	if err == nil {
		t.Fatal("an empty title must be refused")
	}
	if got := e.code(t, err); got != model.CodeBadRequest {
		t.Fatalf("code = %s, want %s", got, model.CodeBadRequest)
	}
	if err.Error() != "BAD_REQUEST: title required" {
		t.Fatalf("root error = %q, want %q (byte-for-byte)", err.Error(), "BAD_REQUEST: title required")
	}
	// A root with children gets the SAME un-wrapped error (the root is
	// still the root — its name is the create itself).
	_, err = e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
		Children: []model.TaskSpec{{Title: "child"}},
	}, "ag1")
	if err == nil || err.Error() != "BAD_REQUEST: title required" {
		t.Fatalf("root-with-children error = %v, want %q", err, "BAD_REQUEST: title required")
	}
	if got := e.countTasks(t); got != 0 {
		t.Fatalf("task count = %d, want 0", got)
	}
}

// TestTreeCreateNestedRefusalNamesPath — a refusal deep in the tree
// names the DEEP path (root.children[0].children[1]).
func TestTreeCreateNestedRefusalNamesPath(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	_, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
		Title: "root task",
		Children: []model.TaskSpec{
			{
				Title:    "mid",
				Children: []model.TaskSpec{{Title: "deep bad", Status: "nope"}},
			},
		},
	}, "ag1")
	if err == nil {
		t.Fatal("a deep refusal must refuse the whole create")
	}
	if got := e.countTasks(t); got != 0 {
		t.Fatalf("task count = %d, want 0 (all-or-nothing)", got)
	}
	if !strings.Contains(err.Error(), "children[0].children[0]") || !strings.Contains(err.Error(), "deep bad") {
		t.Fatalf("error does not name the deep path: %v", err)
	}
}
