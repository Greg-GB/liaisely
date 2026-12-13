// SPDX-License-Identifier: AGPL-3.0-only

// misc_query_test.go — the LIA-421 store pins for the remaining
// untested query surface: the board census (list/count/workflow
// replace), the agent roster (kind filter + last_seen order), the
// blocked-task read, the comment export, the filtered event log
// (board/kind/actor/task/limit/tail), the snapshot name, and the
// A2A create path's history join.
package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// TestSnapshotName — the name shape the prune keeps.
func TestSnapshotName(t *testing.T) {
	got := store.SnapshotName("2026-11-21T15-00-00Z")
	if got != "liaisely-2026-11-21T15-00-00Z.db" {
		t.Fatalf("snapshot name = %q, want liaisely-<stamp>.db", got)
	}
}

// TestBoardCensus — list (id order), count, and the workflow replace
// (a missing board key is an error).
func TestBoardCensus(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/boards.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if n, err := store.CountBoards(ctx, db); err != nil || n != 0 {
		t.Fatalf("fresh count = (%d, %v), want (0, nil)", n, err)
	}
	core := logic.New(db)
	b1, err := core.CreateBoard(ctx, model.BoardSpec{Name: "B1", Key: "b1", Prefix: "A", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create b1: %v", err)
	}
	b2, err := core.CreateBoard(ctx, model.BoardSpec{Name: "B2", Key: "b2", Prefix: "B", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create b2: %v", err)
	}
	boards, err := store.ListBoards(ctx, db)
	if err != nil {
		t.Fatalf("list boards: %v", err)
	}
	if len(boards) != 2 || boards[0].Key != b1.Key || boards[1].Key != b2.Key {
		t.Fatalf("boards = %d rows (first %v), want b1 then b2 in id order", len(boards), boards)
	}
	if n, err := store.CountBoards(ctx, db); err != nil || n != 2 {
		t.Fatalf("count = (%d, %v), want (2, nil)", n, err)
	}
	// Workflow replace: switch b2 to the review-gated workflow.
	wfJSON, err := json.Marshal(model.W2ReviewGated)
	if err != nil {
		t.Fatalf("marshal workflow: %v", err)
	}
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		return store.SetBoardWorkflow(ctx, tx, b2.Key, string(wfJSON))
	})
	if err != nil {
		t.Fatalf("set workflow: %v", err)
	}
	boards, _ = store.ListBoards(ctx, db)
	if boards[1].WorkflowJSON != string(wfJSON) {
		t.Fatalf("workflow after replace = %q, want the W2 JSON", boards[1].WorkflowJSON)
	}
	// A missing board key is an error, not a silent no-op.
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		return store.SetBoardWorkflow(ctx, tx, "no-such", string(wfJSON))
	})
	if err == nil {
		t.Fatalf("set workflow on a missing board must fail")
	}
}

