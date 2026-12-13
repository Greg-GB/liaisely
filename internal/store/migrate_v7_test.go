// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v7_test.go — the v6→v7 migration (M11, LIA-120): a pre-v7 DB
// (every M0–M10 deployment) upgrades with the two attention columns added,
// existing rows intact and unmarked (NULL = no mark until the sweep writes
// one).
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// buildV6DB creates a database at schema v6 with one board and one task
// row: the exact shape of every M0–M10 deployment.
func buildV6DB(t *testing.T, path string) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(context.Background(),
		"CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)"); err != nil {
		t.Fatalf("schema_version: %v", err)
	}
	for i, f := range []string{"schema.sql", "schema_v2.sql", "schema_v3.sql",
		"schema_v4.sql", "schema_v5.sql", "schema_v6.sql"} {
		body, err := schemaFS.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if _, err := raw.ExecContext(context.Background(), string(body)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
		if _, err := raw.ExecContext(context.Background(),
			"INSERT INTO schema_version (version, applied_at) VALUES (?, ?)",
			i+1, nowText(time.Now())); err != nil {
			t.Fatalf("record v%d: %v", i+1, err)
		}
	}
	if _, err := raw.ExecContext(context.Background(),
		`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
		 VALUES ('b', 'B', 'B', '{}', ?)`, nowText(time.Now())); err != nil {
		t.Fatalf("insert board: %v", err)
	}
	if _, err := raw.ExecContext(context.Background(),
		`INSERT INTO tasks (board, key, title, status, labels_json, artifacts_json,
		                   created_by, updated_by, created_at, updated_at)
		 VALUES ('b', 'B-1', 'old row', 'ready', '[]', '[]',
		                 'setup', 'setup', ?, ?)`,
		nowText(time.Now()), nowText(time.Now())); err != nil {
		t.Fatalf("insert task: %v", err)
	}
}

// TestMigrateV6ToV7: opening a pre-v7 DB applies v7 (the attention
// columns) and continues to the latest schema (v8 the review-verdict
// columns, v9 the per-board liveness table); the existing task row
// survives, unmarked (both columns NULL, version untouched). The
// latest-version pin moves with the tree's latest version.
func TestMigrateV6ToV7(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v6.db")
	buildV6DB(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// v7, v8, v9 and v10 are all applied (opening a pre-v7 DB migrates to the
	// latest schema — the pin moves with the latest version; this test
	// pins v7's effect: the columns, the row)...
	var version int
	if err := db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_version").Scan(&version); err != nil {
		t.Fatalf("schema_version: %v", err)
	}
	if version != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (latest)", version, SchemaVersion)
	}

	// ...v7 added exactly the two attention columns...
	var count int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('tasks')
		  WHERE name IN ('attention_reason', 'attention_since')`).Scan(&count); err != nil {
		t.Fatalf("pragma: %v", err)
	}
	if count != 2 {
		t.Fatalf("attention columns = %d, want 2", count)
	}

	// ...and the pre-existing row is intact, unmarked.
	var (
		key, title, status, createdBy string
		reason, since                 sql.NullString
		versionRow                    int
	)
	if err := db.QueryRowContext(ctx,
		`SELECT key, title, status, attention_reason, attention_since, version, created_by
		 FROM tasks WHERE board = 'b' AND key = 'B-1'`).
		Scan(&key, &title, &status, &reason, &since, &versionRow, &createdBy); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if title != "old row" || status != "ready" || createdBy != "setup" {
		t.Fatalf("row changed: title=%q status=%q created_by=%q", title, status, createdBy)
	}
	if reason.Valid || since.Valid {
		t.Fatalf("pre-existing row marked: reason=%v since=%v, want both NULL", reason, since)
	}
	if versionRow != 1 {
		t.Fatalf("version = %d, want 1 (the migration must not touch rows)", versionRow)
	}
}
