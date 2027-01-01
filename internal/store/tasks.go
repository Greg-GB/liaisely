// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// TaskRow is the raw tasks table row plus its dependency list.
type TaskRow struct {
	ID          int64
	Board       string
	Key         string
	Title       string
	Description string
	Status      string
	Priority    int
	Assignee    string
	Reviewer    string
	Labels      []string
	Artifacts   []model.Artifact
	// Paths — the declared scope (M11, LIA-127, autonomy §2 fear 3):
	// repo-relative path globs; empty = the default scope.
	Paths          []string
	ParentID       *int64
	ClaimExpiresAt *time.Time
	BlockedStatus  *string // set only while in the blocked role
	BlockedReason  *string
	// Attention mark (M11, LIA-120, docs/llm-surfaces.md §4b): set by
	// the attention sweep while the row sits in a silent wait; nil while
	// unmarked. Engine-written, never agent-set.
	AttentionReason *string
	AttentionSince  *time.Time
	// Awaiting-merge mark (M12, LIA-218, docs/llm-surfaces.md §5): set
	// (to the moment the exemption began) while the row's claim is exempt
	// from the claim TTL — the row is parked on the owner's merge (an
	// active-status row whose kind "pr" artifact's poller fact observes
	// the open state); nil while the claim runs its normal TTL.
	// Engine-written, never agent-set.
	AwaitingMergeSince *time.Time
	// LastGateRefusal — the last auto-merge gate-refusal reason (M13,
	// LIA-367): the refusing gate's reason string from the row's last
	// policy sweep; nil while the row has no refusal (never refused, or
	// cleared by the merge act / leaving the active role). The
	// board-visible trace of why the row waits in the owner's merge
	// queue. Engine-written, never agent-set.
	LastGateRefusal *string
	// ReviewDecisionJSON — the row's declared review decision (the
	// review-rules rollout, R1; LIA-724) as JSON text; nil = no
	// decision recorded (the pre-routing world: the reviewer field
	// alone decides the gate). Board-written (the routing, the
	// reflexes, the owner's naming), never agent-set.
	ReviewDecisionJSON *string
	CreatedBy          string
	UpdatedBy          string
	A2AID              *string
	// Risk — the task's risk level (LIA-575, agent-declared): "low",
	// "medium", or "high"; "" = absent (a pre-v30 row by
	// construction), which the gate chain treats as low. Settable on
	// creation and by the assignee via the patch surface; the
	// auto-merge gate chain consults it in the FREE phase (high
	// forces human merge, medium requires a posted review verdict).
	Risk string
	// Steps — the task's checklist (the steps feature, PR 1): an
	// ordered list of {text, state} steps (pending | done |
	// cancelled). Agent-declared data, exactly like the risk level —
	// the engine stores and returns it; the agent decides the states
	// (no workflow gate, no engine law beyond the shape). Settable at
	// creation and by the assignee via the patch surface (replaced
	// whole; an empty list clears). An empty slice on a pre-v38 row
	// by construction.
	Steps []model.Step
	// WorkingMemory — the row's living current-state note:
	// the agent's mid-work progress, agent-declared and mutable,
	// assignee-only via the patch surface. NULL = absent (a pre-v41 row
	// reads as absent by construction); the wire omits it when nil.
	WorkingMemory *string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	Version       int
	BlockedBy     []string // keys, stable order
	// Ordered — the ordered-container flag (M13, LIA-342): creating a
	// child of an ordered parent auto-blocks it on the newest existing
	// sibling. Schema v16 column, NOT NULL DEFAULT 0.
	Ordered bool
	// Due — the task's own schedule (LIA-248): nil = unscheduled, a
	// pre-v13 row by construction.
	Due *time.Time
	// Cost — the agent's cost report for the row (LIA-445), in the
	// board's reporting unit (the unit the attention.cost_bound setting
	// is expressed in); nil while unreported (a pre-v22 row by
	// construction). Arrives on the done/handover note's pinned `cost:`
	// field (the note is the evidence surface — one law); the value is
	// the row's cost SO FAR (cumulative — a later report overwrites).
	// Engine-written from the note, never agent-patched.
	Cost *float64
	// Evidence — the structured done-evidence (the evidence feature):
	// the closing note's pinned `evidence:` lines, parsed and
	// shape-checked once at the move (the pinned-note-field pattern
	// extended to acceptance criteria — the `cost:` report the
	// precedent). nil = absent (a pre-v42 row reads as absent by
	// construction); engine-written from the note, never agent-patched.
	// A malformed evidence line never refuses the move (flag-not-refuse):
	// it is flagged and not stored, so a stored entry always carries a
	// legal status and non-empty text (the shape invariant).
	Evidence []model.EvidenceEntry
	// Recurrence — the engine-native recurrence declaration (LIA-452),
	// stored as the JSON text as created (creation-time-only, immutable
	// after); nil = no declaration = today's row by construction.
	// RecurrenceRuns — the engine's run counter for an armed
	// declaration (0 = none yet); engine-written by the spawner, never
	// agent-set.
	RecurrenceJSON *string
	RecurrenceRuns int
	// RecurrenceNextDue — the schedule state for an armed declaration:
	// the next due instant (NULL = spent or disarmed, or no
	// declaration). Engine-written by the spawner (the catch-up cap
	// makes it non-derivable from the run counter — a missed period is
	// skipped, not replayed).
	RecurrenceNextDue *time.Time
	// ScheduledWake — the engine-native scheduled-wake declaration,
	// stored as the JSON text as created (creation-time-only, immutable
	// after); nil = no declaration = today's row by construction.
	// ScheduledWakeRuns — the engine's fire counter for an armed declaration
	// (0 = none yet); engine-written by the sweep, never agent-set.
	ScheduledWakeJSON *string
	ScheduledWakeRuns int
	// ScheduledWakeNextDue — the schedule state for an armed declaration: the
	// next fire instant (NULL = spent or disarmed, or no declaration).
	// Engine-written by the sweep.
	ScheduledWakeNextDue *time.Time
	// ScheduledWakeLastFired — the previous fire's stamp (NULL = never fired).
	// Engine-written by the sweep.
	ScheduledWakeLastFired *time.Time
}

