// SPDX-License-Identifier: AGPL-3.0-only

// ordered_wire_test.go — the ordered-container flag through the REMOTE
// client (internal/api/client.go — the face the MCP server rides when it
// runs with --url, and the CLI's remote mode): the CreateTask wire body
// must carry Ordered, exactly as it carries steps, paths, artifacts,
// template, risk, recurrence, and children.
//
// Regression (the create-body-drop class): the remote client's create body
// had no Ordered field, so a remote create with ordered:true silently
// created an UNORDERED container — and the ordered container's behavior
// (each new child auto-blocked on the newest existing sibling, creation
// order becoming run order) never engaged. The fix retires the mirror: the
// client builds the REST face's own createTaskBody through the recursive
// specToCreateBody mapper, so the flag rides the wire by construction. This
// test pins the client wire and the end-to-end behavior, the same harness
// as steps_wire_test.go.
package api_test

import (
	"context"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// TestRemoteOrderedWire — create carries the ordered-container flag, a
// re-read proves it persisted (not just echoed), and the flag's behavior
// engages end to end: the first child carries no auto-blockers, the second
// is auto-blocked on the first (the newest sibling at its creation).
func TestRemoteOrderedWire(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()
	remote := api.NewRemote(e.ts.URL, itToken, itAgent)

	board, err := remote.CreateBoard(ctx, model.BoardSpec{
		Key: "ocw", Name: "Ordered Create Wire", Workflow: model.W1Default,
	}, itAgent)
	if err != nil {
		t.Fatalf("create board: %v", err)
	}

	// The ordered container: the flag must ride the wire. Pre-fix the
	// client body had no Ordered field, so ordered:true was dropped and
	// the row was created unordered.
	container, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{
		Title:   "the pipeline",
		Ordered: true,
	}, itAgent)
	if err != nil {
		t.Fatalf("create ordered container: %v", err)
	}
	if !container.Ordered {
		t.Fatalf("created ordered = %v, want true (the wire dropped it at create)", container.Ordered)
	}

	// A re-read proves it persisted (not just echoed).
	st, err := remote.GetTask(ctx, board.Key, container.Key, itAgent)
	if err != nil {
		t.Fatalf("get container: %v", err)
	}
	if !st.Task.Ordered {
		t.Fatalf("persisted ordered = %v, want true (the wire dropped it at create)", st.Task.Ordered)
	}

	// The ordered behavior, end to end. The first child has no siblings
	// yet, so it carries no auto-blockers.
	c1, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{
		Title: "step one", Parent: container.Key,
	}, itAgent)
	if err != nil {
		t.Fatalf("create child one: %v", err)
	}
	c1st, err := remote.GetTask(ctx, board.Key, c1.Key, itAgent)
	if err != nil {
		t.Fatalf("get child one: %v", err)
	}
	if len(c1st.Task.BlockedBy) != 0 {
		t.Fatalf("first child must have no auto-blockers: %v", c1st.Task.BlockedBy)
	}

	// The second child is auto-blocked on the newest existing sibling
	// (the first). Pre-fix the flag never reached the engine, so no
	// auto-blocker was wired and this list was empty.
	c2, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{
		Title: "step two", Parent: container.Key,
	}, itAgent)
	if err != nil {
		t.Fatalf("create child two: %v", err)
	}
	c2st, err := remote.GetTask(ctx, board.Key, c2.Key, itAgent)
	if err != nil {
		t.Fatalf("get child two: %v", err)
	}
	if len(c2st.Task.BlockedBy) != 1 || c2st.Task.BlockedBy[0] != c1.Key {
		t.Fatalf("child two must be blocked on child one (the newest sibling): %v", c2st.Task.BlockedBy)
	}
}
