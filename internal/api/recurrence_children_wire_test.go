// SPDX-License-Identifier: AGPL-3.0-only

// recurrence_children_wire_test.go — the recurrence declaration
// (LIA-452) and the children tree (LIA-450) through the REMOTE client
// (internal/api/client.go — the face the MCP server rides when it runs
// with --url): the CreateTask wire body must carry both, exactly as it
// carries paths (LIA-221), artifacts, template, risk, and steps.
//
// Regression (the LIA-221 class, third and fourth occurrences): the
// client create body carried NEITHER field — a remote create with a
// declared recurrence silently created the row WITHOUT it (the
// spawner never arms, the declaration never reaches the row), and a
// remote create with a declared tree silently created the root alone
// (the children never existed). The invalid-declaration refusal never
// saw the declaration either — a silent drop, never a refusal. The
// REST and logic faces carry both (internal/api/rest.go,
// internal/logic/task.go, internal/logic/recurrence.go — the engine
// laws are pinned logic-level); this test pins the client wire, the
// same harness as steps_wire_test.go.
package api_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// TestRemoteRecurrenceChildrenWire — create carries the recurrence
// declaration (persisted on the row, and an invalid declaration is a
// named refusal, never a silent drop), and create carries the children
// tree (the children exist, the parent links are the tree positions,
// the keys are assigned depth-first).
func TestRemoteRecurrenceChildrenWire(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()
	remote := api.NewRemote(e.ts.URL, itToken, itAgent)

	board, err := remote.CreateBoard(ctx, model.BoardSpec{
		Key: "rc", Name: "Recurrence Children Wire", Prefix: "RC", Workflow: model.W1Default,
	}, itAgent)
	if err != nil {
		t.Fatalf("create board: %v", err)
	}

	// --- the recurrence declaration persists ---
	// The returned row carries it, and a re-read proves it persisted
	// (not just echoed) — the wire carried the declaration to the row.
	created, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{
		Title:      "recurring row",
		Recurrence: &model.Recurrence{Period: "24h", Count: 3},
	}, itAgent)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if created.Recurrence == nil || created.Recurrence.Period != "24h" || created.Recurrence.Count != 3 {
		t.Fatalf("created task recurrence = %+v, want the declared {24h x3}", created.Recurrence)
	}
	st, err := remote.GetTask(ctx, board.Key, created.Key, itAgent)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.Recurrence == nil || st.Task.Recurrence.Period != "24h" || st.Task.Recurrence.Count != 3 {
		t.Fatalf("persisted recurrence = %+v, want the declaration (the wire dropped it at create — the LIA-221 class)", st.Task.Recurrence)
	}

	// --- an invalid declaration is a named refusal, never a silent
	// drop --- Paired with the law above: pre-fix the wire dropped the
	// declaration entirely, so the validation never saw it and the
	// create SUCCEEDED (the row was created without it — the exact
	// defect). Post-fix the server validates what the wire carries.
	_, err = remote.CreateTask(ctx, board.Key, model.TaskSpec{
		Title:      "bogus recurrence",
		Recurrence: &model.Recurrence{Period: "bogus", Count: 1},
	}, itAgent)
	if err == nil {
		t.Fatal("invalid recurrence accepted — the wire dropped the declaration before validation (the LIA-221 class)")
	}
	if !strings.Contains(err.Error(), "recurrence") {
		t.Fatalf("refusal does not name recurrence: %v", err)
	}

	// --- the children tree is created atomically ---
	// A root with one child that itself has a child, plus a second
	// child: the tree exists (all four rows), the parent links are the
	// tree positions, and the keys are assigned depth-first (the root,
	// then each node's children in array order — child one AND its
	// subtree before child two).
	root, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{
		Title: "tree root",
		Children: []model.TaskSpec{
			{
				Title:    "child one",
				Children: []model.TaskSpec{{Title: "grandchild"}},
			},
			{Title: "child two"},
		},
	}, itAgent)
	if err != nil {
		t.Fatalf("create tree: %v", err)
	}

	page, err := remote.ListTasks(ctx, board.Key, model.TaskFilter{}, 100, 0)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	byTitle := map[string]model.Task{}
	for _, task := range page.Items {
		byTitle[task.Title] = task
	}
	c1, okC1 := byTitle["child one"]
	c2, okC2 := byTitle["child two"]
	gc, okGC := byTitle["grandchild"]
	if !okC1 || !okC2 || !okGC {
		missing := []string{}
		if !okC1 {
			missing = append(missing, "child one")
		}
		if !okC2 {
			missing = append(missing, "child two")
		}
		if !okGC {
			missing = append(missing, "grandchild")
		}
		t.Fatalf("rows missing from the board: %s — the wire dropped the children tree at create (the LIA-221 class); rows present: %d", strings.Join(missing, ", "), len(page.Items))
	}

	// The tree position is the parent (a child's parent is its
	// containing node).
	if c1.Parent == nil || *c1.Parent != root.Key {
		t.Fatalf("child one parent = %v, want %s (the containing node)", c1.Parent, root.Key)
	}
	if c2.Parent == nil || *c2.Parent != root.Key {
		t.Fatalf("child two parent = %v, want %s (the containing node)", c2.Parent, root.Key)
	}
	if gc.Parent == nil || *gc.Parent != c1.Key {
		t.Fatalf("grandchild parent = %v, want %s (child one — the tree depth)", gc.Parent, c1.Key)
	}

	// Depth-first keys: "<prefix>-<row id>" assigned root, then each
	// node's children in array order — child one's whole subtree before
	// child two.
	keyNum := func(key string) int {
		i := strings.LastIndex(key, "-")
		if i < 0 {
			t.Fatalf("key %q is not <prefix>-<n>", key)
		}
		n, err := strconv.Atoi(key[i+1:])
		if err != nil {
			t.Fatalf("key %q suffix is not a number: %v", key, err)
		}
		return n
	}
	rn, n1, ng, n2 := keyNum(root.Key), keyNum(c1.Key), keyNum(gc.Key), keyNum(c2.Key)
	if !(rn < n1 && n1 < ng && ng < n2) {
		t.Fatalf("keys are not depth-first: root=%s child-one=%s grandchild=%s child-two=%s (want root < child one < grandchild < child two)", root.Key, c1.Key, gc.Key, c2.Key)
	}
}
