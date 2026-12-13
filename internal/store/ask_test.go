// SPDX-License-Identifier: AGPL-3.0-only

// ask_test.go — the E5 deterministic executor gate (plan M8 §5 D3,
// LIA-22): the executor must be EXACT on fixtures. The shared filters
// (status / assignee / reviewer / label / parent) return the same rows,
// in the same order, as ListTasks — the ask path is a strict superset of
// the task list, never a different answer. The ask-only fields
// (priority range, explicit order, limit) are checked against
// hand-computed expected orders on a deterministic fixture.
package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// askFixture seeds one board with 8 deterministic tasks:

// key  status        prio assignee  reviewer  labels       created
// T-1  ready          2    hermes              [go]         00:00
// T-2  ready          4    hermes    opencode  [go,review]  00:01
// T-3  ready          4    opencode              [go]       00:02
// T-4  in_progress    5    hermes    opencode  [infra]      00:03
// T-5  done           1                       []           00:04
// T-6  done           2    hermes              [go]         00:05
// T-7  blocked        0                       []           00:06
// T-8  ready          2    opencode              [] (parent T-4) 00:07
func askFixture(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "ask.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	wf, err := json.Marshal(model.W1Default)
	if err != nil {
		t.Fatalf("marshal workflow: %v", err)
	}
	ctx := context.Background()
	if _, err := db.ExecContext(ctx,
		`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
		 VALUES ('t', 't', 'T', ?, ?)`, wf, nowText(time.Now())); err != nil {
		t.Fatalf("insert board: %v", err)
	}
	day := "2026-11-01T"
	insert := func(key, status string, prio int, assignee, reviewer, labels, parent string, hh string) {
		t.Helper()
		if _, err := db.ExecContext(ctx,
			`INSERT INTO tasks (board, key, title, status, priority, assignee, reviewer,
			    labels_json, parent_id, created_by, updated_by, created_at, updated_at)
			 VALUES ('t', ?, 't', ?, ?, ?, ?, ?,
			          (SELECT id FROM tasks WHERE board = 't' AND key = ?),
			          'tester', 'tester', ?, ?)`,
			key, status, prio, assignee, reviewer, labels, parent, day+hh+":00Z", day+hh+":00Z"); err != nil {
			t.Fatalf("insert %s: %v", key, err)
		}
	}
	insert("T-1", "ready", 2, "hermes", "", `["go"]`, "", "00:00")
	insert("T-2", "ready", 4, "hermes", "opencode", `["go","review"]`, "", "00:01")
	insert("T-3", "ready", 4, "opencode", "", `["go"]`, "", "00:02")
	insert("T-4", "in_progress", 5, "hermes", "opencode", `["infra"]`, "", "00:03")
	insert("T-5", "done", 1, "", "", `[]`, "", "00:04")
	insert("T-6", "done", 2, "hermes", "", `["go"]`, "", "00:05")
	insert("T-7", "blocked", 0, "", "", `[]`, "", "00:06")
	insert("T-8", "ready", 2, "opencode", "", `[]`, "T-4", "00:07")
	return db
}

func askKeys(t *testing.T, db *DB, q *model.AskQuery) []string {
	t.Helper()
	rows, err := ExecuteAsk(context.Background(), db, "t", q)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	keys := make([]string, 0, len(rows))
	for _, r := range rows {
		keys = append(keys, r.Key)
	}
	return keys
}

func sameKeys(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d rows %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("row %d = %s, want %s (got %v, want %v)", i, got[i], want[i], got, want)
		}
	}
}

func intp(n int) *int { return &n }

