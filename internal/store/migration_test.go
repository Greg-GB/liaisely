// SPDX-License-Identifier: AGPL-3.0-only

// migration_test.go — the LIA-523 pins: the migration idempotency pass
// (a DB whose schema objects LEAD their schema_version record converges
// on the forward pass — the instance was the repo-root scratch DB, a
// v9 record with v10's DDL applied by a pre-transactional-era binary)
// and the drift gate (a record that LEADS its objects is refused by
// name — ErrSchemaDrift — never a generic INTERNAL), plus the pin that
// every migration file is re-runnable and the drift manifest is
// complete.

package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// TestMigrateConvergesObjectsLeadingRecord — the LIA-523 instance: a
// DB recorded at v9 whose schema already carries v10's object (the
// split: v10's ALTER applied, the version record never written). The
// forward pass must converge to the tip with every version recorded —
// not brick on the duplicate column.
func TestMigrateConvergesObjectsLeadingRecord(t *testing.T) {
	path := buildDBAtVersion(t, 9)

	// The split: apply v10's DDL without the version record.
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ctx := context.Background()
	if _, err := raw.ExecContext(ctx,
		`ALTER TABLE tasks ADD COLUMN paths_json TEXT NOT NULL DEFAULT '[]'`); err != nil {
		raw.Close()
		t.Fatalf("seed v10 DDL: %v", err)
	}
	raw.Close()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (converge): %v", err)
	}
	defer db.Close()

	var got int
	if err := db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_version").Scan(&got); err != nil {
		t.Fatalf("schema version: %v", err)
	}
	if got != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (converged tip)", got, SchemaVersion)
	}
	var recorded int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_version").Scan(&recorded); err != nil {
		t.Fatalf("count schema rows: %v", err)
	}
	if recorded != SchemaVersion {
		t.Fatalf("recorded versions = %d, want %d (every version recorded)", recorded, SchemaVersion)
	}
	if err := verifySchemaObjects(ctx, db, SchemaVersion); err != nil {
		t.Fatalf("manifest at tip: %v", err)
	}
	// The pre-split row survives and reads the column's default.
	var scope string
	if err := db.QueryRowContext(ctx,
		"SELECT paths_json FROM tasks WHERE board = 'bmx'").Scan(&scope); err != nil {
		t.Fatalf("read scope: %v", err)
	}
	if scope != "[]" {
		t.Fatalf("pre-split row scope = %q, want the empty default", scope)
	}
}

// TestMigrateRefusesRecordLeadingTable — reverse drift, table class:
// the record says tip, the file lacks v14's table. The forward pass is
// a no-op; the drift gate must refuse by name.
func TestMigrateRefusesRecordLeadingTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drift-table.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `DROP TABLE task_search`); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	err = db.MigrateTo(SchemaVersion)
	if err == nil {
		t.Fatal("record-ahead drift must be refused")
	}
	if !errors.Is(err, ErrSchemaDrift) {
		t.Fatalf("err = %v, want the named drift class", err)
	}
	if !strings.Contains(err.Error(), "task_search") {
		t.Fatalf("err = %q, must name the missing table", err)
	}
}

// TestMigrateRefusesRecordLeadingColumn — reverse drift, column class:
// the record says tip, the file lacks v13's column.
func TestMigrateRefusesRecordLeadingColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drift-column.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `ALTER TABLE tasks DROP COLUMN due`); err != nil {
		t.Fatalf("drop column: %v", err)
	}
	err = db.MigrateTo(SchemaVersion)
	if err == nil {
		t.Fatal("record-ahead drift must be refused")
	}
	if !errors.Is(err, ErrSchemaDrift) {
		t.Fatalf("err = %v, want the named drift class", err)
	}
	if !strings.Contains(err.Error(), "tasks.due") {
		t.Fatalf("err = %q, must name the missing column", err)
	}
}

