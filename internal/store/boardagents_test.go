// SPDX-License-Identifier: AGPL-3.0-only

// boardagents_test.go — the per-board liveness table (M11, LIA-129):
// the touch (idempotent per-board upsert), the board-scoped list (ordering),
// the two cascades (agent delete, board delete), and the v8→v9 migration
// seed (every pre-existing board × agent pair inherits the agent's global
// last_seen).
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func openBoardAgentsTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "boardagents.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// The touch: idempotent per (board, agent) — a second touch refreshes
// last_touch without duplicating the row, and boards don't bleed into each
// other's rosters.
func TestTouchAgentBoard_RoundTrip(t *testing.T) {
	db := openBoardAgentsTestDB(t)
	ctx := context.Background()
	mustBoard(t, db, "a")
	mustBoard(t, db, "b")
	now := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	older := now.Add(-time.Hour)

	for _, board := range []string{"a", "b"} {
		if err := TouchAgentBoard(ctx, db, board, "hermes", older); err != nil {
			t.Fatalf("touch %s: %v", board, err)
		}
	}
	// A later touch on one board must not move the other board's touch.
	if err := TouchAgentBoard(ctx, db, "a", "hermes", now); err != nil {
		t.Fatalf("touch a (again): %v", err)
	}
	rows, err := ListBoardAgents(ctx, db, "a")
	if err != nil {
		t.Fatalf("list a: %v", err)
	}
	if len(rows) != 1 || !rows[0].LastTouch.Equal(now) {
		t.Fatalf("board a rows = %+v, want one row touched at %s", rows, now)
	}
	rows, err = ListBoardAgents(ctx, db, "b")
	if err != nil {
		t.Fatalf("list b: %v", err)
	}
	if len(rows) != 1 || !rows[0].LastTouch.Equal(older) {
		t.Fatalf("board b rows = %+v, want one row still at %s", rows, older)
	}
}

// A touch that names no board or no agent is a no-op (a global route stamps
// the global row only; the board actor is not an agent).
func TestTouchAgentBoard_EmptyNoOp(t *testing.T) {
	db := openBoardAgentsTestDB(t)
	ctx := context.Background()
	mustBoard(t, db, "a")
	if err := TouchAgentBoard(ctx, db, "", "hermes", time.Now()); err != nil {
		t.Fatalf("touch empty board: %v", err)
	}
	if err := TouchAgentBoard(ctx, db, "a", "", time.Now()); err != nil {
		t.Fatalf("touch empty agent: %v", err)
	}
	rows, err := ListBoardAgents(ctx, db, "a")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("no-op touch left rows: %+v", rows)
	}
}

// List order: most recently touched first (the board-scoped who's ordering,
// mirroring ListAgents).
func TestListBoardAgents_Ordering(t *testing.T) {
	db := openBoardAgentsTestDB(t)
	ctx := context.Background()
	mustBoard(t, db, "a")
	now := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	if err := TouchAgentBoard(ctx, db, "a", "oldest", now.Add(-2*time.Hour)); err != nil {
		t.Fatalf("touch oldest: %v", err)
	}
	if err := TouchAgentBoard(ctx, db, "a", "newest", now); err != nil {
		t.Fatalf("touch newest: %v", err)
	}
	rows, err := ListBoardAgents(ctx, db, "a")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 2 || rows[0].Name != "newest" || rows[1].Name != "oldest" {
		t.Fatalf("order = %v, want [newest oldest]", names(rows))
	}
}

func names(rows []*BoardAgentRow) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out
}

// The agent cascade: deleting the global agent row removes its per-board
// rows on every board (a deleted agent leaves no roster ghosts).
func TestDeleteAgent_CascadesBoardAgents(t *testing.T) {
	db := openBoardAgentsTestDB(t)
	ctx := context.Background()
	mustBoard(t, db, "a")
	mustBoard(t, db, "b")
	now := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	if err := UpsertAgent(ctx, db, "hermes", "", 0, now); err != nil {
		t.Fatalf("register agent: %v", err)
	}
	for _, board := range []string{"a", "b"} {
		if err := TouchAgentBoard(ctx, db, board, "hermes", now); err != nil {
			t.Fatalf("touch %s: %v", board, err)
		}
	}
	ok, err := DeleteAgent(ctx, db, "hermes")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !ok {
		t.Fatal("delete reported no row removed")
	}
	for _, board := range []string{"a", "b"} {
		rows, err := ListBoardAgents(ctx, db, board)
		if err != nil {
			t.Fatalf("list %s: %v", board, err)
		}
		if len(rows) != 0 {
			t.Fatalf("board %s kept a row for the deleted agent: %+v", board, rows)
		}
	}
}

