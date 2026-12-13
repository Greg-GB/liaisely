// SPDX-License-Identifier: AGPL-3.0-only

// upgrade_matrix_test.go — the upgrade matrix (LIA-256): every prior
// schema_version migrates to the tip and serves. The matrix is the
// acceptance for "a new migration landing extends the matrix
// automatically": the loop iterates the registered migration set
// (MigrateTo's source), NOT a hardcoded version list — landing a v15
// migration adds v14 to the matrix without touching this file.
//
// Per version: a seeded DB built at that version (one board, one task,
// a three-row activity log) is reopened through the production boot
// path (Open, which migrates to the tip), and the assertions are the
// operator's questions: did the upgrade reach the tip, does the
// pre-upgrade data read back unchanged (parity), and does the activity
// log replay gapless?
package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// buildDBAtVersion creates a database at schema v — the shape of a
// deployment that stopped upgrading there — with one board, one task,
// and a three-row activity log.
//
// The fixture runs the REAL migrations (MigrateTo, the same functions
// the boot path runs), not a copy of the SQL files: the migration
// functions are the source, so a drift between them and the embedded
// files cannot hide behind the matrix.
//
// The seed uses only v1-stable columns (present in every version —
// v1's tasks table has no artifacts_json, that is a later addition),
// which is what makes the same seed legal at v1 and v13 alike.
func buildDBAtVersion(t *testing.T, v int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), fmt.Sprintf("v%d.db", v))
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	db := &DB{DB: raw, Path: path}
	if err := db.MigrateTo(v); err != nil {
		raw.Close()
		t.Fatalf("MigrateTo(%d): %v", v, err)
	}
	ctx := context.Background()
	now := nowText(time.Now())
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
		 VALUES ('bmx', 'Bmx', 'Bmx', '{}', ?)`, now); err != nil {
		raw.Close()
		t.Fatalf("insert board: %v", err)
	}
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, status, priority, assignee, labels_json,
		                   created_by, updated_by, created_at, updated_at, version)
		 VALUES ('bmx', 'Bmx-1', 'pre-upgrade row', 'in_progress', 1, 'a1', '[]',
		                 'setup', 'setup', ?, ?, 3)`, now, now); err != nil {
		raw.Close()
		t.Fatalf("insert task: %v", err)
	}
	kinds := []string{"task-created", "task-claimed", "task-moved"}
	for i, kind := range kinds {
		if _, err := raw.ExecContext(ctx,
			`INSERT INTO events (seq, board, task_id, kind, actor, data_json, at)
			 SELECT ?, 'bmx', id, ?, 'a1', '{}', ?
			 FROM tasks WHERE board = 'bmx'`,
			i+1, kind, now); err != nil {
			raw.Close()
			t.Fatalf("insert event %d: %v", i+1, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return path
}

// TestUpgradeMatrix: every version below the tip is a real prior
// deployment. The loop runs over the registered set, not a hardcoded
// list — a new migration extends the matrix by itself.
func TestUpgradeMatrix(t *testing.T) {
	for v := 1; v < SchemaVersion; v++ {
		v := v
		t.Run(fmt.Sprintf("v%d", v), func(t *testing.T) {
			path := buildDBAtVersion(t, v)

			db, err := Open(path)
			if err != nil {
				t.Fatalf("open (upgrade): %v", err)
			}
			defer db.Close()
			ctx := context.Background()

			// 1. The upgrade reaches the tip.
			var got int
			if err := db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_version").Scan(&got); err != nil {
				t.Fatalf("schema_version: %v", err)
			}
			if got != SchemaVersion {
				t.Fatalf("schema version = %d, want %d (tip)", got, SchemaVersion)
			}

			// 2. Parity: the pre-upgrade row reads back unchanged.
			row, err := GetTaskByBoardKey(ctx, db, "bmx", "Bmx-1")
			if err != nil {
				t.Fatalf("get task: %v", err)
			}
			if row == nil {
				t.Fatal("pre-upgrade row missing after migration")
			}
			if row.Title != "pre-upgrade row" || row.Status != "in_progress" ||
				row.Assignee != "a1" || row.Priority != 1 ||
				row.CreatedBy != "setup" || row.Version != 3 {
				t.Fatalf("row parity broken after v%d -> tip: %+v", v, row)
			}

			// 3. The activity log replays gapless, kinds intact,
			// task keys resolved.
			evs, err := ListEvents(ctx, db, "bmx", 0, 10)
			if err != nil {
				t.Fatalf("list events: %v", err)
			}
			if len(evs) != 3 {
				t.Fatalf("events = %d, want 3", len(evs))
			}
			kinds := []string{"task-created", "task-claimed", "task-moved"}
			for i, e := range evs {
				if e.Seq != int64(i+1) {
					t.Fatalf("event %d: seq = %d, want %d (gapless)", i, e.Seq, i+1)
				}
				if e.Kind != kinds[i] {
					t.Fatalf("event %d: kind = %q, want %q", i, e.Kind, kinds[i])
				}
				if e.TaskKey == nil || *e.TaskKey != "Bmx-1" {
					t.Fatalf("event %d: task key = %v, want Bmx-1", i, e.TaskKey)
				}
			}
		})
	}
}

// TestMigrateToBoundaries: MigrateTo is the shared source for the boot
// path — a DB at the tip takes MigrateTo(tip) as a byte-for-byte no-op
// (the Migrate = MigrateTo(SchemaVersion) delegation preserves the
// current-DB boot path: no migration runs, the schema log is untouched),
// and a downgrade is refused (migrations are forward-only).
func TestMigrateToBoundaries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tip.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	var applied int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_version").Scan(&applied); err != nil {
		t.Fatalf("count schema rows: %v", err)
	}
	if applied != SchemaVersion {
		t.Fatalf("schema rows = %d, want %d (one per migration)", applied, SchemaVersion)
	}
	// No-op at the tip.
	if err := db.MigrateTo(SchemaVersion); err != nil {
		t.Fatalf("MigrateTo(tip) must be a no-op, got %v", err)
	}
	var applied2 int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_version").Scan(&applied2); err != nil {
		t.Fatalf("count schema rows: %v", err)
	}
	if applied2 != applied {
		t.Fatalf("MigrateTo(tip) changed the schema log: %d -> %d", applied, applied2)
	}
	// Downgrade refused.
	if err := db.MigrateTo(SchemaVersion - 1); err == nil {
		t.Fatal("downgrade must be refused")
	}
}