// The gate's parity clause: every filter ListTasks supports, run through
// the executor with the same values, returns the SAME rows in the SAME
// order (both are canonical-ordered, unbounded here).
func TestExecuteAsk_ParityWithListTasks(t *testing.T) {
	db := askFixture(t)
	ctx := context.Background()
	cases := []model.TaskFilter{
		{Status: "ready"},
		{Assignee: "hermes"},
		{Reviewer: "opencode"},
		{Label: "go"},
		{Parent: "T-4"},
		{}, // no filter: the whole board
	}
	for i, f := range cases {
		want, _, err := ListTasks(ctx, db, "t", f, 200, 0)
		if err != nil {
			t.Fatalf("case %d list: %v", i, err)
		}
		wantKeys := make([]string, 0, len(want))
		for _, r := range want {
			wantKeys = append(wantKeys, r.Key)
		}
		q := &model.AskQuery{Filter: model.AskFilter{
			Status: f.Status, Assignee: f.Assignee, Reviewer: f.Reviewer,
			Label: f.Label, Parent: f.Parent,
		}}
		got := askKeys(t, db, q)
		if len(got) != len(wantKeys) {
			t.Fatalf("case %d (filter %+v): executor %v, ListTasks %v — the executor must be exact on fixtures",
				i, f, got, wantKeys)
		}
		sameKeys(t, got, wantKeys)
	}
}

// Canonical order (no explicit order): priority desc, created asc, id asc.
func TestExecuteAsk_CanonicalOrder(t *testing.T) {
	db := askFixture(t)
	sameKeys(t, askKeys(t, db, &model.AskQuery{}),
		[]string{"T-4", "T-2", "T-3", "T-1", "T-6", "T-8", "T-5", "T-7"})
}

// The priority range filters ListTasks does not have: min, max, both.
func TestExecuteAsk_PriorityRange(t *testing.T) {
	db := askFixture(t)
	sameKeys(t, askKeys(t, db, &model.AskQuery{Filter: model.AskFilter{PriorityMin: intp(2)}}),
		[]string{"T-4", "T-2", "T-3", "T-1", "T-6", "T-8"})
	sameKeys(t, askKeys(t, db, &model.AskQuery{Filter: model.AskFilter{PriorityMax: intp(2)}}),
		[]string{"T-1", "T-6", "T-8", "T-5", "T-7"}) // priority <= 2, canonical within range
}

// Explicit orders: field from the closed vocabulary, dir asc/desc, the
// (created_at, id) tie-break keeps every result deterministic.
func TestExecuteAsk_ExplicitOrder(t *testing.T) {
	db := askFixture(t)
	byKey := func(dir string) *model.AskQuery {
		return &model.AskQuery{Order: &model.AskOrder{Field: "key", Dir: dir}}
	}
	sameKeys(t, askKeys(t, db, byKey("asc")),
		[]string{"T-1", "T-2", "T-3", "T-4", "T-5", "T-6", "T-7", "T-8"})
	sameKeys(t, askKeys(t, db, byKey("desc")),
		[]string{"T-8", "T-7", "T-6", "T-5", "T-4", "T-3", "T-2", "T-1"})
	// priority asc: ties broken by created asc (T-1 before T-6 before T-8).
	prio := &model.AskQuery{Order: &model.AskOrder{Field: "priority", Dir: "asc"}}
	sameKeys(t, askKeys(t, db, prio),
		[]string{"T-7", "T-5", "T-1", "T-6", "T-8", "T-2", "T-3", "T-4"})
	created := &model.AskQuery{Order: &model.AskOrder{Field: "created_at", Dir: "desc"}}
	sameKeys(t, askKeys(t, db, created),
		[]string{"T-8", "T-7", "T-6", "T-5", "T-4", "T-3", "T-2", "T-1"})
}

// The limit is applied AFTER filtering (and after the label filter), in
// SQL order — a truncated answer is a prefix of the full answer.
func TestExecuteAsk_Limit(t *testing.T) {
	db := askFixture(t)
	sameKeys(t, askKeys(t, db, &model.AskQuery{Limit: intp(3)}),
		[]string{"T-4", "T-2", "T-3"})
	// label + limit: the label filter runs first.
	sameKeys(t, askKeys(t, db, &model.AskQuery{
		Filter: model.AskFilter{Label: "go"}, Limit: intp(2),
	}), []string{"T-2", "T-3"})
}
