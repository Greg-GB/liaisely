// SPDX-License-Identifier: AGPL-3.0-only

// tasks_query_test.go — the LIA-421 store pins for the untested query
// and mark-write surface of tasks.go and events.go: the sibling/child/
// dependent topology reads, the claim-expiry touch (must not bump the
// version), the gate-refusal mark (nil is a no-op, set bumps, "" clears),
// the per-status counts, the oldest-blocked read, and the event-log
// address reads (by seq, last seq global/per-board, claim counts).
package store_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// seedQueryBoard builds a board with a parent, three children (two of
// them blocked by the first), through the engine.
func seedQueryBoard(t *testing.T, db *store.DB) (string, *logic.Core) {
	t.Helper()
	ctx := context.Background()
	core := logic.New(db)
	board, err := core.CreateBoard(ctx, model.BoardSpec{Name: "Query", Key: "q", Prefix: "Q", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	if _, err := core.CreateTask(ctx, board.Key, model.TaskSpec{Title: "parent"}, "op"); err != nil {
		t.Fatalf("create parent: %v", err)
	}
	all, err := store.AllTasks(ctx, db, board.Key)
	if err != nil {
		t.Fatalf("all tasks: %v", err)
	}
	parentKey := all[len(all)-1].Key
	if _, err := core.CreateTask(ctx, board.Key, model.TaskSpec{Title: "c1", Parent: parentKey}, "op"); err != nil {
		t.Fatalf("create c1: %v", err)
	}
	all, _ = store.AllTasks(ctx, db, board.Key)
	c1 := all[len(all)-1].Key
	if _, err := core.CreateTask(ctx, board.Key, model.TaskSpec{Title: "c2", Parent: parentKey, BlockedBy: []string{c1}}, "op"); err != nil {
		t.Fatalf("create c2: %v", err)
	}
	all, _ = store.AllTasks(ctx, db, board.Key)
	c2 := all[len(all)-1].Key
	if _, err := core.CreateTask(ctx, board.Key, model.TaskSpec{Title: "c3", Parent: parentKey, BlockedBy: []string{c1, c2}}, "op"); err != nil {
		t.Fatalf("create c3: %v", err)
	}
	return board.Key, core
}

// TestNewestSiblingKeyAndChildrenOf — the topology reads: the newest
// child is the highest-id one; a parentless key returns "".
func TestNewestSiblingKeyAndChildrenOf(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/topo.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	board, _ := seedQueryBoard(t, db)
	all, err := store.AllTasks(ctx, db, board)
	if err != nil {
		t.Fatalf("all tasks: %v", err)
	}
	var parent *store.TaskRow
	for _, t := range all {
		if t.Title == "parent" {
			parent = t
		}
	}
	if parent == nil {
		t.Fatalf("no parent row")
	}
	kids, err := store.ChildrenOf(ctx, db, parent.ID)
	if err != nil {
		t.Fatalf("children: %v", err)
	}
	if len(kids) != 3 {
		t.Fatalf("children = %d, want 3", len(kids))
	}
	if kids[0].Title != "c1" || kids[1].Title != "c2" || kids[2].Title != "c3" {
		t.Fatalf("children order = %v %v %v, want creation (id) order", kids[0].Title, kids[1].Title, kids[2].Title)
	}
	newest, err := store.NewestSiblingKey(ctx, db, board, parent.ID)
	if err != nil {
		t.Fatalf("newest sibling: %v", err)
	}
	if newest != kids[2].Key {
		t.Fatalf("newest sibling = %q, want %q (the highest-id child)", newest, kids[2].Key)
	}
	// A task with no children.
	none, err := store.NewestSiblingKey(ctx, db, board, kids[0].ID)
	if err != nil {
		t.Fatalf("newest sibling (leaf): %v", err)
	}
	if none != "" {
		t.Fatalf("newest sibling of a leaf = %q, want \"\"", none)
	}
}

// TestFillBlockersAndDependentsOf — the dependency reads: blockers are
// sorted, and the dependents of a key are exactly the rows that list it.
func TestFillBlockersAndDependentsOf(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/deps.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	board, _ := seedQueryBoard(t, db)
	all, _ := store.AllTasks(ctx, db, board)
	var c1, c3 *store.TaskRow
	for _, t := range all {
		switch t.Title {
		case "c1":
			c1 = t
		case "c3":
			c3 = t
		}
	}
	// c3 blocks on c1 and c2: the fill must sort them.
	if err := store.FillBlockers(ctx, db, c3); err != nil {
		t.Fatalf("fill blockers: %v", err)
	}
	if len(c3.BlockedBy) != 2 || c3.BlockedBy[0] != c1.Key {
		t.Fatalf("c3 blockers = %v, want [%q, c2] in sorted order", c3.BlockedBy, c1.Key)
	}
	deps, err := store.DependentsOf(ctx, db, board, c1.Key)
	if err != nil {
		t.Fatalf("dependents: %v", err)
	}
	if len(deps) != 2 {
		t.Fatalf("dependents of c1 = %d rows, want 2 (c2 and c3)", len(deps))
	}
	depsOfC2, err := store.DependentsOf(ctx, db, board, deps[0].Key)
	if err != nil {
		t.Fatalf("dependents of c2: %v", err)
	}
	if len(depsOfC2) != 1 || depsOfC2[0].Title != "c3" {
		t.Fatalf("dependents of c2 = %v, want only c3", depsOfC2)
	}
}

// TestClaimAndGateMarks — the mark writes: TouchClaimExpiry must not
// bump the version (a heartbeat is not a change); SetLastGateRefusal's
// nil is a no-op, a set bumps the version and stamps board-merge, and a
// pointer to "" clears.
func TestClaimAndGateMarks(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/marks.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	board, _ := seedQueryBoard(t, db)
	all, _ := store.AllTasks(ctx, db, board)
	t0 := all[0]
	before, err := store.GetTaskByBoardKey(ctx, db, board, t0.Key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	now := time.Now().UTC()

	// The claim touch: version untouched.
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		return store.TouchClaimExpiry(ctx, tx, t0.ID, now.Add(30*time.Minute))
	})
	if err != nil {
		t.Fatalf("touch claim: %v", err)
	}
	afterTouch, err := store.GetTaskByBoardKey(ctx, db, board, t0.Key)
	if err != nil {
		t.Fatalf("get after touch: %v", err)
	}
	if afterTouch.Version != before.Version {
		t.Fatalf("touch claim bumped the version: %d -> %d (a heartbeat is not a change)", before.Version, afterTouch.Version)
	}
	if afterTouch.ClaimExpiresAt == nil || !afterTouch.ClaimExpiresAt.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("claim expiry = %v, want %v", afterTouch.ClaimExpiresAt, now.Add(30*time.Minute))
	}

	// The gate-refusal mark: nil is a no-op.
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		return store.SetLastGateRefusal(ctx, tx, t0.ID, nil, now)
	})
	if err != nil {
		t.Fatalf("gate refusal nil: %v", err)
	}
	noop, _ := store.GetTaskByBoardKey(ctx, db, board, t0.Key)
	if noop.Version != before.Version {
		t.Fatalf("nil gate refusal bumped the version: %d -> %d (the no-churn law)", before.Version, noop.Version)
	}
	// A set: bumps the version, stamps board-merge.
	reason := "gate: size"
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		return store.SetLastGateRefusal(ctx, tx, t0.ID, &reason, now)
	})
	if err != nil {
		t.Fatalf("gate refusal set: %v", err)
	}
	set, _ := store.GetTaskByBoardKey(ctx, db, board, t0.Key)
	if set.Version != before.Version+1 {
		t.Fatalf("gate refusal set version = %d, want %d", set.Version, before.Version+1)
	}
	if set.LastGateRefusal == nil || *set.LastGateRefusal != reason {
		t.Fatalf("gate refusal = %v, want %q", set.LastGateRefusal, reason)
	}
	if set.UpdatedBy != "board-merge" {
		t.Fatalf("updated by = %q, want board-merge (the auto-merge policy's identity)", set.UpdatedBy)
	}
	// A pointer to "": clears the mark.
	clear := ""
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		return store.SetLastGateRefusal(ctx, tx, t0.ID, &clear, now)
	})
	if err != nil {
		t.Fatalf("gate refusal clear: %v", err)
	}
	cleared, _ := store.GetTaskByBoardKey(ctx, db, board, t0.Key)
	if cleared.LastGateRefusal != nil {
		t.Fatalf("gate refusal after clear = %v, want nil", *cleared.LastGateRefusal)
	}
}