// TestEveryMigrationRerunsClean — each migration is re-runnable on a
// schema that already carries it: the per-statement idempotency pin
// across the whole set (a regression in any one file is red here).
// Each re-run happens in its own transaction and is rolled back — no
// version row is recorded by a re-run, and the schema is verified
// intact afterwards.
func TestEveryMigrationRerunsClean(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tip.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	migrations := db.migrations()
	for v := 1; v <= SchemaVersion; v++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin re-run v%d: %v", v, err)
		}
		if err := migrations[v](ctx, tx); err != nil {
			tx.Rollback()
			t.Fatalf("re-run v%d: %v", v, err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("rollback v%d: %v", v, err)
		}
	}
	if err := verifySchemaObjects(ctx, db, SchemaVersion); err != nil {
		t.Fatalf("manifest after re-runs: %v", err)
	}
}

// TestManifestMatchesFreshSchema — the drift manifest is complete and
// honest: the tip's table set matches the manifest's table set, and for
// every table the columns added AFTER the creating version match the
// manifest's column entries exactly — a forgotten entry (or a phantom
// one) is red here, not silent at drift time.
func TestManifestMatchesFreshSchema(t *testing.T) {
	tipPath := filepath.Join(t.TempDir(), "tip.db")
	db, err := Open(tipPath)
	if err != nil {
		t.Fatalf("open tip: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// The FTS5 shadow tables (task_search_* / doc_search_* —
	// data/idx/content/docsize/config) and the engine's own bookkeeping
	// are not manifest objects.
	internal := map[string]bool{"schema_version": true, "sqlite_sequence": true}
	ftsShadow := func(name string) bool {
		return strings.HasPrefix(name, "task_search_") || strings.HasPrefix(name, "doc_search_")
	}

	tipTables, err := tableSet(ctx, db, internal, ftsShadow)
	if err != nil {
		t.Fatalf("tip tables: %v", err)
	}

	// The manifest's table entries at the tip, and the creating version
	// of each table (the minimum from among its entries).
	manifestTables := map[string]bool{}
	manifestCols := map[string]map[string]bool{}
	createdAt := map[string]int{}
	for _, o := range schemaObjects {
		if !o.at(SchemaVersion) {
			continue
		}
		if o.column {
			if manifestCols[o.table] == nil {
				manifestCols[o.table] = map[string]bool{}
			}
			manifestCols[o.table][o.name] = true
			continue
		}
		manifestTables[o.name] = true
		if v, ok := createdAt[o.name]; !ok || o.from < v {
			createdAt[o.name] = o.from
		}
	}

	// 1. The table sets match, both directions.
	for name := range tipTables {
		if !manifestTables[name] {
			t.Fatalf("tip table %s missing from the manifest", name)
		}
		delete(manifestTables, name)
	}
	for name := range manifestTables {
		t.Fatalf("manifest table %s missing from the tip schema", name)
	}

	// 2. Added columns (tip minus the baseline at the creating
	// version) match the manifest exactly, both directions.
	baseAt := map[int]*sql.DB{}
	defer func() {
		for _, q := range baseAt {
			q.Close()
		}
	}()
	for name := range tipTables {
		v := createdAt[name]
		base, ok := baseAt[v]
		if !ok {
			basePath := buildDBAtVersion(t, v)
			var err error
			base, err = sql.Open("sqlite", "file:"+basePath)
			if err != nil {
				t.Fatalf("open baseline v%d: %v", v, err)
			}
			baseAt[v] = base
		}
		tipCols, err := columnSet(ctx, db, name)
		if err != nil {
			t.Fatalf("tip columns of %s: %v", name, err)
		}
		baseCols, err := columnSet(ctx, base, name)
		if err != nil {
			t.Fatalf("baseline v%d columns of %s: %v", v, name, err)
		}
		expected := manifestCols[name]
		for col := range tipCols {
			if !baseCols[col] && !expected[col] {
				t.Fatalf("tip column %s.%s (added after v%d) missing from the manifest", name, col, v)
			}
		}
		for col := range expected {
			if !tipCols[col] {
				t.Fatalf("manifest column %s.%s missing from the tip schema", name, col)
			}
		}
	}
}

// tableSet lists the schema's tables, dropping the internal bookkeeping
// and any FTS5 shadow table.
func tableSet(ctx context.Context, q Queryer, internal map[string]bool, shadow func(string) bool) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	set := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if internal[name] || shadow(name) {
			continue
		}
		set[name] = true
	}
	return set, nil
}

// columnSet lists a table's columns.
func columnSet(ctx context.Context, q Queryer, table string) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, "SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	set := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		set[name] = true
	}
	return set, nil
}