const taskCols = `id, board, key, title, description, status, priority, assignee,
	reviewer, labels_json, artifacts_json, paths_json, parent_id, claim_expires_at,
	blocked_status, blocked_reason, created_by, updated_by, a2a_id, created_at,
	updated_at, version, attention_reason, attention_since, awaiting_merge_since,
	last_gate_refusal, due, ordered, cost, recurrence_json, recurrence_runs,
	recurrence_next_due, risk, review_decision_json, steps_json, working_memory,
	evidence_json, scheduled_wake_json, scheduled_wake_runs,
	scheduled_wake_next_due, scheduled_wake_last_fired`

func scanTask(s scanner) (*TaskRow, error) {
	var t TaskRow
	var (
		labels                 string
		artifacts              string
		paths                  string
		parentID               sql.NullInt64
		claimEx                sql.NullString
		blockedSt              sql.NullString
		blockedRsn             sql.NullString
		a2aID                  sql.NullString
		attentionRsn           sql.NullString
		attentionSnce          sql.NullString
		awaitingMergeSnc       sql.NullString
		lastGateRfsn           sql.NullString
		due                    sql.NullString
		ordered                int
		cost                   sql.NullFloat64
		recurrenceJSON         sql.NullString
		recurrenceRuns         int
		recurrenceNext         sql.NullString
		reviewDecision         sql.NullString
		createdAt              string
		updatedAt              string
		risk                   string
		stepsJSON              string
		workingMemory          sql.NullString
		evidenceJSON           sql.NullString
		scheduledWakeJSON      sql.NullString
		scheduledWakeRuns      int
		scheduledWakeNextDue   sql.NullString
		scheduledWakeLastFired sql.NullString
	)
	err := s.Scan(&t.ID, &t.Board, &t.Key, &t.Title, &t.Description, &t.Status,
		&t.Priority, &t.Assignee, &t.Reviewer, &labels, &artifacts, &paths, &parentID,
		&claimEx, &blockedSt, &blockedRsn, &t.CreatedBy, &t.UpdatedBy, &a2aID,
		&createdAt, &updatedAt, &t.Version, &attentionRsn, &attentionSnce,
		&awaitingMergeSnc, &lastGateRfsn, &due, &ordered, &cost, &recurrenceJSON,
		&recurrenceRuns, &recurrenceNext, &risk, &reviewDecision, &stepsJSON, &workingMemory, &evidenceJSON, &scheduledWakeJSON, &scheduledWakeRuns, &scheduledWakeNextDue, &scheduledWakeLastFired)
	if err != nil {
		return nil, err
	}
	t.Labels, err = decodeJSONStringSlice(labels)
	if err != nil {
		return nil, fmt.Errorf("task %d labels: %w", t.ID, err)
	}
	t.Artifacts, err = decodeJSONArtifacts(artifacts)
	if err != nil {
		return nil, fmt.Errorf("task %d artifacts: %w", t.ID, err)
	}
	t.Paths, err = decodeJSONStringSlice(paths)
	if err != nil {
		return nil, fmt.Errorf("task %d paths: %w", t.ID, err)
	}
	t.ParentID = nullToPtr(parentID)
	t.ClaimExpiresAt = nullTime(claimEx)
	t.BlockedStatus = nullStr(blockedSt)
	t.BlockedReason = nullStr(blockedRsn)
	t.A2AID = nullStr(a2aID)
	t.AttentionReason = nullStr(attentionRsn)
	t.AttentionSince = nullTime(attentionSnce)
	t.AwaitingMergeSince = nullTime(awaitingMergeSnc)
	t.LastGateRefusal = nullStr(lastGateRfsn)
	t.Due = nullTime(due)
	t.Ordered = ordered == 1
	t.Cost = nullFloat(cost)
	t.RecurrenceJSON = nullStr(recurrenceJSON)
	t.RecurrenceRuns = recurrenceRuns
	t.RecurrenceNextDue = nullTime(recurrenceNext)
	t.Risk = risk
	t.ReviewDecisionJSON = nullStr(reviewDecision)
	t.Steps, err = decodeJSONSteps(stepsJSON)
	if err != nil {
		return nil, fmt.Errorf("task %d steps: %w", t.ID, err)
	}
	t.WorkingMemory = nullStr(workingMemory)
	t.ScheduledWakeJSON = nullStr(scheduledWakeJSON)
	t.ScheduledWakeRuns = scheduledWakeRuns
	t.ScheduledWakeNextDue = nullTime(scheduledWakeNextDue)
	t.ScheduledWakeLastFired = nullTime(scheduledWakeLastFired)
	if evidenceJSON.Valid {
		t.Evidence, err = decodeJSONEvidence(evidenceJSON.String)
		if err != nil {
			return nil, fmt.Errorf("task %d evidence: %w", t.ID, err)
		}
	}
	if t.CreatedAt, err = parseText(createdAt); err != nil {
		return nil, err
	}
	t.UpdatedAt, err = parseText(updatedAt)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func nullToPtr(n sql.NullInt64) *int64 {
	if n.Valid {
		v := n.Int64
		return &v
	}
	return nil
}

func nullStr(n sql.NullString) *string {
	if n.Valid {
		v := n.String
		return &v
	}
	return nil
}

func nullFloat(n sql.NullFloat64) *float64 {
	if n.Valid {
		v := n.Float64
		return &v
	}
	return nil
}

func nullTime(n sql.NullString) *time.Time {
	if !n.Valid {
		return nil
	}
	t, err := parseText(n.String)
	if err != nil {
		return nil
	}
	return &t
}

// boolFromNull reads a stored INTEGER 0/1 boolean column, treating a
// missing value as false (the NOT NULL DEFAULT 0 columns make a missing
// value only possible on a hand-edited file — false is the safe read).
func boolFromNull(n sql.NullInt64) bool {
	return n.Valid && n.Int64 != 0
}

// NextTaskID returns the id the next INSERT will receive. Safe inside a
// BEGIN IMMEDIATE transaction: no other writer can interleave.
func NextTaskID(ctx context.Context, tx *sql.Tx) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) + 1 FROM tasks").Scan(&id)
	return id, err
}

