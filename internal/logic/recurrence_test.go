// SPDX-License-Identifier: AGPL-3.0-only

// recurrence_test.go — engine-native recurring tasks (LIA-452,
// docs/engine-features.md). The acceptance's test plan, verbatim:
// spawn timing on the injected clock, the count law, the until law,
// the terminal-parent law, the catch-up cap, the no-declaration path,
// the board opt-in, and idempotence.
package logic

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// newRecurEnv is newEnv with the board opted into the spawner.
func newRecurEnv(t *testing.T) *env {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	core := New(db)
	core.SetVersion("test")
	clock := &fakeClock{now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	core.SetClock(clock)
	e := &env{core: core, clock: clock, board: "r"}
	if _, err := core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: e.board, Name: e.board, Prefix: "R", Workflow: model.W1Default, Recurrence: true,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}
	return e
}

// sweep runs the engine's recurrence tick and returns the spawn count.
func (e *env) recurSweep(t *testing.T) int {
	t.Helper()
	n, err := e.core.SpawnDueRecurrences(e.ctx())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	return n
}

// recurTask creates a row with a recurrence declaration and returns its key.
func (e *env) recurTask(t *testing.T, title string, decl *model.Recurrence) string {
	t.Helper()
	tau := e.add(t, title, func(s *model.TaskSpec) { s.Recurrence = decl })
	return tau.Key
}

func hourDecl(count int) *model.Recurrence {
	return &model.Recurrence{Period: "1h", Count: count}
}

// TestRecurrenceSpawnTiming — run N lands at arm + N*period, exactly;
// the read carries recurrence, next_due, run_count.
func TestRecurrenceSpawnTiming(t *testing.T) {
	e := newRecurEnv(t)
	arm := e.clock.now
	key := e.recurTask(t, "hourly", hourDecl(3))

	if n := e.recurSweep(t); n != 0 {
		t.Fatalf("sweep at the arm instant: spawned %d, want 0", n)
	}
	got, err := e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Task.Recurrence == nil || got.Task.RecurrenceNextDue == nil || *got.Task.RecurrenceNextDue != arm.Add(time.Hour) {
		t.Fatalf("initial read: recurrence=%v next_due=%v, want arm+1h=%v", got.Task.Recurrence, got.Task.RecurrenceNextDue, arm.Add(time.Hour))
	}

	for run := 1; run <= 3; run++ {
		e.clock.advance(time.Hour)
		if n := e.recurSweep(t); n != 1 {
			t.Fatalf("sweep at run %d: spawned %d, want 1", run, n)
		}
		got, err = e.core.GetTask(e.ctx(), e.board, key, "")
		if err != nil {
			t.Fatalf("get after run %d: %v", run, err)
		}
		if got.Task.RecurrenceRuns == nil || *got.Task.RecurrenceRuns != run {
			t.Fatalf("run_count after run %d = %v", run, got.Task.RecurrenceRuns)
		}
		wantNext := arm.Add(time.Duration(run+1) * time.Hour)
		if run < 3 && (got.Task.RecurrenceNextDue == nil || *got.Task.RecurrenceNextDue != wantNext) {
			t.Fatalf("next_due after run %d = %v, want %v", run, got.Task.RecurrenceNextDue, wantNext)
		}
	}
	// Spent: the count law ended it at the exact boundary.
	got, _ = e.core.GetTask(e.ctx(), e.board, key, "")
	if got.Task.RecurrenceNextDue != nil {
		t.Fatalf("spent next_due = %v, want nil", *got.Task.RecurrenceNextDue)
	}
	if n := e.recurSweep(t); n != 0 {
		t.Fatalf("sweep after spent: spawned %d, want 0", n)
	}
}

// TestRecurrenceUntilLaw — the until law: a due instant >= until spends.
func TestRecurrenceUntilLaw(t *testing.T) {
	e := newRecurEnv(t)
	arm := e.clock.now
	decl := &model.Recurrence{Period: "1h", Until: arm.Add(2 * time.Hour).Format(time.RFC3339)}
	key := e.recurTask(t, "bounded", decl)

	e.clock.advance(time.Hour) // 13:00 < 14:00: run 1 spawns
	if n := e.recurSweep(t); n != 1 {
		t.Fatalf("run 1: spawned %d, want 1", n)
	}
	got, _ := e.core.GetTask(e.ctx(), e.board, key, "")
	if got.Task.RecurrenceNextDue != nil {
		t.Fatalf("next_due after the last legal run = %v, want nil (14:00 >= until)", *got.Task.RecurrenceNextDue)
	}
	if n := e.recurSweep(t); n != 0 {
		t.Fatalf("sweep after until: spawned %d, want 0", n)
	}
}

// TestRecurrenceTerminalParent — a done parent is disarmed: no spawns,
// next_due frozen (kept for the audit, never advanced).
func TestRecurrenceTerminalParent(t *testing.T) {
	e := newRecurEnv(t)
	key := e.recurTask(t, "frozen", hourDecl(5))
	e.done(t, key, "finished", "setup")

	next, err := e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	frozen := *next.Task.RecurrenceNextDue
	e.clock.advance(3 * time.Hour)
	if n := e.recurSweep(t); n != 0 {
		t.Fatalf("sweep with a done parent: spawned %d, want 0", n)
	}
	got, _ := e.core.GetTask(e.ctx(), e.board, key, "")
	if got.Task.RecurrenceNextDue == nil || *got.Task.RecurrenceNextDue != frozen {
		t.Fatalf("frozen next_due = %v, want %v", got.Task.RecurrenceNextDue, frozen)
	}
}

