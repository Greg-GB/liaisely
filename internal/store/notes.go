// SPDX-License-Identifier: AGPL-3.0-only

// notes.go — the board-scoped note entity (LIA-748,
// docs/engine-features.md): the engine-authored, append-only record of a
// done task.
//
// The store owns the row, not the law: the provenance law (engine
// author, append-only, one per done task) lives in the engine
// (internal/logic/note.go, the write in the done move's transaction).
// What the store enforces is the shape:
//
//   - the key is "NT-<id>" — the notes sequence is its own (distinct
//     from the task key space, which rides the board's key_prefix;
//     the documents idiom); AUTOINCREMENT means a key is never reused;
//   - one row per done task (UNIQUE board+task_key): done is
//     terminal-final, so the constraint is the engine law's backstop —
//     a second done is impossible, a duplicate note is a write-time
//     refusal;
//   - the sha is the sha256 of the exact stored body bytes (the
//     byte-stable rendering law's pin: the same state + the same
//     anchor re-render to identical bytes).
//
// The entity has no revision log (there is no revision — the row is
// the log), no search index (the read surface is list/get), and no
// owner (the engine is the single author).
package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// NoteRow is one notes row.
type NoteRow struct {
	ID        int64
	Board     string
	Key       string
	TaskKey   string
	Title     string
	Body      string
	Sha       string
	CreatedBy string
	CreatedAt time.Time
}

// NextNoteID returns the id the next INSERT will receive — the note
// key's number ("NT-<id>"). It reads sqlite_sequence, the
// AUTOINCREMENT counter: the highest id EVER assigned, so a key is
// never reused. Safe inside a BEGIN IMMEDIATE transaction: no other
// writer can interleave.
func NextNoteID(ctx context.Context, tx *sql.Tx) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx,
		`SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'notes'), 0) + 1`).Scan(&id)
	return id, err
}

// CreateNoteTx inserts a note in the caller's transaction (the done
// move's — the note exists iff the move exists). The caller computes
// the key ("NT-" + NextNoteID), the body, and the sha (Sha256Hex of the
// body); the store stores what it is given, the engine owns the law. A
// duplicate (board, task_key) is a write-time refusal — the UNIQUE
// constraint is the one-note-per-done-task law's backstop.
func CreateNoteTx(ctx context.Context, tx *sql.Tx, r *NoteRow) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx,
		`INSERT INTO notes (board, key, task_key, title, body, sha, created_by, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 RETURNING id`,
		r.Board, r.Key, r.TaskKey, r.Title, r.Body, r.Sha,
		r.CreatedBy, nowText(r.CreatedAt)).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("insert note: %w", err)
	}
	return id, nil
}

// GetNoteByBoardKey is the (board, key) point read (nil, nil when
// absent).
func GetNoteByBoardKey(ctx context.Context, q Queryer, board, key string) (*NoteRow, error) {
	row := q.QueryRowContext(ctx,
		`SELECT id, board, key, task_key, title, body, sha, created_by, created_at
		 FROM notes WHERE board = ? AND key = ?`, board, key)
	n, err := scanNote(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return n, err
}

// GetNoteByTaskKey is the (board, task_key) point read (nil, nil when
// the task never reached the primary end — a cancellation writes no
// note).
func GetNoteByTaskKey(ctx context.Context, q Queryer, board, taskKey string) (*NoteRow, error) {
	row := q.QueryRowContext(ctx,
		`SELECT id, board, key, task_key, title, body, sha, created_by, created_at
		 FROM notes WHERE board = ? AND task_key = ?`, board, taskKey)
	n, err := scanNote(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return n, err
}

// ListNotes returns one page of a board's notes in id order (creation
// order — the notes sequence is the ordering), newest last; cursor is
// an offset (the ListDocuments idiom). limit <= 0 means "no limit"
// (the full sequence, no next cursor) — the engine clamps before the
// call, and the store must never index past an empty page.
func ListNotes(ctx context.Context, q Queryer, board string, limit, cursor int) ([]*NoteRow, int, error) {
	query := `SELECT id, board, key, task_key, title, body, sha, created_by, created_at
		 FROM notes WHERE board = ? ORDER BY id ASC`
	args := []any{board}
	if limit > 0 {
		query += " LIMIT ? OFFSET ?"
		args = append(args, limit, cursor)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list notes: %w", err)
	}
	defer rows.Close()
	var out []*NoteRow
	for rows.Next() {
		n, err := scanNote(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	var next int
	if limit > 0 {
		next = cursor + len(out)
		if next < cursor { // offset ran past the end
			next = 0
		}
		if len(out) == limit {
			var more int
			if err := q.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM notes WHERE board = ? AND id > ?`,
				board, out[len(out)-1].ID).Scan(&more); err != nil {
				return nil, 0, fmt.Errorf("count notes past page: %w", err)
			}
			if more > 0 {
				return out, next, nil
			}
		}
	}
	return out, 0, nil
}

// NotesSince returns a board's notes created at or after since, in id
// order — the briefing's candidate pool (the "last 30 days" window is
// the caller's; the store only knows the cut).
func NotesSince(ctx context.Context, q Queryer, board string, since time.Time) ([]*NoteRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, board, key, task_key, title, body, sha, created_by, created_at
		 FROM notes WHERE board = ? AND created_at >= ? ORDER BY id ASC`,
		board, nowText(since))
	if err != nil {
		return nil, fmt.Errorf("notes since: %w", err)
	}
	defer rows.Close()
	var out []*NoteRow
	for rows.Next() {
		n, err := scanNote(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// AllNotes returns a board's notes in id order.
func AllNotes(ctx context.Context, q Queryer, board string) ([]*NoteRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, board, key, task_key, title, body, sha, created_by, created_at
		 FROM notes WHERE board = ? ORDER BY id ASC`, board)
	if err != nil {
		return nil, fmt.Errorf("all notes: %w", err)
	}
	defer rows.Close()
	var out []*NoteRow
	for rows.Next() {
		n, err := scanNote(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func scanNote(s scanner) (*NoteRow, error) {
	var (
		n         NoteRow
		createdAt string
	)
	if err := s.Scan(&n.ID, &n.Board, &n.Key, &n.TaskKey, &n.Title, &n.Body,
		&n.Sha, &n.CreatedBy, &createdAt); err != nil {
		return nil, err
	}
	var err error
	if n.CreatedAt, err = parseText(createdAt); err != nil {
		return nil, err
	}
	return &n, nil
}
