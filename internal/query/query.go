// SPDX-License-Identifier: AGPL-3.0-only

// Package query is the E5 natural-language query surface (plan M8 §5 D3):
// the LLM translates a human sentence into the AskQuery schema, and this
// package is where that translation is validated fail-closed before the
// deterministic executor runs it.
//
// Policy (master plan §10, plan M8 §4 D3):
//
//   - config-gated on LLM_BASE_URL: a nil/disabled client means the
//     surface does not exist (NotFound — "the surface cannot exist
//     unconfigured")
//   - fail-closed: the translation is strict JSON against the schema with
//     closed vocabularies (board statuses, whitelisted fields, dir,
//     limit bounds); ANY parse or validation failure is an error to the
//     human — never a guess, never executed
//   - the LLM never touches events or tasks: only AskQuery.Execute runs,
//     against the hot tables

package query

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"

	"github.com/Greg-GB/liaisely/internal/llm"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// DefaultLimit applies when a translation carries no limit (the same
// page size the task list uses).
const DefaultLimit = 50

// MaxLimit is the largest limit a translation may carry (the list page
// maximum).
const MaxLimit = 200

// Priority bounds mirror the engine's (logic.MinPriority/MaxPriority,
// 0..5): the validator and the prompt name them.
const (
	minPriority = 0
	maxPriority = 5
)

// projectableFields is every Task JSON field a projection may name.
// (Superset of the orderable columns: parent and blocked_by are
// resolved values — projectable, not orderable.)
var projectableFields = map[string]bool{
	"id": true, "key": true, "board": true, "title": true,
	"description": true, "status": true, "priority": true,
	"assignee": true, "reviewer": true, "labels": true,
	"artifacts": true, "parent": true, "blocked_by": true,
	"blocked_status": true, "blocked_reason": true,
	"claim_expires_at": true, "created_by": true, "updated_by": true,
	"a2a_id": true, "created_at": true, "updated_at": true,
	"version": true,
}

// Parse validates a raw LLM translation against the AskQuery schema
// (fail-closed). wf supplies the board's closed status vocabulary.
// An error means the translation must not be executed.
func Parse(raw []byte, wf *model.Workflow) (*model.AskQuery, error) {
	data := stripFences(raw)
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var q model.AskQuery
	if err := dec.Decode(&q); err != nil {
		return nil, fmt.Errorf("malformed query JSON: %v", err)
	}
	// Strict: exactly one JSON value, nothing trailing.
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data after the query JSON")
	}

	statuses := map[string]bool{}
	for _, s := range wf.Statuses {
		statuses[s.Key] = true
	}
	if q.Filter.Status != "" && !statuses[q.Filter.Status] {
		return nil, fmt.Errorf("unknown status %q (board statuses: %s)",
			q.Filter.Status, statusKeys(wf))
	}
	for name, p := range map[string]*int{
		"priority_min": q.Filter.PriorityMin,
		"priority_max": q.Filter.PriorityMax,
	} {
		if p != nil && (*p < minPriority || *p > maxPriority) {
			return nil, fmt.Errorf("%s out of range: %d (want %d..%d)",
				name, *p, minPriority, maxPriority)
		}
	}
	if q.Filter.PriorityMin != nil && q.Filter.PriorityMax != nil &&
		*q.Filter.PriorityMin > *q.Filter.PriorityMax {
		return nil, fmt.Errorf("priority_min %d exceeds priority_max %d",
			*q.Filter.PriorityMin, *q.Filter.PriorityMax)
	}
	for _, f := range q.Projection {
		if !projectableFields[f] {
			return nil, fmt.Errorf("unknown projection field %q (allowed: %s)",
				f, sortedKeys(projectableFields))
		}
	}
	if q.Order != nil {
		if _, ok := store.AskOrderColumns[q.Order.Field]; !ok {
			return nil, fmt.Errorf("unknown order field %q (allowed: %s)",
				q.Order.Field, sortedKeysStr(store.AskOrderColumns))
		}
		if q.Order.Dir != "asc" && q.Order.Dir != "desc" {
			return nil, fmt.Errorf("order dir %q is not asc or desc", q.Order.Dir)
		}
	}
	if q.Limit != nil && (*q.Limit < 1 || *q.Limit > MaxLimit) {
		return nil, fmt.Errorf("limit %d out of range (want 1..%d)", *q.Limit, MaxLimit)
	}
	return &q, nil
}

// stripFences trims whitespace and removes ONE pair of markdown code
// fences, if present. The result must still be strict JSON — a fence with
// anything else in it fails in Parse (fail-closed).
func stripFences(raw []byte) []byte {
	s := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(s, "```") {
		return []byte(s)
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[i+1:])
	}
	s = strings.TrimSuffix(s, "```")
	return []byte(strings.TrimSpace(s))
}

func statusKeys(wf *model.Workflow) string {
	var ks []string
	for _, s := range wf.Statuses {
		ks = append(ks, s.Key)
	}
	return strings.Join(ks, ", ")
}

