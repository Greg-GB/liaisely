// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// BoardRow is the raw boards table row.
type BoardRow struct {
	ID           int64
	Key          string
	Name         string
	KeyPrefix    string
	WorkflowJSON string
	// InputCap is the board's free-text byte cap (M13, LIA-339): 0 =
	// inherit the engine default (the LIA-318 bound), positive = the
	// board's own cap for the mutation fields.
	InputCap int64
	// Retention is the board's event retention window in seconds (M13,
	// LIA-338): 0 = inherit the server's --retention flag, positive =
	// the board's own window.
	Retention int64
	// Recurrence opts the board into the recurrence spawner (LIA-452):
	// true = the serve tick scans this board's armed declarations;
	// false (the default, absent) = today, byte-for-byte — the spawner
	// never reads the board's tasks. Creation-time only.
	Recurrence bool
	// AutoMergeMaxFiles is the board-level override of the diff-bound
	// gate's file bound (M13, LIA-577): 0 = inherit the startup env
	// resolution (the LIAISELY_AUTO_MERGE_MAX_FILES bound or the
	// documented constant), positive = this board's own live bound,
	// read per gate evaluation (board > env > constant).
	AutoMergeMaxFiles int64
	// AutoMergeMaxLines is the board-level override of the diff-bound
	// gate's line bound (M13, LIA-577), same law as AutoMergeMaxFiles.
	AutoMergeMaxLines int64
	// StaleWindow is the board's roster stale window in seconds
	// (roster hygiene): a roster row with no touch inside the window
	// reads `stale` in who/roster — the aging reading, distinct from
	// `dead` (the 5-minute liveness reading). 0 = inherit the engine
	// default (30 days), the same 0 = inherit pattern as InputCap and
	// Retention.
	StaleWindow int64
	// GitHubRepo is the board's GitHub repo binding: the repo the
	// board's URL-less PR artifacts are observed (and auto-merged)
	// against. "" (the default) = unset — the deployment's configured
	// repo (LIAISELY_GITHUB_REPO) answers, byte-for-byte the
	// single-repo construction. An artifact whose URL names a
	// github.com PR outranks this binding (the per-artifact identity).
	GitHubRepo string
	CreatedAt  time.Time
}

// CreateBoard inserts a board. key must be unique.
func CreateBoard(ctx context.Context, tx *sql.Tx, key, name, prefix, workflowJSON string, inputCap, retention int64, recurrence bool, automergeMaxFiles, automergeMaxLines int64, now time.Time) (int64, error) {
	res, err := tx.ExecContext(ctx,
		`INSERT INTO boards (key, name, key_prefix, workflow_json, input_cap, retention, recurrence, automerge_max_files, automerge_max_lines, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		key, name, prefix, workflowJSON, inputCap, retention, boolValue(recurrence), automergeMaxFiles, automergeMaxLines, nowText(now))
	if err != nil {
		return 0, fmt.Errorf("insert board: %w", err)
	}
	return res.LastInsertId()
}

// GetBoard loads one board by key.
func GetBoard(ctx context.Context, db Queryer, key string) (*BoardRow, error) {
	row := db.QueryRowContext(ctx,
		`SELECT id, key, name, key_prefix, workflow_json, input_cap, retention, recurrence, automerge_max_files, automerge_max_lines, stale_window, github_repo, created_at FROM boards WHERE key = ?`, key)
	b, err := scanBoard(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return b, nil
}

// ListBoards returns all boards, oldest first.
func ListBoards(ctx context.Context, db Queryer) ([]*BoardRow, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT id, key, name, key_prefix, workflow_json, input_cap, retention, recurrence, automerge_max_files, automerge_max_lines, stale_window, github_repo, created_at FROM boards ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*BoardRow
	for rows.Next() {
		b, err := scanBoard(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// SetBoardWorkflow replaces the workflow of a board.
func SetBoardWorkflow(ctx context.Context, tx *sql.Tx, key, workflowJSON string) error {
	res, err := tx.ExecContext(ctx,
		`UPDATE boards SET workflow_json = ? WHERE key = ?`, workflowJSON, key)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("board %q not found", key)
	}
	return nil
}

// SetBoardAutoMergeBounds replaces the board-level auto-merge bounds
// (M13, LIA-577): the live override of the diff-bound gate's bounds,
// read per gate evaluation (board > startup env > documented
// constant). 0 clears a bound back to the inheritance.
func SetBoardAutoMergeBounds(ctx context.Context, tx *sql.Tx, key string, maxFiles, maxLines int64) error {
	res, err := tx.ExecContext(ctx,
		`UPDATE boards SET automerge_max_files = ?, automerge_max_lines = ? WHERE key = ?`, maxFiles, maxLines, key)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("board %q not found", key)
	}
	return nil
}

// SetBoardStaleWindow replaces the board's roster stale window in
// seconds: a roster row with no touch inside the window reads `stale`
// in who/roster. 0 clears it back to the engine default (30 days).
func SetBoardStaleWindow(ctx context.Context, tx *sql.Tx, key string, seconds int64) error {
	res, err := tx.ExecContext(ctx,
		`UPDATE boards SET stale_window = ? WHERE key = ?`, seconds, key)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("board %q not found", key)
	}
	return nil
}

// SetBoardGitHubRepo replaces the board's GitHub repo binding: the repo
// the board's URL-less PR artifacts are observed against. "" clears it
// back to the deployment's configured repo (the single-repo default).
func SetBoardGitHubRepo(ctx context.Context, tx *sql.Tx, key, repo string) error {
	res, err := tx.ExecContext(ctx,
		`UPDATE boards SET github_repo = ? WHERE key = ?`, repo, key)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("board %q not found", key)
	}
	return nil
}

// CountBoards returns the number of boards (board resolution: sole board).
func CountBoards(ctx context.Context, db Queryer) (int, error) {
	var n int
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM boards").Scan(&n)
	return n, err
}

type scanner interface {
	Scan(dest ...any) error
}

func scanBoard(s scanner) (*BoardRow, error) {
	var b BoardRow
	var (
		recurrence int
		createdAt  string
	)
	err := s.Scan(&b.ID, &b.Key, &b.Name, &b.KeyPrefix, &b.WorkflowJSON, &b.InputCap, &b.Retention, &recurrence, &b.AutoMergeMaxFiles, &b.AutoMergeMaxLines, &b.StaleWindow, &b.GitHubRepo, &createdAt)
	if err != nil {
		return nil, err
	}
	b.Recurrence = recurrence == 1
	b.CreatedAt, err = parseText(createdAt)
	if err != nil {
		return nil, fmt.Errorf("board created_at: %w", err)
	}
	return &b, nil
}
