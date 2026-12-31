// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v42_test.go — the v42 migration (the structured
// done-evidence): a pre-v42 file opens clean (evidence lands as
// absent — byte-for-byte today's rows; the wire omits evidence when
// nil) and a fresh DB lands at the version tip with the field
// round-tripping the move path (the engine's writer: the closing
// note's parsed entries ride a StatusPatch through UpdateStatus —
// set, read back). Evidence is NOT create-settable and NOT on the
// patch surface (the engine is the only writer — like the cost
// report), so the round-trip drives the status-patch path.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestMigrateV42EvidenceColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v42.db")
	buildV22DBWithOwner(t, path)

	// A pre-v42 task row: it must read as evidence-absent after the
	// column lands.
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	ctx := context.Background()
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, status, created_by, updated_by, created_at, updated_at)
		 VALUES ('free', 'FREE-1', 'pre v42 row', 'ready', 'bob', 'bob', ?, ?)`,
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
		t.Fatalf("pre-v42 task row lost by the migration")
	}
	if row.Evidence != nil {
		t.Fatalf("pre-v42 row reads evidence %v, want absent (nil)", row.Evidence)
	}
}

func TestMigrateV42FreshDBEvidenceRoundTrip(t *testing.T) {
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

	// Create: evidence is NOT create-settable — the row lands with it
	// absent (the engine writes it from the closing note's parsed
	// entries at the move).
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	id, err := CreateTask(ctx, tx, &TaskRow{
		Board: "t", Key: "T-1", Title: "evidence row", Status: "in_progress",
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
	if row.Evidence != nil {
		t.Fatalf("created row reads evidence %v, want absent", row.Evidence)
	}

	// The engine's write path: the closing note's parsed entries ride
	// a StatusPatch through UpdateStatus (the same path the move law
	// runs) — they land and survive a fresh read.
	tx, err = db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	entries := []model.EvidenceEntry{
		{Status: model.EvidenceStatusMet, Text: "the bar is green"},
		{Status: model.EvidenceStatusNotMet, Text: "criteria matching — deferred"},
	}
	if err := UpdateStatus(ctx, tx, id, StatusPatch{
		Status:   "done",
		Evidence: &entries,
		Actor:    "bob",
		Now:      now,
	}); err != nil {
		tx.Rollback()
		t.Fatalf("status patch: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	row, err = GetTaskByBoardKey(ctx, db, "t", "T-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(row.Evidence) != 2 {
		t.Fatalf("after set reads %d evidence entries, want 2", len(row.Evidence))
	}
	if row.Evidence[0].Status != model.EvidenceStatusMet || row.Evidence[0].Text != "the bar is green" {
		t.Fatalf("entry 0 = %+v, want met/the bar is green", row.Evidence[0])
	}
	if row.Evidence[1].Status != model.EvidenceStatusNotMet || row.Evidence[1].Text != "criteria matching — deferred" {
		t.Fatalf("entry 1 = %+v, want not-met/criteria matching — deferred", row.Evidence[1])
	}

	// A later report overwrites (the cumulative law the cost report
	// carries — nil leaves it untouched, a set replaces).
	tx, err = db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	one := []model.EvidenceEntry{{Status: model.EvidenceStatusMet, Text: "re-reported"}}
	if err := UpdateStatus(ctx, tx, id, StatusPatch{
		Status:   "done",
		Evidence: &one,
		Actor:    "bob",
		Now:      now,
	}); err != nil {
		tx.Rollback()
		t.Fatalf("overwrite patch: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	row, err = GetTaskByBoardKey(ctx, db, "t", "T-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(row.Evidence) != 1 || row.Evidence[0].Text != "re-reported" {
		t.Fatalf("after overwrite reads %+v, want the single re-reported entry", row.Evidence)
	}
}