func sortedKeys(m map[string]bool) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ", ")
}

func sortedKeysStr(m map[string]string) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ", ")
}

// Ask runs one natural-language question end to end: LLM translation,
// fail-closed validation, deterministic execution, projection. A nil or
// disabled client is the unconfigured surface (NotFound, not BadRequest —
// the distinction is how the board page probes for the box).
func Ask(ctx context.Context, db *store.DB, board string, client *llm.Client, question string) (*model.AskResult, error) {
	wf, err := workflow(ctx, db, board)
	if err != nil {
		return nil, err
	}
	if client == nil || !client.Enabled() {
		return nil, model.NotFound("ask is unavailable: the board has no LLM endpoint configured (set LLM_BASE_URL on the server)")
	}
	question = strings.TrimSpace(question)
	if question == "" {
		return nil, model.BadRequest("a question is required (the q parameter)")
	}

	system, user := Prompt(ctx, db, board, wf, question)
	content, err := client.Chat(ctx, system, user)
	if err != nil {
		return nil, model.BadRequest("the LLM translation failed: " + err.Error())
	}
	q, err := Parse([]byte(content), wf)
	if err != nil {
		return nil, model.BadRequest("the translation was rejected (fail-closed, nothing executed): " +
			err.Error() + " — raw: " + truncate(content, 300))
	}
	rows, err := store.ExecuteAsk(ctx, db, board, q)
	if err != nil {
		return nil, model.Internalf("execute query: %v", err)
	}
	items, err := Project(ctx, db, rows, q.Projection)
	if err != nil {
		return nil, model.Internalf("project rows: %v", err)
	}
	return &model.AskResult{Question: question, Query: q, Items: items}, nil
}

// workflow loads the board's workflow (the closed status vocabulary for
// validation), NotFound when the board does not exist.
func workflow(ctx context.Context, db *store.DB, board string) (*model.Workflow, error) {
	b, err := store.GetBoard(ctx, db, board)
	if err != nil {
		return nil, model.Internalf("load board %s: %v", board, err)
	}
	if b == nil {
		return nil, model.NotFound("board " + board)
	}
	var wf model.Workflow
	if err := json.Unmarshal([]byte(b.WorkflowJSON), &wf); err != nil {
		return nil, model.Internalf("board %s workflow: %v", board, err)
	}
	return &wf, nil
}

// Prompt builds the translation exchange. The system prompt carries the
// exact schema plus the board's live vocabulary (statuses, agents,
// labels) so the translation uses real values; the user message is the
// question.
func Prompt(ctx context.Context, db *store.DB, board string, wf *model.Workflow, question string) (string, string) {
	agents, labels := vocab(ctx, db, board)
	var b strings.Builder
	b.WriteString("You translate natural-language questions about a Kanban board into a structured JSON query.\n")
	b.WriteString("Reply with ONLY the JSON object — no prose, no markdown, no code fences.\n\n")
	b.WriteString("Exact schema (every key optional unless noted):\n")
	b.WriteString(`{"filter":{"status":"","assignee":"","reviewer":"","label":"","parent":"","priority_min":0,"priority_max":0},` +
		`"projection":[],"order":{"field":"","dir":""},"limit":50}\n\n`)
	b.WriteString("Rules:\n")
	b.WriteString("- filter fields: omit or empty to match all.\n")
	fmt.Fprintf(&b, "- status MUST be one of: %s.\n", statusKeys(wf))
	if len(agents) > 0 {
		fmt.Fprintf(&b, "- assignee/reviewer are agent names; agents on this board: %s.\n", strings.Join(agents, ", "))
	} else {
		b.WriteString("- assignee/reviewer are agent names; leave empty if the question does not name one.\n")
	}
	if len(labels) > 0 {
		fmt.Fprintf(&b, "- label MUST be one of the labels in use: %s.\n", strings.Join(labels, ", "))
	}
	b.WriteString("- parent is a task KEY (for example LIA-1) or empty.\n")
	fmt.Fprintf(&b, "- priority_min/priority_max are integers %d..%d (%d = most urgent); omit both for no priority filter.\n",
		minPriority, maxPriority, maxPriority)
	fmt.Fprintf(&b, "- projection: a list of row fields to keep; omit for all. Allowed: %s.\n", sortedKeys(projectableFields))
	b.WriteString("- order: {\"field\": one of the allowed fields, \"dir\": \"asc\" or \"desc\"}; omit for the default order (priority desc, then creation order).\n")
	fmt.Fprintf(&b, "- limit: an integer 1..%d; omit for %d.\n\n", MaxLimit, DefaultLimit)
	b.WriteString("Emit only the JSON for the given question.")
	return b.String(), question
}

