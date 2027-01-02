// SPDX-License-Identifier: AGPL-3.0-only

package logic

// The scheduled-wake sweep + fire path tests (LIA-1467): the serve-tick
// sweep finds armed, due declarations and fires them — the run row, the
// wake fan-out, the last_fired stamp, the advanced schedule, and the
// named reflex event. The sibling of recurrence_test.go (same env, same
// helpers, same transaction assertions).

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// newScheduledWakeEnv builds an isolated engine over a fresh temp DB with
// one board and a clock fixed at 2026-01-01 12:00 UTC. There is no board
// opt-in gate for v1 (the declaration is the intent), so the board needs
// no special flag — the sibling of newRecurEnv minus the Recurrence flag.
func newScheduledWakeEnv(t *testing.T) *env {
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
	e := &env{core: core, clock: clock, board: "w"}
	if _, err := core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: e.board, Name: e.board, Prefix: "W", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}
	return e
}

// schedSweep runs the engine's scheduled-wake tick and returns the fire count.
func (e *env) schedSweep(t *testing.T) int {
	t.Helper()
	n, err := e.core.SpawnDueScheduledWakes(e.ctx())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	return n
}

// schedTask creates a row carrying a scheduled-wake declaration, returns its key.
func (e *env) schedTask(t *testing.T, title string, decl *model.ScheduledWake) string {
	t.Helper()
	tau := e.add(t, title, func(s *model.TaskSpec) { s.ScheduledWake = decl })
	return tau.Key
}

// dailyWakeDecl is a daily 09:00 UTC wake bounded by count, mentioning opencode.
func dailyWakeDecl(count int) *model.ScheduledWake {
	return &model.ScheduledWake{
		Schedule: model.ScheduledWakeSchedule{DailyAt: "09:00", Tz: "UTC"},
		Wake:     model.ScheduledWakeWake{Agents: []string{"opencode"}},
		Count:    count,
	}
}

// TestScheduledWakeFire — the core fire (LIA-1467 acceptance #2): an armed
// daily declaration is silent before its instant, then the sweep creates the
// run row (a child inheriting the title), fans out one mention per agent,
// stamps last_fired, advances the schedule, and writes the named reflex event.
func TestScheduledWakeFire(t *testing.T) {
	e := newScheduledWakeEnv(t)
	arm := e.clock.now
	key := e.schedTask(t, "nightly", dailyWakeDecl(3))

	// Armed at creation: the next 09:00 UTC after the arm instant.
	wantFirst := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	got, err := e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Task.ScheduledWake == nil || got.Task.ScheduledWakeNextDue == nil || !got.Task.ScheduledWakeNextDue.Equal(wantFirst) {
		t.Fatalf("initial: decl=%v next_due=%v, want %v", got.Task.ScheduledWake, got.Task.ScheduledWakeNextDue, wantFirst)
	}
	if got.Task.ScheduledWakeLastFired != nil {
		t.Fatalf("initial last_fired = %v, want nil", *got.Task.ScheduledWakeLastFired)
	}

	// Before the due instant: nothing fires.
	if n := e.schedSweep(t); n != 0 {
		t.Fatalf("sweep at the arm instant: fired %d, want 0", n)
	}

	// Advance to the due instant and fire.
	e.clock.advance(wantFirst.Sub(arm))
	if n := e.schedSweep(t); n != 1 {
		t.Fatalf("sweep at the due instant: fired %d, want 1", n)
	}

	// The declaring row is stamped: last_fired, runs=1, next due advanced.
	got, err = e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Task.ScheduledWakeLastFired == nil || !got.Task.ScheduledWakeLastFired.Equal(wantFirst) {
		t.Fatalf("last_fired = %v, want %v", got.Task.ScheduledWakeLastFired, wantFirst)
	}
	if got.Task.ScheduledWakeRuns == nil || *got.Task.ScheduledWakeRuns != 1 {
		t.Fatalf("runs = %v, want 1", got.Task.ScheduledWakeRuns)
	}
	wantSecond := time.Date(2026, 1, 3, 9, 0, 0, 0, time.UTC)
	if got.Task.ScheduledWakeNextDue == nil || !got.Task.ScheduledWakeNextDue.Equal(wantSecond) {
		t.Fatalf("next_due after fire = %v, want %v", got.Task.ScheduledWakeNextDue, wantSecond)
	}

	// The run row: a child of the declaring row, inheriting the title.
	children, err := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{Parent: key}, 100, 0)
	if err != nil {
		t.Fatalf("list children: %v", err)
	}
	if len(children.Items) != 1 {
		t.Fatalf("children = %d, want 1", len(children.Items))
	}
	ch := children.Items[0]
	if ch.Title != "nightly" {
		t.Fatalf("run row title = %q, want nightly", ch.Title)
	}

	// The named reflex event names the run row; the wake fans out one
	// mention to opencode on the run row.
	var fired, mentioned int
	for _, ev := range e.events(t, 0) {
		switch ev.Kind {
		case model.EventScheduledWakeFired:
			fired++
			if ev.Task == nil || *ev.Task != ch.Key {
				t.Fatalf("scheduled-wake-fired names task %v, want the run row %s", ev.Task, ch.Key)
			}
		case model.EventMentioned:
			if ev.Task != nil && *ev.Task == ch.Key {
				mentioned++
				if data, ok := ev.Data.(map[string]any); ok {
					if at, _ := data["at"].(string); at != "opencode" {
						t.Fatalf("mention at = %q, want opencode", at)
					}
				}
			}
		}
	}
	if fired != 1 {
		t.Fatalf("scheduled-wake-fired events = %d, want 1", fired)
	}
	if mentioned != 1 {
		t.Fatalf("mention wakes on the run row = %d, want 1 (opencode)", mentioned)
	}
}

