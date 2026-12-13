// SPDX-License-Identifier: AGPL-3.0-only

// roster_hygiene_test.go — the roster hygiene laws: the name-shape law
// at the engine (a malformed name is a BAD_REQUEST naming the name, at
// every registration path, never a roster row) and the stale reading
// (a row with no touch in the window reads `stale` in who/roster — old,
// not just silent — with the board's own window when set, else the
// 30-day default; no row is ever deleted for it).
package logic

import (
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// backdate stamps an agent's liveness (global and per-board) at an old
// time — the test's way of letting a roster row age.
func backdate(t *testing.T, e *env, board, name string, ts time.Time) {
	t.Helper()
	ctx := e.ctx()
	if err := store.UpsertAgent(ctx, e.core.db, name, "", 0, ts); err != nil {
		t.Fatalf("upsert %s: %v", name, err)
	}
	if err := store.TouchAgentBoard(ctx, e.core.db, board, name, ts); err != nil {
		t.Fatalf("touch board %s/%s: %v", board, name, err)
	}
}

// ---- the name-shape law ---------------------------------------------------------

// TestTouchAgentRefusesMalformedName — the request path: a name with
// leading/trailing whitespace or a quote character is refused with
// BAD_REQUEST naming the name, and no row is written.
func TestTouchAgentRefusesMalformedName(t *testing.T) {
	e := newEnv(t, model.W1Default)
	for _, name := range []string{" pi", "pi ", "\tclaude", "claude\n", "'owner", "own\"er"} {
		err := e.core.TouchAgent(e.ctx(), e.board, name)
		if err == nil {
			t.Fatalf("TouchAgent(%q): no refusal", name)
		}
		ce, ok := model.As(err)
		if !ok || ce.Code != model.CodeBadRequest {
			t.Fatalf("TouchAgent(%q): want BAD_REQUEST, got: %v", name, err)
		}
		if !strings.Contains(ce.Message, "quote") && !strings.Contains(ce.Message, "whitespace") {
			t.Fatalf("refusal does not name the shape: %q", ce.Message)
		}
		got, err := store.GetAgent(e.ctx(), e.core.db, name)
		if err != nil {
			t.Fatalf("get agent %q: %v", name, err)
		}
		if got != nil {
			t.Fatalf("refused name %q left a roster row", name)
		}
	}
	// A clean name through the same path still registers.
	if err := e.core.TouchAgent(e.ctx(), e.board, "pi"); err != nil {
		t.Fatalf("TouchAgent(clean): %v", err)
	}
	if a, ok := findAgent(e.who(t), "pi"); !ok || a.LastSeen.IsZero() {
		t.Fatalf("clean name did not register: %+v", a)
	}
}

// TestMutationRefusesMalformedActor — the mutation path: a malformed
// actor is refused with BAD_REQUEST (the transaction rolls back — no
// row, no move, no event) instead of being upserted into the roster
// mid-transaction.
func TestMutationRefusesMalformedActor(t *testing.T) {
	e := newEnv(t, model.W1Default)
	tasks := e.add(t, "the work", nil)
	if _, err := e.core.MoveTask(e.ctx(), e.board, tasks.Key, "ready", "", nil, " pi"); err == nil {
		t.Fatal("a padded actor must be refused")
	}
	// The refusal is a client error naming the name, not an internal.
	tasks2 := e.add(t, "the work two", nil)
	_, err := e.core.MoveTask(e.ctx(), e.board, tasks2.Key, "ready", "", nil, "o'wner")
	if err == nil {
		t.Fatal("a quoted actor must be refused")
	}
	ce, ok := model.As(err)
	if !ok || ce.Code != model.CodeBadRequest {
		t.Fatalf("want BAD_REQUEST, got: %v", err)
	}
	if !strings.Contains(ce.Message, "o'wner") {
		t.Fatalf("refusal must name the offending name: %q", ce.Message)
	}
	// No roster row, and the move did not happen (rollback).
	if got, _ := store.GetAgent(e.ctx(), e.core.db, "o'wner"); got != nil {
		t.Fatal("a malformed actor left a roster row")
	}
	got, err := e.core.GetTask(e.ctx(), e.board, tasks2.Key, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.Task.Status != "backlog" {
		t.Fatalf("the refused move changed the row: %s", got.Task.Status)
	}
}

// ---- the stale reading ----------------------------------------------------------

// TestWhoStaleReading — the global who: a row with no touch in the
// 30-day default reads `stale` (the aging reading, first in the
// derivation — it subsumes dead); a recent miss reads `dead`; a live
// touch reads `idle`.
func TestWhoStaleReading(t *testing.T) {
	e := newEnv(t, model.W1Default)
	now := e.clock.Now()
	backdate(t, e, e.board, "ancient", now.Add(-40*24*time.Hour))
	backdate(t, e, e.board, "quiet", now.Add(-3*24*time.Hour))
	if err := e.core.TouchAgent(e.ctx(), e.board, "live"); err != nil {
		t.Fatalf("touch live: %v", err)
	}
	for _, a := range e.who(t) {
		switch a.Name {
		case "ancient":
			if a.State != AgentStateStale {
				t.Fatalf("40-day-old row: state = %q, want stale", a.State)
			}
		case "quiet":
			if a.State != AgentStateDead {
				t.Fatalf("3-day-old row: state = %q, want dead (not stale)", a.State)
			}
		case "live":
			if a.State != AgentStateIdle {
				t.Fatalf("live row: state = %q, want idle", a.State)
			}
		}
	}
}

// TestWhoBoardStaleWindowOverride — the board's own window: with the
// board set to 1 day, a 3-day-old per-board touch reads `stale` (where
// the 30-day default reads it `dead`); the override is the per-board
// pattern (board > default), read live.
func TestWhoBoardStaleWindowOverride(t *testing.T) {
	e := newEnv(t, model.W1Default)
	now := e.clock.Now()
	backdate(t, e, e.board, "dormant", now.Add(-3*24*time.Hour))

	// Default window (30 days): the 3-day-old touch is dead, not stale.
	if a, ok := findAgent(e.whoBoard(t, e.board), "dormant"); !ok || a.State != AgentStateDead {
		t.Fatalf("default window: want dead, got: %+v", a)
	}

	// The board's own window (1 day): the same row reads stale.
	if _, err := e.core.SetStaleWindow(e.ctx(), e.board, 24*60*60, "op", model.CallerOperator); err != nil {
		t.Fatalf("set stale window: %v", err)
	}
	if a, ok := findAgent(e.whoBoard(t, e.board), "dormant"); !ok || a.State != AgentStateStale {
		t.Fatalf("1-day window: want stale, got: %+v", a)
	}
}

// TestRosterStaleFlag — the page's roster view carries the same reading
// as the who box (the two views never disagree): the stale flag is set
// on a 40-day-old row (default window) and on a 3-day-old row once the
// board's window is 1 day.
func TestRosterStaleFlag(t *testing.T) {
	e := newEnv(t, model.W1Default)
	now := e.clock.Now()
	backdate(t, e, e.board, "ancient", now.Add(-40*24*time.Hour))
	backdate(t, e, e.board, "dormant", now.Add(-3*24*time.Hour))

	roster, err := e.core.Roster(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("roster: %v", err)
	}
	var ancient, dormant *model.RosterItem
	for i := range roster {
		switch roster[i].Name {
		case "ancient":
			ancient = &roster[i]
		case "dormant":
			dormant = &roster[i]
		}
	}
	if ancient == nil || dormant == nil {
		t.Fatalf("roster missing rows: %+v", roster)
	}
	if !ancient.Stale {
		t.Fatal("40-day-old row: the roster stale flag is not set (default window)")
	}
	if dormant.Stale {
		t.Fatal("3-day-old row: stale under the 30-day default (want dead-only)")
	}
	if ancient.Alive {
		t.Fatal("a stale row reads alive")
	}

	// The board's own window (1 day) ages the 3-day-old row too.
	if _, err := e.core.SetStaleWindow(e.ctx(), e.board, 24*60*60, "op", model.CallerOperator); err != nil {
		t.Fatalf("set stale window: %v", err)
	}
	roster, err = e.core.Roster(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("roster: %v", err)
	}
	for i := range roster {
		if roster[i].Name == "dormant" && !roster[i].Stale {
			t.Fatal("1-day window: the 3-day-old row must read stale in the roster")
		}
	}
}

// ---- the setter -----------------------------------------------------------------

// TestSetStaleWindow — the operator-class law: the agent class is
// refused (FORBIDDEN, no write); the operator class writes live (the
// board read carries the window; 0 clears it back to the default); a
// negative value is a client error.
func TestSetStaleWindow(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()

	// The agent class is refused before any write.
	_, err := e.core.SetStaleWindow(ctx, e.board, 86400, "worker", model.CallerAgent)
	if err == nil {
		t.Fatal("the agent class must be refused")
	}
	ce, ok := model.As(err)
	if !ok || ce.Code != model.CodeForbidden {
		t.Fatalf("want FORBIDDEN, got: %v", err)
	}
	b, err := e.core.GetBoard(ctx, e.board)
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	if b.StaleWindow != 0 {
		t.Fatalf("the refused write left a window: %d", b.StaleWindow)
	}

	// A negative value is a client error.
	_, err = e.core.SetStaleWindow(ctx, e.board, -5, "op", model.CallerOperator)
	if err == nil {
		t.Fatal("a negative window must be refused")
	}
	if ce, ok := model.As(err); !ok || ce.Code != model.CodeBadRequest {
		t.Fatalf("want BAD_REQUEST, got: %v", err)
	}

	// The operator write is live: the board read carries the window.
	if _, err := e.core.SetStaleWindow(ctx, e.board, 86400, "op", model.CallerOperator); err != nil {
		t.Fatalf("operator write: %v", err)
	}
	b, err = e.core.GetBoard(ctx, e.board)
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	if b.StaleWindow != 86400 {
		t.Fatalf("window after write = %d, want 86400", b.StaleWindow)
	}

	// 0 clears it back to the inheritance (the JSON omits it).
	if _, err := e.core.SetStaleWindow(ctx, e.board, 0, "op", model.CallerOperator); err != nil {
		t.Fatalf("clear: %v", err)
	}
	b, err = e.core.GetBoard(ctx, e.board)
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	if b.StaleWindow != 0 {
		t.Fatalf("window after clear = %d, want 0", b.StaleWindow)
	}

	// The write leaves the board-level event in the log.
	events, err := store.ListEvents(ctx, e.core.db, e.board, 0, 100)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	n := 0
	for _, ev := range events {
		if ev.Kind == string(model.EventStaleWindowSet) {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("stale-window-set events = %d, want 2 (the two operator writes)", n)
	}
}

// TestStaleWindowDoesNotDelete — the law's negative: the reading never
// prunes. A stale row stays in the roster (and in who) indefinitely —
// the operator deletes, the engine only reads.
func TestStaleWindowDoesNotDelete(t *testing.T) {
	e := newEnv(t, model.W1Default)
	now := e.clock.Now()
	backdate(t, e, e.board, "ancient", now.Add(-40*24*time.Hour))
	e.clock.advance(7 * 24 * time.Hour) // a week of further silence

	// The reading never prunes: after a week of further silence the row
	// is still in the roster (and in who) — the operator deletes, the
	// engine only reads.
	if a, ok := findAgent(e.who(t), "ancient"); !ok || a.State != AgentStateStale {
		t.Fatalf("the stale row must remain, reading stale: %+v", a)
	}
	roster, err := e.core.Roster(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("roster: %v", err)
	}
	found := false
	for i := range roster {
		if roster[i].Name == "ancient" {
			found = true
			if !roster[i].Stale {
				t.Fatalf("the stale row must keep reading stale: %+v", roster[i])
			}
		}
	}
	if !found {
		t.Fatalf("the stale row must remain in the roster: %+v", roster)
	}
}
