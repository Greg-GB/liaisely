// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v27_test.go — the v27 migration (docs/github-integration.md,
// LIA-468): a pre-v27 file opens clean (the check half of the pr_facts
// row lands empty by default; every existing row reads byte-for-byte)
// and a fresh DB lands at version 27.
package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// TestMigrateV27CheckColumns — a pre-v27 file (v22 + a pr_facts row
// seeded before the migration) opens clean: the two columns land empty
// (the unobserved check half), the existing row reads byte-for-byte,
// and the upsert round-trip carries the new fields.
func TestMigrateV27CheckColumns(t *testing.T) {
	path := t.TempDir() + "/v27.db"
	buildV22DBWithOwner(t, path)
	ctx := context.Background()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	// A pre-v27 fact row (state open, a verdict beside it): the row that
	// must read byte-for-byte after the migration.
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO pr_facts (board, task_key, pr_ref, state, last_reported, reported_by, review_verdict, review_note)
		 VALUES ('owned', 'T-1', '42', 'open', ?, 'poller', 'pass', 'the findings')`, nowText(time.Now())); err != nil {
		t.Fatalf("seed pr fact: %v", err)
	}
	raw.Close()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()

	v, err := SchemaVersionOf(path)
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v != SchemaVersion {
		t.Fatalf("schema version = %d, want the tip (SchemaVersion)", v)
	}

	// The pre-v27 row reads with the unobserved check half (empty in
	// both): byte-for-byte today's behavior plus two empty columns.
	f, err := GetPRFact(ctx, db, "owned", "T-1", "42")
	if err != nil {
		t.Fatalf("get pr fact: %v", err)
	}
	if f == nil {
		t.Fatal("pre-v27 row vanished")
	}
	if f.State != "open" || f.ReviewVerdict != "pass" || f.ReviewNote != "the findings" {
		t.Fatalf("existing halves changed: %+v", f)
	}
	if f.CheckName != "" || f.CheckConclusion != "" {
		t.Fatalf("pre-v27 row has a check half: %+v", f)
	}

	// The round-trip carries the new fields.
	if err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		return UpsertPRFactTx(ctx, tx, &PRFactRow{
			Board: "owned", TaskKey: "T-1", PRRef: "42", State: "open",
			LastReported: time.Now(), ReportedBy: "poller",
			ReviewVerdict: "pass", ReviewNote: "the findings",
			CheckName: "standing-bar", CheckConclusion: "failed",
		})
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	f, err = GetPRFact(ctx, db, "owned", "T-1", "42")
	if err != nil {
		t.Fatalf("get pr fact (round-trip): %v", err)
	}
	if f.CheckName != "standing-bar" || f.CheckConclusion != "failed" {
		t.Fatalf("check half did not round-trip: %+v", f)
	}
	if f.State != "open" || f.ReviewVerdict != "pass" {
		t.Fatalf("upsert touched other halves: %+v", f)
	}
}

// TestMigrateV27FreshDB — a fresh file lands at 27.
func TestMigrateV27FreshDB(t *testing.T) {
	path := t.TempDir() + "/fresh.db"
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if v, err := SchemaVersionOf(path); err != nil || v != SchemaVersion {
		t.Fatalf("schema version = %v (%v), want the tip (SchemaVersion)", v, err)
	}
}
