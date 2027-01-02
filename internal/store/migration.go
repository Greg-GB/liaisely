// SPDX-License-Identifier: AGPL-3.0-only

// migration.go — the migration idempotency pass and the drift gate
// (M13, LIA-523).
//
// The runner (MigrateTo) applies each migration's embedded SQL file
// statement by statement with per-statement idempotency, so a DB whose
// schema objects LEAD its schema_version record — a migration applied by
// a pre-transactional-era binary that died before the version record was
// written — converges on the forward pass instead of bricking on a
// duplicate object:
//
//   - ALTER TABLE … ADD COLUMN: the guard is per column, not per file —
//     the statement runs only when the column is absent (SQLite has no
//     ADD COLUMN IF NOT EXISTS).
//   - every CREATE statement in the files is IF NOT EXISTS, so a re-run
//     is a no-op.
//   - the backfill INSERTs are idempotent in the files themselves
//     (INSERT OR IGNORE; the FTS backfill's empty-index guard).
//
// The mirror case — a record that LEADS its objects (the version rows
// exist, the schema does not) — no forward pass can repair: MigrateTo
// would build v15+ on top of a missing v14 table and serve a half-schema.
// verifySchemaObjects refuses it by name (ErrSchemaDrift) at the end of
// every MigrateTo — the boot gate's stop-condition class
// (docs/operations.md §13): the operator verifies the file against the
// schema files or restores a backup; there is no silent "repair".

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ErrSchemaDrift is the named refusal for a DB whose schema_version
// record leads the actual schema (reverse drift): an object the record
// says exists is missing from the file. Fail-closed and not retryable —
// the fix is operator-side (verify the schema against the files in
// internal/store/, or restore this file from a backup).
var ErrSchemaDrift = errors.New("schema drift: the schema_version record leads the actual schema")

// applyMigrationFile runs one migration's embedded SQL with the
// per-statement idempotency above. The file format is a convention the
// migrations own: whole-line "--" comments, semicolon-terminated
// statements, no string literal spanning the terminator.
func applyMigrationFile(ctx context.Context, tx *sql.Tx, name string) error {
	body, err := schemaFS.ReadFile(name)
	if err != nil {
		return err
	}
	for _, stmt := range splitStatements(string(body)) {
		if table, column, ok := columnAlter(stmt); ok {
			exists, err := columnExists(ctx, tx, table, column)
			if err != nil {
				return err
			}
			if exists {
				continue
			}
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// splitStatements strips whole-line comments and splits the file body
// on the statement terminator. Comment lines are dropped BEFORE the
// split — they may contain ';' (prose), and a split-first pass would
// leave the comment tail as a bogus statement.
func splitStatements(body string) []string {
	var kept strings.Builder
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		kept.WriteString(line)
		kept.WriteByte('\n')
	}
	var stmts []string
	for _, part := range strings.Split(kept.String(), ";") {
		if s := strings.TrimSpace(part); s != "" {
			stmts = append(stmts, s)
		}
	}
	return stmts
}

// columnAlter reports whether stmt is an ALTER TABLE … ADD COLUMN and
// yields its table and column. The migrations own this format; an
// unrecognized shape is not a column alter — it falls through to plain
// execution and fails like it does today, never by guesswork.
func columnAlter(stmt string) (table, column string, ok bool) {
	f := strings.Fields(stmt)
	if len(f) < 6 {
		return "", "", false
	}
	if !strings.EqualFold(f[0], "ALTER") || !strings.EqualFold(f[1], "TABLE") ||
		!strings.EqualFold(f[3], "ADD") || !strings.EqualFold(f[4], "COLUMN") {
		return "", "", false
	}
	return f[2], f[5], true
}

// columnExists reports whether table already carries column
// (PRAGMA table_info as a table-valued function).
func columnExists(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?", table, column).Scan(&n); err != nil {
		return false, fmt.Errorf("pragma_table_info(%s): %w", table, err)
	}
	return n > 0, nil
}

// tableExists reports whether the table (a virtual table counts: FTS5
// tables sit in sqlite_master as type 'table') is present.
func tableExists(ctx context.Context, tx *sql.Tx, name string) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", name).Scan(&n); err != nil {
		return false, fmt.Errorf("sqlite_master(%s): %w", name, err)
	}
	return n > 0, nil
}

// schemaObject is one drift-manifest entry: an object a migration
// guarantees. column distinguishes an added column (checked in
// PRAGMA table_info of table) from a table (checked in sqlite_master);
// from is the creating version, to the dropping version (0 = never
// dropped). Indexes are deliberately out of the manifest: a missing
// index degrades speed, never correctness — the queries it serves run
// without it.
type schemaObject struct {
	column bool
	table  string
	name   string
	from   int
	to     int
}