// CreateTask inserts a task plus its dependency list. Callers compute the
// key as "<prefix>-<id>" using NextTaskID first (same transaction).
func CreateTask(ctx context.Context, tx *sql.Tx, r *TaskRow, blockedBy []string) (int64, error) {
	labels, err := encodeJSON(r.Labels)
	if err != nil {
		return 0, err
	}
	// paths_json: '[]' when unset (the default scope), so the column never
	// holds NULL and a pre-declaration task reads as the default.
	paths := r.Paths
	if paths == nil {
		paths = []string{}
	}
	pathsJSON, err := encodeJSON(paths)
	if err != nil {
		return 0, err
	}
	// artifacts_json: the create-surface declaration (LIA-504) — '[]'
	// when unset, the same never-NULL convention as labels/paths.
	arts := r.Artifacts
	if arts == nil {
		arts = []model.Artifact{}
	}
	artsJSON, err := encodeJSON(arts)
	if err != nil {
		return 0, err
	}
	// steps_json: the checklist (the steps feature, PR 1) — '[]' when
	// unset, the same never-NULL convention as labels/paths.
	steps := r.Steps
	if steps == nil {
		steps = []model.Step{}
	}
	stepsJSON, err := encodeJSON(steps)
	if err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, description, status, priority, assignee,
		   reviewer, labels_json, artifacts_json, paths_json, parent_id, created_by, updated_by,
		   a2a_id, created_at, updated_at, version, due, ordered, recurrence_json,
		   recurrence_runs, recurrence_next_due, risk, steps_json, scheduled_wake_json, scheduled_wake_runs, scheduled_wake_next_due, scheduled_wake_last_fired)
		 VALUES (?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Board, r.Key, r.Title, r.Description, r.Status, r.Priority,
		r.Reviewer, labels, artsJSON, pathsJSON, r.ParentID, r.CreatedBy, r.UpdatedBy,
		r.A2AID, nowText(r.CreatedAt), nowText(r.UpdatedAt), dueValue(r.Due),
		boolValue(r.Ordered), r.RecurrenceJSON, recurrenceRunsValue(r.RecurrenceRuns),
		dueValue(r.RecurrenceNextDue), r.Risk, stepsJSON, r.ScheduledWakeJSON, recurrenceRunsValue(r.ScheduledWakeRuns), dueValue(r.ScheduledWakeNextDue), dueValue(r.ScheduledWakeLastFired))
	if err != nil {
		return 0, fmt.Errorf("insert task: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if len(blockedBy) > 0 {
		if err := SetBlockers(ctx, tx, id, blockedBy); err != nil {
			return 0, err
		}
	}
	// Search index in the same transaction (schema v14, LIA-249).
	if err := syncTaskIndex(ctx, tx, id); err != nil {
		return 0, fmt.Errorf("index task: %w", err)
	}
	return id, nil
}

// dueValue renders the task's schedule for the nullable due column:
// nil (unscheduled) stays SQL NULL.
func dueValue(d *time.Time) any {
	if d == nil {
		return nil
	}
	return nowText(*d)
}

// boolValue renders a boolean for the 0/1 INTEGER columns (the SQLite
// boolean convention; the ordered column, schema v16).
func boolValue(b bool) int {
	if b {
		return 1
	}
	return 0
}

// recurrenceRunsValue renders the run counter for the recurrence_runs
// column (0 when the row carries no declaration — the column is NOT
// NULL DEFAULT 0).
func recurrenceRunsValue(runs int) int {
	if runs < 0 {
		return 0
	}
	return runs
}

// CountChildren is the container read (M13, LIA-342): how many tasks
// carry the given task as their parent, and of those how many sit in an
// end role (closedKeys — done or cancelled on the shipped workflows; a
// cancelled child counts as closed). The container gate (the move
// refusal) and the task-get counts both ride on this one query.
func CountChildren(ctx context.Context, db Queryer, board string, parentID int64, closedKeys []string) (total, closed int, err error) {
	in := make([]string, len(closedKeys))
	for i := range closedKeys {
		in[i] = "?"
	}
	q := `SELECT COUNT(*),
	       COALESCE(SUM(CASE WHEN status IN (` + strings.Join(in, ", ") + `) THEN 1 ELSE 0 END), 0)
	       FROM tasks WHERE board = ? AND parent_id = ?`
	args := make([]any, 0, len(closedKeys)+2)
	for _, k := range closedKeys {
		args = append(args, k)
	}
	args = append(args, board, parentID)
	err = db.QueryRowContext(ctx, q, args...).Scan(&total, &closed)
	return total, closed, err
}

