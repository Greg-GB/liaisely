// SPDX-License-Identifier: AGPL-3.0-only

// search_test.go — the FTS5 task search (LIA-249): the query law, the
// in-source index maintenance (no drift), and the v13→v14 backfill.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Greg-GB/liaisely/internal/model"
)

func openSearchTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// mkTaskTitled is mkTask (deletes_test.go) with its own words.
func mkTaskTitled(t *testing.T, db *DB, board, key, title, desc string) int64 {
	t.Helper()
	var id int64
	err := WriteTx(context.Background(), db, func(tx *sql.Tx) error {
		var e error
		id, e = NextTaskID(context.Background(), tx)
		if e != nil {
			return e
		}
		id, e = CreateTask(context.Background(), tx, &TaskRow{
			Board: board, Key: key, Title: title, Description: desc,
			Status: "backlog", CreatedBy: "test", UpdatedBy: "test",
			CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}, nil)
		if e != nil {
			return e
		}
		_, e = AppendEvent(context.Background(), tx, board, &id,
			string(model.EventTaskCreated), "test", "{}", time.Now())
		return e
	})
	if err != nil {
		t.Fatalf("task %s: %v", key, err)
	}
	return id
}

// searchKeys returns the result keys of a small search, in rank order.
func searchKeys(t *testing.T, db *DB, board, q string) []string {
	t.Helper()
	rows, next, err := SearchTasks(context.Background(), db, board, q, 200, 0)
	if err != nil {
		t.Fatalf("search %q: %v", q, err)
	}
	if next != 0 {
		t.Fatalf("search %q: next = %d, want 0", q, next)
	}
	keys := make([]string, 0, len(rows))
	for _, r := range rows {
		keys = append(keys, r.Key)
	}
	return keys
}

// TestSearchRank: the BM25 default rank — the task holding the term more times leads.
func TestSearchRank(t *testing.T) {
	db := openSearchTestDB(t)
	mkBoard(t, db, "rk")
	mkTaskTitled(t, db, "rk", "T-1", "needle", "")
	mkTaskTitled(t, db, "rk", "T-2", "needle needle needle needle needle", "")
	if keys := searchKeys(t, db, "rk", "needle"); len(keys) != 2 || keys[0] != "T-2" || keys[1] != "T-1" {
		t.Fatalf("rank order = %v, want T-2 (5x term) before T-1 (1x)", keys)
	}
}

// TestSearchAndSemantics: EVERY term must match; term order is irrelevant.
func TestSearchAndSemantics(t *testing.T) {
	db := openSearchTestDB(t)
	mkBoard(t, db, "an")
	mkTaskTitled(t, db, "an", "T-1", "alpha only", "")
	mkTaskTitled(t, db, "an", "T-2", "beta only", "")
	mkTaskTitled(t, db, "an", "T-3", "alpha beta both", "")
	if keys := searchKeys(t, db, "an", "alpha"); len(keys) != 2 {
		t.Fatalf("one term: %v, want T-1 and T-3", keys)
	}
	for _, q := range []string{"alpha beta", "beta alpha"} {
		if keys := searchKeys(t, db, "an", q); len(keys) != 1 || keys[0] != "T-3" {
			t.Fatalf("two terms %q: %v, want only T-3", q, keys)
		}
	}
}

// TestSearchBoardIsolation: the UNINDEXED filter column scopes the index to one board.
func TestSearchBoardIsolation(t *testing.T) {
	db := openSearchTestDB(t)
	mkBoard(t, db, "iso1")
	mkBoard(t, db, "iso2")
	mkTaskTitled(t, db, "iso1", "T-1", "shared term", "")
	mkTaskTitled(t, db, "iso2", "T-1", "shared term", "")
	if keys := searchKeys(t, db, "iso1", "shared"); len(keys) != 1 || keys[0] != "T-1" {
		t.Fatalf("iso1 search: %v, want exactly iso1's row", keys)
	}
	if n := countRows(t, db, "task_search", "board = ?", "iso1"); n != 1 {
		t.Fatalf("index rows for iso1 = %d, want 1 (no cross-board bleed)", n)
	}
}

