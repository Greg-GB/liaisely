// SPDX-License-Identifier: AGPL-3.0-only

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

// Event is a decoded activity-log entry. TaskID is the raw column; TaskKey
// is its resolved form (set by ListEvents / EventsForTask when non-nil).
type Event struct {
	Seq      int64
	Board    string
	TaskID   *int64
	TaskKey  *string
	Kind     string
	Actor    string
	DataJSON string
	At       time.Time
}

// Data parses the event payload (always a JSON object; "{}" when empty).
func (e Event) Data() (any, error) {
	var v any
	if err := json.Unmarshal([]byte(e.DataJSON), &v); err != nil {
		return map[string]any{}, err
	}
	if v == nil {
		return map[string]any{}, nil
	}
	return v, nil
}

// eventsSeqMetaKey is the seq_meta key holding the highest events.seq ever
// allocated (schema v4, plan M7 §4.5). The counter is what makes seq
// allocation delete-safe: retention compaction removes old hot rows, and
// the allocator must never hand out a deleted (archived) seq again — seq is
// global and strictly monotonic, the long-poll cursor and the backup-parity
// anchor.
const eventsSeqMetaKey = "events_seq"

// AppendEvent inserts one activity-log row and returns its global seq.
// Called inside the same transaction as the mutation that caused it, so the
// log is never ahead of (or behind) the state it describes. The seq is
// MAX(counter, hot max) + 1 — the counter (advanced in the same
// transaction) is the high-water mark, immune to compaction deletes; the
// hot max is belt-and-braces for a counter ever below the live table.
func AppendEvent(ctx context.Context, tx *sql.Tx, board string, taskID *int64, kind, actor, dataJSON string, now time.Time) (int64, error) {
	var taskIDArg any
	if taskID != nil {
		taskIDArg = *taskID
	}
	var seq int64
	err := tx.QueryRowContext(ctx,
		`INSERT INTO events (seq, board, task_id, kind, actor, data_json, at)
		 SELECT (SELECT MAX(COALESCE((SELECT value FROM seq_meta WHERE key = ?), 0),
			                COALESCE((SELECT MAX(seq) FROM events), 0)) + 1),
		        ?, ?, ?, ?, ?, ?
		 RETURNING seq`,
		eventsSeqMetaKey, board, taskIDArg, kind, actor, dataJSON, nowText(now)).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("append event: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE seq_meta SET value = ? WHERE key = ?`, seq, eventsSeqMetaKey); err != nil {
		return 0, fmt.Errorf("advance seq counter: %w", err)
	}
	return seq, nil
}