// The board cascade: DeleteBoardAgents removes one board's rows and leaves
// the other boards' rows intact (the board delete path runs this same
// store call — see deletes.go).
func TestDeleteBoardAgents_Scoped(t *testing.T) {
	db := openBoardAgentsTestDB(t)
	ctx := context.Background()
	mustBoard(t, db, "a")
	mustBoard(t, db, "b")
	now := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	for _, board := range []string{"a", "b"} {
		if err := TouchAgentBoard(ctx, db, board, "hermes", now); err != nil {
			t.Fatalf("touch %s: %v", board, err)
		}
	}
	err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		return DeleteBoardAgents(ctx, tx, "a")
	})
	if err != nil {
		t.Fatalf("delete board agents: %v", err)
	}
	if rows, _ := ListBoardAgents(ctx, db, "a"); len(rows) != 0 {
		t.Fatalf("board a rows remain: %+v", rows)
	}
	rows, err := ListBoardAgents(ctx, db, "b")
	if err != nil {
		t.Fatalf("list b: %v", err)
	}
	if len(rows) != 1 || rows[0].Name != "hermes" {
		t.Fatalf("board b row disturbed: %+v", rows)
	}
}

// The v8→v9 migration: a pre-v9 DB (every deployment up to and including the
// LIA-128 PR-fact verdict) with existing boards and agents opens clean —
// board_agents is seeded with the cross product at each agent's GLOBAL
// last_seen, so a single-board-era deployment keeps today's behavior at t0.
func TestMigrateV8ToV9_SeedsBoardAgents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v8.db")
	buildV8DBForBoardAgents(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	var version int
	if err := db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_version").Scan(&version); err != nil {
		t.Fatalf("schema_version: %v", err)
	}
	if version != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (latest)", version, SchemaVersion)
	}
	var count int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('board_agents')`).Scan(&count); err != nil {
		t.Fatalf("pragma: %v", err)
	}
	if count != 3 {
		t.Fatalf("board_agents columns = %d, want 3 (board, name, last_touch)", count)
	}

	// The seed: 2 boards × 2 agents = 4 rows, each at the agent's global
	// last_seen (a pre-registered agent carries the epoch).
	rows, err := ListBoardAgents(ctx, db, "a")
	if err != nil {
		t.Fatalf("list a: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("board a members = %d, want 2", len(rows))
	}
	byName := map[string]time.Time{}
	for _, r := range rows {
		byName[r.Name] = r.LastTouch
	}
	epoch := time.Unix(0, 0).UTC()
	if got := byName["hermes"]; !got.Equal(epoch) {
		t.Fatalf("hermes seeded last_touch = %s, want the global last_seen (epoch)", got)
	}
	touched := time.Date(2026, 11, 7, 9, 30, 0, 0, time.UTC)
	if got := byName["opencode"]; !got.Equal(touched) {
		t.Fatalf("opencode seeded last_touch = %s, want %s", got, touched)
	}
	if n, _ := ListBoardAgents(ctx, db, "b"); len(n) != 2 {
		t.Fatalf("board b members = %d, want 2", len(n))
	}
}

// buildV8DBForBoardAgents creates a database at schema v8 (the shape of
// every pre-LIA-129 deployment) with two boards and two agents — one with a
// real last_seen, one pre-registered (epoch).
func buildV8DBForBoardAgents(t *testing.T, path string) {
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
		"schema_v8.sql"} {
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
	for _, key := range []string{"a", "b"} {
		if _, err := raw.ExecContext(ctx,
			`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
			 VALUES (?, 't', 'T', '{}', ?)`, key, nowText(time.Now())); err != nil {
			t.Fatalf("insert board %s: %v", key, err)
		}
	}
	touched := nowText(time.Date(2026, 11, 7, 9, 30, 0, 0, time.UTC))
	for _, agent := range []string{"hermes", "opencode"} {
		seen := nowText(time.Unix(0, 0).UTC())
		if agent == "opencode" {
			seen = touched
		}
		if _, err := raw.ExecContext(ctx,
			`INSERT INTO agents (name, capabilities_json, first_seen, last_seen)
			 VALUES (?, '[]', ?, ?)`, agent, seen, seen); err != nil {
			t.Fatalf("insert agent %s: %v", agent, err)
		}
	}
}
