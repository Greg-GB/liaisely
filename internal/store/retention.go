// SPDX-License-Identifier: AGPL-3.0-only

// retention.go — the store-level surface of log retention (plan M7 §4.5,
// D4): candidate selection, the hot delete, and the hot table's seq sets.
// The archive side (file layout, manifest, verify-before-delete) lives in
// internal/retention, which stays the only writer of archive files.
package store

import (
	"context"
	"database/sql"
	"time"
)

// RetentionCandidate is one hot event eligible for archival (plan M7
// §4.5): older than the retention window, on a task in an end role with no
// live claim. TaskKey is resolved by the join to tasks — which is also what
// excludes board-level events (task_id NULL): they are never candidates in
// M7, and neither are events of a task whose row was deleted (the join
// fails; conservative by design, documented in the retention package).
type RetentionCandidate struct {
	Seq      int64
	Board    string
	TaskID   int64
	TaskKey  string
	Kind     string
	Actor    string
	DataJSON string
	At       time.Time
}

// SelectRetentionCandidates returns the board's events older than cutoff
// that belong to closed tasks (end role, no live claim), in seq order.
// An empty endStatuses list returns no candidates. Times compare at second
// precision (strftime('%s')): the retention window is not finer-grained,
// and a row exactly at the cutoff is NOT a candidate (strictly older).
func SelectRetentionCandidates(ctx context.Context, db Queryer, board string, endStatuses []string, cutoff time.Time) ([]RetentionCandidate, error) {
	if len(endStatuses) == 0 {
		return nil, nil
	}
	args := []any{board, nowText(cutoff)}
	for _, s := range endStatuses {
		args = append(args, s)
	}
	q := `SELECT e.seq, e.board, e.task_id, t.key, e.kind, e.actor, e.data_json, e.at
	      FROM events e
	      JOIN tasks t ON t.id = e.task_id
	      WHERE e.board = ?
	        AND strftime('%s', e.at) < strftime('%s', ?)
	        AND t.status IN (` + inPlaceholders(len(endStatuses)) + `)
	        AND t.claim_expires_at IS NULL
	      ORDER BY e.seq`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RetentionCandidate
	for rows.Next() {
		var (
			c  RetentionCandidate
			at string
		)
		if err := rows.Scan(&c.Seq, &c.Board, &c.TaskID, &c.TaskKey, &c.Kind, &c.Actor, &c.DataJSON, &at); err != nil {
			return nil, err
		}
		if c.At, err = parseText(at); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteEventsBySeq removes the given seqs from the hot table in ONE write
// transaction (chunked IN list). It returns the rows deleted; the
// compaction contract asserts it equals len(seqs) exactly — the hot delete
// runs only after the archive verified from disk, so the sets must match.
func DeleteEventsBySeq(ctx context.Context, db *DB, seqs []int64) (int, error) {
	if len(seqs) == 0 {
		return 0, nil
	}
	deleted := 0
	err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		for start := 0; start < len(seqs); start += 500 {
			end := start + 500
			if end > len(seqs) {
				end = len(seqs)
			}
			chunk := seqs[start:end]
			args := make([]any, len(chunk))
			for i, s := range chunk {
				args[i] = s
			}
			res, err := tx.ExecContext(ctx, `DELETE FROM events WHERE seq IN (`+inPlaceholders(len(chunk))+`)`, args...)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			deleted += int(n)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// SeqHighWater returns the highest events.seq ever allocated (the seq_meta
// counter, schema v4) — 0 on a fresh database. Unlike the hot max, it
// survives compaction deletes, so the retention Verify can detect a lost
// TAIL (a deleted newest event leaves the 1..max union untouched).
func SeqHighWater(ctx context.Context, db Queryer) (int64, error) {
	var hw int64
	err := db.QueryRowContext(ctx,
		`SELECT COALESCE(value, 0) FROM seq_meta WHERE key = ?`, eventsSeqMetaKey).Scan(&hw)
	if err != nil {
		return 0, err
	}
	return hw, nil
}

// HotSeqs returns the seqs currently in the hot table, sorted ascending
// (board "" = every board). The retention Verify uses them as the hot half
// of the gapless union.
func HotSeqs(ctx context.Context, db Queryer, board string) ([]int64, error) {
	q := `SELECT seq FROM events`
	args := []any{}
	if board != "" {
		q += ` WHERE board = ?`
		args = append(args, board)
	}
	q += ` ORDER BY seq`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var s int64
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// HotBoardCounts returns hot row counts per board (board "" = every board)
// — the per-board breakdown of the Verify report.
func HotBoardCounts(ctx context.Context, db Queryer, board string) (map[string]int, error) {
	q := `SELECT board, COUNT(*) FROM events`
	args := []any{}
	if board != "" {
		q += ` WHERE board = ?`
		args = append(args, board)
	}
	q += ` GROUP BY board`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var b string
		var n int
		if err := rows.Scan(&b, &n); err != nil {
			return nil, err
		}
		out[b] = n
	}
	return out, rows.Err()
}

// inPlaceholders renders n `?` placeholders joined by commas.
func inPlaceholders(n int) string {
	b := make([]byte, 0, 2*n-1)
	for i := 0; i < n; i++ {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, '?')
	}
	return string(b)
}
