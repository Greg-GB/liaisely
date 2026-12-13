// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v13_test.go — the v12→v13 migration (LIA-248): the task's own
// schedule (tasks.due). A pre-v13 DB (every deployment up to and
// including the accounts work) opens clean on first serve: the column is
// added and every existing row reads as unscheduled (NULL) by
// construction — no backfill.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// buildV12DB creates a database at schema v12 (the shape of every
// pre-LIA-248 deployment) with one board and one pre-existing active row
// holding a claim.
func buildV12DB(t *testing.T, path string) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer raw.Close()
	ctx := context.Background()
	if _, err := raw.ExecContext(ctx,
		"CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)"); err != nil {
		t.Fatalf("schema_version: %v", err)
	}
	for i, f := range []string{"schema.sql", "schema_v2.sql", "schema_v3.sql",
		"schema_v4.sql", "schema_v5.sql", "schema_v6.sql", "schema_v7.sql",
		"schema_v8.sql", "schema_v9.sql", "schema_v10.sql", "schema_v11.sql",
		"schema_v12.sql"} {
		body, err := schemaFS.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if _, err := raw.ExecContext(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
		if _, err := raw.ExecContext(ctx,
			"INSERT INTO schema_version (version, applied_at) VALUES (?, ?)",
			i+1, nowText(time.Now())); err != nil {
			t.Fatalf("record v%d: %v", i+1, err)
		}
	}
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
		 VALUES ('b13', 'B13', 'B13', '{}', ?)`, nowText(time.Now())); err != nil {
		t.Fatalf("insert board: %v", err)
	}
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, status, assignee, labels_json,
		                   artifacts_json, claim_expires_at,
		                   created_by, updated_by, created_at, updated_at)
		 VALUES ('b13', 'B13-1', 'pre-v13 row', 'in_progress', 'a1', '[]', '[]',
		                 ?, 'setup', 'setup', ?, ?)`,
		nowText(time.Now().Add(time.Hour)), nowText(time.Now()), nowText(time.Now())); err != nil {
		t.Fatalf("insert task: %v", err)
	}
}

// TestMigrateV12ToV13: opening a pre-v13 DB applies v13 and every later
// migration (v15 today); the pre-existing row survives and reads as
// unscheduled, with its claim intact.
func TestMigrateV12ToV13(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v12.db")
	buildV12DB(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// v13 (and every later migration) is applied...
	var version int
	if err := db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_version").Scan(&version); err != nil {
		t.Fatalf("schema_version: %v", err)
	}
	if version != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (latest)", version, SchemaVersion)
	}
	// ...and the new column exists.
	var count int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name = 'due'`).Scan(&count); err != nil {
		t.Fatalf("pragma: %v", err)
	}
	if count != 1 {
		t.Fatalf("due columns = %d, want 1", count)
	}

	// The pre-existing row survives, unscheduled, with its claim intact.
	row, err := GetTaskByBoardKey(ctx, db, "b13", "B13-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if row == nil {
		t.Fatal("pre-v13 row missing after migration")
	}
	if row.Due != nil {
		t.Fatalf("pre-v13 row must read as unscheduled, got %v", *row.Due)
	}
	if row.ClaimExpiresAt == nil {
		t.Fatal("pre-v13 row must keep its claim expiry")
	}
}

// TestDueStore: the due column round-trips through the store: a value
// sets the schedule, a pointer-to-zero-time clears it back to
// unscheduled (the SetAwaitingMerge convention), and a nil patch field
// leaves the row untouched.
func TestDueStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "due.db")
	buildV12DB(t, path)
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	var id int64
	err = WriteTx(ctx, db, func(tx *sql.Tx) error {
		row, err := GetTaskByBoardKey(ctx, tx, "b13", "B13-1")
		if err != nil {
			return err
		}
		id = row.ID
		return nil
	})
	if err != nil {
		t.Fatalf("read row: %v", err)
	}

	// nil = untouched.
	err = WriteTx(ctx, db, func(tx *sql.Tx) error {
		return UpdateTaskFields(ctx, tx, id, TaskFieldsPatch{Actor: "a1", Now: time.Now()})
	})
	if err != nil {
		t.Fatalf("no-op patch: %v", err)
	}
	row, err := GetTaskByBoardKey(ctx, db, "b13", "B13-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if row.Due != nil {
		t.Fatalf("nil patch field must leave the due unset, got %v", *row.Due)
	}

	// Set the schedule.
	due := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	err = WriteTx(ctx, db, func(tx *sql.Tx) error {
		return UpdateTaskFields(ctx, tx, id, TaskFieldsPatch{Due: &due, Actor: "a1", Now: time.Now()})
	})
	if err != nil {
		t.Fatalf("set due: %v", err)
	}
	row, err = GetTaskByBoardKey(ctx, db, "b13", "B13-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if row.Due == nil || !row.Due.Equal(due) {
		t.Fatalf("due = %v, want %v", row.Due, due)
	}

	// Clear it (pointer-to-zero-time → NULL).
	zero := time.Time{}
	err = WriteTx(ctx, db, func(tx *sql.Tx) error {
		return UpdateTaskFields(ctx, tx, id, TaskFieldsPatch{Due: &zero, Actor: "a1", Now: time.Now()})
	})
	if err != nil {
		t.Fatalf("clear due: %v", err)
	}
	row, err = GetTaskByBoardKey(ctx, db, "b13", "B13-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if row.Due != nil {
		t.Fatalf("due must be cleared, got %v", *row.Due)
	}
}