// NewestSiblingKey returns the key of the newest existing child of the
// given parent (highest id — the task ids are the creation sequence), or
// "" when the parent has no children yet (no row at all, not a NULL).
// The ordered-container auto-block (M13, LIA-342) wires a new child
// behind exactly this row: creation order becomes run order.
func NewestSiblingKey(ctx context.Context, db Queryer, board string, parentID int64) (string, error) {
	var key sql.NullString
	err := db.QueryRowContext(ctx,
		`SELECT key FROM tasks WHERE board = ? AND parent_id = ? ORDER BY id DESC LIMIT 1`,
		board, parentID).Scan(&key)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return key.String, nil
}

// GetTaskByID loads one task by row id (nil, nil when absent).
func GetTaskByID(ctx context.Context, db Queryer, id int64) (*TaskRow, error) {
	row := db.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, id)
	t, err := scanTask(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := t.fillBlockers(ctx, db); err != nil {
		return nil, err
	}
	return t, nil
}

// GetTaskByBoardKey loads one task by board + key (nil, nil when absent).
func GetTaskByBoardKey(ctx context.Context, db Queryer, board, key string) (*TaskRow, error) {
	row := db.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE board = ? AND key = ?`, board, key)
	t, err := scanTask(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := t.fillBlockers(ctx, db); err != nil {
		return nil, err
	}
	return t, nil
}

// fillBlockers loads a task's dependency keys from task_blockers.
func (t *TaskRow) fillBlockers(ctx context.Context, db Queryer) error {
	rows, err := db.QueryContext(ctx,
		"SELECT blocker_key FROM task_blockers WHERE task_id = ? ORDER BY blocker_key", t.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	t.BlockedBy = []string{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return err
		}
		t.BlockedBy = append(t.BlockedBy, k)
	}
	return rows.Err()
}

// FillBlockers is the exported form of TaskRow.fillBlockers: callers
// outside the package (the cross-board union, M13 LIA-347) must apply
// the same step so the union's items stay byte-for-byte the per-board
// list's items.
func FillBlockers(ctx context.Context, db Queryer, t *TaskRow) error {
	return t.fillBlockers(ctx, db)
}

// TaskFilter is an alias for model.TaskFilter so every face (REST, MCP,
// CLI) filters with the same canonical type.
type TaskFilter = model.TaskFilter

// ListTasks returns board tasks matching the filter, ordered priority desc,
// then created asc, then id.
//
// Pagination: cursor = offset into the ordered filtered snapshot, fetched
// in one query and sliced in memory. At MVP scale (two agents, low hundreds
// of tasks) this is simpler than a three-key tuple cursor and equally
// correct; the snapshot is taken inside a read on the single-connection
// pool, so it is consistent.
// ListSnapshot returns the board's FULL filtered + ordered task snapshot
// (the same query, order, and label filter as ListTasks) without the
// cursor slice — the cross-board union (M13, LIA-347) concatenates the
// snapshots of the boards the caller can reach.
func ListSnapshot(ctx context.Context, db Queryer, board string, f TaskFilter) ([]*TaskRow, error) {
	q := `SELECT ` + taskCols + ` FROM tasks WHERE board = ?`
	args := []any{board}
	if f.Status != "" {
		q += ` AND status = ?`
		args = append(args, f.Status)
	}
	if len(f.StatusNotIn) > 0 {
		// The terminal-row exclusion (LIA-1270): pushed into the query
		// (not a post-filter) so the cursor pagination stays correct.
		q += ` AND status NOT IN (` + strings.Repeat("?,", len(f.StatusNotIn)-1) + `?)`
		for _, s := range f.StatusNotIn {
			args = append(args, s)
		}
	}
	if f.Assignee != "" {
		q += ` AND assignee = ?`
		args = append(args, f.Assignee)
	}
	if f.Reviewer != "" {
		q += ` AND reviewer = ?`
		args = append(args, f.Reviewer)
	}
	if f.Parent != "" {
		q += ` AND parent_id = (SELECT id FROM tasks WHERE board = ? AND key = ?)`
		args = append(args, board, f.Parent)
	}
	q += ` ORDER BY priority DESC, created_at ASC, id ASC`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []*TaskRow
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		all = append(all, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if f.Label != "" {
		filtered := all[:0]
		for _, t := range all {
			if hasString(t.Labels, f.Label) {
				filtered = append(filtered, t)
			}
		}
		all = filtered
	}
	if len(f.Caps) > 0 {
		// The R4 set-intersection law (the dispatcher's capability
		// routing): a row is a candidate when its labels and the
		// filter set share at least one capability. Rows outside the
		// intersection are invisible — not returned, hence not examined
		// or mutated by whatever selected them.
		filtered := all[:0]
		for _, t := range all {
			if model.CapabilityIntersection(t.Labels, f.Caps) > 0 {
				filtered = append(filtered, t)
			}
		}
		all = filtered
	}
	return all, nil
}

func ListTasks(ctx context.Context, db Queryer, board string, f TaskFilter, limit, cursor int) ([]*TaskRow, int, error) {
	all, err := ListSnapshot(ctx, db, board, f)
	if err != nil {
		return nil, 0, err
	}
	total := len(all)
	if cursor > total {
		cursor = total
	}
	end := cursor + limit
	if end > total {
		end = total
	}
	out := all[cursor:end]
	next := 0
	if end < total {
		next = end
	}
	// The snapshot is already materialized (ListSnapshot closed its rows):
	// a nested pool query for the per-row blocker lookups cannot
	// self-deadlock the single-connection pool.
	for i := range out {
		if err := out[i].fillBlockers(ctx, db); err != nil {
			return nil, 0, err
		}
	}
	return out, next, nil
}

func hasString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// SetBlockers replaces a task's dependency list.
func SetBlockers(ctx context.Context, tx *sql.Tx, taskID int64, keys []string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_blockers WHERE task_id = ?", taskID); err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO task_blockers (task_id, blocker_key) VALUES (?, ?)", taskID, k); err != nil {
			return fmt.Errorf("blocker %s: %w", k, err)
		}
	}
	return nil
}

// BlockersOf returns the blocker keys of a task (stable order).
func BlockersOf(ctx context.Context, db Queryer, taskID int64) ([]string, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT blocker_key FROM task_blockers WHERE task_id = ? ORDER BY blocker_key", taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// DependentsOf returns same-board tasks that list key as a blocker.
func DependentsOf(ctx context.Context, db Queryer, board, key string) ([]*TaskRow, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT t.`+taskCols+` FROM tasks t JOIN task_blockers b ON b.task_id = t.id
		  WHERE t.board = ? AND b.blocker_key = ? ORDER BY t.id`, board, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*TaskRow
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ActiveClaimedRows is the board's active-status rows holding a claim
// (M12, LIA-218): the awaiting-merge mark's sync set — the rows whose
// claims run (or are exempted from) the claim TTL.
func ActiveClaimedRows(ctx context.Context, q Queryer, board, activeStatus string) ([]*TaskRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+taskCols+` FROM tasks
		  WHERE board = ? AND status = ? AND assignee != ''
		  ORDER BY id`, board, activeStatus)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*TaskRow
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// StatusPatch is one engine mutation of a task's state, applied atomically
// by UpdateStatus. Nil pointer fields leave the column untouched; a pointer
// to "" clears the column.
type StatusPatch struct {
	Status         string
	Assignee       *string
	ClaimExpiresAt *time.Time // pointer to zero time clears
	BlockedStatus  *string
	BlockedReason  *string
	// AwaitingMergeSince — the awaiting-merge mark (M12, LIA-218): pointer
	// to zero time clears it (the row leaves the active role); nil leaves
	// it untouched.
	AwaitingMergeSince *time.Time
	// LastGateRefusal — the last auto-merge gate-refusal mark (M13,
	// LIA-367): pointer to "" clears it (the row leaves the active role;
	// the merge act has its own clear), nil leaves it untouched.
	LastGateRefusal *string
	// Labels replaces the label list wholesale (the attempt ceiling's
	// force-block adds the [ops] label atomically with the move,
	// M11, LIA-121); nil leaves it untouched.
	Labels *[]string
	// Cost — the cost report (LIA-445): the done/handover note's pinned
	// `cost:` field, applied in the same write transaction; nil leaves
	// it untouched (a report only ever overwrites — the cumulative law).
	Cost *float64
	// Evidence — the structured done-evidence (the evidence feature):
	// the closing note's parsed `evidence:` lines, applied in the same
	// write transaction; nil leaves it untouched (a report only ever
	// overwrites — the cumulative law the cost report carries).
	Evidence *[]model.EvidenceEntry
	Actor    string
	Now      time.Time
}

// UpdateStatus applies the patch and bumps version + updated_at.
func UpdateStatus(ctx context.Context, tx *sql.Tx, id int64, p StatusPatch) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE tasks SET status = ?, version = version + 1, updated_at = ?, updated_by = ? WHERE id = ?`,
		p.Status, nowText(p.Now), p.Actor, id); err != nil {
		return err
	}
	if p.Assignee != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET assignee = ? WHERE id = ?", *p.Assignee, id); err != nil {
			return err
		}
	}
	if p.ClaimExpiresAt != nil {
		var v any
		if !p.ClaimExpiresAt.IsZero() {
			v = nowText(*p.ClaimExpiresAt)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET claim_expires_at = ? WHERE id = ?", v, id); err != nil {
			return err
		}
	}
	if p.AwaitingMergeSince != nil {
		var v any
		if !p.AwaitingMergeSince.IsZero() {
			v = nowText(*p.AwaitingMergeSince)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET awaiting_merge_since = ? WHERE id = ?", v, id); err != nil {
			return err
		}
	}
	if p.LastGateRefusal != nil {
		var v any
		if *p.LastGateRefusal != "" {
			v = *p.LastGateRefusal
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET last_gate_refusal = ? WHERE id = ?", v, id); err != nil {
			return err
		}
	}
	if p.BlockedStatus != nil {
		var v any
		if *p.BlockedStatus != "" {
			v = *p.BlockedStatus
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET blocked_status = ? WHERE id = ?", v, id); err != nil {
			return err
		}
	}
	if p.BlockedReason != nil {
		var v any
		if *p.BlockedReason != "" {
			v = *p.BlockedReason
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET blocked_reason = ? WHERE id = ?", v, id); err != nil {
			return err
		}
	}
	if p.Labels != nil {
		labels, err := encodeJSON(*p.Labels)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET labels_json = ? WHERE id = ?", labels, id); err != nil {
			return err
		}
	}
	if p.Cost != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET cost = ? WHERE id = ?", *p.Cost, id); err != nil {
			return err
		}
	}
	if p.Evidence != nil {
		evidenceJSON, err := encodeJSON(*p.Evidence)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET evidence_json = ? WHERE id = ?", evidenceJSON, id); err != nil {
			return err
		}
	}
	return nil
}

// SetA2AID records the A2A task UUID join column.
func SetA2AID(ctx context.Context, tx *sql.Tx, id int64, a2aID string) error {
	_, err := tx.ExecContext(ctx, "UPDATE tasks SET a2a_id = ? WHERE id = ?", a2aID, id)
	return err
}

// TouchClaimExpiry refreshes a task's claim TTL without touching version,
// updated_at, or status: a claim heartbeat is internal machinery and must
// not surface as a task change for optimistic concurrency (LIA-9 —
// assignee activity refreshes the claim).
func TouchClaimExpiry(ctx context.Context, tx *sql.Tx, id int64, expires time.Time) error {
	_, err := tx.ExecContext(ctx, "UPDATE tasks SET claim_expires_at = ? WHERE id = ?", nowText(expires), id)
	return err
}

// SetAttention writes the attention mark (M11, LIA-120): reason nil clears
// the mark, non-nil sets it (since = when this mark was set). The mark is
// board metadata, not row state: it writes no version, no updated_at, no
// updated_by — the row-state clock (updated_at) is stamped only by real
// row changes, so a mark's own write never invalidates the mark's own
// clock (the review-stale flicker fix, R3 of the review-rules rollout):
// a standing mark persists tick over tick (marked exactly once, for every
// class) and the stale classes that ride the row-state clock measure real
// silence, not their own bookkeeping. The sweep's task-patched event is
// the mark's activity record (the event stream, not the row, is the log).
func SetAttention(ctx context.Context, tx *sql.Tx, id int64, reason, since *string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE tasks SET attention_reason = ?, attention_since = ? WHERE id = ?`,
		reason, since, id)
	return err
}

