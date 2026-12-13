// SPDX-License-Identifier: AGPL-3.0-only

// deletes.go — the D5 delete surface (plan M7 §4.6): board, task, and
// agent-row deletion with explicit cascades.
//
// Design (settled in the M7 D5 exploration):
//
//   - DELETE is an operator verb, not engine law. The engine's event log
//     is reconstructable forever: NO delete path ever touches the events
//     table (the D4 archive MOVE is the only exception, manifest-gated).
//     Events of deleted boards/tasks keep their (now unresolvable) task
//     refs; the lister renders them raw (documented audit note).
//
//   - The DSN has NO `foreign_keys=ON`: every FK in the schema is
//     decorative, so each cascade is explicit SQL here, in the same
//     order for every verb: a2a join rows, comments, blockers, task
//     rows, then the row itself.
//
//   - Refusal checks and the delete run in ONE WriteTx (BEGIN IMMEDIATE)
//     — no TOCTOU between "check" and "delete": a claim that lands
//     between our check and our DELETE cannot interpose, because the
//     writer is serialized and the read happens under the write lock.
//
//   - `now` and the liveness window are INJECTED (the store cannot
//     import logic): callers pass logic.LivenessWindow, so the liveness
//     rule has exactly one definition (M6 P4) and the tests can pin
//     the clock.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// endStartRoles extracts the status keys of the end- and start-role
// statuses from a board's stored workflow JSON. The delete predicates
// (board: "no live tasks"; task: "terminal or never started") are
// defined in workflow terms, so a custom workflow's terminal keys are
// honored, not just the built-ins.
func endStartRoles(workflowJSON string) (end, start []string, err error) {
	var wf model.Workflow
	if err := json.Unmarshal([]byte(workflowJSON), &wf); err != nil {
		return nil, nil, err
	}
	for _, s := range wf.Statuses {
		switch s.Role {
		case model.RoleEnd:
			end = append(end, s.Key)
		case model.RoleStart:
			start = append(start, s.Key)
		}
	}
	return end, start, nil
}

// countNonTerminal returns the number of board tasks whose status is not
// an end-role key (i.e. still live work).
func countNonTerminal(ctx context.Context, q Queryer, board string, endKeys []string) (int, error) {
	query := `SELECT COUNT(*) FROM tasks WHERE board = ?`
	args := []any{board}
	if len(endKeys) > 0 {
		query += ` AND status NOT IN (` + inPlaceholders(len(endKeys)) + `)`
		for _, k := range endKeys {
			args = append(args, k)
		}
	}
	var n int
	err := q.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

// taskHasHistory reports whether a task has any comment or any event
// other than the single `task-created` the engine appends on create
// (logic CreateTask). A start-status task with no history is
// "never started" and deletable.
func taskHasHistory(ctx context.Context, q Queryer, taskID int64) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM comments WHERE task_id = ?`, taskID).Scan(&n)
	if err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	err = q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE task_id = ? AND kind != ?`,
		taskID, string(model.EventTaskCreated)).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// DeleteBoard removes a board and everything it owns — tasks, comments,
