// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v39_test.go — the v39 migration (the note entity, LIA-748
// PR 1, docs/engine-features.md): a pre-v39 file (every deployment before
// the note face) opens clean on first serve — the notes table lands
// empty, the existing rows are byte-for-byte, and the new write path
// works on the migrated shape.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestMigrateV39NotesTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v39.db")
	// A deployment at v38 (the shape of every pre-note serve), built
	// through the real runner: Open would migrate to the tip, so the
	// test assembles the DB handle and stops at v38.
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	raw.SetMaxOpenConns(1)
	db := &DB{DB: raw, Path: path}
	if err := db.MigrateTo(38); err != nil {
		t.Fatalf("migrate to v38: %v", err)
	}
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
		 VALUES ('t', 't', 'T', '{"statuses":[]}', ?)`, nowText(now)); err != nil {
		t.Fatalf("seed board: %v", err)
	}
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, status, created_by, updated_by, created_at, updated_at)
		 VALUES ('t', 'T-1', 'pre v39 row', 'done', 'a', 'a', ?, ?)`,
		nowText(now), nowText(now)); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	raw.Close()

	// The first serve after the upgrade: Open migrates to the tip.
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db2.Close()

	v, err := SchemaVersionOf(path)
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (the tip)", v, SchemaVersion)
	}

	// The pre-v39 rows survive the migration byte-for-byte.
	var title, status string
	if err := db2.QueryRowContext(ctx,
		`SELECT title, status FROM tasks WHERE board = 't' AND key = 'T-1'`).Scan(&title, &status); err != nil {
		t.Fatalf("pre-v39 task row lost by the migration: %v", err)
	}
	if title != "pre v39 row" || status != "done" {
		t.Fatalf("pre-v39 row = %q/%q, want 'pre v39 row'/'done'", title, status)
	}

	// The new table: empty on arrival, and the write path works on the
	// migrated shape.
	var count int
	if err := db2.QueryRowContext(ctx, `SELECT COUNT(*) FROM notes`).Scan(&count); err != nil {
		t.Fatalf("notes table: %v", err)
	}
	if count != 0 {
		t.Fatalf("notes table = %d rows on arrival, want 0", count)
	}
	row := &NoteRow{
		Board: "t", Key: "NT-1", TaskKey: "T-1", Title: "pre v39 row",
		Body: "body", Sha: Sha256Hex([]byte("body")),
		CreatedBy: "board", CreatedAt: now,
	}
	if err := WriteTx(ctx, db2, func(tx *sql.Tx) error {
		_, err := CreateNoteTx(ctx, tx, row)
		return err
	}); err != nil {
		t.Fatalf("write on the migrated shape: %v", err)
	}
	got, err := GetNoteByBoardKey(ctx, db2, "t", "NT-1")
	if err != nil || got == nil || got.TaskKey != "T-1" {
		t.Fatalf("read back: %+v, %v", got, err)
	}
}