// vocab collects the board's distinct assignee names and labels (hot
// table, small) for the prompt vocabulary.
func vocab(ctx context.Context, db *store.DB, board string) (agents, labels []string) {
	rows, err := db.QueryContext(ctx,
		`SELECT DISTINCT assignee FROM tasks WHERE board = ? AND assignee != '' ORDER BY assignee`, board)
	if err == nil {
		for rows.Next() {
			var a string
			if rows.Scan(&a) == nil {
				agents = append(agents, a)
			}
		}
		rows.Close()
	}
	lrows, err := db.QueryContext(ctx, `SELECT labels_json FROM tasks WHERE board = ?`, board)
	if err == nil {
		seen := map[string]bool{}
		var out []string
		for lrows.Next() {
			var raw string
			if lrows.Scan(&raw) != nil {
				continue
			}
			var ls []string
			if json.Unmarshal([]byte(raw), &ls) != nil {
				continue
			}
			for _, l := range ls {
				if !seen[l] {
					seen[l] = true
					out = append(out, l)
				}
			}
		}
		lrows.Close()
		sort.Strings(out)
		labels = out
	}
	return agents, labels
}

// Project renders the selected rows as JSON objects keeping only the
// projected fields (all fields when the projection is empty). Rows are the
// canonical model.Task wire shape; an empty selection is [] not null.
// q is the queryer the parent-key resolution uses (the rows are returned
// outside any transaction, so pool-side lookups are safe).
func Project(ctx context.Context, q store.Queryer, rows []*store.TaskRow, projection []string) ([]map[string]any, error) {
	var keep map[string]bool
	if len(projection) > 0 {
		keep = map[string]bool{}
		for _, f := range projection {
			keep[f] = true
		}
	}
	items := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		task, err := rowToTask(ctx, q, r)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(task)
		if err != nil {
			return nil, err
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		if keep != nil {
			for k := range m {
				if !keep[k] {
					delete(m, k)
				}
			}
		}
		items = append(items, m)
	}
	return items, nil
}

// rowToTask converts a store row to the wire task, resolving the parent's
// KEY (the wire field is the key, not the id) when the row has a parent.
func rowToTask(ctx context.Context, q store.Queryer, r *store.TaskRow) (*model.Task, error) {
	out := &model.Task{
		ID:             r.ID,
		Key:            r.Key,
		Board:          r.Board,
		Title:          r.Title,
		Description:    r.Description,
		Status:         r.Status,
		Priority:       r.Priority,
		Assignee:       r.Assignee,
		Reviewer:       r.Reviewer,
		Labels:         r.Labels,
		Artifacts:      r.Artifacts,
		BlockedBy:      r.BlockedBy,
		BlockedStatus:  r.BlockedStatus,
		BlockedReason:  r.BlockedReason,
		ClaimExpiresAt: r.ClaimExpiresAt,
		CreatedBy:      r.CreatedBy,
		UpdatedBy:      r.UpdatedBy,
		A2AID:          r.A2AID,
		Risk:           r.Risk,
		CreatedAt:      r.CreatedAt,
		UpdatedAt:      r.UpdatedAt,
		Version:        r.Version,
	}
	if out.Labels == nil {
		out.Labels = []string{}
	}
	if out.BlockedBy == nil {
		out.BlockedBy = []string{}
	}
	if out.Artifacts == nil {
		out.Artifacts = []model.Artifact{}
	}
	if r.ParentID != nil {
		if p, err := store.GetTaskByID(ctx, q, *r.ParentID); err == nil && p != nil {
			k := p.Key
			out.Parent = &k
		}
	}
	return out, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// taskWireFields is the closed set of Task JSON field names — the fields
// a projection may name. Derived from the struct's tags so it cannot
// drift when model.Task gains a field (the contract law: unknowns 400).
var taskWireFields = func() map[string]bool {
	set := map[string]bool{}
	t := reflect.TypeOf(model.Task{})
	for i := 0; i < t.NumField(); i++ {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if name != "" && name != "-" {
			set[name] = true
		}
	}
	return set
}()

// ParseFields — the list endpoints' `fields` parameter (LIA-261):
// comma-separated Task wire fields. Fail-closed: an empty name or a name
// that is not a Task wire field is a 400 (the contract law).
func ParseFields(v string) ([]string, error) {
	var out []string
	for _, f := range strings.Split(v, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			return nil, model.BadRequest("fields: empty field name")
		}
		if !taskWireFields[f] {
			return nil, model.BadRequest("unknown field: " + f)
		}
		out = append(out, f)
	}
	return out, nil
}

// ProjectTask — the wire task reduced to the named fields (the list
// endpoints' `fields` parameter, LIA-261). The caller validates the names
// with ParseFields first; the marshal keeps the projection faithful to
// the wire task (the same JSON a full list item carries, minus the
// unrequested keys).
func ProjectTask(t *model.Task, fields []string) (map[string]any, error) {
	keep := make(map[string]bool, len(fields))
	for _, f := range fields {
		keep[f] = true
	}
	raw, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	for k := range m {
		if !keep[k] {
			delete(m, k)
		}
	}
	return m, nil
}
