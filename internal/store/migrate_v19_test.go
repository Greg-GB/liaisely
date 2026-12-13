// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v19_test.go — the v18→v19 migration (M13, LIA-367): the
// last-gate-refusal mark (tasks.last_gate_refusal). A pre-v19 DB
// (every deployment up to and including the ordered-container flag)
// opens clean on first serve: the column is added NULL and every
// existing row reads as "no refusal" by construction — no backfill,
// byte-for-byte today's behavior for the row's existing fields.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// buildV18DB creates a database at schema v18 (the shape of every
// pre-refusal-mark deployment) with one board and a pre-existing task
// row.
func buildV18DB(t *testing.T, path string) {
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
		"schema_v12.sql", "schema_v13.sql", "schema_v14.sql", "schema_v15.sql",
		"schema_v16.sql", "schema_v17.sql", "schema_v18.sql"} {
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
		 VALUES ('b19', 'B19', 'B19', '{}', ?)`, nowText(time.Now())); err != nil {
		t.Fatalf("insert board: %v", err)
	}
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, description, status, priority, assignee,
		                   reviewer, labels_json, artifacts_json, paths_json, parent_id,
		                   claim_expires_at, created_by, updated_by,
		                   created_at, updated_at, version, ordered)
		 VALUES ('b19', 'B19-1', 'pre-v19 row', '', 'in_progress', 2, 'a1', '',
		         '[]', '[]', '[]', NULL, NULL, 'setup', 'setup', ?, ?, 3, 0)`,
		nowText(time.Now()), nowText(time.Now())); err != nil {
		t.Fatalf("insert task: %v", err)
	}
}

// TestMigrateV18ToV19: opening a pre-v19 DB applies v19; the new
// column exists, and the pre-existing row survives with its fields
// unchanged and reads as "no refusal" (the NULL — no backfill).
func TestMigrateV18ToV19(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v18.db")
	buildV18DB(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// v19 is applied.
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
		`SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name = 'last_gate_refusal'`).Scan(&count); err != nil {
		t.Fatalf("pragma: %v", err)
	}
	if count != 1 {
		t.Fatalf("last_gate_refusal columns = %d, want 1", count)
	}

	// The pre-existing row survives: its fields are unchanged, and it
	// reads as "no refusal".
	row, err := GetTaskByBoardKey(ctx, db, "b19", "B19-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if row == nil {
		t.Fatal("pre-v19 row missing after migration")
	}
	if row.Title != "pre-v19 row" || row.Status != "in_progress" ||
		row.Assignee != "a1" || row.Priority != 2 || row.Version != 3 ||
		row.Ordered {
		t.Fatalf("row parity broken after v18 -> v19: %+v", row)
	}
	if row.LastGateRefusal != nil {
		t.Fatalf("pre-v19 row must read as no refusal: %v", *row.LastGateRefusal)
	}
}
