// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v17_test.go — the v16→v17 migration (M13, LIA-338): the
// per-board event retention window (boards.retention). A pre-v17 DB
// (every deployment up to and including the per-board input cap) opens
// clean on first serve: the column is added with the 0 default, and
// every existing board reads 0 = inherit (byte-for-byte today) by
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

// buildV16DB creates a database at schema v16 (the shape of every
// pre-LIA-338 deployment) with one board.
func buildV16DB(t *testing.T, path string) {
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
		"schema_v16.sql"} {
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
		 VALUES ('b17', 'B17', 'B17', '{}', ?)`, nowText(time.Now())); err != nil {
		t.Fatalf("insert board: %v", err)
	}
}

// TestMigrateV16ToV17: opening a pre-v17 DB applies v17; the pre-
// existing board survives and reads 0 = inherit (byte-for-byte today).
func TestMigrateV16ToV17(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v16.db")
	buildV16DB(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// v17 is applied...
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
		`SELECT COUNT(*) FROM pragma_table_info('boards') WHERE name = 'retention'`).Scan(&count); err != nil {
		t.Fatalf("pragma: %v", err)
	}
	if count != 1 {
		t.Fatalf("retention columns = %d, want 1", count)
	}

	// The pre-existing board survives and reads 0 = inherit.
	b, err := GetBoard(ctx, db, "b17")
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	if b == nil {
		t.Fatal("pre-v17 board missing after migration")
	}
	if b.Retention != 0 {
		t.Fatalf("pre-v17 board must read 0 = inherit, got %d", b.Retention)
	}
}
