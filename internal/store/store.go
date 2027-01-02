// SPDX-License-Identifier: AGPL-3.0-only

// Package store is the persistence layer: a single SQLite file (WAL mode)
// holding all board state. It knows rows and JSON encoding, NOT business
// rules — the engine (internal/logic) owns transitions, claims, and reflexes.
//
// Concurrency model: one connection, one writer. All writes run inside
// BEGIN IMMEDIATE transactions (SQLite's _txlock=immediate DSN pragma), so
// two agents racing a claim serialize cleanly and exactly one wins. Reads
// run on the same serialized connection — trivially consistent at the scale
// this board serves (a handful of agents), and it keeps the code simple.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql schema_v2.sql schema_v3.sql schema_v4.sql schema_v5.sql schema_v6.sql schema_v7.sql schema_v8.sql schema_v9.sql schema_v10.sql schema_v11.sql schema_v12.sql schema_v13.sql schema_v14.sql schema_v15.sql schema_v16.sql schema_v17.sql schema_v18.sql schema_v19.sql schema_v20.sql schema_v21.sql schema_v22.sql schema_v23.sql schema_v24.sql schema_v25.sql schema_v26.sql schema_v27.sql schema_v28.sql schema_v29.sql schema_v30.sql schema_v31.sql schema_v32.sql schema_v33.sql schema_v34.sql schema_v35.sql schema_v36.sql schema_v37.sql schema_v38.sql schema_v39.sql schema_v40.sql schema_v41.sql schema_v42.sql schema_v43.sql schema_v44.sql schema_v45.sql
var schemaFS embed.FS

// DB wraps the SQLite handle.
type DB struct {
	*sql.DB
	// Path is the on-disk file (used for the db_bytes metric and backups).
	Path string
}

// Queryer is the query surface the accessors need. Both *sql.DB and
// *sql.Tx satisfy it, which is what lets the engine run reads inside its
// BEGIN IMMEDIATE write transactions (see store.WriteTx).
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// SchemaVersion is the current schema version.
const SchemaVersion = 45

// Open opens (creating if needed) the SQLite file at path with the
// production pragmas: WAL for durable concurrent reads, busy timeout so
// writers queue instead of failing, and IMMEDIATE write transactions.
func Open(path string) (*DB, error) {
	// _txlock=immediate: every BeginTx issues BEGIN IMMEDIATE, which is the
	// single-writer guarantee the claim contract depends on.
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_txlock=immediate"
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// One connection: correctness first. The board's workload (two agents,
	// sub-second requests) never needs connection pooling; serializing also
	// makes "single writer" a property of the pool, not of discipline.
	raw.SetMaxOpenConns(1)
	if err := raw.Ping(); err != nil {
		raw.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	db := &DB{DB: raw, Path: path}
	if err := db.Migrate(); err != nil {
		raw.Close()
		return nil, err
	}
	return db, nil
}

// SchemaVersionOf reports the schema version recorded in the DB at path
// WITHOUT migrating: it opens the file read-only (mode=ro) and reads
// MAX(schema_version). 0 means "no schema recorded yet". A missing or
// unopenable file is an error. The doctor verb (LIA-256) is this probe on
// the CLI — "what state is this DB in, and what would the next serve do?"
// — and the read-only open is the law: the probe must never change
// anything, not even create the file, so it is safe to run next to a live
// board.
func SchemaVersionOf(path string) (int, error) {
	raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return 0, fmt.Errorf("open sqlite (read-only): %w", err)
	}
	defer raw.Close()
	ctx := context.Background()
	// Ping is what surfaces a missing/unopenable file: sql.Open is lazy.
	if err := raw.Ping(); err != nil {
		return 0, fmt.Errorf("open sqlite (read-only): %w", err)
	}
	var v int
	if err := raw.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(version), 0) FROM schema_version").Scan(&v); err != nil {
		return 0, fmt.Errorf("read schema_version: %w", err)
	}
	return v, nil
}