// TestSearchIndexesTitleDescriptionComments: all three source fields are indexed.
func TestSearchIndexesTitleDescriptionComments(t *testing.T) {
	db := openSearchTestDB(t)
	ctx := context.Background()
	mkBoard(t, db, "id3")
	id := mkTaskTitled(t, db, "id3", "T-1", "plain title", "quartz in the description")
	if keys := searchKeys(t, db, "id3", "title"); len(keys) != 1 {
		t.Fatalf("title: %v, want T-1", keys)
	}
	if keys := searchKeys(t, db, "id3", "quartz"); len(keys) != 1 || keys[0] != "T-1" {
		t.Fatalf("description: %v, want T-1", keys)
	}
	for _, body := range []string{"zephyr marker", "second marker"} {
		if err := WriteTx(ctx, db, func(tx *sql.Tx) error {
			_, err := AddComment(ctx, tx, id, "cli", body, "", time.Now())
			return err
		}); err != nil {
			t.Fatalf("comment %q: %v", body, err)
		}
	}
	if keys := searchKeys(t, db, "id3", "zephyr"); len(keys) != 1 || keys[0] != "T-1" {
		t.Fatalf("comment: %v, want T-1 (the comment body is indexed)", keys)
	}
	if keys := searchKeys(t, db, "id3", "marker"); len(keys) != 1 {
		t.Fatalf("marker: %v, want T-1 (both comments indexed)", keys)
	}
}

// TestSearchDeletedTextNeverReturns: the index row dies with the source row
// (task delete and board delete cascades, in-source).
func TestSearchDeletedTextNeverReturns(t *testing.T) {
	db := openSearchTestDB(t)
	ctx := context.Background()
	mkBoard(t, db, "del")
	mkTaskTitled(t, db, "del", "T-1", "ghostword one", "")
	mkTaskTitled(t, db, "del", "T-2", "ghostword two", "")
	if keys := searchKeys(t, db, "del", "ghostword"); len(keys) != 2 {
		t.Fatalf("before delete: %v, want both tasks", keys)
	}
	if err := DeleteTask(ctx, db, "del", "T-2", "tester"); err != nil {
		t.Fatalf("delete T-2: %v", err)
	}
	keys := searchKeys(t, db, "del", "ghostword")
	if len(keys) != 1 || keys[0] != "T-1" {
		t.Fatalf("after task delete: %v, want only T-1 (the deleted text never returns)", keys)
	}
	if n := countRows(t, db, "task_search", "1=1"); n != 1 {
		t.Fatalf("index rows = %d, want 1 (the row died with the task)", n)
	}
	if err := DeleteTask(ctx, db, "del", "T-1", "tester"); err != nil {
		t.Fatalf("delete T-1: %v", err)
	}
	if err := DeleteBoard(ctx, db, "del", false, "tester"); err != nil {
		t.Fatalf("delete board: %v", err)
	}
	if n := countRows(t, db, "task_search", "1=1"); n != 0 {
		t.Fatalf("index rows = %d, want 0 (the board cascade took them)", n)
	}
}

// TestSearchIndexWriteFailureRollsBack: a failed index write rolls the
// source write back — the deleted row's text never returns.
func TestSearchIndexWriteFailureRollsBack(t *testing.T) {
	db := openSearchTestDB(t)
	ctx := context.Background()
	mkBoard(t, db, "rb")
	mkTaskTitled(t, db, "rb", "T-1", "drift word", "")
	// Kill the index: the cascades' task_search delete is the failure.
	if _, err := db.ExecContext(ctx, "DROP TABLE task_search"); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	if err := DeleteTask(ctx, db, "rb", "T-1", "tester"); err == nil {
		t.Fatalf("task delete with a dead index: want an error, got nil")
	}
	if n := countRows(t, db, "tasks", "board = ?", "rb"); n != 1 {
		t.Fatalf("tasks rows = %d, want 1 (the rollback kept the source row)", n)
	}
	if err := DeleteBoard(ctx, db, "rb", true, "tester"); err == nil {
		t.Fatalf("board delete with a dead index: want an error, got nil")
	}
	if n := countRows(t, db, "boards", "1=1"); n != 1 {
		t.Fatalf("boards rows = %d, want 1 (the rollback kept the board)", n)
	}
}

// TestSearchEmptyQuery: an empty or whitespace-only q is an empty page, not an error.
func TestSearchEmptyQuery(t *testing.T) {
	db := openSearchTestDB(t)
	ctx := context.Background()
	mkBoard(t, db, "eq")
	mkTaskTitled(t, db, "eq", "T-1", "anything here", "")
	for _, q := range []string{"", "   ", "\t"} {
		rows, next, err := SearchTasks(ctx, db, "eq", q, 50, 0)
		if err != nil {
			t.Fatalf("empty q %q: %v, want an empty page without error", q, err)
		}
		if rows == nil || len(rows) != 0 || next != 0 {
			t.Fatalf("empty q %q: %d rows, want a non-nil empty page", q, len(rows))
		}
	}
}

