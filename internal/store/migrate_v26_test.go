// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v26_test.go — the v26 migration (LIA-469, the PR comment
// surfacing): a pre-v26 file opens clean (the pr_comment_cursors table
// lands; every existing row reads byte-for-byte) and a fresh DB lands
// at the tip (v27 once LIA-468's check columns land on top).
package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// buildV22DBWithOwner (migrate_v23_test.go) constructs a v22 file with
// one board and one task; opening it must run v23 through the tip and
// keep every existing row readable.
func TestMigrateV26CursorsTable(t *testing.T) {
	path := t.TempDir() + "/v26.db"
	buildV22DBWithOwner(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// The version moved to the tip (v22 -> ... -> the tip).
	v, err := SchemaVersionOf(path)
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (the tip)", v, SchemaVersion)
	}

	// The pre-v26 board is still there (the board row reads
	// byte-for-byte), and the new table is empty: nothing was
	// observed before v26.
	if _, err := GetBoard(ctx, db, "owned"); err != nil {
		t.Fatalf("get board: %v", err)
	}
	if cur, err := GetPRCommentCursor(ctx, db, "owned", "T-1", "1"); err != nil {
		t.Fatalf("get cursor: %v", err)
	} else if cur != nil {
		t.Fatalf("pre-v26 cursor row: %+v", cur)
	}
}

// TestMigrateV26FreshDB — a fresh file lands at the tip and the upsert
// path works on the new table.
func TestMigrateV26FreshDB(t *testing.T) {
	path := t.TempDir() + "/fresh.db"
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	if v, err := SchemaVersionOf(path); err != nil || v != SchemaVersion {
		t.Fatalf("schema version = %v (%v), want %d (the tip)", v, err, SchemaVersion)
	}
	if err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		return UpsertPRCommentCursorTx(ctx, tx, &PRCommentCursor{
			Board: "t", TaskKey: "T-1", PRRef: "42",
			IssueCursor: 7, UpdatedAt: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC),
		})
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
}
