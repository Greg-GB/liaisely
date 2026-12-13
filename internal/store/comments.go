// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// CommentRow is the raw comments table row.
type CommentRow struct {
	ID        int64
	TaskID    int64
	Author    string
	Body      string
	At        *string // mentioned agent
	CreatedAt time.Time
}

// AddComment inserts a comment and returns its id.
func AddComment(ctx context.Context, tx *sql.Tx, taskID int64, author, body, at string, now time.Time) (int64, error) {
	var atArg any
	if at != "" {
		atArg = at
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO comments (task_id, author, body, at, created_at) VALUES (?, ?, ?, ?, ?)`,
		taskID, author, body, atArg, nowText(now))
	if err != nil {
		return 0, fmt.Errorf("insert comment: %w", err)
	}
	// Search index in the same transaction (schema v14, LIA-249).
	if err := syncTaskIndex(ctx, tx, taskID); err != nil {
		return 0, fmt.Errorf("index task: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, nil
}

// ListComments returns a task's comments, newest first, paginated by offset
// cursor (same in-memory policy as ListTasks; comment counts are small).
func ListComments(ctx context.Context, db Queryer, taskID int64, limit, cursor int) ([]*CommentRow, int, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT id, task_id, author, body, at, created_at
		  FROM comments WHERE task_id = ? ORDER BY id DESC`, taskID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var all []*CommentRow
	for rows.Next() {
		var c CommentRow
		var at sql.NullString
		var createdAt string
		if err := rows.Scan(&c.ID, &c.TaskID, &c.Author, &c.Body, &at, &createdAt); err != nil {
			return nil, 0, err
		}
		c.At = nullStr(at)
		c.CreatedAt, err = parseText(createdAt)
		if err != nil {
			return nil, 0, err
		}
		all = append(all, &c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	total := len(all)
	if cursor > total {
		cursor = total
	}
	end := cursor + limit
	if end > total {
		end = total
	}
	next := 0
	if end < total {
		next = end
	}
	return all[cursor:end], next, nil
}

// GetComment is the primary-key point read of one comment row (nil, nil
// when absent). The wake payload's mention enrichment (the §6
// no-second-round-trip) reads the triggering comment by the id the
// mentioned event's data carries.
func GetComment(ctx context.Context, db Queryer, id int64) (*CommentRow, error) {
	var c CommentRow
	var at sql.NullString
	var createdAt string
	err := db.QueryRowContext(ctx,
		`SELECT id, task_id, author, body, at, created_at
		  FROM comments WHERE id = ?`, id).
		Scan(&c.ID, &c.TaskID, &c.Author, &c.Body, &at, &createdAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.At = nullStr(at)
	if c.CreatedAt, err = parseText(createdAt); err != nil {
		return nil, err
	}
	return &c, nil
}

// CommentsForExport returns all comments of a board's tasks, oldest first.
func CommentsForExport(ctx context.Context, db Queryer, board string) ([]*CommentRow, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT c.id, c.task_id, c.author, c.body, c.at, c.created_at
		  FROM comments c JOIN tasks t ON t.id = c.task_id
		  WHERE t.board = ? ORDER BY c.id`, board)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*CommentRow
	for rows.Next() {
		var c CommentRow
		var at sql.NullString
		var createdAt string
		if err := rows.Scan(&c.ID, &c.TaskID, &c.Author, &c.Body, &at, &createdAt); err != nil {
			return nil, err
		}
		c.At = nullStr(at)
		c.CreatedAt, err = parseText(createdAt)
		if err != nil {
			return nil, err
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}
