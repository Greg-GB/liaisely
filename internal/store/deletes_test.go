// SPDX-License-Identifier: AGPL-3.0-only

// deletes_test.go — the D5 store gate (plan M7 §4.6): the per-verb
// refusal matrix, the explicit cascades, and the invariant that a delete
// NEVER rewrites or drops event rows (the audit log is reconstructable
// forever; events of deleted rows keep their task refs and render raw).
// LIA-163 added one append per delete — a global audit row (board=”) in
// the same WriteTx; a failed audit append rolls the whole delete back.
//
// Store-level by construction: no engine on the path, so the fixtures
// call the store directly (board row + task rows + events) with the same
// helpers the engine uses. The API-level gate (internal/api/deletes_test.go)
// re-runs this matrix end-to-end against a live server.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

func openDeletesTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "deletes.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// mkBoard inserts a board row with the built-in W1 workflow (start
// backlog, end done/cancelled) plus its board-created event — the same
// JSON and event the engine stores.
func mkBoard(t *testing.T, db *DB, key string) {
	t.Helper()
	wfJSON, err := json.Marshal(model.W1Default)
	if err != nil {
		t.Fatalf("marshal workflow: %v", err)
	}
	err = WriteTx(context.Background(), db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(context.Background(),
			`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
			 VALUES (?, ?, 'T', ?, ?)`,
			key, key, string(wfJSON), nowText(time.Now())); err != nil {
			return err
		}
		_, err := AppendEvent(context.Background(), tx, key, nil,
			string(model.EventBoardCreated), "test", "{}", time.Now())
		return err
	})
	if err != nil {
		t.Fatalf("board %s: %v", key, err)
	}
}

// mkTask inserts a task row plus its single task-created event (the
// engine's CreateTask appends exactly one).
func mkTask(t *testing.T, db *DB, board, key, status string, blockedBy []string) int64 {
	t.Helper()
	var id int64
	err := WriteTx(context.Background(), db, func(tx *sql.Tx) error {
		var e error
		id, e = NextTaskID(context.Background(), tx)
		if e != nil {
			return e
		}
		id, e = CreateTask(context.Background(), tx, &TaskRow{
			Board: board, Key: key, Title: key, Status: status,
			CreatedBy: "test", UpdatedBy: "test",
			CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}, blockedBy)
		if e != nil {
			return e
		}
		_, e = AppendEvent(context.Background(), tx, board, &id,
			string(model.EventTaskCreated), "test", "{}", time.Now())
		return e
	})
	if err != nil {
		t.Fatalf("task %s: %v", key, err)
	}
	return id
}

func countRows(t *testing.T, db *DB, table, where string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM "+table+" WHERE "+where, args...).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func boardEventSeqs(t *testing.T, db *DB, board string) []int64 {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		"SELECT seq FROM events WHERE board = ? ORDER BY seq", board)
	if err != nil {
		t.Fatalf("event seqs: %v", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var s int64
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan seq: %v", err)
		}
		out = append(out, s)
	}
	return out
}

// assertSameEvents pins the audit-log invariant: the event table of a
// deleted board is byte-identical (same seqs in order) after the delete.
func assertSameEvents(t *testing.T, db *DB, board string, before []int64) {
	t.Helper()
	after := boardEventSeqs(t, db, board)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("event table changed by delete: before=%v after=%v (invariant: the audit log is never touched)", before, after)
	}
}

// ---- board ---------------------------------------------------------------

// Fault: the per-board liveness table missing — DeleteBoard aborts and
// the transaction rolls back: the board and everything it owns survive
// (the cascade is transactional, M11 LIA-129).
func TestDeleteBoard_BoardAgentsFault(t *testing.T) {
	db := openDeletesTestDB(t)
	ctx := context.Background()
	mkBoard(t, db, "x")
	if _, err := db.ExecContext(ctx, "DROP TABLE board_agents"); err != nil {
		t.Fatalf("drop board_agents: %v", err)
	}
	if err := DeleteBoard(ctx, db, "x", false, "tester"); err == nil {
		t.Fatal("delete = nil, want an error (the board_agents cascade failed)")
	}
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM boards WHERE key = 'x'").Scan(&n); err != nil {
		t.Fatalf("count boards: %v", err)
	}
	if n != 1 {
		t.Fatal("the board row disappeared — the tx must roll back on a cascade fault")
	}
}