// at reports whether the object is expected at schema version.
func (o schemaObject) at(version int) bool {
	return version >= o.from && (o.to == 0 || version < o.to)
}

func tableObject(name string, from int) schemaObject {
	return schemaObject{table: name, name: name, from: from}
}

func columnObject(table, name string, from int) schemaObject {
	return schemaObject{column: true, table: table, name: name, from: from}
}

// schemaObjects is the drift manifest, ordered by creating version:
// every table and every added column, tagged with the version that
// creates it. Hand-kept: landing a migration adds its objects here in
// the same PR — TestManifestMatchesFreshSchema cross-checks the
// manifest against a freshly migrated schema, so a forgotten entry is
// red in the bar, not silent at drift time.
var schemaObjects = []schemaObject{
	// v1 — the base schema (schema.sql).
	tableObject("boards", 1),
	tableObject("tasks", 1),
	tableObject("task_blockers", 1),
	tableObject("comments", 1),
	tableObject("events", 1),
	tableObject("agents", 1),
	// v2 — the A2A join table (M2).
	tableObject("a2a_tasks", 2),
	// v3 — per-agent tokens (M6 D3).
	columnObject("agents", "token_hash", 3),
	columnObject("agents", "token_issued_at", 3),
	// v4 — the seq high-water counter (M7 D4).
	tableObject("seq_meta", 4),
	// v5 — task artifact references (M8 D5).
	columnObject("tasks", "artifacts_json", 5),
	// v6 — per-task PR facts (M10).
	tableObject("pr_facts", 6),
	// v7 — attention marks (M11).
	columnObject("tasks", "attention_reason", 7),
	columnObject("tasks", "attention_since", 7),
	// v8 — the review verdict (M11).
	columnObject("pr_facts", "review_verdict", 8),
	columnObject("pr_facts", "review_note", 8),
	// v9 — per-board agent liveness (M11).
	tableObject("board_agents", 9),
	// v10 — the declared scope (M11; the LIA-523 instance object).
	columnObject("tasks", "paths_json", 10),
	// v11 — the awaiting-merge mark (M12).
	columnObject("tasks", "awaiting_merge_since", 11),
	// v12 — the principal class (the operator kind).
	columnObject("agents", "kind", 12),
	// v13 — the task's own schedule.
	columnObject("tasks", "due", 13),
	// v14 — the FTS5 task search index.
	tableObject("task_search", 14),
	// v15 — mode B: the accounts store and per-board ownership.
	tableObject("accounts", 15),
	schemaObject{table: "board_owners", name: "board_owners", from: 15, to: 23},
	// v16 — the per-board input cap.
	columnObject("boards", "input_cap", 16),
	// v17 — the per-board retention window.
	columnObject("boards", "retention", 17),
	// v18 — the ordered-container flag.
	columnObject("tasks", "ordered", 18),
	// v19 — the auto-merge gate's last refusal.
	columnObject("tasks", "last_gate_refusal", 19),
	// v20 — the board page's sessions.
	tableObject("sessions", 20),
	// v21 — the fixed workflow-role vocabulary.
	columnObject("agents", "roles_json", 21),
	// v22 — the agent's cost report.
	columnObject("tasks", "cost", 22),
	// v23 — the membership tiers (board_owners is copied in and
	// dropped here).
	tableObject("board_members", 23),
	// v24 — the engine-native recurrence.
	columnObject("tasks", "recurrence_json", 24),
	columnObject("tasks", "recurrence_runs", 24),
	columnObject("tasks", "recurrence_next_due", 24),
	columnObject("boards", "recurrence", 24),
	// v25 — per-task issue facts.
	tableObject("issue_facts", 25),
	// v26 — the PR comment surfacing cursors.
	tableObject("pr_comment_cursors", 26),
	// v27 — the check half of the PR fact.
	columnObject("pr_facts", "check_name", 27),
	columnObject("pr_facts", "check_conclusion", 27),
	// v28 — process liveness (host + pid).
	columnObject("agents", "host", 28),
	columnObject("agents", "pid", 28),
	// v29 — board-level auto-merge bounds (LIA-577).
	columnObject("boards", "automerge_max_files", 29),
	columnObject("boards", "automerge_max_lines", 29),
	// v30 — the task's risk level (LIA-575).
	columnObject("tasks", "risk", 30),
	// v31 — the late-hold observation half of the PR fact (M14,
	// LIA-613).
	columnObject("pr_facts", "no_auto_pr_label", 31),
	columnObject("pr_facts", "no_auto_row_label", 31),
	columnObject("pr_facts", "first_green_at", 31),
	columnObject("pr_facts", "label_at_first_green", 31),
	columnObject("pr_facts", "late_hold_at", 31),
	columnObject("boards", "stale_window", 32),
	// v33 — the board-scoped document entity (LIA-677).
	tableObject("documents", 33),
	tableObject("doc_revisions", 33),
	// v34 — the document references + the document search index
	// (LIA-679).
	columnObject("documents", "refs_json", 34),
	tableObject("doc_search", 34),
	// v35 — the thread-read watermark (LIA-681): a read by a named agent
	// records how far it saw; the attention projection reads it.
	tableObject("thread_reads", 35),
	// v36 — the review-decision record (LIA-724, the review-rules
	// rollout R1): the row's declared review decision as JSON.
	columnObject("tasks", "review_decision_json", 36),
	// v37 — the PR-fact diff half (LIA-725, the review-rules rollout
	// R2): the observed changed-file list, diff size, commit authors,
	// and the head-change guard the poller's re-read law reads.
	columnObject("pr_facts", "files_json", 37),
	columnObject("pr_facts", "diff_files", 37),
	columnObject("pr_facts", "diff_lines", 37),
	columnObject("pr_facts", "authors_json", 37),
	columnObject("pr_facts", "head_sha", 37),
	// v38 — the task's checklist (the steps feature, PR 1): the
	// ordered steps list as a JSON array ('[]' = the absent value).
	columnObject("tasks", "steps_json", 38),
	// v39 — the board-scoped note entity (LIA-748 PR 1): the
	// engine-authored, append-only record of a done task.
	tableObject("notes", 39),
	// v40 — the board's GitHub repo binding: the repo a board's
	// URL-less PR artifacts are observed against.
	columnObject("boards", "github_repo", 40),
	// v41 — the working-memory field: the row's living
	// current-state note (the agent's mid-work progress, carried across
	// sessions). NULL = absent.
	columnObject("tasks", "working_memory", 41),
	// v42 — the structured done-evidence: the closing note's pinned
	// `evidence:` lines, parsed and shape-checked once at the move (the
	// pinned-note-field pattern extended to acceptance criteria, the
	// `cost:` report the precedent). JSON array of {status, text}
	// entries; NULL = absent.
	columnObject("tasks", "evidence_json", 42),
	// v43 — the Gitea observation's fact-repo column (layer 2 of the
	// forge law — pi's note 2): the observed forge's repo
	// identity for Gitea observations; '' = unrecorded (the GitHub
	// observations, every historical row).
	columnObject("pr_facts", "repo", 43),
	// v44 — the scheduled-wake declaration: the wake
	// declaration JSON, the fire counter, the next-due state, and the
	// last-fired stamp on the task row (NULL = no declaration);
	// the board flag opts a board into the sweep.
	columnObject("tasks", "scheduled_wake_json", 44),
	columnObject("tasks", "scheduled_wake_runs", 44),
	columnObject("tasks", "scheduled_wake_next_due", 44),
	columnObject("tasks", "scheduled_wake_last_fired", 44),
	columnObject("boards", "scheduled_wake", 44),
	// v45 — the forge-side review request: the last
	// observed requested-reviewer set on an open PR — the
	// transition-dedupe anchor for the reviewer wake. '' = never
	// observed (every historical row); a JSON array otherwise.
	columnObject("pr_facts", "requested_reviewers_json", 45),
}

// verifySchemaObjects checks the manifest at version: every object
// expected there must be present. The first missing object is the named
// ErrSchemaDrift refusal — the record leads the file, a forward pass
// cannot repair that, and serving the half-schema is how random engine
// errors days later are born (docs/operations.md §13).
func verifySchemaObjects(ctx context.Context, q Queryer, version int) error {
	for _, o := range schemaObjects {
		if !o.at(version) {
			continue
		}
		var n int
		var err error
		if o.column {
			err = q.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?", o.table, o.name).Scan(&n)
			if err == nil && n == 0 {
				return fmt.Errorf("%w: column %s.%s (added in v%d) is missing at schema v%d — verify the schema against internal/store/, or restore this file from a backup",
					ErrSchemaDrift, o.table, o.name, o.from, version)
			}
		} else {
			err = q.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", o.name).Scan(&n)
			if err == nil && n == 0 {
				return fmt.Errorf("%w: table %s (created in v%d) is missing at schema v%d — verify the schema against internal/store/, or restore this file from a backup",
					ErrSchemaDrift, o.name, o.from, version)
			}
		}
		if err != nil {
			return fmt.Errorf("verify schema at v%d: %w", version, err)
		}
	}
	return nil
}
