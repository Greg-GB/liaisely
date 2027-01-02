// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v32_test.go — the v31→v32 migration (roster hygiene): the
// per-board roster stale window (boards.stale_window). A pre-v32 DB
// (every deployment before the stale reading) opens clean on first
// serve: the column is added with the 0 default, and every existing
// board reads 0 = inherit the engine default (30 days) by
// construction — no backfill, byte-for-byte today's readings.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestMigrateV32StaleWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v32.db")
	// A deployment at v31 (the shape of every pre-roster-hygiene
	// serve), built through the real runner: Open would migrate to the
	// tip, so the test assembles the DB handle and stops at v31.
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	raw.SetMaxOpenConns(1)
	db := &DB{DB: raw, Path: path}
	defer raw.Close()
	if err := db.MigrateTo(31); err != nil {
		t.Fatalf("migrate to v31: %v", err)
	}
	ctx := context.Background()

	// One live board on the v31 shape.
	now := time.Now().UTC()
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
		 VALUES ('t', 't', 'T', '{"statuses":[]}', ?)`, nowText(now)); err != nil {
		t.Fatalf("seed board: %v", err)
	}

	// The forward pass adds the column; the existing board lands at
	// 0 (inherit the 30-day default).
	if err := db.MigrateTo(SchemaVersion); err != nil {
		t.Fatalf("migrate to the tip: %v", err)
	}
	// The pin tracks the tip: the v32 migration is exercised as part of
	// the v31→tip forward pass (bumped with v33, LIA-677; v34,
	// LIA-679; v36, LIA-724; v37, LIA-725; v38, the steps feature PR 1;
	// v39, the note entity PR 1; v40, the board's GitHub repo binding;
	// v41, the working-memory field; v42, the structured done-evidence;
	// v43, the Gitea observation's fact-repo column; v44, the
	// scheduled-wake declaration LIA-1467; v45, the forge-side
	// review-request dedupe column LIA-1475).
	if SchemaVersion != 45 {
		t.Fatalf("SchemaVersion = %d, want 45", SchemaVersion)
	}
	var window int64
	if err := raw.QueryRowContext(ctx,
		`SELECT stale_window FROM boards WHERE key = 't'`).Scan(&window); err != nil {
		t.Fatalf("read stale_window: %v", err)
	}
	if window != 0 {
		t.Fatalf("existing board stale_window = %d, want 0 (inherit)", window)
	}

	// The board reader sees the column through the normal shape.
	b, err := GetBoard(ctx, db, "t")
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	if b == nil {
		t.Fatal("board missing after migration")
	}
	if b.StaleWindow != 0 {
		t.Fatalf("BoardRow.StaleWindow = %d, want 0", b.StaleWindow)
	}

	// The setter writes through the same column.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := SetBoardStaleWindow(ctx, tx, "t", 86400); err != nil {
		t.Fatalf("set stale window: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	b, err = GetBoard(ctx, db, "t")
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	if b.StaleWindow != 86400 {
		t.Fatalf("stale window after set = %d, want 86400", b.StaleWindow)
	}
}
