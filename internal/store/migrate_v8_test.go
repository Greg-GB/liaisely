// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v8_test.go — the v7→v8 migration (M11, LIA-128): a pre-v8 DB
// (every M0–M10 deployment) upgrades with the two review-verdict columns
// added to pr_facts, existing fact rows intact and unreported (the empty
// default = no verdict until the reviewer reports one).
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// buildV7DB creates a database at schema v7 with one board, one task row,
// and one pr_facts row: the exact shape of every M0–M10 deployment that
// saw a PR report.
func buildV7DB(t *testing.T, path string) {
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
		"schema_v4.sql", "schema_v5.sql", "schema_v6.sql", "schema_v7.sql"} {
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
	if _, err := raw.ExecContext(context.Background(),
		`INSERT INTO pr_facts (board, task_key, pr_ref, state, merged_at, merge_commit,
		                      last_reported, reported_by, error_class)
		 VALUES ('b', 'B-1', '42', 'open', NULL, '', ?, 'a1', '')`,
		nowText(time.Now())); err != nil {
		t.Fatalf("insert pr fact: %v", err)
	}
}

// TestMigrateV7ToV8: opening a pre-v8 DB applies only v8; the existing
// fact row survives, unreported (both columns the empty default).
func TestMigrateV7ToV8(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v7.db")
	buildV7DB(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// v8, v9 and v10 are all applied (opening a pre-v8 DB migrates to the
	// latest schema — the pin moves with the latest version)...
	var version int
	if err := db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_version").Scan(&version); err != nil {
		t.Fatalf("schema_version: %v", err)
	}
	if version != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (latest)", version, SchemaVersion)
	}

	// ...and it added exactly the two review-verdict columns...
	var count int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('pr_facts')
		  WHERE name IN ('review_verdict', 'review_note')`).Scan(&count); err != nil {
		t.Fatalf("pragma: %v", err)
	}
	if count != 2 {
		t.Fatalf("verdict columns = %d, want 2", count)
	}

	// ...and the pre-existing fact row is intact, unreported.
	var (
		taskKey, prRef, state, reportedBy string
		verdict, note                     string
	)
	if err := db.QueryRowContext(ctx,
		`SELECT task_key, pr_ref, state, reported_by, review_verdict, review_note
		 FROM pr_facts WHERE board = 'b'`).
		Scan(&taskKey, &prRef, &state, &reportedBy, &verdict, &note); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if taskKey != "B-1" || prRef != "42" || state != "open" || reportedBy != "a1" {
		t.Fatalf("row changed: task=%q pr=%q state=%q reported_by=%q",
			taskKey, prRef, state, reportedBy)
	}
	if verdict != "" || note != "" {
		t.Fatalf("pre-existing row reported: verdict=%q note=%q, want both empty", verdict, note)
	}
}