// migrations — the registered numbered migration set (the single source
// of truth): Migrate runs it to the tip, and the upgrade-matrix fixture
// builder (LIA-256) runs its prefix to build a DB at a prior version.
// Adding a migration here extends the matrix automatically — the matrix
// test iterates the registered set, not a hardcoded list.
func (db *DB) migrations() map[int]func(context.Context, *sql.Tx) error {
	return map[int]func(context.Context, *sql.Tx) error{
		1:  db.migrateV1,
		2:  db.migrateV2,
		3:  db.migrateV3,
		4:  db.migrateV4,
		5:  db.migrateV5,
		6:  db.migrateV6,
		7:  db.migrateV7,
		8:  db.migrateV8,
		9:  db.migrateV9,
		10: db.migrateV10,
		11: db.migrateV11,
		12: db.migrateV12,
		13: db.migrateV13,
		14: db.migrateV14,
		15: db.migrateV15,
		16: db.migrateV16,
		17: db.migrateV17,
		18: db.migrateV18,
		19: db.migrateV19,
		20: db.migrateV20,
		21: db.migrateV21,
		22: db.migrateV22,
		23: db.migrateV23,
		24: db.migrateV24,
		25: db.migrateV25,
		26: db.migrateV26,
		27: db.migrateV27,
		28: db.migrateV28,
		29: db.migrateV29,
		30: db.migrateV30,
		31: db.migrateV31,
		32: db.migrateV32,
		33: db.migrateV33,
		34: db.migrateV34,
		35: db.migrateV35,
		36: db.migrateV36,
		37: db.migrateV37,
		38: db.migrateV38,
		39: db.migrateV39,
		40: db.migrateV40,
		41: db.migrateV41,
		42: db.migrateV42,
		43: db.migrateV43,
		44: db.migrateV44,
		45: db.migrateV45,
	}
}

// Migrate applies numbered forward-only migrations to the current
// schema. MVP ships v1 only; the schema_version table keeps the door
// open for v2+ without lossy upgrades.
func (db *DB) Migrate() error {
	return db.MigrateTo(SchemaVersion)
}

// MigrateTo applies the numbered forward-only migrations up to version
// (inclusive) — the shared source for the boot path (Migrate =
// MigrateTo(SchemaVersion)) and the upgrade-matrix fixture builder
// (LIA-256: a DB at a prior version is a deployment that predates the
// rest). A DB already at or past the target is an error: migrations
// are forward-only, there is no downgrade.
func (db *DB) MigrateTo(version int) error {
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS schema_version (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)"); err != nil {
		return fmt.Errorf("create schema_version: %w", err)
	}
	var current int
	err := db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_version").Scan(&current)
	if err != nil {
		return fmt.Errorf("read schema_version: %w", err)
	}
	if current > version {
		return fmt.Errorf("downgrade refused: schema is at v%d, want v%d (migrations are forward-only)", current, version)
	}
	// Migrations run on the transaction itself, NOT the pool: with
	// MaxOpenConns(1) a pool-side Exec would block forever on the very
	// connection the open tx holds (BEGIN IMMEDIATE write lock).
	migrations := db.migrations()
	for v := current + 1; v <= version; v++ {
		apply := migrations[v]
		if apply == nil {
			return fmt.Errorf("no migration defined for version %d", v)
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", v, err)
		}
		if err := apply(ctx, tx); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", v, err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO schema_version (version, applied_at) VALUES (?, ?)", v, nowText(time.Now())); err != nil {
			tx.Rollback()
			return fmt.Errorf("record migration %d: %w", v, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", v, err)
		}
	}
	// The drift gate (M13, LIA-523): the idempotent pass above
	// converges a record that LAGS its objects; a record that LEADS
	// them cannot be repaired forward — refuse by name (ErrSchemaDrift)
	// instead of serving the half-schema (docs/operations.md §13: a
	// refused boot is a stop condition, not a warning).
	if err := verifySchemaObjects(ctx, db, version); err != nil {
		return err
	}
	return nil
}