// TestSchemaVersionOf: the read-only probe reports the recorded version
// without migrating — an old DB stays exactly where the doctor found it,
// a current DB reads the tip, and a missing file is an error.
func TestSchemaVersionOf(t *testing.T) {
	oldPath := buildDBAtVersion(t, 1)
	got, err := SchemaVersionOf(oldPath)
	if err != nil {
		t.Fatalf("probe old DB: %v", err)
	}
	if got != 1 {
		t.Fatalf("version = %d, want 1", got)
	}
	// Probe again: the first probe must not have migrated the file.
	got2, err := SchemaVersionOf(oldPath)
	if err != nil {
		t.Fatalf("re-probe: %v", err)
	}
	if got2 != 1 {
		t.Fatalf("version after probe = %d, want 1 (the probe must not migrate)", got2)
	}

	tipPath := filepath.Join(t.TempDir(), "tip.db")
	db, err := Open(tipPath)
	if err != nil {
		t.Fatalf("open tip DB: %v", err)
	}
	db.Close()
	got, err = SchemaVersionOf(tipPath)
	if err != nil {
		t.Fatalf("probe tip DB: %v", err)
	}
	if got != SchemaVersion {
		t.Fatalf("version = %d, want %d (tip)", got, SchemaVersion)
	}

	if _, err := SchemaVersionOf(filepath.Join(t.TempDir(), "missing.db")); err == nil {
		t.Fatal("missing file must be an error")
	}
}