// SetAwaitingMerge writes the awaiting-merge mark (M12, LIA-218,
// docs/llm-surfaces.md §5): a non-zero since sets the mark (since =
// when the exemption began); a pointer to the zero time clears it (the
// exemption ended) — the same zero-clears idiom as ClaimExpiresAt; a nil
// pointer is a no-op. Like a real row change it bumps version and stamps
// updated_at/updated_by ('board' — the sync is the system, the reaper's
// attribution precedent), so a mark toggle participates in optimistic
// concurrency like any other change.
func SetAwaitingMerge(ctx context.Context, tx *sql.Tx, id int64, since *time.Time, now time.Time) error {
	if since == nil {
		return nil
	}
	var v any
	if !since.IsZero() {
		v = nowText(*since)
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE tasks SET awaiting_merge_since = ?,
		   version = version + 1, updated_at = ?, updated_by = 'board' WHERE id = ?`,
		v, nowText(now), id)
	return err
}

// SetLastGateRefusal writes the last auto-merge gate-refusal mark (M13,
// LIA-367): a non-nil reason sets the mark (the refusing gate's reason
// string); a pointer to "" clears it (the merge act — the row leaving
// the active role clears through the move's own patch) — the same
// pointer-to-""-clears idiom as the blocked fields; a nil pointer is a
// no-op (the caller's no-churn law: an identical-value sweep never
// reaches the write). Like a real row change it bumps version and
// stamps updated_at/updated_by (board-merge — the auto-merge policy's
// identity, model.MergeActor: the sweep is the board's act, the
// reaper/'board' attribution precedent), so a mark change participates
// in optimistic concurrency like any other change.
func SetLastGateRefusal(ctx context.Context, tx *sql.Tx, id int64, reason *string, now time.Time) error {
	if reason == nil {
		return nil
	}
	var v any
	if *reason != "" {
		v = *reason
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE tasks SET last_gate_refusal = ?,
		   version = version + 1, updated_at = ?, updated_by = 'board-merge' WHERE id = ?`,
		v, nowText(now), id)
	return err
}