// TestScheduledWakeOneShotFiresOnce — an `at` declaration fires exactly once
// and is then spent (next_due nil, no further fires).
func TestScheduledWakeOneShotFiresOnce(t *testing.T) {
	e := newScheduledWakeEnv(t)
	arm := e.clock.now
	at := arm.Add(2 * time.Hour) // 2026-01-01 14:00 UTC
	decl := &model.ScheduledWake{
		Schedule: model.ScheduledWakeSchedule{At: at.Format(time.RFC3339)},
		Wake:     model.ScheduledWakeWake{Agents: []string{"opencode"}},
	}
	key := e.schedTask(t, "oneshot", decl)

	got, err := e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Task.ScheduledWakeNextDue == nil || !got.Task.ScheduledWakeNextDue.Equal(at) {
		t.Fatalf("initial next_due = %v, want %v", got.Task.ScheduledWakeNextDue, at)
	}

	e.clock.advance(2 * time.Hour)
	if n := e.schedSweep(t); n != 1 {
		t.Fatalf("first sweep: fired %d, want 1", n)
	}
	if n := e.schedSweep(t); n != 0 {
		t.Fatalf("second sweep: fired %d, want 0 (spent)", n)
	}
	got, err = e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Task.ScheduledWakeNextDue != nil {
		t.Fatalf("spent next_due = %v, want nil", *got.Task.ScheduledWakeNextDue)
	}
	if got.Task.ScheduledWakeRuns == nil || *got.Task.ScheduledWakeRuns != 1 {
		t.Fatalf("runs = %v, want 1", got.Task.ScheduledWakeRuns)
	}
}

// TestScheduledWakeCountBound — a daily declaration bounded by count fires
// exactly `count` times, then is spent (the bounded law, end to end).
func TestScheduledWakeCountBound(t *testing.T) {
	e := newScheduledWakeEnv(t)
	arm := e.clock.now
	key := e.schedTask(t, "bounded", dailyWakeDecl(2))

	// Fire 1 at 2026-01-02 09:00.
	e.clock.advance(time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC).Sub(arm))
	if n := e.schedSweep(t); n != 1 {
		t.Fatalf("fire 1: fired %d, want 1", n)
	}
	// Fire 2 at 2026-01-03 09:00 (the last legal run; count=2).
	e.clock.advance(24 * time.Hour)
	if n := e.schedSweep(t); n != 1 {
		t.Fatalf("fire 2: fired %d, want 1", n)
	}
	// Spent: count reached, no further fires.
	e.clock.advance(24 * time.Hour)
	if n := e.schedSweep(t); n != 0 {
		t.Fatalf("after count: fired %d, want 0 (spent)", n)
	}
	got, err := e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Task.ScheduledWakeNextDue != nil {
		t.Fatalf("spent next_due = %v, want nil", *got.Task.ScheduledWakeNextDue)
	}
	if got.Task.ScheduledWakeRuns == nil || *got.Task.ScheduledWakeRuns != 2 {
		t.Fatalf("runs = %v, want 2", got.Task.ScheduledWakeRuns)
	}
}