// The per-verb matrix, board side: no tasks → ok; live task → CONFLICT;
// live task + force → ok; only terminal tasks → ok; unknown → NOT_FOUND.
func TestDeleteBoard_Matrix(t *testing.T) {
	db := openDeletesTestDB(t)
	ctx := context.Background()

	mkBoard(t, db, "empty")
	if err := DeleteBoard(ctx, db, "empty", false, "tester"); err != nil {
		t.Fatalf("delete empty board: %v", err)
	}
	if countRows(t, db, "boards", "key = ?", "empty") != 0 {
		t.Fatal("board row still present")
	}

	mkBoard(t, db, "live")
	mkTask(t, db, "live", "T-1", "backlog", nil)
	err := DeleteBoard(ctx, db, "live", false, "tester")
	if e, _ := model.As(err); e == nil || e.Code != model.CodeConflict {
		t.Fatalf("live board: err = %v, want CONFLICT", err)
	}
	if countRows(t, db, "boards", "key = ?", "live") != 1 {
		t.Fatal("refused delete removed the board anyway")
	}
	if err := DeleteBoard(ctx, db, "live", true, "tester"); err != nil {
		t.Fatalf("force delete: %v", err)
	}
	if countRows(t, db, "boards", "key = ?", "live") != 0 ||
		countRows(t, db, "tasks", "board = ?", "live") != 0 {
		t.Fatal("force delete left rows behind")
	}

	mkBoard(t, db, "terminal")
	mkTask(t, db, "terminal", "T-1", "done", nil)
	if err := DeleteBoard(ctx, db, "terminal", false, "tester"); err != nil {
		t.Fatalf("terminal-only board is deletable without force: %v", err)
	}

	err = DeleteBoard(ctx, db, "nope", false, "tester")
	if e, _ := model.As(err); e == nil || e.Code != model.CodeNotFound {
		t.Fatalf("unknown board: err = %v, want NOT_FOUND", err)
	}
}

// The cascade: comments, blockers (both directions), A2A join rows all go
// with the board; the event table is byte-identical afterwards.
func TestDeleteBoard_Cascade_EventsUntouched(t *testing.T) {
	db := openDeletesTestDB(t)
	ctx := context.Background()
	mkBoard(t, db, "bc")
	idA := mkTask(t, db, "bc", "T-1", "in_progress", nil)
	mkTask(t, db, "bc", "T-2", "backlog", []string{"T-1"})

	// A comment on A, an A2A join row for A.
	err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		if _, err := AddComment(ctx, tx, idA, "cli", "wip", "x", time.Now()); err != nil {
			return err
		}
		return CreateA2ATask(ctx, tx, &A2ATaskRow{
			A2AID: "a2a-1", ContextID: "ctx-1", Board: "bc", TaskKey: "T-1",
			StatusState: "TASK_STATE_WORKING", StatusAt: time.Now(),
			UserMessage: "{}", History: nil, CreatedAt: time.Now(),
		})
	})
	if err != nil {
		t.Fatalf("fixtures: %v", err)
	}
	if countRows(t, db, "comments", "1=1") != 1 {
		t.Fatal("fixture: comment not present")
	}
	if countRows(t, db, "task_blockers", "1=1") != 1 {
		t.Fatal("fixture: blocker not present")
	}
	if countRows(t, db, "a2a_tasks", "1=1") != 1 {
		t.Fatal("fixture: a2a row not present")
	}
	before := boardEventSeqs(t, db, "bc")

	if err := DeleteBoard(ctx, db, "bc", true, "tester"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	for table, want := range map[string]int{
		"boards": 0, "tasks": 0, "comments": 0, "task_blockers": 0, "a2a_tasks": 0,
	} {
		if n := countRows(t, db, table, "1=1"); n != want {
			t.Fatalf("%s rows after board delete = %d, want %d", table, n, want)
		}
	}
	assertSameEvents(t, db, "bc", before)
}

// ---- task ------------------------------------------------------------------

