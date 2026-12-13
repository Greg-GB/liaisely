// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"time"
)

// ListRecurrenceTasks returns every task on the board carrying a
// recurrence declaration (recurrence_json NOT NULL), all statuses —
// the spawner filters the terminal parents itself. Stable order: task
// id (the store's insertion order).
func ListRecurrenceTasks(ctx context.Context, db *DB, board string) ([]*TaskRow, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT "+taskCols+" FROM tasks WHERE board = ? AND recurrence_json IS NOT NULL ORDER BY id",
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

// SetRecurrenceState writes the schedule state for an armed declaration
// after a spawn, in the caller's transaction (the spawn, its counter,
// and its next due share the transaction — one or nothing). The state
// is engine state, not a row move: it does not touch updated_at or the
// version. nextDue is nil when the declaration is spent.
func SetRecurrenceState(ctx context.Context, tx *sql.Tx, id int64, runs int, nextDue *time.Time) error {
	var due any
	if nextDue != nil {
		due = nowText(*nextDue)
	}
	_, err := tx.ExecContext(ctx,
		"UPDATE tasks SET recurrence_runs = ?, recurrence_next_due = ? WHERE id = ?",
		recurrenceRunsValue(runs), due, id)
	return err
}
