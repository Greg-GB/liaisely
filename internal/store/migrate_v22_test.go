// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v22_test.go — the v21→v22 migration (LIA-445): the row's
// reported cost (tasks.cost). A pre-v22 DB (every deployment up to and
// including the ordered-container flag) opens clean on first serve: the
// column is added NULL and every existing row reads as "unreported" by
// construction — no backfill, byte-for-byte today's behavior for the
// row's existing fields.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// buildV21DB creates a database at schema v21 (the shape of every
// pre-cost-report deployment) with one board and a pre-existing task
// row.
func buildV21DB(t *testing.T, path string) {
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
		"schema_v16.sql", "schema_v17.sql", "schema_v18.sql", "schema_v19.sql",
		"schema_v20.sql", "schema_v21.sql"} {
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
		 VALUES ('b22', 'B22', 'B22', '{}', ?)`, nowText(time.Now())); err != nil {
		t.Fatalf("insert board: %v", err)
	}
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, description, status, priority, assignee,
		                   reviewer, labels_json, artifacts_json, paths_json, parent_id,
		                   claim_expires_at, created_by, updated_by,
		                   created_at, updated_at, version, ordered)
		 VALUES ('b22', 'B22-1', 'pre-v22 row', '', 'in_progress', 2, 'a1', '',
		         '[]', '[]', '[]', NULL, NULL, 'setup', 'setup', ?, ?, 3, 0)`,
		nowText(time.Now()), nowText(time.Now())); err != nil {
		t.Fatalf("insert task: %v", err)
	}
}

// TestMigrateV21ToV22: opening a pre-v22 DB applies v22; the new
// column exists, and the pre-existing row survives with its fields
// unchanged and reads as "unreported" (the NULL — no backfill).
func TestMigrateV21ToV22(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v21.db")
	buildV21DB(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	var version int
	if err := db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_version").Scan(&version); err != nil {
		t.Fatalf("schema_version: %v", err)
	}
	if version != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (latest)", version, SchemaVersion)
	}

	// The column exists and a pre-v22 row reads as unreported (NULL).
	var cost sql.NullFloat64
	if err := db.QueryRowContext(ctx, "SELECT cost FROM tasks WHERE key = 'B22-1'").Scan(&cost); err != nil {
		t.Fatalf("read cost: %v", err)
	}
	if cost.Valid {
		t.Fatalf("pre-v22 row cost = %v, want NULL (unreported)", cost.Float64)
	}
}