// The per-verb matrix, task side: terminal → ok; never-started → ok;
// start-with-history → CONFLICT; live-claimed → CONFLICT; unknown →
// NOT_FOUND.
func TestDeleteTask_Matrix(t *testing.T) {
	db := openDeletesTestDB(t)
	ctx := context.Background()
	mkBoard(t, db, "tm")
	mkTask(t, db, "tm", "T-1", "done", nil)
	mkTask(t, db, "tm", "T-2", "backlog", nil) // never started, no history
	idStarted := mkTask(t, db, "tm", "T-3", "backlog", nil)
	idClaimed := mkTask(t, db, "tm", "T-4", "in_progress", nil)

	// T-3 gets history: a comment.
	if err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err := AddComment(ctx, tx, idStarted, "cli", "hmm", "x", time.Now())
		return err
	}); err != nil {
		t.Fatalf("comment fixture: %v", err)
	}
	// T-4 holds a live claim.
	if _, err := db.ExecContext(ctx,
		`UPDATE tasks SET assignee = 'go', claim_expires_at = ? WHERE id = ?`,
		nowText(time.Now().Add(time.Hour)), idClaimed); err != nil {
		t.Fatalf("claim fixture: %v", err)
	}

	if err := DeleteTask(ctx, db, "tm", "T-1", "tester"); err != nil {
		t.Fatalf("terminal task is deletable: %v", err)
	}
	if err := DeleteTask(ctx, db, "tm", "T-2", "tester"); err != nil {
		t.Fatalf("never-started task is deletable: %v", err)
	}
	err := DeleteTask(ctx, db, "tm", "T-3", "tester")
	if e, _ := model.As(err); e == nil || e.Code != model.CodeConflict {
		t.Fatalf("start task with history: err = %v, want CONFLICT", err)
	}
	err = DeleteTask(ctx, db, "tm", "T-4", "tester")
	if e, _ := model.As(err); e == nil || e.Code != model.CodeConflict {
		t.Fatalf("live-claimed task: err = %v, want CONFLICT", err)
	}
	err = DeleteTask(ctx, db, "tm", "T-9", "tester")
	if e, _ := model.As(err); e == nil || e.Code != model.CodeNotFound {
		t.Fatalf("unknown task: err = %v, want NOT_FOUND", err)
	}
	if countRows(t, db, "tasks", "board = ?", "tm") != 2 {
		t.Fatal("refused deletes removed tasks anyway")
	}
}

// The event-count side of "never started": the create event alone is the
// baseline (deletable); a single move event makes the task started
// (refused). This pins the contract the predicate relies on: the engine
// appends exactly one task-created per create.
func TestDeleteTask_NeverStarted_EventCount(t *testing.T) {
	db := openDeletesTestDB(t)
	ctx := context.Background()
	mkBoard(t, db, "ns")
	id1 := mkTask(t, db, "ns", "T-1", "backlog", nil)
	id2 := mkTask(t, db, "ns", "T-2", "backlog", nil)
	// Give T-2 a move event (it was started and parked back).
	if err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err := AppendEvent(ctx, tx, "ns", &id2,
			string(model.EventTaskMoved), "go", `{"from":"ready","to":"backlog"}`, time.Now())
		return err
	}); err != nil {
		t.Fatalf("move event: %v", err)
	}
	_ = id1
	if err := DeleteTask(ctx, db, "ns", "T-1", "tester"); err != nil {
		t.Fatalf("create-event-only task is never started: %v", err)
	}
	err := DeleteTask(ctx, db, "ns", "T-2", "tester")
	if e, _ := model.As(err); e == nil || e.Code != model.CodeConflict {
		t.Fatalf("task with a move event is started: err = %v, want CONFLICT", err)
	}
}

// The cascade: the task's own blockers AND the blockers of other tasks
// that reference it (both directions in one predicate), plus its
// comments and A2A row, all go with it; the other task survives intact;
// the event table is byte-identical.
func TestDeleteTask_Cascade_EventsUntouched(t *testing.T) {
	db := openDeletesTestDB(t)
	ctx := context.Background()
	mkBoard(t, db, "tc")
	mkTask(t, db, "tc", "T-1", "backlog", []string{"T-2"}) // A blocked by B
	idB := mkTask(t, db, "tc", "T-2", "done", nil)         // B: terminal, deletable

	// A comment and an A2A row on B.
	err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		if _, err := AddComment(ctx, tx, idB, "cli", "wip", "x", time.Now()); err != nil {
			return err
		}
		return CreateA2ATask(ctx, tx, &A2ATaskRow{
			A2AID: "a2a-2", ContextID: "ctx-2", Board: "tc", TaskKey: "T-2",
			StatusState: "TASK_STATE_COMPLETED", StatusAt: time.Now(),
			UserMessage: "{}", History: nil, CreatedAt: time.Now(),
		})
	})
	if err != nil {
		t.Fatalf("fixtures: %v", err)
	}
	if countRows(t, db, "task_blockers", "1=1") != 1 {
		t.Fatal("fixture: blocker not present")
	}
	before := boardEventSeqs(t, db, "tc")

	if err := DeleteTask(ctx, db, "tc", "T-2", "tester"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if countRows(t, db, "tasks", "key = ?", "T-2") != 0 {
		t.Fatal("task row still present")
	}
	if countRows(t, db, "comments", "1=1") != 0 || countRows(t, db, "a2a_tasks", "1=1") != 0 {
		t.Fatal("comments/a2a rows still reference the deleted task")
	}
	// A's blocker row referenced T-2 by key: it must be gone (the both-
	// directions predicate), and A itself survives.
	if n := countRows(t, db, "task_blockers", "blocker_key = ?", "T-2"); n != 0 {
		t.Fatalf("%d blocker rows still reference deleted T-2", n)
	}
	tA, err := GetTaskByBoardKey(ctx, db, "tc", "T-1")
	if err != nil {
		t.Fatalf("get T-1: %v", err)
	}
	if tA == nil {
		t.Fatal("T-1 (which was blocked by T-2) was deleted too")
	}
	if len(tA.BlockedBy) != 0 {
		t.Fatalf("T-1 blockers = %v, want [] (its blocker T-2 was deleted)", tA.BlockedBy)
	}
	assertSameEvents(t, db, "tc", before)
}

