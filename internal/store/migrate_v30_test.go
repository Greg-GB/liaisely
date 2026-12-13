// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v30_test.go — the v30 migration (M13, LIA-575, the task risk
// level): a pre-v30 file opens clean (risk lands as ABSENT — the low
// behavior, byte-for-byte today's rows; a pre-v30 file's gate policy is
// unchanged) and a fresh DB lands at the version tip with the level
// round-tripping both write surfaces (create, patch — including the
// clear back to absent).
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestMigrateV30TaskRiskColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v30.db")
	buildV22DBWithOwner(t, path)

	// A pre-v30 task row: it must read as risk-absent after the column
	// lands.
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	ctx := context.Background()
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, status, created_by, updated_by, created_at, updated_at)
		 VALUES ('free', 'FREE-1', 'pre v30 row', 'ready', 'bob', 'bob', ?, ?)`,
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
		t.Fatalf("pre-v30 task row lost by the migration")
	}
	if row.Risk != "" {
		t.Fatalf("pre-v30 row reads risk %q, want absent (the low behavior)", row.Risk)
	}
}

func TestMigrateV29FreshDBRiskRoundTrip(t *testing.T) {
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

	// Create with a declared level: it lands and survives a fresh read.
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	id, err := CreateTask(ctx, tx, &TaskRow{
		Board: "t", Key: "T-1", Title: "risk row", Status: "backlog",
		Priority: 2, CreatedBy: "bob", UpdatedBy: "bob",
		CreatedAt: now, UpdatedAt: now, Risk: "high",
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
	if row.Risk != "high" {
		t.Fatalf("created row reads risk %q, want high", row.Risk)
	}

	// Patch the level: the change lands.
	tx, err = db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	low := "low"
	if err := UpdateTaskFields(ctx, tx, id, TaskFieldsPatch{Risk: &low}); err != nil {
		tx.Rollback()
		t.Fatalf("patch low: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	row, err = GetTaskByBoardKey(ctx, db, "t", "T-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row.Risk != "low" {
		t.Fatalf("after patch reads risk %q, want low", row.Risk)
	}

	// Clear back to absent: the wire form for "no level" (the low
	// behavior).
	tx, err = db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	absent := ""
	if err := UpdateTaskFields(ctx, tx, id, TaskFieldsPatch{Risk: &absent}); err != nil {
		tx.Rollback()
		t.Fatalf("patch absent: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	row, err = GetTaskByBoardKey(ctx, db, "t", "T-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row.Risk != "" {
		t.Fatalf("after clear reads risk %q, want absent", row.Risk)
	}
}
