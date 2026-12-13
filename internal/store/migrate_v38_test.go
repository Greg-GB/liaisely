// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v38_test.go — the v38 migration (the steps feature, PR 1,
// the task's checklist): a pre-v38 file opens clean (steps land as an
// empty list — byte-for-byte today's rows; the wire omits steps when
// empty) and a fresh DB lands at the version tip with the checklist
// round-tripping both write surfaces (create, patch — including the
// clear back to empty).
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	_ "modernc.org/sqlite"
)

func TestMigrateV38StepsColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v38.db")
	buildV22DBWithOwner(t, path)

	// A pre-v38 task row: it must read as steps-empty after the column
	// lands.
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	ctx := context.Background()
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, status, created_by, updated_by, created_at, updated_at)
		 VALUES ('free', 'FREE-1', 'pre v38 row', 'ready', 'bob', 'bob', ?, ?)`,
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
		t.Fatalf("pre-v38 task row lost by the migration")
	}
	if row.Steps == nil || len(row.Steps) != 0 {
		t.Fatalf("pre-v38 row reads %v steps, want an empty list", row.Steps)
	}
}

func TestMigrateV38FreshDBStepsRoundTrip(t *testing.T) {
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

	// Create with a declared checklist: it lands and survives a fresh
	// read.
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	steps := []model.Step{
		{Text: "write the parser", State: model.StepStatePending},
		{Text: "wire the store", State: model.StepStateDone},
	}
	id, err := CreateTask(ctx, tx, &TaskRow{
		Board: "t", Key: "T-1", Title: "steps row", Status: "backlog",
		Priority: 2, CreatedBy: "bob", UpdatedBy: "bob",
		CreatedAt: now, UpdatedAt: now, Steps: steps,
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
	if len(row.Steps) != 2 || row.Steps[0].Text != "write the parser" || row.Steps[1].State != model.StepStateDone {
		t.Fatalf("created row reads %+v, want the two steps", row.Steps)
	}

	// Patch the list (re-state the first step): the change lands.
	tx, err = db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	reStated := []model.Step{
		{Text: "write the parser", State: model.StepStateDone},
		{Text: "wire the store", State: model.StepStateDone},
	}
	if err := UpdateTaskFields(ctx, tx, id, TaskFieldsPatch{Steps: &reStated}); err != nil {
		tx.Rollback()
		t.Fatalf("patch re-state: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	row, err = GetTaskByBoardKey(ctx, db, "t", "T-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row.Steps[0].State != model.StepStateDone {
		t.Fatalf("after re-state reads %q, want done", row.Steps[0].State)
	}

	// Clear back to empty: the wire form for "no checklist".
	tx, err = db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	empty := []model.Step{}
	if err := UpdateTaskFields(ctx, tx, id, TaskFieldsPatch{Steps: &empty}); err != nil {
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
	if len(row.Steps) != 0 {
		t.Fatalf("after clear reads %d steps, want none", len(row.Steps))
	}
}
