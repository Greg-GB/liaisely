// SPDX-License-Identifier: AGPL-3.0-only

// a2a.go — the A2A join table (M2).
//
// The board's tasks table stays the single source of truth for board
// operations. A2A adds its own id space (task UUIDs, context IDs) and its
// own state vocabulary (TASK_STATE_*), so a small join table carries the
// A2A-specific identity:
//
//   - a2a_id ↔ task key: both id spaces resolve (plan §18.5); the task row
//     also holds a2a_id so a board-side read finds the A2A side.
//   - status_state / status_at: the A2A-side state, written by (a) the SDK
//     task store on A2A-driven events and (b) the cross-face bridge on
//     board-driven events. Readers (Get/List) see exactly what both paths
//     maintain, which is what makes cross-face propagation coherent.
//   - user_message / history_json: the A2A conversation history, which has
//     no board equivalent.
//   - version: A2A-side OCC token, bumped on every store update.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// ErrA2ATaskNotFound mirrors taskstore semantics: no A2A task for this id.
var ErrA2ATaskNotFound = errors.New("a2a task not found")

// ErrA2AConcurrentModification mirrors taskstore.ErrConcurrentModification:
// the row exists but its version moved since the caller read it. The
// a2aserver package maps these two errors to the SDK sentinels.
var ErrA2AConcurrentModification = errors.New("a2a concurrent modification")

// A2ATaskRow is one row of the a2a_tasks join table. UserMessage and
// History hold raw JSON (a2a.Message documents); the a2aserver package
// decodes them into SDK types.
type A2ATaskRow struct {
	A2AID       string
	ContextID   string
	Board       string
	TaskKey     string
	StatusState string // A2A task state, e.g. "TASK_STATE_WORKING"
	StatusAt    time.Time
	UserMessage string // JSON a2a.Message: the original request
	History     []string
	Version     int64
	CreatedAt   time.Time
}

