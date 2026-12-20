// SPDX-License-Identifier: AGPL-3.0-only

// recurrence_children_wire_test.go — the recurrence declaration and the
// children tree through the REMOTE client
// (internal/api/client.go — the face the MCP server rides when it runs
// with --url): the CreateTask wire body must carry both, exactly as it
// carries steps, paths, artifacts, template, and risk.
//
// Regression (the create-body-drop class, last of its line): the remote
// client's
// hand-written create body was a mirror of the REST face's createTaskBody
// that had silently dropped Recurrence and Children — a remote create
// with a declared recurrence silently created the row WITHOUT it, and a
// remote create with a children tree silently created the root alone (the
// tree never materialized). The fix retires the mirror: the client builds
// the REST face's own createTaskBody through one recursive mapper
// (specToCreateBody), so a new create field cannot be dropped by a second
// definition. This test pins the client wire, the same harness as
// steps_wire_test.go.
package api_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// TestRemoteRecurrenceWire — create carries the recurrence declaration,
// and a re-read proves it persisted (not just echoed).
func TestRemoteRecurrenceWire(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()
	remote := api.NewRemote(e.ts.URL, itToken, itAgent)

	board, err := remote.CreateBoard(ctx, model.BoardSpec{
		Key: "rcw", Name: "Recurrence Wire", Prefix: "RC", Workflow: model.W1Default,
	}, itAgent)
	if err != nil {
		t.Fatalf("create board: %v", err)
	}

	created, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{
		Title:      "daily standup",
		Recurrence: &model.Recurrence{Period: "24h", Count: 3},
	}, itAgent)
	if err != nil {
		t.Fatalf("create recurring task: %v", err)
	}
	if created.Recurrence == nil || created.Recurrence.Period != "24h" || created.Recurrence.Count != 3 {
		t.Fatalf("created recurrence = %+v, want {Period:24h Count:3}", created.Recurrence)
	}

	// A re-read proves it persisted (not just echoed).
	st, err := remote.GetTask(ctx, board.Key, created.Key, itAgent)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.Recurrence == nil || st.Task.Recurrence.Period != "24h" || st.Task.Recurrence.Count != 3 {
		t.Fatalf("persisted recurrence = %+v, want {Period:24h Count:3} (the wire dropped it at create)", st.Task.Recurrence)
	}
}

// TestRemoteTreeCreateWire — the children tree is created atomically
// through the remote client: depth-first keys, parent links, and the
// container read (children_total) all land. The mirror-era drop created
// the root alone — the tree never materialized.
func TestRemoteTreeCreateWire(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()
	remote := api.NewRemote(e.ts.URL, itToken, itAgent)

	board, err := remote.CreateBoard(ctx, model.BoardSpec{
		Key: "trw", Name: "Tree Wire", Prefix: "TR", Workflow: model.W1Default,
	}, itAgent)
	if err != nil {
		t.Fatalf("create board: %v", err)
	}

	root, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{
		Title: "ship the release",
		Children: []model.TaskSpec{
			{Title: "cut branch", Children: []model.TaskSpec{{Title: "tag"}}},
			{Title: "write notes"},
		},
	}, itAgent)
	if err != nil {
		t.Fatalf("create tree: %v", err)
	}
	// The task-key prefix is derived from the returned root key, not
	// assumed — the remote create-board face does not currently carry the
	// board's Prefix (the engine defaults it to "LIA"). The root is the
	// first task on the fresh board; children follow in depth-first order
	// (the same numbering the logic face assigns — decompose_test.go):
	// child one, then child one's child, then child two.
	dash := strings.LastIndex(root.Key, "-")
	if dash < 0 {
		t.Fatalf("root key %q is not prefix-number", root.Key)
	}
	rootNum, err := strconv.Atoi(root.Key[dash+1:])
	if err != nil {
		t.Fatalf("root key %q number: %v", root.Key, err)
	}
	childKey := func(offset int) string {
		return root.Key[:dash] + "-" + strconv.Itoa(rootNum+offset)
	}

	c1, err := remote.GetTask(ctx, board.Key, childKey(1), itAgent)
	if err != nil {
		t.Fatalf("get child one: %v", err)
	}
	if c1.Task.Title != "cut branch" || c1.Task.Parent == nil || *c1.Task.Parent != root.Key {
		t.Fatalf("child one = %q parent=%v, want %q under %s", c1.Task.Title, c1.Task.Parent, "cut branch", root.Key)
	}

	gc, err := remote.GetTask(ctx, board.Key, childKey(2), itAgent)
	if err != nil {
		t.Fatalf("get grandchild: %v", err)
	}
	if gc.Task.Title != "tag" || gc.Task.Parent == nil || *gc.Task.Parent != childKey(1) {
		t.Fatalf("grandchild = %q parent=%v, want %q under %s", gc.Task.Title, gc.Task.Parent, "tag", childKey(1))
	}

	c2, err := remote.GetTask(ctx, board.Key, childKey(3), itAgent)
	if err != nil {
		t.Fatalf("get child two: %v", err)
	}
	if c2.Task.Title != "write notes" || c2.Task.Parent == nil || *c2.Task.Parent != root.Key {
		t.Fatalf("child two = %q parent=%v, want %q under %s", c2.Task.Title, c2.Task.Parent, "write notes", root.Key)
	}

	// The container read: the root counts its DIRECT children (the
	// grandchild belongs to TR-2, not the root).
	rootB, err := remote.GetTask(ctx, board.Key, root.Key, itAgent)
	if err != nil {
		t.Fatalf("get root: %v", err)
	}
	if rootB.Task.ChildrenTotal == nil || *rootB.Task.ChildrenTotal != 2 {
		t.Fatalf("root children_total = %v, want 2", rootB.Task.ChildrenTotal)
	}
}
