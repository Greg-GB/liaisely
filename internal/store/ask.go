// SPDX-License-Identifier: AGPL-3.0-only

// ask.go — the E5 deterministic executor (plan M8 §5 D3): a validated
// AskQuery runs as plain SQL against the hot task table. The LLM never
// touches tasks or events — only this executor runs, and only on a
// translation that query.Parse has fully validated (fail-closed).
//
// The label filter is applied in memory (the labels column is a JSON
// array, matching ListTasks' approach), so rows are fetched without a SQL
// LIMIT and the limit is applied after the label filter, in Go — the
// ordering comes from the SQL ORDER BY, so the slice is the answer.

package store

import (
	"context"
	"fmt"

	"github.com/Greg-GB/liaisely/internal/model"
)

// AskOrderColumns maps an orderable Task JSON field name to its task-table
// column. The names are closed vocabulary (validated by query.Parse), so a
// validated value is safe to splice into ORDER BY. Fields with no plain
// column (parent resolves to a key, blocked_by to the task_blockers table)
// are not orderable.
var AskOrderColumns = map[string]string{
	"id":               "id",
	"key":              "key",
	"board":            "board",
	"title":            "title",
	"description":      "description",
	"status":           "status",
	"priority":         "priority",
	"assignee":         "assignee",
	"reviewer":         "reviewer",
	"labels":           "labels_json",
	"artifacts":        "artifacts_json",
	"claim_expires_at": "claim_expires_at",
	"blocked_status":   "blocked_status",
	"blocked_reason":   "blocked_reason",
	"created_by":       "created_by",
	"updated_by":       "updated_by",
	"a2a_id":           "a2a_id",
	"created_at":       "created_at",
	"updated_at":       "updated_at",
	"version":          "version",
}

// ExecuteAsk runs a validated AskQuery against the board's hot tasks and
// returns the matching rows (label filter + limit applied, order stable).
// The query must already have passed query.Parse — every spliced name is
// drawn from AskOrderColumns.
func ExecuteAsk(ctx context.Context, db Queryer, board string, q *model.AskQuery) ([]*TaskRow, error) {
	query := `SELECT ` + taskCols + ` FROM tasks WHERE board = ?`
	args := []any{board}
	if q.Filter.Status != "" {
		query += ` AND status = ?`
		args = append(args, q.Filter.Status)
	}
	if q.Filter.Assignee != "" {
		query += ` AND assignee = ?`
		args = append(args, q.Filter.Assignee)
	}
	if q.Filter.Reviewer != "" {
		query += ` AND reviewer = ?`
		args = append(args, q.Filter.Reviewer)
	}
	if q.Filter.Parent != "" {
		query += ` AND parent_id = (SELECT id FROM tasks WHERE board = ? AND key = ?)`
		args = append(args, board, q.Filter.Parent)
	}
	if q.Filter.PriorityMin != nil {
		query += ` AND priority >= ?`
		args = append(args, *q.Filter.PriorityMin)
	}
	if q.Filter.PriorityMax != nil {
		query += ` AND priority <= ?`
		args = append(args, *q.Filter.PriorityMax)
	}

	if q.Order != nil {
		// Closed vocabulary (validated): both splices are safe.
		// The trailing pair is a deterministic tie-break.
		query += ` ORDER BY ` + AskOrderColumns[q.Order.Field] + ` ` + q.Order.Dir + `, created_at ASC, id ASC`
	} else {
		query += ` ORDER BY priority DESC, created_at ASC, id ASC` // canonical
	}

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ask query: %w", err)
	}
	var all []*TaskRow
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	// Label filter in memory (JSON array column), preserving the SQL order.
	if q.Filter.Label != "" {
		filtered := all[:0]
		for _, t := range all {
			if hasString(t.Labels, q.Filter.Label) {
				filtered = append(filtered, t)
			}
		}
		all = filtered
	}
	limit := 50
	if q.Limit != nil {
		limit = *q.Limit
	}
	if limit < len(all) {
		all = all[:limit]
	}
	// Close the main rows BEFORE the per-row blocker lookups: the pool is
	// single-connection (see ListTasks).
	rows.Close()
	for _, t := range all {
		if err := t.fillBlockers(ctx, db); err != nil {
			return nil, err
		}
	}
	return all, nil
}