// TestScheduledWakeGuardSkipsWhileOpenChild — acceptance #3: with the guard
// on, a fire whose previous run's child is still open (non-terminal) is
// skipped, not stacked. The skip is recorded (a scheduled-wake-skipped
// event), the occurrence is consumed (the run counter moves), and last_fired
// is left untouched. The nightly open-check law: a skipped night is lost,
// the next runs fresh.
func TestScheduledWakeGuardSkipsWhileOpenChild(t *testing.T) {
	e := newScheduledWakeEnv(t)
	arm := e.clock.now
	decl := dailyWakeDecl(5)
	decl.SkipIfOpenChild = true
	key := e.schedTask(t, "guarded", decl)

	wantFirst := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	// Fire 1: no children yet, so the guard passes — the run row is created.
	e.clock.advance(wantFirst.Sub(arm))
	if n := e.schedSweep(t); n != 1 {
		t.Fatalf("fire 1: fired %d, want 1", n)
	}
	children, err := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{Parent: key}, 100, 0)
	if err != nil {
		t.Fatalf("list children: %v", err)
	}
	if len(children.Items) != 1 {
		t.Fatalf("children after fire 1 = %d, want 1", len(children.Items))
	}

	// Fire 2: the previous run's child is still open — the guard skips.
	e.clock.advance(24 * time.Hour)
	if n := e.schedSweep(t); n != 0 {
		t.Fatalf("fire 2 (guarded): fired %d, want 0 (skipped)", n)
	}
	children, _ = e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{Parent: key}, 100, 0)
	if len(children.Items) != 1 {
		t.Fatalf("children after guarded fire 2 = %d, want 1 (the skip creates none)", len(children.Items))
	}
	// The skip is recorded, not silent.
	var skipped int
	for _, ev := range e.events(t, 0) {
		if ev.Kind == model.EventScheduledWakeSkipped {
			skipped++
		}
	}
	if skipped != 1 {
		t.Fatalf("scheduled-wake-skipped events = %d, want 1", skipped)
	}
	// The occurrence is consumed (runs=2: one fire + one skip) + last_fired
	// is left exactly as the fire stamped it.
	got, err := e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Task.ScheduledWakeRuns == nil || *got.Task.ScheduledWakeRuns != 2 {
		t.Fatalf("runs = %v, want 2 (one fire + one skipped occurrence)", got.Task.ScheduledWakeRuns)
	}
	if got.Task.ScheduledWakeLastFired == nil || !got.Task.ScheduledWakeLastFired.Equal(wantFirst) {
		t.Fatalf("last_fired = %v, want %v (the skip left it untouched)", got.Task.ScheduledWakeLastFired, wantFirst)
	}
}

// TestScheduledWakeGuardOffStacksIsOptIn — the guard is opt-in: with
// SkipIfOpenChild off (the default), a second fire happens even while the
// first run's child is open (no behavior change for declarations without
// the guard).
func TestScheduledWakeGuardOffStacksIsOptIn(t *testing.T) {
	e := newScheduledWakeEnv(t)
	arm := e.clock.now
	key := e.schedTask(t, "unguarded", dailyWakeDecl(3)) // guard off (default)

	wantFirst := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	e.clock.advance(wantFirst.Sub(arm))
	if n := e.schedSweep(t); n != 1 {
		t.Fatalf("fire 1: fired %d, want 1", n)
	}
	// Fire 2 with the first run's child still open — the guard is off, so it
	// fires anyway (stacking is the caller's choice, not refused by the engine).
	e.clock.advance(24 * time.Hour)
	if n := e.schedSweep(t); n != 1 {
		t.Fatalf("fire 2 (guard off): fired %d, want 1", n)
	}
	children, _ := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{Parent: key}, 100, 0)
	if len(children.Items) != 2 {
		t.Fatalf("children = %d, want 2 (guard off stacks)", len(children.Items))
	}
}

// TestScheduledWakeMissedFireMark — acceptance #4: a recurring fire landing
// more than one period late (the server was down across a fire) writes a
// missed-fire mark — the engine-side alarm independence. The catch-up fire
// itself still happens (the run row is created); the missed middles are
// skipped, never replayed.
func TestScheduledWakeMissedFireMark(t *testing.T) {
	e := newScheduledWakeEnv(t)
	arm := e.clock.now
	key := e.schedTask(t, "nightly", dailyWakeDecl(5))

	wantFirst := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	// The server was down: the sweep runs 48h past the due instant — more
	// than one period late, so a night was missed.
	late := wantFirst.Add(48 * time.Hour)
	e.clock.advance(late.Sub(arm))
	if n := e.schedSweep(t); n != 1 {
		t.Fatalf("late fire: fired %d, want 1 (the catch-up fire still happens)", n)
	}
	var missed int
	for _, ev := range e.events(t, 0) {
		if ev.Kind == model.EventScheduledWakeMissed {
			missed++
		}
	}
	if missed != 1 {
		t.Fatalf("scheduled-wake-missed events = %d, want 1", missed)
	}
	// The catch-up fire still created its run row.
	children, _ := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{Parent: key}, 100, 0)
	if len(children.Items) != 1 {
		t.Fatalf("children = %d, want 1 (the catch-up fire creates the run row)", len(children.Items))
	}
	// The schedule jumped to the next future occurrence (the missed middles
	// were skipped, not replayed): occurrence 4, 2026-01-05 09:00.
	got, err := e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	wantNext := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	if got.Task.ScheduledWakeNextDue == nil || !got.Task.ScheduledWakeNextDue.Equal(wantNext) {
		t.Fatalf("next_due after the late fire = %v, want %v (missed middles skipped)", got.Task.ScheduledWakeNextDue, wantNext)
	}
}