func (db *DB) migrateV1(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema.sql")
}

// migrateV2 adds the A2A join table (M2). See a2a.go for the rationale.
func (db *DB) migrateV2(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v2.sql")
}

// migrateV3 adds the per-agent token columns to agents (M6 D3). Existing
// rows upgrade with NULLs — no personal tokens exist until one is issued.
func (db *DB) migrateV3(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v3.sql")
}

func (db *DB) migrateV4(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v4.sql")
}

// migrateV5 adds the tasks.artifacts_json column (M8 D5, LIA-10).
// Pre-v5 files open clean on first serve; existing rows get '[]'.
func (db *DB) migrateV5(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v5.sql")
}

// migrateV6 adds the pr_facts table (M10, LIA-60,
// docs/github-integration.md §1). Pre-v6 files open clean on first
// serve: a task simply has no facts until one is reported.
func (db *DB) migrateV6(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v6.sql")
}

// migrateV7 adds the attention-mark columns to tasks (M11, LIA-120).
// Existing rows upgrade with NULLs — no mark exists until the sweep writes
// one (see schema_v7.sql).
func (db *DB) migrateV7(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v7.sql")
}

// migrateV8 adds the review-verdict columns to pr_facts (M11, LIA-128).
// Existing rows upgrade with the empty default — no verdict exists until
// the reviewer reports one (see schema_v8.sql).
func (db *DB) migrateV8(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v8.sql")
}

// migrateV9 adds the per-board agent liveness table and seeds it from the
// global agents × boards (M11, LIA-129). The seed is in schema_v9.sql — a
// single multi-statement DDL+DML pass on the migration tx.
func (db *DB) migrateV9(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v9.sql")
}

// migrateV10 adds the tasks.paths_json column (M11, LIA-127,
// docs/llm-surfaces.md §2 fear 3): the task's declared scope — the
// path globs its work is allowed to touch. Pre-v10 files open clean on
// first serve: a task simply has the default scope ('[]' = the whole
// repo minus the protected trio) until its assignee declares one.
func (db *DB) migrateV10(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v10.sql")
}

// migrateV11 adds the tasks.awaiting_merge_since column (M12, LIA-218,
// docs/llm-surfaces.md §5): the awaiting-merge mark — the claim-TTL
// exemption for rows parked on the owner's merge (an active-status row
// whose kind "pr" artifact's poller fact observes the open state).
// Pre-v11 files open clean on first serve: a row simply starts unmarked
// (NULL), its claim on its normal TTL.
func (db *DB) migrateV11(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v11.sql")
}

// migrateV12 adds the agents.kind column (LIA-282): the principal class
// of an agent row — 'agent' (the worker default, every pre-v12 row by
// the column default) or 'operator' (the human authority token).
func (db *DB) migrateV12(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v12.sql")
}

// migrateV13 adds the tasks.due column (LIA-248): the task's own
// schedule — NULL while unscheduled. Pre-v13 files open clean on first
// serve: every row simply reads as unscheduled, and the attention sweep
// (docs/llm-surfaces.md §4b) marks an active-role row past its due —
// a mark, never an auto-move.
func (db *DB) migrateV13(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v13.sql")
}

// migrateV14 adds the FTS5 task search index and backfills it from every
// existing task (LIA-249; see schema_v14.sql for the table shape).
func (db *DB) migrateV14(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v14.sql")
}

// migrateV15 adds the mode B tables (M12 #3, LIA-153,
// docs/product-direction.md §5): accounts (the owner/operator store) and
// board_owners (per-board membership). Pre-v15 files open clean on first
// serve: no accounts, no ownership rows — byte-for-byte mode A.
func (db *DB) migrateV15(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v15.sql")
}