// GetEventBySeq is the primary-key point read of one event row (nil, nil
// when absent). The post-commit event-log hook (plan M8, LIA-32) uses it to
// load a row after the mutation that wrote it has committed — the durable
// source, never a pre-commit in-memory copy.
func GetEventBySeq(ctx context.Context, db Queryer, seq int64) (*Event, error) {
	row := db.QueryRowContext(ctx,
		`SELECT seq, board, task_id, kind, actor, data_json, at FROM events WHERE seq = ?`, seq)
	e, err := scanEvent(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return e, err
}

func scanEvent(s scanner) (*Event, error) {
	var e Event
	var (
		taskID    sql.NullInt64
		createdAt string
	)
	if err := s.Scan(&e.Seq, &e.Board, &taskID, &e.Kind, &e.Actor, &e.DataJSON, &createdAt); err != nil {
		return nil, err
	}
	if taskID.Valid {
		v := taskID.Int64
		e.TaskID = &v
	}
	var err error
	e.At, err = parseText(createdAt)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// resolveKeys fills TaskKey from TaskID for every event.
func resolveKeys(ctx context.Context, db Queryer, events []*Event) error {
	cache := map[int64]string{}
	for _, e := range events {
		if e.TaskID == nil {
			continue
		}
		if k, ok := cache[*e.TaskID]; ok {
			v := k
			e.TaskKey = &v
			continue
		}
		k, err := TaskKeyByID(ctx, db, *e.TaskID)
		if err != nil {
			// Task may have been exported-then-deleted; leave key nil.
			continue
		}
		cache[*e.TaskID] = k
		v := k
		e.TaskKey = &v
	}
	return nil
}

// ListEvents returns events with seq > since (all boards when board == ""),
// oldest first, capped at maxEvents (the long-poll batch limit).
func ListEvents(ctx context.Context, db Queryer, board string, since int64, maxEvents int) ([]*Event, error) {
	q := `SELECT seq, board, task_id, kind, actor, data_json, at FROM events WHERE seq > ?`
	args := []any{since}
	if board != "" {
		q += ` AND board = ?`
		args = append(args, board)
	}
	q += ` ORDER BY seq ASC LIMIT ?`
	args = append(args, maxEvents)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Close the main rows BEFORE key resolution: the pool is
	// single-connection, and resolveKeys runs per-event pool queries —
	// a nested pool query while these rows hold the connection is a
	// self-deadlock. The snapshot is already materialized.
	rows.Close()
	return out, resolveKeys(ctx, db, out)
}

// ListEventsFiltered is the snapshot read behind the service's
// EventsSnapshot: the filters the wire carries, applied in one place so
// every face agrees. Tail N is the last N events of the filtered stream
// (newest first in the query, reversed to chronological on return);
// Since S is the events with seq > S (chronological). Kind/Actor are
// equality filters composing with the window (an unknown value simply
// matches nothing); Limit caps the output.
func ListEventsFiltered(ctx context.Context, db Queryer, f model.EventFilter) ([]*Event, error) {
	conds := []string{}
	args := []any{}
	if f.Board != "" {
		conds = append(conds, "board = ?")
		args = append(args, f.Board)
	}
	if f.Kind != "" {
		conds = append(conds, "kind = ?")
		args = append(args, f.Kind)
	}
	if f.Actor != "" {
		conds = append(conds, "actor = ?")
		args = append(args, f.Actor)
	}
	if f.Task != "" {
		// The task filter resolves the key to task id(s) first: events
		// store the row id, not the key. Scoped to the board when Board
		// is set; unscoped, a key shared by several boards matches all
		// of them (the id is the row's globally-unique identity). A key
		// no task row owns — unknown, or the task deleted (events are
		// kept, the row is not) — resolves to nothing: an empty page,
		// the filter law, not an error.
		idq := "SELECT id FROM tasks WHERE key = ?"
		idargs := []any{f.Task}
		if f.Board != "" {
			idq += " AND board = ?"
			idargs = append(idargs, f.Board)
		}
		idrows, err := db.QueryContext(ctx, idq, idargs...)
		if err != nil {
			return nil, err
		}
		var ids []int64
		for idrows.Next() {
			var id int64
			if err := idrows.Scan(&id); err != nil {
				idrows.Close()
				return nil, err
			}
			ids = append(ids, id)
		}
		if err := idrows.Err(); err != nil {
			idrows.Close()
			return nil, err
		}
		idrows.Close()
		if len(ids) == 0 {
			return nil, nil
		}
		ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		conds = append(conds, "task_id IN ("+ph+")")
		for _, id := range ids {
			args = append(args, id)
		}
	}
	join := func(extra string) (string, []any) {
		if extra != "" {
			conds = append(conds, extra)
		}
		q := "SELECT seq, board, task_id, kind, actor, data_json, at FROM events"
		a := args
		if len(conds) > 0 {
			q += " WHERE " + strings.Join(conds, " AND ")
		}
		return q, a
	}
	var (
		q    string
		rows *sql.Rows
		err  error
	)
	if f.Tail > 0 {
		q, args = join("")
		q += " ORDER BY seq DESC LIMIT ?"
		args = append(args, f.Tail)
		rows, err = db.QueryContext(ctx, q, args...)
	} else {
		q, args = join("seq > ?")
		args = append(args, f.Since, f.Limit)
		q += " ORDER BY seq ASC LIMIT ?"
		rows, err = db.QueryContext(ctx, q, args...)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Close the main rows BEFORE key resolution: the pool is
	// single-connection, and resolveKeys runs per-event pool queries —
	// a nested pool query while these rows hold the connection is a
	// self-deadlock. The snapshot is already materialized.
	rows.Close()
	if f.Tail > 0 {
		// The query returns newest first; the log prints chronological.
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, resolveKeys(ctx, db, out)
}

// LastSeq returns the global max seq (0 when the log is empty).
func LastSeq(ctx context.Context, db Queryer) (int64, error) {
	var seq int64
	err := db.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) FROM events").Scan(&seq)
	return seq, err
}

// LastSeqForBoard returns the max seq on one board (0 when none).
func LastSeqForBoard(ctx context.Context, db Queryer, board string) (int64, error) {
	var seq int64
	err := db.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(seq), 0) FROM events WHERE board = ?", board).Scan(&seq)
	return seq, err
}

// EventsForTask returns a task's most recent events (the context-pack
// "activity" list), newest first, capped at limit.
func EventsForTask(ctx context.Context, db Queryer, taskID int64, limit int) ([]*Event, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT seq, board, task_id, kind, actor, data_json, at FROM events
		  WHERE task_id = ? ORDER BY seq DESC LIMIT ?`, taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, resolveKeys(ctx, db, out)
}

// EventsForTaskAsc returns a task's events oldest-first (seq order),
// capped at limit — the note's timeline window (LIA-748): a bounded,
// deterministic read over the task's slice of the durable log.
func EventsForTaskAsc(ctx context.Context, db Queryer, taskID int64, limit int) ([]*Event, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT seq, board, task_id, kind, actor, data_json, at FROM events
		  WHERE task_id = ? ORDER BY seq ASC LIMIT ?`, taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, resolveKeys(ctx, db, out)
}

// CountClaimEvents counts the task's claim-grant events (kind = 'claimed';
// M11, LIA-121, docs/llm-surfaces.md §4a). It is the durable attempt
// counter the attempt ceiling derives from — replayable, no new state.
// Only a claim GRANT writes a claimed event: heartbeats record nothing,
// and re-arms (reject, handover, unblock) write their own kinds, so the
// count is attempts, not activity.
func CountClaimEvents(ctx context.Context, db Queryer, taskID int64) (int, error) {
	var n int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = 'claimed'", taskID).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// CountClaimEventsPostReset counts the task's claim-grant events (kind =
// 'claimed') after its newest ceiling-reset event (kind = 'ceiling-reset';
// LIA-449, docs/llm-surfaces.md §4a) — the attempt ceiling's count,
// whose replay law is the reset epoch: a reset starts a new counting
// epoch, and the counter derives from the log both before and after it.
// With no reset event on the row it equals CountClaimEvents.
func CountClaimEventsPostReset(ctx context.Context, db Queryer, taskID int64) (int, error) {
	var n int
	const q = `SELECT COUNT(*) FROM events
	 WHERE task_id = ? AND kind = ?
	   AND seq > COALESCE((SELECT MAX(seq) FROM events
	                       WHERE task_id = ? AND kind = ?), 0)`
	if err := db.QueryRowContext(ctx, q, taskID, model.EventClaimed, taskID, model.EventCeilingReset).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// LastEventAtForTask returns the at-timestamp of the newest event on the
// task (any kind — comments count as activity), nil when the task has no
// events at all (freshly created rows have their creation event, so a nil
// here means the event log for this row was compacted away).
//
// The attention sweep's own mark events are excluded: they are the
// system actor's task-patched events carrying the attention_reason field
// (a shape no agent patch can produce — agents cannot set the field, and
// the liveness law keeps "board" out of agent actors). A mark is a
// consequence of the silence, not activity that resolves it: counting it
// would make the sweep oscillate (mark → its own event clears it → mark).
func LastEventAtForTask(ctx context.Context, db Queryer, taskID int64) (*time.Time, error) {
	var at sql.NullString
	if err := db.QueryRowContext(ctx,
		`SELECT MAX(at) FROM events WHERE task_id = ?
		  AND NOT (kind = 'task-patched' AND actor = 'board'
		           AND data_json LIKE '%"fields":{"attention_reason"%')`, taskID).Scan(&at); err != nil {
		return nil, err
	}
	if !at.Valid {
		return nil, nil
	}
	t, err := parseText(at.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// LatestEngagementEvent returns the task's latest engagement record —
// the delivery-outcome events (delivered | not-reached,
// docs/dispatcher-engagement.md §2, LIA-755) — nil when the task carries
// none (or the event log compacted them away). The attention sweep's
// not-reached mark reads through it: the row's latest delivery outcome
// is the mark's condition — a later delivered ack supersedes it (the
// mark clears), and a row that ends clears it by role.
func LatestEngagementEvent(ctx context.Context, db Queryer, taskID int64) (*Event, error) {
	row := db.QueryRowContext(ctx,
		`SELECT seq, board, task_id, kind, actor, data_json, at FROM events
		  WHERE task_id = ? AND kind IN ('delivered', 'not-reached')
		  ORDER BY seq DESC LIMIT 1`, taskID)
	e, err := scanEvent(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return e, err
}

// LatestMentionEvent returns the task's latest mention event — the wake a
// board reflex or an agent posted to a target. The attention sweep's
// unacked-wake mark reads through it: a mention to a live target that the
// target has not acknowledged or read past a threshold marks the row
// wake-unacked (the delivered-but-unanswered class; the not-reached mark
// owns the failed-delivery class). Nil when the task carries no mention.
func LatestMentionEvent(ctx context.Context, db Queryer, taskID int64) (*Event, error) {
	row := db.QueryRowContext(ctx,
		`SELECT seq, board, task_id, kind, actor, data_json, at FROM events
		  WHERE task_id = ? AND kind = 'mentioned'
		  ORDER BY seq DESC LIMIT 1`, taskID)
	e, err := scanEvent(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return e, err
}

// MaxEventSeqForTask returns the highest seq of any event on the task,
// EXCLUDING the sweep's own attention-mark events (the task-patched
// events by the board actor carrying an attention_reason) — mirroring
// LastEventAtForTask's exclusion. The not-reached mark reads through it:
// the not-reached record must be the row's LATEST event to stand (any
// subsequent row activity — a re-pick, a comment, a delivered ack, a
// move — supersedes it and clears the mark). Returns 0 when the task has
// no non-mark events.
func MaxEventSeqForTask(ctx context.Context, db Queryer, taskID int64) (int64, error) {
	var seq sql.NullInt64
	if err := db.QueryRowContext(ctx,
		`SELECT MAX(seq) FROM events WHERE task_id = ?
		  AND NOT (kind = 'task-patched' AND actor = 'board'
		           AND data_json LIKE '%"fields":{"attention_reason"%')`, taskID).Scan(&seq); err != nil {
		return 0, err
	}
	if !seq.Valid {
		return 0, nil
	}
	return seq.Int64, nil
}
