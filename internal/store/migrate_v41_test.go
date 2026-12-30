// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v41_test.go — the v41 migration (the working-memory field,
// LIA-1425): a pre-v41 file opens clean (working memory lands as absent
// — byte-for-byte today's rows; the wire omits working_memory when nil)
// and a fresh DB lands at the version tip with the field round-tripping
// the patch surface (set, read back, clear back to absent). Working
// memory is NOT create-settable — the mid-work state arrives by the
// assignee's patch — so the round-trip drives the store's patch path.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestMigrateV41WorkingMemoryColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v41.db")
	buildV22DBWithOwner(t, path)

	// A pre-v41 task row: it must read as working-memory-absent after
	// the column lands.
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	ctx := context.Background()
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, status, created_by, updated_by, created_at, updated_at)
		 VALUES ('free', 'FREE-1', 'pre v41 row', 'ready', 'bob', 'bob', ?, ?)`,
		nowText(time.Now()), nowText(time.Now())); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	raw.Close()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()

	v, err := SchemaVersionOf(path)
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (the tip)", v, SchemaVersion)
	}
	row, err := GetTaskByBoardKey(ctx, db, "free", "FREE-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if row == nil {
		t.Fatalf("pre-v41 task row lost by the migration")
	}
	if row.WorkingMemory != nil {
		t.Fatalf("pre-v41 row reads working memory %q, want absent (nil)", *row.WorkingMemory)
	}
}

func TestMigrateV41FreshDBWorkingMemoryRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if v, err := SchemaVersionOf(path); err != nil || v != SchemaVersion {
		t.Fatalf("schema version = %v (%v), want %d (the tip)", v, err, SchemaVersion)
	}
	ctx := context.Background()
	now := time.Now()

	// Create: working memory is NOT create-settable — the row lands with
	// it absent (the mid-work state arrives by the assignee's patch).
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	id, err := CreateTask(ctx, tx, &TaskRow{
		Board: "t", Key: "T-1", Title: "wm row", Status: "backlog",
		Priority: 2, CreatedBy: "bob", UpdatedBy: "bob",
		CreatedAt: now, UpdatedAt: now,
	}, nil)
	if err != nil {
		tx.Rollback()
		t.Fatalf("create: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	row, err := GetTaskByBoardKey(ctx, db, "t", "T-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row.WorkingMemory != nil {
		t.Fatalf("created row reads working memory %q, want absent", *row.WorkingMemory)
	}

	// Patch the note on: it lands and survives a fresh read.
	tx, err = db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	note := "wired the store; parser next"
	if err := UpdateTaskFields(ctx, tx, id, TaskFieldsPatch{WorkingMemory: &note}); err != nil {
		tx.Rollback()
		t.Fatalf("patch set: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	row, err = GetTaskByBoardKey(ctx, db, "t", "T-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row.WorkingMemory == nil || *row.WorkingMemory != note {
		t.Fatalf("after set reads working memory %v, want the note", row.WorkingMemory)
	}

	// Clear back to absent: the empty-string clear rides the store.
	tx, err = db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	empty := ""
	if err := UpdateTaskFields(ctx, tx, id, TaskFieldsPatch{WorkingMemory: &empty}); err != nil {
		tx.Rollback()
		t.Fatalf("patch clear: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	row, err = GetTaskByBoardKey(ctx, db, "t", "T-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row.WorkingMemory != nil {
		t.Fatalf("after clear reads working memory %q, want absent (nil)", *row.WorkingMemory)
	}
}