// CreateA2ATask inserts a new A2A join row. Fails on a duplicate a2a_id
// (the SDK maps that to ErrTaskAlreadyExists).
func CreateA2ATask(ctx context.Context, tx *sql.Tx, r *A2ATaskRow) error {
	userMsg := r.UserMessage
	if userMsg == "" {
		userMsg = "null"
	}
	hist := userMsg
	if len(r.History) > 0 {
		hist = "[" + joinJSON(r.History) + "]"
	} else {
		hist = "[" + userMsg + "]"
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO a2a_tasks (a2a_id, context_id, board, task_key, status_state,
		                      status_at, user_message, history_json, version, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.A2AID, r.ContextID, r.Board, r.TaskKey, r.StatusState,
		nowText(r.StatusAt), r.UserMessage, hist, r.Version, nowText(r.CreatedAt))
	return err
}

// A2AListFilter narrows A2ATaskList (mirrors a2a.ListTasksRequest).
type A2AListFilter struct {
	ContextID   string
	State       string // "" = any
	StatusAtAft *time.Time
}

// A2ATaskList returns A2A join rows newest-first (status_at desc, then
// a2a_id desc for a stable cursor), limit rows after the (statusAt, a2aID)
// cursor. cursorStatusAt/cursorID zero values mean "from the beginning".
func A2ATaskList(ctx context.Context, q Queryer, f A2AListFilter, limit int, cursorStatusAt time.Time, cursorID string) ([]*A2ATaskRow, error) {
	qs := "SELECT a2a_id, context_id, board, task_key, status_state, status_at, user_message, history_json, version, created_at FROM a2a_tasks WHERE 1=1"
	var args []any
	if f.ContextID != "" {
		qs += " AND context_id = ?"
		args = append(args, f.ContextID)
	}
	if f.State != "" {
		qs += " AND status_state = ?"
		args = append(args, f.State)
	}
	if f.StatusAtAft != nil {
		qs += " AND status_at > ?"
		args = append(args, nowText(*f.StatusAtAft))
	}
	// Zero cursor = "from the beginning": no cursor clause. The zero time is
	// older than every stored status_at, so the clause matched no rows and
	// the first page (the bridge's empty-PageToken path) came back empty —
	// LIA-433.
	if !cursorStatusAt.IsZero() {
		qs += " AND (? > status_at OR (status_at = ? AND ? > a2a_id))"
		args = append(args, nowText(cursorStatusAt), nowText(cursorStatusAt), cursorID)
	}
	qs += " ORDER BY status_at DESC, a2a_id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := q.QueryContext(ctx, qs, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*A2ATaskRow
	for rows.Next() {
		var (
			r                                  A2ATaskRow
			statusAt, createdAt, userMsg, hist string
		)
		if err := rows.Scan(&r.A2AID, &r.ContextID, &r.Board, &r.TaskKey, &r.StatusState,
			&statusAt, &userMsg, &hist, &r.Version, &createdAt); err != nil {
			return nil, err
		}
		if r.StatusAt, err = parseText(statusAt); err != nil {
			return nil, err
		}
		if r.CreatedAt, err = parseText(createdAt); err != nil {
			return nil, err
		}
		r.UserMessage = userMsg
		r.History, err = splitJSONArray(hist)
		if err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// GetA2ATask loads one join row; (nil, nil) when absent.
func GetA2ATask(ctx context.Context, q Queryer, a2aID string) (*A2ATaskRow, error) {
	var (
		r                                  A2ATaskRow
		statusAt, createdAt, userMsg, hist string
	)
	err := q.QueryRowContext(ctx,
		`SELECT a2a_id, context_id, board, task_key, status_state, status_at,
		        user_message, history_json, version, created_at
		 FROM a2a_tasks WHERE a2a_id = ?`, a2aID).
		Scan(&r.A2AID, &r.ContextID, &r.Board, &r.TaskKey, &r.StatusState,
			&statusAt, &userMsg, &hist, &r.Version, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if r.StatusAt, err = parseText(statusAt); err != nil {
		return nil, err
	}
	if r.CreatedAt, err = parseText(createdAt); err != nil {
		return nil, err
	}
	r.UserMessage = userMsg
	if r.History, err = splitJSONArray(hist); err != nil {
		return nil, err
	}
	return &r, nil
}

// UpdateA2AStatusState applies an A2A-side state change with OCC: the row's
// version must match prevVersion. Returns the new version; ErrA2ATaskNotFound
// when the row is absent, sql.ErrNoRows when the OCC check fails (callers map
// that to taskstore.ErrConcurrentModification).
func UpdateA2AStatusState(ctx context.Context, tx *sql.Tx, a2aID, state string, at time.Time, prevVersion int64) (int64, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE a2a_tasks SET status_state = ?, status_at = ?, version = version + 1
		  WHERE a2a_id = ? AND version = ?`, state, nowText(at), a2aID, prevVersion)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return occOutcome(ctx, tx, a2aID)
	}
	var v int64
	if err := tx.QueryRowContext(ctx, "SELECT version FROM a2a_tasks WHERE a2a_id = ?", a2aID).Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

// occOutcome disambiguates an OCC update that matched no row: the row is
// absent (ErrA2ATaskNotFound) or its version moved (ErrA2AConcurrentModification).
func occOutcome(ctx context.Context, tx *sql.Tx, a2aID string) (int64, error) {
	row, err := GetA2ATask(ctx, tx, a2aID)
	if err != nil {
		return 0, err
	}
	if row == nil {
		return 0, ErrA2ATaskNotFound
	}
	return 0, ErrA2AConcurrentModification
}

// AppendA2AHistory appends one message (raw JSON) to the A2A history with OCC.
func AppendA2AHistory(ctx context.Context, tx *sql.Tx, a2aID, msgJSON string, prevVersion int64) (int64, error) {
	// json(?) parses the parameter as a JSON document before splicing it in.
	// A bare bound TEXT parameter is stored as a JSON string (double-encoded),
	// which decodeHistory could not decode — appended messages were silently
	// dropped from List/Get reads (LIA-434).
	res, err := tx.ExecContext(ctx,
		`UPDATE a2a_tasks SET history_json = json_set(history_json, '$[#]', json(?)), version = version + 1
		  WHERE a2a_id = ? AND version = ?`, msgJSON, a2aID, prevVersion)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return occOutcome(ctx, tx, a2aID)
	}
	var v int64
	if err := tx.QueryRowContext(ctx, "SELECT version FROM a2a_tasks WHERE a2a_id = ?", a2aID).Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

// SetA2ATaskState overwrites the A2A-side state WITHOUT an OCC check.
// This is the bridge path (a2aserver): the board's activity log is the
// arbiter of board-side changes, and the bridge and the SDK's own store
// updates converge on the same board truth, so they do not need to race.
// The version is deliberately left untouched: it stays the SDK's OCC token
// for A2A-side updates. Returns the (unchanged) version.
func SetA2ATaskState(ctx context.Context, tx *sql.Tx, a2aID, state string, at time.Time) (int64, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE a2a_tasks SET status_state = ?, status_at = ? WHERE a2a_id = ?`,
		state, nowText(at), a2aID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		if _, gerr := GetA2ATask(ctx, tx, a2aID); gerr != nil {
			return 0, gerr
		}
		return 0, ErrA2ATaskNotFound
	}
	var v int64
	if err := tx.QueryRowContext(ctx, "SELECT version FROM a2a_tasks WHERE a2a_id = ?", a2aID).Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

// A2ATaskCount counts join rows matching the filter (ListTasksResponse's
// TotalSize).
func A2ATaskCount(ctx context.Context, q Queryer, f A2AListFilter) (int, error) {
	qs := "SELECT COUNT(*) FROM a2a_tasks WHERE 1=1"
	var args []any
	if f.ContextID != "" {
		qs += " AND context_id = ?"
		args = append(args, f.ContextID)
	}
	if f.State != "" {
		qs += " AND status_state = ?"
		args = append(args, f.State)
	}
	if f.StatusAtAft != nil {
		qs += " AND status_at > ?"
		args = append(args, nowText(*f.StatusAtAft))
	}
	var n int
	err := q.QueryRowContext(ctx, qs, args...).Scan(&n)
	return n, err
}

// FindA2ATaskByBoardKey resolves the A2A join row for a board task key.
func FindA2ATaskByBoardKey(ctx context.Context, q Queryer, board, key string) (*A2ATaskRow, error) {
	var a2aID sql.NullString
	err := q.QueryRowContext(ctx,
		`SELECT a2a_id FROM tasks WHERE board = ? AND key = ?`, board, key).Scan(&a2aID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil || !a2aID.Valid {
		return nil, err
	}
	return GetA2ATask(ctx, q, a2aID.String)
}

// joinJSON joins raw JSON fragments with commas.
func joinJSON(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ","
		}
		out += p
	}
	return out
}

// splitJSONArray splits a stored JSON array into its raw element documents.
func splitJSONArray(s string) ([]string, error) {
	var raw []json.RawMessage
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, err
	}
	out := make([]string, len(raw))
	for i, r := range raw {
		out[i] = string(r)
	}
	return out, nil
}