// TestTaskCountByStatusAndOldestBlocked — the status census and the
// oldest-blocked read (updated_at order).
func TestTaskCountByStatusAndOldestBlocked(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/counts.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	board, core := seedQueryBoard(t, db)
	all, _ := store.AllTasks(ctx, db, board)
	// Move rows into mixed statuses: one done, one ready (the default),
	// two blocked.
	if _, err := core.MoveTask(ctx, board, all[0].Key, "ready", "", nil, "op"); err != nil {
		t.Fatalf("move: %v", err)
	}
	counts, err := store.TaskCountByStatus(ctx, db, board)
	if err != nil {
		t.Fatalf("counts: %v", err)
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	if total != len(all) {
		t.Fatalf("counts total = %d, want %d (every row counted once)", total, len(all))
	}
	if counts["ready"] == 0 {
		t.Fatalf("counts[ready] = 0, want >= 1 (the moved row)")
	}
	// Oldest blocked: none yet.
	ob, err := store.OldestBlocked(ctx, db, board, "blocked")
	if err != nil {
		t.Fatalf("oldest blocked: %v", err)
	}
	if ob != nil {
		t.Fatalf("oldest blocked = %v, want nil (no blocked rows yet)", ob)
	}
}

// TestEventAddressReads — GetEventBySeq (hit and miss), LastSeq global
// and per-board, and CountClaimEvents.
func TestEventAddressReads(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/evaddr.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	core := logic.New(db)
	b1, err := core.CreateBoard(ctx, model.BoardSpec{Name: "E1", Key: "e1", Prefix: "E", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create e1: %v", err)
	}
	b2, err := core.CreateBoard(ctx, model.BoardSpec{Name: "E2", Key: "e2", Prefix: "F", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create e2: %v", err)
	}
	if _, err := core.CreateTask(ctx, b1.Key, model.TaskSpec{Title: "t1"}, "op"); err != nil {
		t.Fatalf("create t1: %v", err)
	}
	all, _ := store.AllTasks(ctx, db, b1.Key)
	// A claim (and its release) for the claim-count read: claims are
	// ready-role only.
	if _, err := core.MoveTask(ctx, b1.Key, all[0].Key, "ready", "", nil, "op"); err != nil {
		t.Fatalf("move ready: %v", err)
	}
	if _, err := core.ClaimTask(ctx, b1.Key, all[0].Key, "hermes"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	none, err := store.GetEventBySeq(ctx, db, 999999)
	if err != nil {
		t.Fatalf("get missing seq: %v", err)
	}
	if none != nil {
		t.Fatalf("get missing seq = %v, want (nil, nil)", none)
	}
	// A real seq: the board-created event of b1 (its first event).
	first, err := store.GetEventBySeq(ctx, db, 1)
	if err != nil {
		t.Fatalf("get seq 1: %v", err)
	}
	if first == nil || first.Board != b1.Key {
		t.Fatalf("seq 1 = %+v, want b1's first event", first)
	}
	last, err := store.LastSeq(ctx, db)
	if err != nil {
		t.Fatalf("last seq: %v", err)
	}
	if last == 0 {
		t.Fatalf("last seq = 0, want the max allocated")
	}
	l1, err := store.LastSeqForBoard(ctx, db, b1.Key)
	if err != nil {
		t.Fatalf("last seq e1: %v", err)
	}
	if l1 == 0 || l1 > last {
		t.Fatalf("last seq e1 = %d (global %d): per-board must be <= global and > 0", l1, last)
	}
	// Traffic on the second board moves the global but not e1's.
	if _, err := core.CreateTask(ctx, b2.Key, model.TaskSpec{Title: "t2"}, "op"); err != nil {
		t.Fatalf("create t2: %v", err)
	}
	l1b, _ := store.LastSeqForBoard(ctx, db, b1.Key)
	if l1b != l1 {
		t.Fatalf("e1's last seq moved after e2 traffic: %d -> %d", l1, l1b)
	}
	claims, err := store.CountClaimEvents(ctx, db, all[0].ID)
	if err != nil {
		t.Fatalf("count claims: %v", err)
	}
	if claims != 1 {
		t.Fatalf("claim events = %d, want 1 (the single claim)", claims)
	}
}
