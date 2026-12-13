// SPDX-License-Identifier: AGPL-3.0-only

// prcomments.go — the pr_comment_cursors table access (LIA-469,
// docs/github-integration.md): the PR comment surfacing's position,
// one row per (board, task, PR ref). Per endpoint, the max GitHub
// comment ID already surfaced. The store knows rows; the engine
// (internal/logic) owns the law — what is new, what gets written.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// PRCommentCursor is one pr_comment_cursors row.
type PRCommentCursor struct {
	Board        string
	TaskKey      string
	PRRef        string
	IssueCursor  int64 // max issue-comment ID surfaced (0 = unseeded)
	ReviewCursor int64 // max review-comment ID surfaced (0 = unseeded)
	UpdatedAt    time.Time
}

const prCommentCursorSelect = `board, task_key, pr_ref, issue_cursor, review_cursor, updated_at`

// GetPRCommentCursor returns the cursor row, or (nil, nil) when the
// (board, task, PR) pair is unseeded.
func GetPRCommentCursor(ctx context.Context, q Queryer, board, taskKey, prRef string) (*PRCommentCursor, error) {
	row := q.QueryRowContext(ctx,
		`SELECT `+prCommentCursorSelect+` FROM pr_comment_cursors WHERE board = ? AND task_key = ? AND pr_ref = ?`,
		board, taskKey, prRef)
	var (
		c   PRCommentCursor
		ats string
	)
	err := row.Scan(&c.Board, &c.TaskKey, &c.PRRef, &c.IssueCursor,
		&c.ReviewCursor, &ats)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get pr_comment_cursors: %w", err)
	}
	c.UpdatedAt, err = parseText(ats)
	if err != nil {
		return nil, fmt.Errorf("pr_comment_cursors updated_at: %w", err)
	}
	return &c, nil
}

// UpsertPRCommentCursorTx writes the cursor row (seed or advance) inside
// the caller's transaction.
func UpsertPRCommentCursorTx(ctx context.Context, tx *sql.Tx, c *PRCommentCursor) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO pr_comment_cursors (board, task_key, pr_ref, issue_cursor, review_cursor, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (board, task_key, pr_ref) DO UPDATE SET
		   issue_cursor = excluded.issue_cursor,
		   review_cursor = excluded.review_cursor,
		   updated_at = excluded.updated_at`,
		c.Board, c.TaskKey, c.PRRef, c.IssueCursor, c.ReviewCursor,
		nowText(c.UpdatedAt))
	if err != nil {
		return fmt.Errorf("upsert pr_comment_cursors: %w", err)
	}
	return nil
}
