// SPDX-License-Identifier: AGPL-3.0-only

// issuefacts.go — the issue_facts table access (M14, LIA-454,
// docs/github-integration.md §10).
//
// One fact per (board, task, issue ref): the observed state of the issue a
// kind="issue" artifact references, the closed evidence, the
// last_reported stamp (staleness made visible) and the failure class of a
// failed query (a class, never a message). The pr_facts shape minus the
// verdict half — a close carries no judgment. The store knows rows; the
// engine (internal/logic) owns the law — which reports are legal and which
// ones are transitions.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// IssueFactRow is one issue_facts row.
type IssueFactRow struct {
	Board        string
	TaskKey      string
	IssueRef     string
	State        string // "" until the first state observation
	ClosedAt     *time.Time
	LastReported time.Time
	ReportedBy   string
	ErrorClass   string
}

// issueFactSelect is the shared column list (order = IssueFactRow field order).
const issueFactSelect = `board, task_key, issue_ref, state, closed_at, last_reported, reported_by, error_class`

func scanIssueFactRow(board, taskKey, issueRef, state string,
	closedAt sql.NullString, lastReported, reportedBy, errorClass string) (*IssueFactRow, error) {
	t, err := parseText(lastReported)
	if err != nil {
		return nil, fmt.Errorf("issue_facts last_reported: %w", err)
	}
	return &IssueFactRow{
		Board: board, TaskKey: taskKey, IssueRef: issueRef, State: state,
		ClosedAt: nullTime(closedAt), LastReported: t, ReportedBy: reportedBy,
		ErrorClass: errorClass,
	}, nil
}

// IssueArtifactRef is one task-to-issue identity: a task's kind="issue"
// artifact (board, task key, issue ref) — the issue bridge's sweep unit
// (M14, LIA-454, docs/github-integration.md §10).
type IssueArtifactRef struct {
	Board string
	Task  string
	Issue string
}

// ListIssueArtifactRefs returns every kind="issue" artifact on every
// board — the issue bridge's sweep list. The ListPRArtifactRefs shape:
// the scan decodes the artifact JSON in Go.
func ListIssueArtifactRefs(ctx context.Context, db Queryer) ([]IssueArtifactRef, error) {
	rows, err := db.QueryContext(ctx, `SELECT board, key, artifacts_json FROM tasks`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IssueArtifactRef
	for rows.Next() {
		var board, key, artifacts string
		if err := rows.Scan(&board, &key, &artifacts); err != nil {
			return nil, err
		}
		arts, err := decodeJSONArtifacts(artifacts)
		if err != nil {
			return nil, fmt.Errorf("task %s/%s artifacts: %w", board, key, err)
		}
		for _, a := range arts {
			if a.Kind == "issue" {
				out = append(out, IssueArtifactRef{Board: board, Task: key, Issue: a.Ref})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// GetIssueFact returns one fact (nil, nil when absent).
func GetIssueFact(ctx context.Context, q Queryer, board, taskKey, issueRef string) (*IssueFactRow, error) {
	var (
		boardCol, taskKeyCol, issueRefCol, stateCol string
		closedAt                                    sql.NullString
		lastReported, reportedBy, errCls            string
	)
	err := q.QueryRowContext(ctx,
		`SELECT `+issueFactSelect+` FROM issue_facts WHERE board = ? AND task_key = ? AND issue_ref = ?`,
		board, taskKey, issueRef).Scan(&boardCol, &taskKeyCol, &issueRefCol, &stateCol, &closedAt,
		&lastReported, &reportedBy, &errCls)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get issue fact: %s: %w", issueRef, err)
	}
	return scanIssueFactRow(boardCol, taskKeyCol, issueRefCol, stateCol, closedAt,
		lastReported, reportedBy, errCls)
}

// ListIssueFacts returns a task's facts, by issue ref (deterministic order).
func ListIssueFacts(ctx context.Context, q Queryer, board, taskKey string) ([]*IssueFactRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+issueFactSelect+` FROM issue_facts WHERE board = ? AND task_key = ? ORDER BY issue_ref`,
		board, taskKey)
	if err != nil {
		return nil, fmt.Errorf("list issue facts: %w", err)
	}
	defer rows.Close()
	var out []*IssueFactRow
	for rows.Next() {
		var (
			boardCol, taskKeyCol, issueRefCol, stateCol string
			closedAt                                    sql.NullString
			lastReported, reportedBy, errCls            string
		)
		if err := rows.Scan(&boardCol, &taskKeyCol, &issueRefCol, &stateCol, &closedAt,
			&lastReported, &reportedBy, &errCls); err != nil {
			return nil, fmt.Errorf("scan issue fact: %w", err)
		}
		r, err := scanIssueFactRow(boardCol, taskKeyCol, issueRefCol, stateCol, closedAt,
			lastReported, reportedBy, errCls)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// UpsertIssueFactTx inserts or updates one fact row inside the caller's
// transaction (the single-writer ordering makes read-modify-write safe).
func UpsertIssueFactTx(ctx context.Context, tx *sql.Tx, r *IssueFactRow) error {
	var closedAt any
	if r.ClosedAt != nil {
		closedAt = nowText(*r.ClosedAt)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO issue_facts (board, task_key, issue_ref, state, closed_at, last_reported, reported_by, error_class)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(board, task_key, issue_ref) DO UPDATE SET
		   state = excluded.state,
		   closed_at = excluded.closed_at,
		   last_reported = excluded.last_reported,
		   reported_by = excluded.reported_by,
		   error_class = excluded.error_class`,
		r.Board, r.TaskKey, r.IssueRef, r.State, closedAt,
		nowText(r.LastReported), r.ReportedBy, r.ErrorClass)
	if err != nil {
		return fmt.Errorf("upsert issue fact: %s: %w", r.IssueRef, err)
	}
	return nil
}

// DeleteIssueFacts removes all of a task's facts (the DeleteTask/
// DeleteBoard cascade: facts are a task's rows and die with it).
func DeleteIssueFacts(ctx context.Context, tx *sql.Tx, board, taskKey string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM issue_facts WHERE board = ? AND task_key = ?`, board, taskKey)
	if err != nil {
		return fmt.Errorf("delete issue facts: %w", err)
	}
	return nil
}
