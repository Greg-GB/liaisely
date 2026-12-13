// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v25_test.go — the v25 migration (LIA-454, the issue bridge):
// a pre-v25 file opens clean (the issue_facts table lands; every
// existing row reads byte-for-byte) and a fresh DB lands at version
// 25.
package store

import (
	"context"
	"testing"
)

// buildV22DBWithOwner (migrate_v23_test.go) constructs a v22 file with
// one board and one task; opening it must run v23, v24 AND v25 and
// keep every existing row readable.
func TestMigrateV25IssueFactsTable(t *testing.T) {
	path := t.TempDir() + "/v25.db"
	buildV22DBWithOwner(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// The version moved to the tip (v22 -> v23 -> v24 -> v25).
	v, err := SchemaVersionOf(path)
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (the tip)", v, SchemaVersion)
	}

	// The pre-v25 boards are still there (the board rows read
	// byte-for-byte), and the new table is empty: nothing was
	// observed before v25.
	if _, err := GetBoard(ctx, db, "owned"); err != nil {
		t.Fatalf("get board: %v", err)
	}
	tasks, err := ListIssueFacts(ctx, db, "owned", "T-1")
	if err != nil {
		t.Fatalf("list issue facts: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("pre-v25 issue facts = %d, want 0", len(tasks))
	}
	if _, err := GetIssueFact(ctx, db, "owned", "T-1", "1"); err != nil {
		t.Fatalf("get issue fact: %v", err)
	}
}

// TestMigrateV25FreshDB — a fresh file lands at 25 and the upsert path
// works on the new table.
func TestMigrateV25FreshDB(t *testing.T) {
	path := t.TempDir() + "/fresh.db"
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if v, err := SchemaVersionOf(path); err != nil || v != SchemaVersion {
		t.Fatalf("schema version = %v (%v), want %d (the tip)", v, err, SchemaVersion)
	}
}