// TestRecurrenceCatchUp — a 3-period gap spawns exactly one child (the
// first missed); next_due jumps to the first due instant strictly
// after now (the missed middle runs are skipped, not replayed).
func TestRecurrenceCatchUp(t *testing.T) {
	e := newRecurEnv(t)
	arm := e.clock.now
	key := e.recurTask(t, "catchup", hourDecl(10))

	e.clock.advance(2*time.Hour + 30*time.Minute) // 14:30: two periods missed
	if n := e.recurSweep(t); n != 1 {
		t.Fatalf("catch-up sweep: spawned %d, want exactly 1", n)
	}
	got, _ := e.core.GetTask(e.ctx(), e.board, key, "")
	if *got.Task.RecurrenceRuns != 1 {
		t.Fatalf("run_count after catch-up = %d, want 1", *got.Task.RecurrenceRuns)
	}
	want := arm.Add(3 * time.Hour) // first due strictly after 14:30
	if got.Task.RecurrenceNextDue == nil || *got.Task.RecurrenceNextDue != want {
		t.Fatalf("next_due after catch-up = %v, want %v", got.Task.RecurrenceNextDue, want)
	}
	// The child is a normal task: the parent's title, the start status,
	// parent = the declaring row.
	children, err := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{Parent: key}, 100, 0)
	if err != nil {
		t.Fatalf("list children: %v", err)
	}
	if len(children.Items) != 1 {
		t.Fatalf("children = %d, want 1", len(children.Items))
	}
	ch := children.Items[0]
	if ch.Title != "catchup" || ch.Parent == nil || *ch.Parent != key || ch.Status != "backlog" {
		t.Fatalf("child shape: title=%q parent=%v status=%s (want title catchup, parent %s, status backlog)", ch.Title, ch.Parent, ch.Status, key)
	}
}

// TestRecurrenceIdempotent — two ticks at the same clock instant
// spawn once.
func TestRecurrenceIdempotent(t *testing.T) {
	e := newRecurEnv(t)
	key := e.recurTask(t, "idempotent", hourDecl(5))
	e.clock.advance(time.Hour)
	if n := e.recurSweep(t); n != 1 {
		t.Fatalf("first sweep: spawned %d, want 1", n)
	}
	if n := e.recurSweep(t); n != 0 {
		t.Fatalf("re-sweep at the same instant: spawned %d, want 0", n)
	}
	if _, err := e.core.GetTask(e.ctx(), e.board, key, ""); err != nil {
		t.Fatalf("get: %v", err)
	}
	children, _ := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{Parent: key}, 100, 0)
	if len(children.Items) != 1 {
		t.Fatalf("children = %d, want 1", len(children.Items))
	}
}

// TestRecurrenceOptIn — a declaration on a board that did not opt in
// spawns nothing (the spawner skips the board; the row is stored but
// inert).
func TestRecurrenceOptIn(t *testing.T) {
	e := newEnv(t, model.W1Default) // NOT opted in
	key := e.recurTask(t, "inert", hourDecl(5))
	e.clock.advance(5 * time.Hour)
	if n := e.recurSweep(t); n != 0 {
		t.Fatalf("sweep on a non-opted-in board: spawned %d, want 0", n)
	}
	got, _ := e.core.GetTask(e.ctx(), e.board, key, "")
	if got.Task.Recurrence == nil {
		t.Fatalf("the declaration is still stored: recurrence is nil")
	}
}

// TestRecurrenceNoDeclaration — the no-declaration path is byte-for-
// byte: the three fields never appear in the JSON, the sweep never
// touches the row.
func TestRecurrenceNoDeclaration(t *testing.T) {
	e := newRecurEnv(t)
	key := e.add(t, "plain", nil).Key
	e.clock.advance(24 * time.Hour)
	if n := e.recurSweep(t); n != 0 {
		t.Fatalf("sweep over an undeclared row: spawned %d, want 0", n)
	}
	got, err := e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Task.Recurrence != nil || got.Task.RecurrenceNextDue != nil || got.Task.RecurrenceRuns != nil {
		t.Fatalf("undeclared row carries recurrence state: %+v", got)
	}
	b, err := json.Marshal(got.Task)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, field := range []string{`"recurrence"`, `"recurrence_next_due"`, `"recurrence_runs"`} {
		if contains(string(b), field) {
			t.Fatalf("undeclared row JSON carries %s: %s", field, b)
		}
	}
}

// TestRecurrenceEvent — each spawn writes the task-recurred reflex
// event (data: parent + run).
func TestRecurrenceEvent(t *testing.T) {
	e := newRecurEnv(t)
	key := e.recurTask(t, "evented", hourDecl(2))
	e.clock.advance(time.Hour)
	e.recurSweep(t)
	var recurred []model.Event
	for _, ev := range e.events(t, 0) {
		if ev.Kind == model.EventTaskRecurred {
			recurred = append(recurred, ev)
		}
	}
	if len(recurred) != 1 {
		t.Fatalf("task-recurred events = %d, want 1", len(recurred))
	}
	ev := recurred[0]
	if ev.Task == nil || *ev.Task == "" {
		t.Fatalf("the event names the spawned child: task is %v", ev.Task)
	}
	data, ok := ev.Data.(map[string]any)
	if !ok {
		t.Fatalf("event data is %T, want map[string]any", ev.Data)
	}
	if data["parent"] != key {
		t.Fatalf("event data parent = %v, want %s", data["parent"], key)
	}
	if run, ok := data["run"].(float64); !ok || run != 1 {
		t.Fatalf("event data run = %v, want 1", data["run"])
	}
}

// contains is the string containment the byte-for-byte check needs.
func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