// TestAgentRosterAndBlockedTask — the roster lists agent-kind rows in
// last_seen order (operator rows are the human authority, not roster
// entries), and the blocked-task read names the agent's blocked row.
func TestAgentRosterAndBlockedTask(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/agents.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	now := time.Now().UTC()
	for _, name := range []string{"hermes", "opencode"} {
		if err := store.UpsertAgent(ctx, db, name, "", 0, now.Add(time.Minute*time.Duration(len(name)))); err != nil {
			t.Fatalf("upsert %s: %v", name, err)
		}
	}
	// An operator row: must not appear in the roster.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO agents (name, capabilities_json, first_seen, last_seen, kind)
		 VALUES ('greg-gb', '[]', ?, ?, 'operator')`,
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("seed operator: %v", err)
	}
	agents, err := store.ListAgents(ctx, db)
	if err != nil {
		t.Fatalf("list agents: %v", err)
	}
	if len(agents) != 2 {
		t.Fatalf("roster = %d rows, want 2 (the operator row is excluded)", len(agents))
	}
	// last_seen desc: opencode was upserted at now+8m, hermes at now+6m.
	if agents[0].Name != "opencode" || agents[1].Name != "hermes" {
		t.Fatalf("roster order = %v then %v, want last_seen desc (opencode upserted later)", agents[0].Name, agents[1].Name)
	}
	if agents[0].Kind != "agent" {
		t.Fatalf("kind = %q, want agent", agents[0].Kind)
	}

	// The blocked-task read: a claimed, blocked row.
	core := logic.New(db)
	board, err := core.CreateBoard(ctx, model.BoardSpec{Name: "A", Key: "ab", Prefix: "K", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	if _, err := core.CreateTask(ctx, board.Key, model.TaskSpec{Title: "blocked row"}, "op"); err != nil {
		t.Fatalf("create task: %v", err)
	}
	all, _ := store.AllTasks(ctx, db, board.Key)
	if _, err := core.MoveTask(ctx, board.Key, all[0].Key, "ready", "", nil, "op"); err != nil {
		t.Fatalf("move ready: %v", err)
	}
	if _, err := core.ClaimTask(ctx, board.Key, all[0].Key, "hermes"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	// A claimed row moves only by its assignee (the engine law).
	if _, err := core.MoveTask(ctx, board.Key, all[0].Key, "blocked", "waiting on infra", nil, "hermes"); err != nil {
		t.Fatalf("move blocked: %v", err)
	}
	key, err := store.BlockedTaskOf(ctx, db, board.Key, "hermes", "blocked")
	if err != nil {
		t.Fatalf("blocked task: %v", err)
	}
	if key != all[0].Key {
		t.Fatalf("blocked task = %q, want %q", key, all[0].Key)
	}
	// An agent with no blocked row: the empty string, not an error.
	none, err := store.BlockedTaskOf(ctx, db, board.Key, "opencode", "blocked")
	if err != nil {
		t.Fatalf("blocked task (none): %v", err)
	}
	if none != "" {
		t.Fatalf("blocked task for an unblocked agent = %q, want \"\"", none)
	}
}

// TestListEventsFiltered — the filtered event log: the board, kind,
// actor, and task filters compose; a task key no row owns resolves to
// an empty page (the filter law, not an error); since/limit and tail
// page the log.
func TestListEventsFiltered(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/filt.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	core := logic.New(db)
	b1, err := core.CreateBoard(ctx, model.BoardSpec{Name: "F1", Key: "f1", Prefix: "F", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create f1: %v", err)
	}
	if _, err := core.CreateBoard(ctx, model.BoardSpec{Name: "F2", Key: "f2", Prefix: "G", Workflow: model.W1Default}, "op"); err != nil {
		t.Fatalf("create f2: %v", err)
	}
	if _, err := core.CreateTask(ctx, b1.Key, model.TaskSpec{Title: "t1"}, "op"); err != nil {
		t.Fatalf("create t1: %v", err)
	}
	all, _ := store.AllTasks(ctx, db, b1.Key)
	if _, err := core.AddComment(ctx, b1.Key, all[0].Key, "c1", "", "hermes"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if _, err := core.AddComment(ctx, b1.Key, all[0].Key, "c2", "", "op"); err != nil {
		t.Fatalf("comment: %v", err)
	}

	// Board scope: only f1's events.
	b1ev, err := store.ListEventsFiltered(ctx, db, model.EventFilter{Board: b1.Key, Limit: 1000})
	if err != nil {
		t.Fatalf("board filter: %v", err)
	}
	for _, e := range b1ev {
		if e.Board != b1.Key {
			t.Fatalf("board filter leaked an event from %q", e.Board)
		}
	}
	// Kind: only comments (the comment event kind is "commented").
	comments, err := store.ListEventsFiltered(ctx, db, model.EventFilter{Board: b1.Key, Kind: "commented", Limit: 1000})
	if err != nil {
		t.Fatalf("kind filter: %v", err)
	}
	if len(comments) != 2 {
		t.Fatalf("kind filter = %d events, want the two comments", len(comments))
	}
	// Actor: only hermes's.
	hermes, err := store.ListEventsFiltered(ctx, db, model.EventFilter{Board: b1.Key, Actor: "hermes", Limit: 1000})
	if err != nil {
		t.Fatalf("actor filter: %v", err)
	}
	if len(hermes) != 1 || hermes[0].Kind != "commented" {
		t.Fatalf("actor filter = %v, want only hermes's comment", hermes)
	}
	// Task key: resolves to the row's events only.
	tasks, err := store.ListEventsFiltered(ctx, db, model.EventFilter{Board: b1.Key, Task: all[0].Key, Limit: 1000})
	if err != nil {
		t.Fatalf("task filter: %v", err)
	}
	if len(tasks) == 0 {
		t.Fatalf("task filter returned no events for %q", all[0].Key)
	}
	// A task key no row owns: an empty page, not an error.
	none, err := store.ListEventsFiltered(ctx, db, model.EventFilter{Board: b1.Key, Task: "F-999", Limit: 1000})
	if err != nil {
		t.Fatalf("unknown task filter: %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("unknown task key returned %d events, want an empty page", len(none))
	}
	// Since: only events after the first.
	since := b1ev[0].Seq
	after, err := store.ListEventsFiltered(ctx, db, model.EventFilter{Board: b1.Key, Since: since, Limit: 1000})
	if err != nil {
		t.Fatalf("since filter: %v", err)
	}
	if len(after) != len(b1ev)-1 {
		t.Fatalf("since filter = %d events, want %d (strictly after %d)", len(after), len(b1ev)-1, since)
	}
	// Limit: caps the page.
	page, err := store.ListEventsFiltered(ctx, db, model.EventFilter{Board: b1.Key, Limit: 2})
	if err != nil {
		t.Fatalf("limit filter: %v", err)
	}
	if len(page) != 2 {
		t.Fatalf("limit filter = %d events, want 2", len(page))
	}
	// Tail: the newest N, in seq order.
	tail, err := store.ListEventsFiltered(ctx, db, model.EventFilter{Board: b1.Key, Tail: 2})
	if err != nil {
		t.Fatalf("tail filter: %v", err)
	}
	if len(tail) != 2 || tail[0].Seq >= tail[1].Seq {
		t.Fatalf("tail filter = %v %v, want the two newest in seq order", tail[0].Seq, tail[1].Seq)
	}
	if tail[1].Seq != b1ev[len(b1ev)-1].Seq {
		t.Fatalf("tail end = %d, want the newest event %d", tail[1].Seq, b1ev[len(b1ev)-1].Seq)
	}
}

// TestA2ACreateHistoryJoin — the create path joins a pre-seeded history
// list into the stored JSON (joinJSON) and the read splits it back
// (splitJSONArray).
func TestA2ACreateHistoryJoin(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/a2ahistj.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	now := time.Now().UTC()
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		return store.CreateA2ATask(ctx, tx, &store.A2ATaskRow{
			A2AID: "a2a-h", ContextID: "ctx", Board: "b", TaskKey: "B-9",
			StatusState: "submitted", StatusAt: now,
			History: []string{`{"role":"user","parts":[{"text":"one"}]}`, `{"role":"agent","parts":[{"text":"two"}]}`},
			Version: 1, CreatedAt: now,
		})
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := store.GetA2ATask(ctx, db, "a2a-h")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.History) != 2 || got.History[0] != `{"role":"user","parts":[{"text":"one"}]}` || got.History[1] != `{"role":"agent","parts":[{"text":"two"}]}` {
		t.Fatalf("history round-trip = %v, want both entries intact", got.History)
	}
}

// TestCommentsForExport — the export read: a board's comments in id
// order, other boards' comments excluded.
func TestCommentsForExport(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/export.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	core := logic.New(db)
	b1, _ := core.CreateBoard(ctx, model.BoardSpec{Name: "E1", Key: "x1", Prefix: "X", Workflow: model.W1Default}, "op")
	b2, _ := core.CreateBoard(ctx, model.BoardSpec{Name: "E2", Key: "x2", Prefix: "Y", Workflow: model.W1Default}, "op")
	if _, err := core.CreateTask(ctx, b1.Key, model.TaskSpec{Title: "t1"}, "op"); err != nil {
		t.Fatalf("create t1: %v", err)
	}
	all1, _ := store.AllTasks(ctx, db, b1.Key)
	if _, err := core.CreateTask(ctx, b2.Key, model.TaskSpec{Title: "t2"}, "op"); err != nil {
		t.Fatalf("create t2: %v", err)
	}
	all2, _ := store.AllTasks(ctx, db, b2.Key)
	if _, err := core.AddComment(ctx, b1.Key, all1[0].Key, "first", "", "op"); err != nil {
		t.Fatalf("comment 1: %v", err)
	}
	if _, err := core.AddComment(ctx, b1.Key, all1[0].Key, "second", "", "op"); err != nil {
		t.Fatalf("comment 2: %v", err)
	}
	if _, err := core.AddComment(ctx, b2.Key, all2[0].Key, "other board", "", "op"); err != nil {
		t.Fatalf("comment 3: %v", err)
	}
	rows, err := store.CommentsForExport(ctx, db, b1.Key)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("export = %d rows, want 2 (the other board's comment is excluded)", len(rows))
	}
	if rows[0].Body != "first" || rows[1].Body != "second" {
		t.Fatalf("export order = %q, %q, want id order (first then second)", rows[0].Body, rows[1].Body)
	}
}
