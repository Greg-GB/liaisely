// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v18_test.go — the v17→v18 migration (M13, LIA-342): the
// ordered-container flag (tasks.ordered). A pre-v18 DB (every deployment
// up to and including the per-board event retention window) opens clean
// on first serve: the column is added NOT NULL DEFAULT 0 and every
// existing row reads as non-ordered by construction — no backfill,
// byte-for-byte today's behavior for every existing parent.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// buildV17DB creates a database at schema v17 (the shape of every
// pre-container-law deployment) with one board and a pre-existing parent
// row that has a child.
func buildV17DB(t *testing.T, path string) {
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
		"schema_v16.sql", "schema_v17.sql"} {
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
		 VALUES ('b18', 'B18', 'B18', '{}', ?)`, nowText(time.Now())); err != nil {
		t.Fatalf("insert board: %v", err)
	}
	parentID, err := insertPreV18Task(t, raw, "B18-1", "pre-v18 parent", nil)
	if err != nil {
		t.Fatalf("insert parent: %v", err)
	}
	if _, err := insertPreV18Task(t, raw, "B18-2", "pre-v18 child", &parentID); err != nil {
		t.Fatalf("insert child: %v", err)
	}
}

// insertPreV18Task inserts a task row with the pre-v18 column set (no
// ordered column) and returns its id.
func insertPreV18Task(t *testing.T, raw *sql.DB, key, title string, parentID *int64) (int64, error) {
	t.Helper()
	var parentRef any
	if parentID != nil {
		parentRef = *parentID
	}
	res, err := raw.ExecContext(context.Background(),
		`INSERT INTO tasks (board, key, title, description, status, priority, assignee,
		                   reviewer, labels_json, artifacts_json, paths_json, parent_id,
		                   claim_expires_at, created_by, updated_by,
		                   created_at, updated_at, version)
		 VALUES ('b18', ?, ?, '', 'backlog', 2, '', '', '[]', '[]', '[]', ?,
		                 NULL, 'setup', 'setup', ?, ?, 1)`,
		key, title, parentRef, nowText(time.Now()), nowText(time.Now()))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// TestMigrateV17ToV18: opening a pre-v18 DB applies v18; the new column
// exists, and the pre-existing parent and child rows survive and read as
// non-ordered (the NOT NULL DEFAULT 0 — no backfill).
func TestMigrateV17ToV18(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v17.db")
	buildV17DB(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// v18 is applied.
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
		`SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name = 'ordered'`).Scan(&count); err != nil {
		t.Fatalf("pragma: %v", err)
	}
	if count != 1 {
		t.Fatalf("ordered columns = %d, want 1", count)
	}

	// The pre-existing rows survive and read as non-ordered.
	row, err := GetTaskByBoardKey(ctx, db, "b18", "B18-1")
	if err != nil {
		t.Fatalf("get parent: %v", err)
	}
	if row == nil {
		t.Fatal("pre-v18 parent row missing after migration")
	}
	if row.Ordered {
		t.Fatal("pre-v18 row must read as non-ordered")
	}
	child, err := GetTaskByBoardKey(ctx, db, "b18", "B18-2")
	if err != nil {
		t.Fatalf("get child: %v", err)
	}
	if child == nil {
		t.Fatal("pre-v18 child row missing after migration")
	}
	if child.Ordered {
		t.Fatal("pre-v18 child row must read as non-ordered")
	}
	// The parent link survived (the container read has its data).
	if child.ParentID == nil || *child.ParentID != row.ID {
		t.Fatalf("child parent link = %v, want %d", child.ParentID, row.ID)
	}
}

// TestOrderedStore: the ordered column round-trips through the store:
// true persists and reads back true; the zero value reads back false.
func TestOrderedStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ordered.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	if _, err := db.ExecContext(ctx,
		`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
		 VALUES ('b18s', 'B18S', 'B18S', '{}', ?)`, nowText(time.Now())); err != nil {
		t.Fatalf("insert board: %v", err)
	}
	now := time.Now()
	err = WriteTx(ctx, db, func(tx *sql.Tx) error {
		if _, err := CreateTask(ctx, tx, &TaskRow{
			Board: "b18s", Key: "B18S-1", Title: "ordered parent",
			Status: "backlog", CreatedBy: "setup", UpdatedBy: "setup",
			CreatedAt: now, UpdatedAt: now, Ordered: true,
		}, nil); err != nil {
			return err
		}
		_, err := CreateTask(ctx, tx, &TaskRow{
			Board: "b18s", Key: "B18S-2", Title: "plain parent",
			Status: "backlog", CreatedBy: "setup", UpdatedBy: "setup",
			CreatedAt: now, UpdatedAt: now,
		}, nil)
		return err
	})
	if err != nil {
		t.Fatalf("insert rows: %v", err)
	}

	ordered, err := GetTaskByBoardKey(ctx, db, "b18s", "B18S-1")
	if err != nil {
		t.Fatalf("get ordered row: %v", err)
	}
	if !ordered.Ordered {
		t.Fatal("ordered = false, want true (round-trip)")
	}
	plain, err := GetTaskByBoardKey(ctx, db, "b18s", "B18S-2")
	if err != nil {
		t.Fatalf("get plain row: %v", err)
	}
	if plain.Ordered {
		t.Fatal("ordered = true on a zero-value row, want false")
	}
}
