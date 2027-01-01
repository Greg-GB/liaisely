// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"time"
)

// ListScheduledWakeTasks returns every task on the board carrying a
// scheduled-wake declaration (scheduled_wake_json NOT NULL), all
// statuses — the sweep filters the terminal declaring rows itself.
// Stable order: task id (the store's insertion order). The scheduled-wake
// sibling of ListRecurrenceTasks; the scheduled wake is the
// heartbeat that moves the acta nights off the host automation.
func ListScheduledWakeTasks(ctx context.Context, db *DB, board string) ([]*TaskRow, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT "+taskCols+" FROM tasks WHERE board = ? AND scheduled_wake_json IS NOT NULL ORDER BY id",
		board)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*TaskRow
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SetScheduledWakeState writes the schedule state for an armed declaration
// after a fire, in the caller's transaction (the fire, its run count, its
// last-fired stamp, and its next due share the transaction — one or
// nothing). The state is engine state, not a row move: it does not touch
// updated_at or the version. nextDue is nil when the declaration is spent.
func SetScheduledWakeState(ctx context.Context, tx *sql.Tx, id int64, runs int, nextDue *time.Time, lastFired *time.Time) error {
	var due, fired any
	if nextDue != nil {
		due = nowText(*nextDue)
	}
	if lastFired != nil {
		fired = nowText(*lastFired)
	}
	_, err := tx.ExecContext(ctx,
		"UPDATE tasks SET scheduled_wake_runs = ?, scheduled_wake_next_due = ?, scheduled_wake_last_fired = ? WHERE id = ?",
		recurrenceRunsValue(runs), due, fired, id)
	return err
}