// migrateV16 adds the boards.input_cap column (M13, LIA-339): the
// per-board free-text byte cap — 0 = inherit the engine default
// (byte-for-byte today). Pre-v16 files open clean on first serve:
// every board reads 0 = inherit.
func (db *DB) migrateV16(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v16.sql")
}

// migrateV17 adds the boards.retention column (M13, LIA-338): the
// per-board event retention window in seconds — 0 = inherit the
// server's --retention flag (byte-for-byte today). Pre-v17 files open
// clean on first serve: every board reads 0 = inherit.
func (db *DB) migrateV17(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v17.sql")
}

// migrateV18 adds the tasks.ordered column (M13, LIA-342): the
// ordered-container flag. Pre-v18 files open clean on first serve: every
// existing row reads as non-ordered (the NOT NULL DEFAULT 0) — no
// backfill, byte-for-byte today's behavior for every existing parent.
func (db *DB) migrateV18(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v18.sql")
}

// migrateV19 adds the tasks.last_gate_refusal column (M13, LIA-367):
// the auto-merge policy's last refusal reason for a row. Pre-v19 files
// open clean on first serve: every existing row reads as "no refusal"
// (NULL) — no backfill, byte-for-byte today's behavior.
func (db *DB) migrateV19(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v19.sql")
}

// migrateV20 adds the sessions table (LIA-401): server-side sessions
// (the one-time-token-entry credential of the board page).
func (db *DB) migrateV20(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v20.sql")
}

// migrateV21 adds the agents.roles_json column (LIA-441): the fixed
// vocabulary of workflow roles. Existing rows upgrade with NULL = no
// roles (see schema_v21.sql).
func (db *DB) migrateV21(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v21.sql")
}

// migrateV22 adds the tasks.cost column (LIA-445): the agent's cost
// report for the row, arrived on the done/handover note's pinned
// `cost:` field. Pre-v22 files open clean on first serve: every
// existing row reads as unreported (NULL) — no backfill, byte-for-byte
// today's behavior.
func (db *DB) migrateV22(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v22.sql")
}

// migrateV23 adds the board-membership tiers (LIA-446): the
// board_members table generalizes the per-board ownership. The v15
// board_owners rows are copied in as owner rows and the old table is
// dropped. Pre-v23 files open clean on first serve: an existing owner
// row answers exactly as before, and a board with no ownership row is a
// mode A board (zero member rows) — byte-for-byte today's behavior.
func (db *DB) migrateV23(ctx context.Context, tx *sql.Tx) error {
	if err := applyMigrationFile(ctx, tx, "schema_v23.sql"); err != nil {
		return err
	}
	// The ownership rows move into board_members only while the old
	// table still exists — a fully applied v23 has dropped it, and the
	// drop is the completion mark. OR IGNORE makes a partially applied
	// copy (pre-transactional era) converge instead of violating the
	// primary key.
	exists, err := tableExists(ctx, tx, "board_owners")
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO board_members (board, member, role, created_at)
		 SELECT board, owner, 'owner', created_at FROM board_owners`); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DROP TABLE board_owners`)
	return err
}

// migrateV24 adds the engine-native recurring tasks (LIA-452): the
// recurrence declaration on the task row (NULL = no declaration =
// today's row) plus the engine's run counter, and the per-board
// opt-in flag. Pre-v24 files open clean on first serve — byte-for-byte
// today's behavior.
func (db *DB) migrateV24(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v24.sql")
}

func (db *DB) migrateV25(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v25.sql")
}

// migrateV26 adds the pr_comment_cursors table (LIA-469,
// docs/github-integration.md): the PR comment surfacing's position —
// per (board, task, PR), per endpoint, the max comment ID already
// surfaced. Pre-v26 files open clean on first serve: no row is
// unseeded until the first observation.
func (db *DB) migrateV26(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v26.sql")
}