// SetReviewDecision writes the row's review-decision record (the
// review-rules rollout, R1; LIA-724): the decision's JSON text (nil =
// leave as is; a non-nil pointer to "" clears it back to no decision).
// Like SetLastGateRefusal it stamps updated_at/updated_by and bumps the
// version — a decision change participates in optimistic concurrency
// like any other change. updatedBy is the writing principal: "board"
// for the routing and the reflexes, the naming principal for an
// owner-set decision. The no-churn law sits on the CALLER (the
// record path refuses an identical decision before calling — an
// identical-value write would churn the version for nothing).
func SetReviewDecision(ctx context.Context, tx *sql.Tx, id int64, jsonText *string, updatedBy string, now time.Time) error {
	if jsonText == nil {
		return nil
	}
	var v any
	if *jsonText != "" {
		v = *jsonText
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE tasks SET review_decision_json = ?,
		   version = version + 1, updated_at = ?, updated_by = ? WHERE id = ?`,
		v, nowText(now), updatedBy, id)
	return err
}

// TaskFieldsPatch carries the non-status fields a PATCH may change
// (plan §18.3). Nil pointers mean "leave as is"; labels, paths, and
// artifacts are replaced whole (a non-nil pointer to an empty slice
// clears the list).
type TaskFieldsPatch struct {
	Priority  *int
	Reviewer  *string
	Labels    *[]string
	Paths     *[]string
	Artifacts *[]model.Artifact
	// Due — the schedule (LIA-248): nil = unchanged, a non-nil pointer to
	// a zero time clears it back to unscheduled.
	Due *time.Time
	// Title / Description — the text amend (M13, LIA-345): nil =
	// unchanged. The engine enforces the amend law (unclaimed, no
	// artifacts) before this runs.
	Title       *string
	Description *string
	// Risk — the risk level (LIA-575): nil = unchanged, a non-nil
	// pointer to "" clears it back to absent (the low behavior).
	// Assignee-settable (the assignee declares the row's risk); the
	// engine validates the value on the logic side.
	Risk *string
	// Steps — the checklist (the steps feature, PR 1): nil = unchanged,
	// a non-nil pointer to an empty slice clears the list (back to no
	// checklist). Assignee-settable, like risk (the assignee declares
	// the row's work shape); the engine validates the shape on the
	// logic side.
	Steps *[]model.Step
	// WorkingMemory — the row's living current-state note:
	// nil = unchanged, a non-nil pointer to "" clears it back to absent
	// (NULL). Assignee-settable, like risk and steps (the assignee keeps
	// the row's mid-work state); the engine bounds the length on the
	// logic side.
	WorkingMemory *string
	Actor         string
	Now           time.Time
}

// UpdateTaskFields applies the field patch and bumps version + updated_at
// (same conventions as UpdateStatus). A no-op patch (all nils) bumps
// nothing.
func UpdateTaskFields(ctx context.Context, tx *sql.Tx, id int64, p TaskFieldsPatch) error {
	if p.Priority != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET priority = ? WHERE id = ?", *p.Priority, id); err != nil {
			return err
		}
	}
	if p.Reviewer != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET reviewer = ? WHERE id = ?", *p.Reviewer, id); err != nil {
			return err
		}
	}
	if p.Labels != nil {
		labels, err := encodeJSON(*p.Labels)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET labels_json = ? WHERE id = ?", labels, id); err != nil {
			return err
		}
	}
	if p.Paths != nil {
		paths := *p.Paths
		if paths == nil {
			paths = []string{}
		}
		pathsJSON, err := encodeJSON(paths)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET paths_json = ? WHERE id = ?", pathsJSON, id); err != nil {
			return err
		}
	}
	if p.Artifacts != nil {
		artifacts, err := encodeJSON(*p.Artifacts)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET artifacts_json = ? WHERE id = ?", artifacts, id); err != nil {
			return err
		}
	}
	if p.Due != nil {
		var v any
		if !p.Due.IsZero() {
			v = nowText(*p.Due)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET due = ? WHERE id = ?", v, id); err != nil {
			return err
		}
	}
	if p.Title != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET title = ? WHERE id = ?", *p.Title, id); err != nil {
			return err
		}
	}
	if p.Description != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET description = ? WHERE id = ?", *p.Description, id); err != nil {
			return err
		}
	}
	if p.Risk != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET risk = ? WHERE id = ?", *p.Risk, id); err != nil {
			return err
		}
	}
	if p.Steps != nil {
		steps := *p.Steps
		if steps == nil {
			steps = []model.Step{}
		}
		stepsJSON, err := encodeJSON(steps)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET steps_json = ? WHERE id = ?", stepsJSON, id); err != nil {
			return err
		}
	}
	if p.WorkingMemory != nil {
		// Empty string clears (NULL = absent); any other value stores
		// verbatim. NULL is the absent value (a pre-v41 row reads as
		// absent by construction).
		var v any
		if *p.WorkingMemory != "" {
			v = *p.WorkingMemory
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET working_memory = ? WHERE id = ?", v, id); err != nil {
			return err
		}
	}
	if p.Priority == nil && p.Reviewer == nil && p.Labels == nil && p.Paths == nil && p.Artifacts == nil && p.Due == nil &&
		p.Title == nil && p.Description == nil && p.Risk == nil && p.Steps == nil && p.WorkingMemory == nil {
		return nil // nothing changed: no version bump, no event
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE tasks SET version = version + 1, updated_at = ?, updated_by = ? WHERE id = ?`,
		nowText(p.Now), p.Actor, id); err != nil {
		return err
	}
	return nil
}

