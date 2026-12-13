// SPDX-License-Identifier: AGPL-3.0-only

package store

// integrity.go — the DB integrity surface (LIA-255). The board's entire
// state is one SQLite file on a volume; a torn write or a dying disk must
// surface as a clean refusal (boot) or a degraded health signal (runtime),
// not as random engine errors days later. Both PRAGMAs run through the
// existing modernc.org/sqlite driver — no new dependency.

import (
	"context"
	"fmt"
)

// IntegrityCheck runs PRAGMA quick_check over the whole file and returns
// the first non-ok result as an error (nil = structurally sound).
//
// quick_check on a healthy file returns a single row "ok"; every problem
// row is the problem's description (bad page header, malformed B-tree,
// a broken freelist chain). A zero-byte file is a valid empty database
// per the SQLite format spec and passes — that is the first-run serve
// path (the file does not exist until the first write).
//
// The error carries the file path: the boot gate's refusal is a log line
// the operator reads, and it must name the file and the error, not just
// "something failed".
func (db *DB) IntegrityCheck(ctx context.Context) error {
	rows, err := db.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return fmt.Errorf("quick_check %s: %w", db.Path, err)
	}
	defer rows.Close()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return fmt.Errorf("quick_check %s: %w", db.Path, err)
		}
		if line != "ok" {
			return fmt.Errorf("quick_check %s: %s", db.Path, line)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("quick_check %s: %w", db.Path, err)
	}
	return nil
}

// CheckpointWAL forces PRAGMA wal_checkpoint(TRUNCATE): flushes the WAL
// contents into the main database file and truncates the WAL file to
// zero. The driver's autocheckpoint (1000 pages) keeps CONTENT flowing
// into the DB, but it does not shrink the WAL file — after activity
// stops the volume can sit with a large -wal behind the main file. The
// TRUNCATE mode is what bounds the file.
//
// Returns an error when the checkpoint could not run to completion
// (busy = 1: another connection held a read snapshot; the caller logs,
// the next tick retries).
func (db *DB) CheckpointWAL(ctx context.Context) error {
	row := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	var busy, logPages, checkpointed int
	if err := row.Scan(&busy, &logPages, &checkpointed); err != nil {
		return fmt.Errorf("wal_checkpoint %s: %w", db.Path, err)
	}
	if busy != 0 {
		return fmt.Errorf("wal_checkpoint %s: busy (checkpointed %d/%d pages)", db.Path, checkpointed, logPages)
	}
	return nil
}
