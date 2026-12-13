// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v23_test.go — the v22→v23 migration (LIA-446): the board
// membership tiers. A pre-v23 DB opens clean on first serve: the
// board_owners rows are copied into board_members as owner rows, the
// old table is dropped, and the owner query answers exactly as before —
// a board with no ownership row is a mode A board (zero member rows),
// byte-for-byte today's behavior.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// buildV22DBWithOwner creates a database at schema v22 with two boards:
// "owned" (one board_owners row) and "free" (none — a mode A board).
func buildV22DBWithOwner(t *testing.T, path string) {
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
		"schema_v16.sql", "schema_v17.sql", "schema_v18.sql", "schema_v19.sql",
		"schema_v20.sql", "schema_v21.sql", "schema_v22.sql"} {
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
	for _, key := range []string{"owned", "free"} {
		if _, err := raw.ExecContext(ctx,
			`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
			 VALUES (?, ?, ?, '{}', ?)`, key, key, key, nowText(time.Now())); err != nil {
			t.Fatalf("insert board %s: %v", key, err)
		}
	}
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO board_owners (board, owner, created_at)
		 VALUES ('owned', 'alice', ?)`, nowText(time.Now())); err != nil {
		t.Fatalf("insert owner: %v", err)
	}
}

func TestMigrateV23MembershipTiers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v23.db")
	buildV22DBWithOwner(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// The version moved to the tip (a pre-v24 file opens clean: the v24
	// columns land as NULL/0 — byte-for-byte today's rows; v25's
	// issue_facts table lands beside them).
	v, err := SchemaVersionOf(path)
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (the tip)", v, SchemaVersion)
	}

	// The ownership row copied as an owner membership; the owner query
	// answers exactly as before the tiers.
	owner, err := BoardOwner(ctx, db, "owned")
	if err != nil {
		t.Fatalf("board owner: %v", err)
	}
	if owner != "alice" {
		t.Fatalf("owner = %q, want alice", owner)
	}
	role, err := BoardRole(ctx, db, "owned", "alice")
	if err != nil {
		t.Fatalf("board role: %v", err)
	}
	if role != "owner" {
		t.Fatalf("role = %q, want owner", role)
	}
	// The mode A board: zero rows, no owner.
	if o, err := BoardOwner(ctx, db, "free"); err != nil || o != "" {
		t.Fatalf("free board owner = %q (err %v), want none", o, err)
	}
	if role, err := BoardRole(ctx, db, "free", "alice"); err != nil || role != "" {
		t.Fatalf("free board role = %q (err %v), want none", role, err)
	}
	members, err := BoardMembers(ctx, db, "free")
	if err != nil {
		t.Fatalf("members: %v", err)
	}
	if len(members) != 0 {
		t.Fatalf("free board members = %+v, want none", members)
	}

	// The old table is gone (a query against it fails).
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM board_owners`).Scan(&n); err == nil {
		t.Fatal("the board_owners table must be dropped by v23")
	}
}

func TestMembershipTiersStore(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "members.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Now().UTC()

	// Board creation records the owner row (the engine's act).
	if _, err := db.ExecContext(ctx,
		`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
		 VALUES ('b', 'B', 'B', '{}', ?)`, nowText(now)); err != nil {
		t.Fatalf("insert board: %v", err)
	}
	if err := SetBoardOwner(ctx, db, "b", "alice", now); err != nil {
		t.Fatalf("set owner: %v", err)
	}

	// The management surface: editor and viewer upserts.
	if err := SetBoardMember(ctx, db, "b", "bob", "editor", now); err != nil {
		t.Fatalf("set editor: %v", err)
	}
	if err := SetBoardMember(ctx, db, "b", "carol", "viewer", now); err != nil {
		t.Fatalf("set viewer: %v", err)
	}
	// The owner role is refused (the owner row is engine-set; transfer
	// is out of scope) — named.
	if err := SetBoardMember(ctx, db, "b", "dave", "owner", now); err == nil {
		t.Fatal("the owner role must be refused on the management surface")
	}
	// A role change is an upsert on the same row.
	if err := SetBoardMember(ctx, db, "b", "carol", "editor", now); err != nil {
		t.Fatalf("role change: %v", err)
	}

	// The list is deterministic (sorted by member).
	members, err := BoardMembers(ctx, db, "b")
	if err != nil {
		t.Fatalf("members: %v", err)
	}
	want := []MemberRow{
		{Board: "b", Member: "alice", Role: "owner"},
		{Board: "b", Member: "bob", Role: "editor"},
		{Board: "b", Member: "carol", Role: "editor"},
	}
	if len(members) != len(want) {
		t.Fatalf("members = %+v, want %+v", members, want)
	}
	for i := range want {
		if members[i] != want[i] {
			t.Fatalf("members[%d] = %+v, want %+v", i, members[i], want[i])
		}
	}

	// Removal: the editor row goes; the owner row is refused (named);
	// a missing member answers ok=false (NOT_FOUND upstream).
	ok, err := RemoveBoardMember(ctx, db, "b", "bob")
	if err != nil || !ok {
		t.Fatalf("remove editor: ok=%v err=%v", ok, err)
	}
	if ok, err := RemoveBoardMember(ctx, db, "b", "alice"); err == nil || ok {
		t.Fatalf("removing the owner row must be refused: ok=%v err=%v", ok, err)
	}
	if ok, err := RemoveBoardMember(ctx, db, "b", "nobody"); err != nil || ok {
		t.Fatalf("removing a missing member: ok=%v err=%v", ok, err)
	}

	// The one-owner law: a re-set REPLACES the owner (no second owner
	// row, the old owner's membership is gone).
	if err := SetBoardOwner(ctx, db, "b", "dave", now); err != nil {
		t.Fatalf("re-set owner: %v", err)
	}
	owner, err := BoardOwner(ctx, db, "b")
	if err != nil {
		t.Fatalf("owner after re-set: %v", err)
	}
	if owner != "dave" {
		t.Fatalf("owner after re-set = %q, want dave", owner)
	}
	if role, err := BoardRole(ctx, db, "b", "alice"); err != nil || role != "" {
		t.Fatalf("old owner role after re-set = %q (err %v), want none", role, err)
	}
	members, err = BoardMembers(ctx, db, "b")
	if err != nil {
		t.Fatalf("members after re-set: %v", err)
	}
	if len(members) != 2 { // dave (owner) + carol (editor)
		t.Fatalf("members after re-set = %+v, want 2 rows", members)
	}
}
