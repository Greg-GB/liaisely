// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v10_test.go — the v9→v10 migration (M11, LIA-127,
// docs/llm-surfaces.md §2 fear 3): the declared-scope column
// (tasks.paths_json). A pre-v10 DB (every deployment up to and
// including LIA-129's board_agents) opens clean on first serve:
// the column is added, and every existing row reads as the default
// scope ('[]' — the whole repo minus the protected trio).
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// buildV9DB creates a database at schema v9 (the shape of every
// pre-LIA-127 deployment — v8's LIA-128 verdict columns + LIA-129's
// board_agents) with one board and one pre-existing task.
func buildV9DB(t *testing.T, path string) {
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
		"schema_v8.sql"} {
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
		 VALUES ('b8', 'B8', 'B8', '{}', ?)`, nowText(time.Now())); err != nil {
		t.Fatalf("insert board: %v", err)
	}
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, status, labels_json, artifacts_json,
		                   created_by, updated_by, created_at, updated_at)
		 VALUES ('b8', 'B8-1', 'pre-v8 row', 'ready', '[]', '[]',
		                 'setup', 'setup', ?, ?)`,
		nowText(time.Now()), nowText(time.Now())); err != nil {
		t.Fatalf("insert task: %v", err)
	}
}

// TestMigrateV9ToV10: opening a pre-v10 DB applies only v10; the
// pre-existing row survives and reads as the default scope.
func TestMigrateV9ToV10(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v9.db")
	buildV9DB(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// v10 is the only migration applied...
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
		`SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name = 'paths_json'`).Scan(&count); err != nil {
		t.Fatalf("pragma: %v", err)
	}
	if count != 1 {
		t.Fatalf("paths_json columns = %d, want 1", count)
	}

	// The pre-existing row survives with the default scope.
	row, err := GetTaskByBoardKey(ctx, db, "b8", "B8-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if row == nil {
		t.Fatal("pre-v10 row missing after migration")
	}
	if len(row.Paths) != 0 {
		t.Fatalf("pre-v10 row paths = %v, want the empty default", row.Paths)
	}
}

// TestPathsFieldsUpdate: the declared-scope column round-trips through
// the store's field patch (M11, LIA-127): a non-nil Paths replaces the
// list whole (including clearing it back to the default scope via a
// pointer to a nil slice), and a nil pointer leaves the column
// untouched. The engine gate (internal/logic) pins the write-time law;
// this pins the column itself.
func TestPathsFieldsUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paths.db")
	buildV9DB(t, path)
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	var id int64
	err = WriteTx(ctx, db, func(tx *sql.Tx) error {
		var e error
		id, e = NextTaskID(ctx, tx)
		if e != nil {
			return e
		}
		// A fresh row: the default scope (paths_json '[]').
		id, e = CreateTask(ctx, tx, &TaskRow{
			Board: "b8", Key: "B8-2", Title: "scoped row", Status: "ready",
			CreatedBy: "setup", UpdatedBy: "setup",
			CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}, nil)
		if e != nil {
			return e
		}
		return nil
	})
	if err != nil {
		t.Fatalf("create row: %v", err)
	}

	patch := func(p TaskFieldsPatch) error {
		return WriteTx(ctx, db, func(tx *sql.Tx) error {
			return UpdateTaskFields(ctx, tx, id, p)
		})
	}
	get := func() (*TaskRow, error) {
		return GetTaskByID(ctx, db, id)
	}

	// SET: replace the whole list.
	set := []string{"internal/logic/*.go", "docs/llm-surfaces.md"}
	if err := patch(TaskFieldsPatch{Paths: &set, Actor: "setup", Now: time.Now()}); err != nil {
		t.Fatalf("set: %v", err)
	}
	row, err := get()
	if err != nil {
		t.Fatalf("get after set: %v", err)
	}
	if len(row.Paths) != 2 || row.Paths[0] != "internal/logic/*.go" {
		t.Fatalf("set: paths = %v", row.Paths)
	}

	// CLEAR: a pointer to a nil slice clears back to the default scope.
	var nilPaths []string
	if err := patch(TaskFieldsPatch{Paths: &nilPaths, Actor: "setup", Now: time.Now()}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	row, err = get()
	if err != nil {
		t.Fatalf("get after clear: %v", err)
	}
	if len(row.Paths) != 0 {
		t.Fatalf("clear: paths = %v, want the empty default", row.Paths)
	}

	// A nil pointer leaves the column untouched.
	again := []string{"internal/scope/*.go"}
	if err := patch(TaskFieldsPatch{Paths: &again, Actor: "setup", Now: time.Now()}); err != nil {
		t.Fatalf("set2: %v", err)
	}
	if err := patch(TaskFieldsPatch{Actor: "setup", Now: time.Now()}); err != nil {
		t.Fatalf("no-op: %v", err)
	}
	row, err = get()
	if err != nil {
		t.Fatalf("get after no-op: %v", err)
	}
	if len(row.Paths) != 1 || row.Paths[0] != "internal/scope/*.go" {
		t.Fatalf("no-op must leave the column: paths = %v", row.Paths)
	}
}