// TestSearchSanitization: user text never becomes FTS5 syntax.
func TestSearchSanitization(t *testing.T) {
	db := openSearchTestDB(t)
	mkBoard(t, db, "op")
	mkTaskTitled(t, db, "op", "T-1", "NOT a negation", "")
	mkTaskTitled(t, db, "op", "T-2", "alpha NOT both", "")
	mkTaskTitled(t, db, "op", "T-3", `he said "hi" loudly`, "")
	if keys := searchKeys(t, db, "op", "NOT"); len(keys) != 2 {
		t.Fatalf("literal NOT: %v, want T-1 and T-2", keys)
	}
	if keys := searchKeys(t, db, "op", "alpha NOT"); len(keys) != 1 || keys[0] != "T-2" {
		t.Fatalf("alpha NOT: %v, want only T-2 (both terms required, no operator)", keys)
	}
	if keys := searchKeys(t, db, "op", `"hi"`); len(keys) != 1 || keys[0] != "T-3" {
		t.Fatalf("quoted term: %v, want T-3", keys)
	}
}

// TestSearchQueryPlan: no full scans — the FTS index does the filtering
// (VIRTUAL TABLE), pinned against the PRODUCTION query string.
func TestSearchQueryPlan(t *testing.T) {
	db := openSearchTestDB(t)
	ctx := context.Background()
	mkBoard(t, db, "qp")
	mkTaskTitled(t, db, "qp", "T-1", "plan term", "")
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+searchQuery, "qp", `"plan"`)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan []string
	hasVirtual := false
	for rows.Next() {
		var (
			id, parent, notused int
			detail              string
		)
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan = append(plan, detail)
		if strings.Contains(detail, "VIRTUAL TABLE") {
			hasVirtual = true
		}
		if strings.HasPrefix(detail, "SCAN t ") || strings.HasPrefix(detail, "SCAN tasks") {
			t.Fatalf("plan is a full tasks scan: %v", plan)
		}
	}
	if !hasVirtual {
		t.Fatalf("plan has no FTS index scan: %v", plan)
	}
}

// buildV13DB creates a schema-v13 database (a pre-LIA-249 deployment).
func buildV13DB(t *testing.T, path string) {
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
	files := []string{"schema.sql", "schema_v2.sql", "schema_v3.sql",
		"schema_v4.sql", "schema_v5.sql", "schema_v6.sql", "schema_v7.sql",
		"schema_v8.sql", "schema_v9.sql", "schema_v10.sql", "schema_v11.sql",
		"schema_v12.sql", "schema_v13.sql"}
	for i, f := range files {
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
		 VALUES ('b14', 'B14', 'B14', '{}', ?)`, nowText(time.Now())); err != nil {
		t.Fatalf("insert board: %v", err)
	}
	for _, tc := range []struct{ key, title, desc string }{
		{"B14-1", "backfillword one", ""},
		{"B14-2", "plain title", "backfillword two"},
	} {
		if _, err := raw.ExecContext(ctx,
			`INSERT INTO tasks (board, key, title, description, status, assignee,
			                   labels_json, artifacts_json, claim_expires_at,
			                   created_by, updated_by, created_at, updated_at)
			 VALUES ('b14', ?, ?, ?, 'backlog', 'a1', '[]', '[]',
			                 ?, 'setup', 'setup', ?, ?)`,
			tc.key, tc.title, tc.desc, nowText(time.Now().Add(time.Hour)),
			nowText(time.Now()), nowText(time.Now())); err != nil {
			t.Fatalf("insert task %s: %v", tc.key, err)
		}
	}
	var id1 int64
	if err := raw.QueryRowContext(ctx,
		"SELECT id FROM tasks WHERE key = 'B14-1'").Scan(&id1); err != nil {
		t.Fatalf("task id: %v", err)
	}
	if _, err := raw.ExecContext(ctx,
		`INSERT INTO comments (task_id, author, body, at, created_at)
		 VALUES (?, 'setup', 'backfillword three', '', ?)`,
		id1, nowText(time.Now())); err != nil {
		t.Fatalf("insert comment: %v", err)
	}
}

// TestSearchBackfillV13ToV14: a pre-LIA-249 DB opens clean on first serve.
func TestSearchBackfillV13ToV14(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v13.db")
	buildV13DB(t, path)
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
	if n := countRows(t, db, "task_search", "1=1"); n != 2 {
		t.Fatalf("index rows = %d, want 2 (the backfill seeded every task)", n)
	}
	// Title (B14-1), description (B14-2), and comment body (B14-1) hold the word.
	if keys := searchKeys(t, db, "b14", "backfillword"); len(keys) != 2 {
		t.Fatalf("backfill search: %v, want both tasks", keys)
	}
}
