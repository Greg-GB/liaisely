// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v24_test.go — the v24 migration (LIA-452, engine-native
// recurring tasks): a pre-v24 file opens clean (the new columns land
// as NULL/0 — byte-for-byte today's rows) and a fresh DB lands at
// version 24 with the board's opt-in flag defaulting to 0.
package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// buildV22DBWithOwner (migrate_v23_test.go) constructs a v22 file with
// one board and one task; opening it must run v23 AND v24 and keep
// every existing row readable as pre-recurrence.
func TestMigrateV24RecurrenceColumns(t *testing.T) {
	path := t.TempDir() + "/v24.db"
	buildV22DBWithOwner(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// The version moved to the tip (v23 -> v24 -> v25; the v25
	// issue_facts table lands beside the recurrence columns).
	v, err := SchemaVersionOf(path)
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (the tip)", v, SchemaVersion)
	}

	// The pre-v24 board: the opt-in flag defaults to 0 (not opted in —
	// the spawner never reads the board, byte-for-byte today).
	b, err := GetBoard(ctx, db, "owned")
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	if b.Recurrence {
		t.Fatalf("pre-v24 board recurrence = true, want false (default)")
	}

	// The pre-v24 task: no declaration (NULL), zero runs, no next due —
	// the row reads exactly as today's row.
	tasks, err := ListRecurrenceTasks(ctx, db, "owned")
	if err != nil {
		t.Fatalf("list recurrence tasks: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("pre-v24 tasks with a declaration = %d, want 0", len(tasks))
	}
}

// TestMigrateV24FreshDB — a fresh file lands at 24 with the flag off.
func TestMigrateV24FreshDB(t *testing.T) {
	db, err := Open(t.TempDir() + "/fresh.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err := CreateBoard(ctx, tx, "b", "B", "T", `{"statuses":[{"key":"ready","role":"ready"}]}`, 0, 0, false, 0, 0, time.Now())
		return err
	}); err != nil {
		t.Fatalf("create board: %v", err)
	}
	b, err := GetBoard(ctx, db, "b")
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	if b.Recurrence {
		t.Fatalf("fresh board recurrence = true, want false")
	}
}