// migrateV27 adds the check half of the pr_facts row
// (docs/github-integration.md, LIA-468): the poller's observation of the bar
// check run beside the state (check_name + check_conclusion, empty in
// both = unobserved). Pre-v27 files open clean on first serve — every
// existing row reads as unobserved, byte-for-byte today's behavior.
func (db *DB) migrateV27(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v27.sql")
}

// migrateV28 adds host + pid to the agents table (LIA-464, process
// liveness): the long-lived host's own process registration. The
// columns default to ” / 0 (unregistered): a client that sends
// neither is byte-for-byte today's touch-based liveness reading.
func (db *DB) migrateV28(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v28.sql")
}

// migrateV29 adds the board-level auto-merge bounds (LIA-577): the
// live override for the diff-bound gate. Both columns default to 0
// (inherit the startup env resolution): pre-v29 boards are
// byte-for-byte today's policy.
func (db *DB) migrateV29(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v29.sql")
}

// migrateV30 adds the task's risk level column (LIA-575, the
// agent-declared risk level the auto-merge gate chain consults): the
// level name or the empty string (absent, which behaves as low —
// a pre-v30 file opens clean on first serve, byte-for-byte today's
// gate policy).
func (db *DB) migrateV30(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v30.sql")
}

// migrateV31 adds the late-hold observation half to pr_facts (M14,
// LIA-613): the no-auto label's appearance after the first green
// sweep — the two face booleans (the poller's observation of each
// face), the first-green stamp, the face snapshot beside it, and the
// appearance episode stamp the attention sweep marks from.
func (db *DB) migrateV31(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v31.sql")
}

func (db *DB) migrateV32(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v32.sql")
}

// migrateV33 adds the board-scoped document entity
// (docs/product-direction.md, LIA-677): the documents row (key
// DOC-<id>, the own sequence) plus the append-only doc_revisions log.
// A pre-v33 DB opens clean on first serve: no documents exist until
// one is created — byte-for-byte today's board.
func (db *DB) migrateV33(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v33.sql")
}

// migrateV34 adds the document references and the document search
// index (docs/product-direction.md, LIA-679): the documents
// refs_json column (same-board task keys, validated at the document's
// create/update) and the doc_search FTS5 index (the task_search idiom:
// one row per document, the index commits with the source write so it
// cannot drift). A pre-v34 DB opens clean: existing documents carry
// the empty refs list and get their index row from the backfill.
func (db *DB) migrateV34(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v34.sql")
}

// migrateV35 adds the thread-read watermark table (LIA-681): a read of a
// task's thread by a named agent records how far the read saw, so the
// attention projection can treat a read mention as seen.
func (db *DB) migrateV35(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v35.sql")
}

// migrateV36 adds the review-decision record (LIA-724, the
// review-rules rollout R1): the row's declared review decision as a
// JSON column (NULL = no decision recorded — the pre-routing world).
func (db *DB) migrateV36(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v36.sql")
}

func (db *DB) migrateV37(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v37.sql")
}

// migrateV38 adds the task's checklist column (the steps feature,
// PR 1): the ordered steps list as a JSON array. The '[]' default —
// a pre-v38 row reads as an empty checklist (the absent value),
// byte-for-byte today's task shape on the wire (steps is omitted
// from JSON when empty).
func (db *DB) migrateV38(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v38.sql")
}

// migrateV39 — the board-scoped note entity (LIA-748 PR 1): the
// engine-authored, append-only record of a done task.
func (db *DB) migrateV39(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v39.sql")
}

// migrateV40 adds the board's GitHub repo binding (LIA-1034): the repo
// the board's URL-less PR artifacts are observed against. The empty
// default — a pre-v40 board reads as unset (the configured repo
// answers), byte-for-byte the single-repo construction.
func (db *DB) migrateV40(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v40.sql")
}

// migrateV41 adds the working-memory column: the row's
// living current-state note (the agent's mid-work progress, carried
// across sessions). The nullable default — a pre-v41 row reads as
// absent (the wire omits working_memory when nil), byte-for-byte
// today's task shape.
func (db *DB) migrateV41(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v41.sql")
}

