// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v11_test.go — the v10→v11 migration (M12, LIA-218,
// docs/llm-surfaces.md §5): the awaiting-merge column
// (tasks.awaiting_merge_since) — the claim-TTL exemption for rows parked
// on the owner's merge. A pre-v11 DB (every deployment up to and
// including LIA-127's paths_json) opens clean on first serve: the column
// is added, every existing row reads as unmarked (NULL), and its claim
// runs its normal TTL.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// buildV10DB creates a database at schema v10 (the shape of every
// pre-LIA-218 deployment — v10's paths_json on top of everything before)
// with one board and one pre-existing active row holding a claim.
func buildV10DB(t *testing.T, path string) {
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
		"schema_v8.sql", "schema_v9.sql", "schema_v10.sql"} {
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
		 VALUES ('b11', 'B11', 'B11', '{}', ?)`, nowText(time.Now())); err != nil {
		t.Fatalf("insert board: %v", err)
	}
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, status, assignee, labels_json,
		                   artifacts_json, claim_expires_at,
		                   created_by, updated_by, created_at, updated_at)
		 VALUES ('b11', 'B11-1', 'pre-v11 row', 'in_progress', 'a1', '[]', '[]',
		                 ?, 'setup', 'setup', ?, ?)`,
		nowText(time.Now().Add(time.Hour)), nowText(time.Now()), nowText(time.Now())); err != nil {
		t.Fatalf("insert task: %v", err)
	}
}

// TestMigrateV10ToV11: opening a pre-v11 DB applies only v11; the
// pre-existing row survives, reads as unmarked, and keeps its claim.
func TestMigrateV10ToV11(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v10.db")
	buildV10DB(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// v11 is the only migration applied...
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
		`SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name = 'awaiting_merge_since'`).Scan(&count); err != nil {
		t.Fatalf("pragma: %v", err)
	}
	if count != 1 {
		t.Fatalf("awaiting_merge_since columns = %d, want 1", count)
	}

	// The pre-existing row survives, unmarked, with its claim intact.
	row, err := GetTaskByBoardKey(ctx, db, "b11", "B11-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if row == nil {
		t.Fatal("pre-v11 row missing after migration")
	}
	if row.AwaitingMergeSince != nil {
		t.Fatalf("pre-v11 row must read as unmarked, got %v", *row.AwaitingMergeSince)
	}
	if row.ClaimExpiresAt == nil {
		t.Fatal("pre-v11 row must keep its claim expiry")
	}
}

// TestAwaitingMergeStore: the awaiting-merge column round-trips through
// the store's mark writer (M12, LIA-218): a non-nil since sets the mark
// (bumping the version, like the attention mark), nil clears it, and the
// StatusPatch field rides UpdateStatus the same way (the move path's
// clear-on-leaving-active).
func TestAwaitingMergeStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "awm.db")
	buildV10DB(t, path)
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	var id int64
	var v0 int
	err = WriteTx(ctx, db, func(tx *sql.Tx) error {
		row, err := GetTaskByBoardKey(ctx, tx, "b11", "B11-1")
		if err != nil {
			return err
		}
		id, v0 = row.ID, row.Version
		return nil
	})
	if err != nil {
		t.Fatalf("read row: %v", err)
	}

	// Set the mark (the exemption began).
	since := time.Now()
	err = WriteTx(ctx, db, func(tx *sql.Tx) error {
		return SetAwaitingMerge(ctx, tx, id, &since, time.Now())
	})
	if err != nil {
		t.Fatalf("set mark: %v", err)
	}
	row, err := GetTaskByBoardKey(ctx, db, "b11", "B11-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if row.AwaitingMergeSince == nil || !row.AwaitingMergeSince.Equal(since) {
		t.Fatalf("mark = %v, want %v", row.AwaitingMergeSince, since)
	}
	if row.Version != v0+1 {
		t.Fatalf("version = %d, want %d (the mark is a row change)", row.Version, v0+1)
	}

	// Clear it via the StatusPatch field (the move path's clear).
	zero := time.Time{}
	err = WriteTx(ctx, db, func(tx *sql.Tx) error {
		return UpdateStatus(ctx, tx, id, StatusPatch{
			Status: "ready", AwaitingMergeSince: &zero, Actor: "board", Now: time.Now(),
		})
	})
	if err != nil {
		t.Fatalf("clear via patch: %v", err)
	}
	row, err = GetTaskByBoardKey(ctx, db, "b11", "B11-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if row.AwaitingMergeSince != nil {
		t.Fatalf("mark must be cleared, got %v", *row.AwaitingMergeSince)
	}
}