// ---- agent ---------------------------------------------------------------

// The per-verb matrix, agent side: unknown → NOT_FOUND; alive →
// CONFLICT; dead + holding a live claim → CONFLICT naming the task;
// dead + no holds → ok (the personal token goes with the row);
// dead + EXPIRED claim → ok (the gate is a LIVE claim, not any assignee).
func TestDeleteAgentChecked_Matrix(t *testing.T) {
	db := openDeletesTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	window := 5 * time.Minute

	mkAgent := func(name string, lastSeen time.Time, tokenHash string) {
		t.Helper()
		const sqlText = `INSERT INTO agents (name, capabilities_json, first_seen, last_seen, token_hash)
			 VALUES (?, '[]', ?, ?, ?)`
		args := []any{name, nowText(lastSeen), nowText(lastSeen)}
		if tokenHash == "" {
			args = append(args, nil)
		} else {
			args = append(args, tokenHash)
		}
		if _, err := db.ExecContext(ctx, sqlText, args...); err != nil {
			t.Fatalf("agent %s fixture: %v", name, err)
		}
	}

	mkAgent("alive", now.Add(-time.Minute), "")
	err := DeleteAgentChecked(ctx, db, "alive", now, window, "tester")
	if e, _ := model.As(err); e == nil || e.Code != model.CodeConflict {
		t.Fatalf("alive agent: err = %v, want CONFLICT", err)
	}

	// holding: dead by liveness, but holds a live claim on some board.
	mkTask(t, db, "am", "T-1", "in_progress", nil)
	if _, err := db.ExecContext(ctx,
		`UPDATE tasks SET assignee = 'holding', claim_expires_at = ? WHERE key = 'T-1'`,
		nowText(now.Add(time.Hour))); err != nil {
		t.Fatalf("claim fixture: %v", err)
	}
	mkAgent("holding", now.Add(-time.Hour), "")
	err = DeleteAgentChecked(ctx, db, "holding", now, window, "tester")
	if e, _ := model.As(err); e == nil || e.Code != model.CodeConflict {
		t.Fatalf("holding agent: err = %v, want CONFLICT", err)
	}

	// dead + no holds: ok; the row (and its token) is gone.
	mkAgent("gone", now.Add(-time.Hour), "deadbeef")
	if err := DeleteAgentChecked(ctx, db, "gone", now, window, "tester"); err != nil {
		t.Fatalf("dead agent with no holds is deletable: %v", err)
	}
	row, err := GetAgent(ctx, db, "gone")
	if err != nil {
		t.Fatalf("get gone: %v", err)
	}
	if row != nil {
		t.Fatal("agent row still present")
	}
	// LIA-163: the delete leaves a durable audit row in the global
	// namespace (board=''), committed in the same WriteTx. LIA-686:
	// the payload names what the row carried at deletion.
	var auditActor, auditData string
	if err := db.QueryRowContext(ctx,
		`SELECT actor, data_json FROM events WHERE board='' AND kind='agent-deleted' AND json_extract(data_json,'$.agent')='gone'`).
		Scan(&auditActor, &auditData); err != nil {
		t.Fatalf("agent-deleted audit row: %v", err)
	}
	if auditActor != "tester" || auditData != `{"agent":"gone","capabilities":"","roles":""}` {
		t.Fatalf("audit row = %q %q, want actor tester and the (empty) capability/role sets named", auditActor, auditData)
	}

	// LIA-686: a role-carrying agent — the audit must name the removed
	// sets, so the deletion of a reviewer is reconstructable.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO agents (name, capabilities_json, roles_json, first_seen, last_seen, token_hash)
		 VALUES ('reviewer-gone', '["coding","testing"]', '["reviewer"]', ?, ?, NULL)`,
		nowText(now.Add(-time.Hour)), nowText(now.Add(-time.Hour))); err != nil {
		t.Fatalf("role-carrying agent fixture: %v", err)
	}
	if err := DeleteAgentChecked(ctx, db, "reviewer-gone", now, window, "tester"); err != nil {
		t.Fatalf("dead role-carrying agent is deletable: %v", err)
	}
	if err := db.QueryRowContext(ctx,
		`SELECT data_json FROM events WHERE board='' AND kind='agent-deleted' AND json_extract(data_json,'$.agent')='reviewer-gone'`).
		Scan(&auditData); err != nil {
		t.Fatalf("role-carrying agent-deleted audit row: %v", err)
	}
	if auditData != `{"agent":"reviewer-gone","capabilities":"coding,testing","roles":"reviewer"}` {
		t.Fatalf("audit row = %q, want the removed capability and role sets named", auditData)
	}

	// dead + EXPIRED claim: not a live hold → deletable.
	mkTask(t, db, "am", "T-2", "in_progress", nil)
	if _, err := db.ExecContext(ctx,
		`UPDATE tasks SET assignee = 'expired', claim_expires_at = ? WHERE key = 'T-2'`,
		nowText(now.Add(-time.Hour))); err != nil {
		t.Fatalf("claim fixture: %v", err)
	}
	mkAgent("expired", now.Add(-2*time.Hour), "")
	if err := DeleteAgentChecked(ctx, db, "expired", now, window, "tester"); err != nil {
		t.Fatalf("dead agent with an EXPIRED claim is deletable: %v", err)
	}

	// unknown: NOT_FOUND.
	err = DeleteAgentChecked(ctx, db, "nope", now, window, "tester")
	if e, _ := model.As(err); e == nil || e.Code != model.CodeNotFound {
		t.Fatalf("unknown agent: err = %v, want NOT_FOUND", err)
	}
}

// LIA-163: the audit append shares the delete's WriteTx. A failing audit
// insert aborts the whole transaction — the delete never lands without
// its audit row. A BEFORE-insert trigger is the deterministic failure.
func TestDeleteRollsBackWhenAuditAppendFails(t *testing.T) {
	db := openDeletesTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

	mkBoard(t, db, "rb")
	mkTask(t, db, "rb", "T-1", "backlog", nil)
	if _, err := db.ExecContext(ctx,
		`INSERT INTO agents (name, capabilities_json, first_seen, last_seen, token_hash)
		 VALUES ('rb-agent', '[]', ?, ?, NULL)`, nowText(now), nowText(now)); err != nil {
		t.Fatalf("agent fixture: %v", err)
	}

	if _, err := db.ExecContext(ctx, `CREATE TRIGGER forced_audit_fail BEFORE INSERT ON events
		WHEN NEW.kind IN ('task-deleted', 'board-deleted', 'agent-deleted')
		BEGIN SELECT RAISE(ABORT, 'forced audit failure'); END`); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	defer db.Exec(`DROP TRIGGER forced_audit_fail`)

	for _, del := range []struct {
		verb string
		call func() error
	}{
		{"task", func() error { return DeleteTask(ctx, db, "rb", "T-1", "tester") }},
		{"board", func() error { return DeleteBoard(ctx, db, "rb", true, "tester") }},
		{"agent", func() error {
			return DeleteAgentChecked(ctx, db, "rb-agent", now, 5*time.Minute, "tester")
		}},
	} {
		if err := del.call(); err == nil {
			t.Fatalf("%s delete succeeded despite the forced audit failure", del.verb)
		}
	}

	// Nothing vanished: task, board and agent all survived their aborted txs.
	var n int
	for _, q := range []string{
		`SELECT COUNT(*) FROM tasks WHERE board = 'rb' AND key = 'T-1'`,
		`SELECT COUNT(*) FROM boards WHERE key = 'rb'`,
		`SELECT COUNT(*) FROM agents WHERE name = 'rb-agent'`,
		`SELECT COUNT(*) FROM events WHERE kind IN ('task-deleted','board-deleted','agent-deleted')`,
	} {
		if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil {
			t.Fatalf("count %q: %v", q, err)
		}
		if n != 1 && !strings.Contains(q, "events") {
			t.Fatalf("row survived audit failure but vanished anyway (%q: %d)", q, n)
		}
		if n != 0 && strings.Contains(q, "events") {
			t.Fatalf("aborted delete left audit rows behind: %d", n)
		}
	}
}