// TaskCountByStatus returns per-status counts for a board.
func TaskCountByStatus(ctx context.Context, db Queryer, board string) (map[string]int, error) {
	rows, err := db.QueryContext(ctx, "SELECT status, COUNT(*) FROM tasks WHERE board = ? GROUP BY status", board)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var s string
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			return nil, err
		}
		out[s] = n
	}
	return out, rows.Err()
}

// CountAttention counts the rows currently carrying an attention mark
// (M11, LIA-120) on a board.
func CountAttention(ctx context.Context, db Queryer, board string) (int, error) {
	var n int
	err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tasks WHERE board = ? AND attention_reason IS NOT NULL", board).Scan(&n)
	return n, err
}

// OldestBlocked returns the oldest blocked-role task (by updated_at), or
// nil when none. blockedStatus is the board workflow's blocked-role key.
func OldestBlocked(ctx context.Context, db Queryer, board, blockedStatus string) (*TaskRow, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT `+taskCols+` FROM tasks WHERE board = ? AND status = ?
		  ORDER BY updated_at ASC, id ASC LIMIT 1`, board, blockedStatus)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, nil
	}
	t, err := scanTask(rows)
	if err != nil {
		return nil, err
	}
	return t, rows.Err()
}

// ExpiredClaims returns active-role tasks whose claim TTL has passed.
// activeStatus is the board workflow's active-role key.
func ExpiredClaims(ctx context.Context, db Queryer, board string, activeStatus string, now time.Time) ([]*TaskRow, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT `+taskCols+` FROM tasks
		  WHERE board = ? AND status = ? AND claim_expires_at IS NOT NULL AND claim_expires_at <= ?
		  ORDER BY claim_expires_at ASC`, board, activeStatus, nowText(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*TaskRow
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// UnexpiredClaims is ExpiredClaims' mirror (LIA-464): active-role
// tasks whose claim TTL has NOT yet passed — the liveness advance's
// candidates. A dead registered process lapses them now (the probe may
// advance a lapse, never extend one); everything else about them is
// left to the TTL.
func UnexpiredClaims(ctx context.Context, db Queryer, board string, activeStatus string, now time.Time) ([]*TaskRow, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT `+taskCols+` FROM tasks
		  WHERE board = ? AND status = ? AND claim_expires_at IS NOT NULL AND claim_expires_at > ?
		  ORDER BY id ASC`, board, activeStatus, nowText(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*TaskRow
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ChildrenOf returns a parent's child tasks in id order.
func ChildrenOf(ctx context.Context, db Queryer, parentID int64) ([]*TaskRow, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE parent_id = ? ORDER BY id`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*TaskRow
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TaskKeyByID resolves a task key from its id.
func TaskKeyByID(ctx context.Context, db Queryer, id int64) (string, error) {
	var k string
	err := db.QueryRowContext(ctx, "SELECT key FROM tasks WHERE id = ?", id).Scan(&k)
	return k, err
}

// AllTasks returns every task of a board in id order (export).
func AllTasks(ctx context.Context, db Queryer, board string) ([]*TaskRow, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE board = ? ORDER BY id`, board)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*TaskRow
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Close the main rows BEFORE the per-row blocker lookups: the pool is
	// single-connection, and a nested pool query while these rows hold the
	// connection is a self-deadlock. The snapshot is already materialized.
	rows.Close()
	for _, t := range out {
		if err := t.fillBlockers(ctx, db); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---- task search (LIA-249) ---------------------------------------------------
// One FTS5 index row per task (schema v14, rowid = tasks.id) over title
// + description + comment bodies, maintained in the source transaction
// so it cannot drift. Query law (documented on every face):
// whitespace-separated terms, EVERY term must match (each term is a
// phrase), BM25 rank, ties by task id; an empty query returns an EMPTY
// PAGE before FTS5, so a search is never a full scan. Sanitization:
// each term is a double-quoted phrase (internal quotes doubled), the
// phrases ANDed — FTS operators are impossible.

// searchMatchExpr renders the sanitized MATCH expression for q (see
// the query law above); empty q renders to "".
func searchMatchExpr(q string) string {
	fields := strings.Fields(q)
	if len(fields) == 0 {
		return ""
	}
	phrases := make([]string, 0, len(fields))
	for _, f := range fields {
		phrases = append(phrases, `"`+strings.ReplaceAll(f, `"`, `""`)+`"`)
	}
	return strings.Join(phrases, " AND ")
}

// searchSelectCols is taskCols with every column qualified to the tasks
// alias: task_search carries its own board and key columns, so a bare
// column list is ambiguous in the join.
var searchSelectCols = "t." + strings.ReplaceAll(taskCols, ",", ", t.")

// searchQuery is the production search query — the EXPLAIN QUERY PLAN
// test (search_test.go) pins the plan against this exact string.
var searchQuery = `SELECT ` + searchSelectCols + ` FROM task_search ts
  JOIN tasks t ON t.id = ts.rowid
  WHERE ts.board = ? AND task_search MATCH ?
  ORDER BY bm25(task_search), t.id`

// SearchTasks returns one page of board tasks matching every term of q
// (see the query law above), ranked by BM25, ties by id; pagination is
// the ListTasks idiom.
func SearchTasks(ctx context.Context, db Queryer, board, q string, limit, cursor int) ([]*TaskRow, int, error) {
	match := searchMatchExpr(q)
	if match == "" {
		return []*TaskRow{}, 0, nil // empty query = empty page (documented)
	}
	rows, err := db.QueryContext(ctx, searchQuery, board, match)
	if err != nil {
		return nil, 0, err
	}
	var all []*TaskRow
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		all = append(all, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	total := len(all)
	if cursor > total {
		cursor = total
	}
	end := cursor + limit
	if end > total {
		end = total
	}
	out := all[cursor:end]
	next := 0
	if end < total {
		next = end
	}
	// Close the main rows BEFORE the per-row blocker lookups: the pool is
	// single-connection, and a nested pool query while these rows hold the
	// connection is a self-deadlock (the ListTasks precedent).
	rows.Close()
	for i := range out {
		if err := out[i].fillBlockers(ctx, db); err != nil {
			return nil, 0, err
		}
	}
	return out, next, nil
}

// taskSearchKeyAndText reads a task's board, key, and assembles its
// indexed text: title, description, and comment bodies in comment-id
// order, newline-joined — all from the source tables in the caller's
// transaction.
func taskSearchKeyAndText(ctx context.Context, q Queryer, id int64) (board, key, text string, err error) {
	var title, desc string
	if err := q.QueryRowContext(ctx,
		"SELECT board, key, title, description FROM tasks WHERE id = ?", id).Scan(&board, &key, &title, &desc); err != nil {
		if err == sql.ErrNoRows {
			return "", "", "", nil
		}
		return "", "", "", err
	}
	var comments string
	if err := q.QueryRowContext(ctx,
		`SELECT COALESCE(group_concat(body, char(10)), '') FROM comments WHERE task_id = ?`,
		id).Scan(&comments); err != nil {
		return "", "", "", err
	}
	var b strings.Builder
	b.WriteString(title)
	b.WriteByte('\n')
	b.WriteString(desc)
	if comments != "" {
		b.WriteByte('\n')
		b.WriteString(comments)
	}
	return board, key, b.String(), nil
}

// syncTaskIndex rewrites a task's search-index row from its source text
// (title + description + comments) in the caller's transaction: a
// delete + insert keyed by rowid (tasks.id) — the index commits or rolls
// back with the source write, so it cannot drift.
func syncTaskIndex(ctx context.Context, tx *sql.Tx, id int64) error {
	board, key, text, err := taskSearchKeyAndText(ctx, tx, id)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM task_search WHERE rowid = ?`, id); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO task_search (rowid, board, key, text) VALUES (?, ?, ?, ?)`,
		id, board, key, text)
	return err
}