// blockers (both directions), A2A join rows, PR facts. Event rows are LEFT
// (audit log, plan §2.4/§4.6).
//
// Refusal: a board with any non-terminal task is refused with
// CONFLICT unless force is true (force deletes everything).
func DeleteBoard(ctx context.Context, db *DB, key string, force bool, actor string) error {
	return WriteTx(ctx, db, func(tx *sql.Tx) error {
		b, err := GetBoard(ctx, tx, key)
		if err != nil {
			return err
		}
		if b == nil {
			return model.NotFound("board " + key)
		}
		end, _, err := endStartRoles(b.WorkflowJSON)
		if err != nil {
			return model.Internalf("board %s: workflow unparseable: %v", key, err)
		}
		live, err := countNonTerminal(ctx, tx, key, end)
		if err != nil {
			return err
		}
		if live > 0 && !force {
			return model.Conflict(fmt.Sprintf(
				"board %s has %d non-terminal task(s); delete them first or pass force=true",
				key, live))
		}
		// ---- cascade (order: join/child tables first) ----------------
		if _, err := tx.ExecContext(ctx, `DELETE FROM a2a_tasks WHERE board = ?`, key); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM comments WHERE task_id IN (SELECT id FROM tasks WHERE board = ?)`, key); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM thread_reads WHERE task_id IN (SELECT id FROM tasks WHERE board = ?)`, key); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM task_blockers
			  WHERE task_id IN (SELECT id FROM tasks WHERE board = ?)
			     OR blocker_key IN (SELECT key FROM tasks WHERE board = ?)`, key, key); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM pr_facts WHERE board = ?`, key); err != nil {
			return err
		}
		// Search index (schema v14, LIA-249): one statement for the board's rows.
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_search WHERE board = ?`, key); err != nil {
			return err
		}
		// The board's documents (schema v33, LIA-677): the rows go with the
		// board. The revision logs stay — a document is an audit object (a
		// deleted document's body lives in its log), the same law as the
		// events above.
		if _, err := tx.ExecContext(ctx, `DELETE FROM documents WHERE board = ?`, key); err != nil {
			return err
		}
		// The board's per-board liveness rows (M11, LIA-129): a deleted
		// board keeps no roster.
		if err := DeleteBoardAgents(ctx, tx, key); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE board = ?`, key); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM boards WHERE key = ?`, key)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return model.NotFound("board " + key) // raced away under us (defensive)
		}
		// Durable audit of the destructive op, same WriteTx (LIA-163).
		if _, err := AppendAuditTx(ctx, tx, string(model.EventBoardDeleted), actor,
			fmt.Sprintf(`{"board":%q}`, key), time.Now()); err != nil {
			return err
		}
		return nil
	})
}

// DeleteTask removes one task and its rows: comments, blockers (both
// directions — it as task, and it as a blocker_key of other tasks), its
// A2A join row and its PR facts. Event rows are LEFT (audit log).
//
// Refusal: only a TERMINAL task (end-role status) or a NEVER-STARTED
// task (start-role status with no comments and no events beyond its
// create) is deletable. Anything with history (a move, a claim, a
// comment, a review) is refused with CONFLICT — that history lives in
// the event log, and a task that did work is part of the record.
func DeleteTask(ctx context.Context, db *DB, board, key string, actor string) error {
	return WriteTx(ctx, db, func(tx *sql.Tx) error {
		t, err := GetTaskByBoardKey(ctx, tx, board, key)
		if err != nil {
			return err
		}
		if t == nil {
			return model.NotFound(fmt.Sprintf("task %s/%s", board, key))
		}
		b, err := GetBoard(ctx, tx, board)
		if err != nil {
			return err
		}
		if b == nil {
			return model.NotFound("board " + board)
		}
		end, start, err := endStartRoles(b.WorkflowJSON)
		if err != nil {
			return model.Internalf("board %s: workflow unparseable: %v", board, err)
		}
		terminal := hasString(end, t.Status)
		if !terminal {
			neverStarted := hasString(start, t.Status)
			if neverStarted {
				hist, err := taskHasHistory(ctx, tx, t.ID)
				if err != nil {
					return err
				}
				neverStarted = !hist
			}
			if !neverStarted {
				return model.Conflict(fmt.Sprintf(
					"task %s/%s is in status %q (live or has history); only terminal or never-started tasks are deletable",
					board, key, t.Status))
			}
		}
		// ---- cascade ---------------------------------------------------
		// Search index first (schema v14, LIA-249) — a removed task's text never returns.
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_search WHERE rowid = ?`, t.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM comments WHERE task_id = ?`, t.ID); err != nil {
			return err
		}
		// The thread-read watermarks (schema v35, LIA-681): a deleted
		// task's reads are moot.
		if _, err := tx.ExecContext(ctx, `DELETE FROM thread_reads WHERE task_id = ?`, t.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM task_blockers WHERE task_id = ? OR blocker_key = ?`, t.ID, key); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM a2a_tasks WHERE board = ? AND task_key = ?`, board, key); err != nil {
			return err
		}
		if err := DeletePRFacts(ctx, tx, board, key); err != nil {
			return err
		}
		if err := DeleteIssueFacts(ctx, tx, board, key); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE id = ? AND board = ?`, t.ID, board)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return model.NotFound(fmt.Sprintf("task %s/%s", board, key)) // raced away (defensive)
		}
		// Durable audit of the destructive op, same WriteTx (LIA-163).
		if _, err := AppendAuditTx(ctx, tx, string(model.EventTaskDeleted), actor,
			fmt.Sprintf(`{"board":%q,"task":%q}`, board, key), time.Now()); err != nil {
			return err
		}
		return nil
	})
}

// DeleteAgentChecked refuses and deletes an agent row in one WriteTx.
// Refusals (plan M7 §4.6):
//
//   - ALIVE: last_seen within liveness (the M6 P4 window — the same
//     constant `who` uses, so the verb and the roster agree);
//   - HOLDING: the agent has a live (unexpired) claim on any board,
//     which includes review work under a review gate.
//
// The personal token is on the same row (schema v3), so DeleteAgent
// removes it too. now and liveness are injected (see package doc).
func DeleteAgentChecked(ctx context.Context, db *DB, name string, now time.Time, liveness time.Duration, actor string) error {
	return WriteTx(ctx, db, func(tx *sql.Tx) error {
		a, err := GetAgent(ctx, tx, name)
		if err != nil {
			return err
		}
		if a == nil {
			return model.NotFound("agent " + name)
		}
		if now.Sub(a.LastSeen) <= liveness {
			return model.Conflict(fmt.Sprintf(
				"agent %s is alive (last seen %s, within %s)", name, a.LastSeen.Format(time.RFC3339), liveness))
		}
		held, err := ActiveHeldTasks(ctx, tx, name, now)
		if err != nil {
			return err
		}
		if len(held) > 0 {
			where := make([]string, 0, len(held))
			for _, h := range held {
				where = append(where, h.Board+"/"+h.Task)
			}
			return model.Conflict(fmt.Sprintf(
				"agent %s holds live claim(s): %s", name, strings.Join(where, ", ")))
		}
		ok, err := DeleteAgent(ctx, tx, name)
		if err != nil {
			return err
		}
		if !ok {
			return model.NotFound("agent " + name) // raced away (defensive)
		}
		// Durable audit of the destructive op, same WriteTx (LIA-163).
		// The payload names what the row carried at deletion (LIA-686):
		// the removed capability and role sets — a deletion of a
		// role-carrying agent (like a reviewer) must be reconstructable
		// from the record, not just the name. The configured-audit shape
		// (comma-joined sets, sorted keys) keeps the vocabulary uniform.
		data := map[string]any{
			"agent":        name,
			"capabilities": strings.Join(a.Capabilities, ","),
			"roles":        strings.Join(a.Roles, ","),
		}
		audit, aerr := json.Marshal(data)
		if aerr != nil {
			return aerr
		}
		if _, err := AppendAuditTx(ctx, tx, string(model.EventAgentDeleted), actor,
			string(audit), now); err != nil {
			return err
		}
		return nil
	})
}
