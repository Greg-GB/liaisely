// SPDX-License-Identifier: AGPL-3.0-only

// thread_reads.go — the thread-read watermark (LIA-681). A read of a
// task's thread by a named agent records how far the read saw: the
// highest comment id in the read. The attention projection consumes the
// watermark: a @mention is SEEN when the mentioned agent's watermark
// reaches the mention's comment — the read is the acknowledgment (a
// post-merge cross-review verdict needs a look, not a reply). The
// watermark is monotonic per (task, agent): a re-read at an earlier
// point never moves it back.
package store

import (
	"context"
	"strings"
	"time"
)

// UpsertThreadRead records that actor read the thread of taskID up to
// commentID (the highest comment id the read saw; 0 for an empty
// thread). Monotonic: the stored watermark only ever advances. The
// caller treats a failure as non-fatal (a read must not fail because
// its watermark write did).
func UpsertThreadRead(ctx context.Context, db *DB, taskID int64, actor string, commentID int64, at time.Time) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO thread_reads (task_id, actor, comment_id, at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (task_id, actor) DO UPDATE SET
			comment_id = MAX(comment_id, excluded.comment_id),
			at = excluded.at`,
		taskID, actor, commentID, at.Format(time.RFC3339Nano))
	return err
}

// ThreadReadsForActor returns the actor's read watermarks across the
// given task ids: taskID -> the highest comment id the actor's read
// saw. Tasks the actor never read are absent from the map. An empty
// actor or an empty id set returns an empty map (no query).
func ThreadReadsForActor(ctx context.Context, q Queryer, taskIDs []int64, actor string) (map[int64]int64, error) {
	out := map[int64]int64{}
	if actor == "" || len(taskIDs) == 0 {
		return out, nil
	}
	ph := make([]string, len(taskIDs))
	args := make([]any, 0, len(taskIDs)+1)
	for i, id := range taskIDs {
		ph[i] = "?"
		args = append(args, id)
	}
	args = append(args, actor)
	rows, err := q.QueryContext(ctx,
		"SELECT task_id, comment_id FROM thread_reads WHERE task_id IN ("+strings.Join(ph, ",")+") AND actor = ?",
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, cid int64
		if err := rows.Scan(&id, &cid); err != nil {
			return nil, err
		}
		out[id] = cid
	}
	return out, rows.Err()
}

// The watermark table's row count for a task (the test's eye).
func ThreadReadCount(ctx context.Context, q Queryer, taskID int64) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM thread_reads WHERE task_id = ?", taskID).Scan(&n)
	return n, err
}