// migrateV42 adds the structured-done-evidence column: the closing
// note's pinned `evidence:` lines, parsed and shape-checked once at
// the move (the pinned-note-field pattern extended to acceptance
// criteria, the `cost:` report the precedent). The nullable default —
// a pre-v42 row reads as absent (the wire omits evidence when nil),
// byte-for-byte today's task shape.
func (db *DB) migrateV42(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v42.sql")
}

// migrateV43 adds the Gitea observation's fact-repo column (layer 2
// of the forge law — pi's note 2): the observed forge's repo identity
// for Gitea observations, ” = unrecorded (the GitHub observations,
// every historical row — byte-for-byte today's fact shape, and the
// wire omits the field when empty).
func (db *DB) migrateV43(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v43.sql")
}

// migrateV44 adds the scheduled-wake declaration columns:
// the wake declaration, the fire counter, the next-due state, and the
// last-fired stamp on the task row; the board flag opts a board into
// the sweep. NULL/0 = no declaration / not opted in (byte-for-byte
// today's row and board shape).
func (db *DB) migrateV44(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v44.sql")
}

// migrateV45 adds the forge-side review request's dedupe column:
// the last observed requested-reviewer set on an open PR
// rides the fact row (” = never observed — every historical row,
// byte-for-byte today's fact shape; a JSON array otherwise). The
// engine diffs the observed set against the stored one and wakes each
// newly added registered board agent once.
func (db *DB) migrateV45(ctx context.Context, tx *sql.Tx) error {
	return applyMigrationFile(ctx, tx, "schema_v45.sql")
}

// WriteTx runs fn inside one BEGIN IMMEDIATE transaction.
//
// NOTE: the migration path above uses BeginTx on the pool directly; runtime
// write paths MUST use WriteTx (or a *sql.Tx obtained from it) so the
// _txlock=immediate pragma applies — it does, since the DSN sets it globally.
func WriteTx(ctx context.Context, db *DB, fn func(tx *sql.Tx) error) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
				err = fmt.Errorf("%w (rollback: %v)", err, rbErr)
			}
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- encoding helpers ---------------------------------------------------

// nowText renders a time as the store's canonical TEXT form (UTC RFC3339Nano).
func nowText(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// parseText parses a store timestamp back to time.Time.
func parseText(s string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, s)
}

// encodeJSON renders []string-style columns; empty slices become "[]" so
// the column never holds NULL.
func encodeJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// decodeJSONStringSlice decodes a JSON array-of-strings column.
func decodeJSONStringSlice(s string) ([]string, error) {
	if s == "" || s == "null" {
		return []string{}, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// decodeJSONArtifacts decodes the tasks.artifacts_json column
// ([]model.Artifact); empty or null becomes an empty slice.
func decodeJSONArtifacts(s string) ([]model.Artifact, error) {
	if s == "" || s == "null" {
		return []model.Artifact{}, nil
	}
	var out []model.Artifact
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []model.Artifact{}
	}
	return out, nil
}

// decodeJSONSteps decodes the tasks.steps_json column
// ([]model.Step); empty, null, or a missing value becomes an empty
// slice (a pre-v36 row by construction).
func decodeJSONSteps(s string) ([]model.Step, error) {
	if s == "" || s == "null" {
		return []model.Step{}, nil
	}
	var out []model.Step
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []model.Step{}
	}
	return out, nil
}

// decodeJSONEvidence decodes the tasks.evidence_json column
// ([]model.EvidenceEntry); empty, null, or a missing value becomes
// nil — absent (a pre-v42 row by construction; the wire omits the
// field when nil, the same absent-is-omitted convention as the other
// optional task fields).
func decodeJSONEvidence(s string) ([]model.EvidenceEntry, error) {
	if s == "" || s == "null" {
		return nil, nil
	}
	var out []model.EvidenceEntry
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, err
	}
	return out, nil
}
