// SPDX-License-Identifier: AGPL-3.0-only

// logic_test.go — shared harness for the engine unit tests (plan §25.1,
// U1–U19). Every test runs against a fresh temp SQLite file and a fake
// clock, so the suite is deterministic and safe under -race.
package logic

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// fakeClock is the deterministic time source the engine trusts (plan §25:
// fake clock). Tests advance it explicitly to simulate TTL expiry, liveness
// decay, and task aging.
type fakeClock struct{ now time.Time }

func (f *fakeClock) Now() time.Time          { return f.now }
func (f *fakeClock) advance(d time.Duration) { f.now = f.now.Add(d) }

// env bundles a Core under test, its fake clock, and the test board key.
type env struct {
	core  *Core
	clock *fakeClock
	board string
}

// newEnv builds an isolated engine over a fresh temp DB with one board.
func newEnv(t *testing.T, wf model.Workflow) *env {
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

	e := &env{core: core, clock: clock, board: "t"}
	if _, err := core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: e.board, Name: e.board, Prefix: "T", Workflow: wf,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}
	return e
}

func (e *env) ctx() context.Context { return context.Background() }

// add creates a task (title unique per test) with optional spec tweaks.
func (e *env) add(t *testing.T, title string, mutate func(*model.TaskSpec)) *model.Task {
	t.Helper()
	spec := model.TaskSpec{Title: title, Priority: 2}
	if mutate != nil {
		mutate(&spec)
	}
	tau, err := e.core.CreateTask(e.ctx(), e.board, spec, "setup")
	if err != nil {
		t.Fatalf("create task %q: %v", title, err)
	}
	return tau
}

// holdChannel registers a held long-poll channel for an agent on the test
// board (the held-channel registry, docs/dispatcher-engagement.md §1/§4,
// LIA-755). The test world models the normal case: an agent that is
// actively working a row is connected (holding a long-poll), so the
// engagement's delivery outcome is a delivered ack, not a not-reached
// event. The registry is per (board, agent) and idempotent; the touch-
// based liveness (who, the dead-reviewer reflex) is a separate law and is
// untouched by a channel. Tests that exercise the not-reached path
// (a dead watcher) simply do not register the channel.
func (e *env) holdChannel(t *testing.T, agent string) {
	t.Helper()
	e.core.RegisterChannel(e.board, agent)
}

// holdAllChannels registers a held channel for EVERY agent on the board
// (see holdChannel). It uses the full agents table (store.ListAgents), not
// the liveness-filtered roster (WhoBoard): a dead-but-registered agent is
// still a wake target (a named reviewer, a re-pick), and the test world
// models every such agent as connected, so every engagement (named target
// or the fallback's pick) is a delivered ack, never a not-reached — the
// pre-existing attention and event pins (which assume no delivery records)
// hold unchanged. Tests that exercise the not-reached path register no
// channel for their target. Idempotent.
func (e *env) holdAllChannels(t *testing.T) {
	t.Helper()
	agents, err := store.ListAgents(e.ctx(), e.core.db)
	if err != nil {
		t.Fatalf("roster: %v", err)
	}
	for _, a := range agents {
		e.core.RegisterChannel(e.board, a.Name)
	}
}

// move is a plain MoveTask with no version check. The board's roster is
// modeled as connected (holdAllChannels), and the acting agent is too:
// the move registers its own actor, and the fallback rung may pick that
// actor, so the actor gets a channel as well — the move's delivery
// outcome is a delivered ack, never a not-reached (see holdAllChannels).
func (e *env) move(t *testing.T, key, to, note, actor string) *model.Task {
	t.Helper()
	e.holdAllChannels(t)
	e.holdChannel(t, actor)
	out, err := e.core.MoveTask(e.ctx(), e.board, key, to, note, nil, actor)
	if err != nil {
		t.Fatalf("move %s -> %s: %v", key, to, err)
	}
	return out
}

// claim performs the idempotent claim. A claim is always self-wake
// suppressed (the claimer is the new assignee), so it writes no delivery
// record; the roster is modeled as connected for any it does.
func (e *env) claim(t *testing.T, actor string) *model.ClaimResult {
	t.Helper()
	e.holdAllChannels(t)
	res, err := e.core.Claim(e.ctx(), e.board, actor, "", nil)
	if err != nil {
		t.Fatalf("claim (%s): %v", actor, err)
	}
	return res
}

// done finishes a task in the primary end status.
func (e *env) done(t *testing.T, key, note, actor string) *model.Task {
	t.Helper()
	endSt, err := e.endStatus()
	if err != nil {
		t.Fatal(err)
	}
	return e.move(t, key, endSt.Key, note, actor)
}

func (e *env) endStatus() (model.Status, error) {
	b, err := e.core.GetBoard(e.ctx(), e.board)
	if err != nil {
		return model.Status{}, err
	}
	return b.Workflow.PrimaryEnd()
}

// task reloads a task (NotFound fails the test).
func (e *env) task(t *testing.T, key string) *model.Task {
	t.Helper()
	st, err := e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	return st.Task
}

// events returns the board's events with seq > since (snapshot, no wait).
func (e *env) events(t *testing.T, since int64) []model.Event {
	t.Helper()
	page, err := e.core.WaitEvents(e.ctx(), e.board, since, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	return page.Items
}

// lastSeq is the board's current last event seq.
func (e *env) lastSeq(t *testing.T) int64 {
	t.Helper()
	page, err := e.core.WaitEvents(e.ctx(), e.board, 0, 0)
	if err != nil {
		t.Fatalf("last seq: %v", err)
	}
	return page.LastSeq
}

// code extracts the canonical error code, failing the test when err is nil
// or non-canonical.
func (e *env) code(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	ce, ok := model.As(err)
	if !ok {
		t.Fatalf("non-canonical error: %v", err)
	}
	return ce.Code
}

// qualifyReviewer registers name in the roster carrying the reviewer
// role (the LIA-441 qualification law: a reviewer must be a registered
// agent carrying the role — the patch-time law reads only registration
// and role, never liveness, so no touch is needed here).
func qualifyReviewer(t *testing.T, e *env, name string) {
	t.Helper()
	if err := store.SetAgentRoles(e.ctx(), e.core.db, name, []string{model.RoleReviewer}, e.clock.Now()); err != nil {
		t.Fatalf("qualify reviewer %s: %v", name, err)
	}
}

// mustMove returns the canonical error code of a failed move, or fails the
// test when the move unexpectedly succeeded.
func (e *env) mustMove(t *testing.T, key, to, note, actor string) string {
	t.Helper()
	_, err := e.core.MoveTask(e.ctx(), e.board, key, to, note, nil, actor)
	return e.code(t, err)
}

// Search (LIA-249): the page law, the limit clamp, cursor pagination,
// and the unknown-board precedent (an empty page, like ListTasks).

func TestSearchTasksPageLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.add(t, "alpha only", nil)
	e.add(t, "alpha beta both", nil)
	e.add(t, "needle", nil)
	e.add(t, "needle needle needle needle needle", nil)

	// Every term must match, ranked by BM25.
	page, err := e.core.SearchTasks(e.ctx(), e.board, "alpha beta", 0, 0)
	if err != nil || len(page.Items) != 1 || page.Items[0].Title != "alpha beta both" {
		t.Fatalf("AND: err=%v items=%+v, want only the both-terms row", err, page.Items)
	}
	page, err = e.core.SearchTasks(e.ctx(), e.board, "needle", 0, 0)
	if err != nil || len(page.Items) != 2 || page.Items[0].Title != "needle needle needle needle needle" {
		t.Fatalf("rank: err=%v first=%+v, want the 5x-needle task", err, page.Items)
	}
	for _, q := range []string{"", "   "} {
		page, err := e.core.SearchTasks(e.ctx(), e.board, q, 0, 0)
		if err != nil || len(page.Items) != 0 || page.NextCursor != nil {
			t.Fatalf("empty q %q: err=%v items=%d, want an empty page", q, err, len(page.Items))
		}
	}
	// Unknown board: an empty page, no error.
	page, err = e.core.SearchTasks(e.ctx(), "nope", "x", 0, 0)
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("unknown board: err=%v items=%d, want an empty page", err, len(page.Items))
	}
}

func TestSearchTasksPagination(t *testing.T) {
	e := newEnv(t, model.W1Default)
	for i := 0; i < 5; i++ {
		e.add(t, fmt.Sprintf("paged row %d", i), nil)
	}
	page, err := e.core.SearchTasks(e.ctx(), e.board, "paged", 1, 0)
	if err != nil || len(page.Items) != 1 || page.NextCursor == nil || *page.NextCursor != "1" {
		t.Fatalf("page 1: err=%v items=%d next=%v", err, len(page.Items), page.NextCursor)
	}
	page, err = e.core.SearchTasks(e.ctx(), e.board, "paged", 2, 1)
	if err != nil || len(page.Items) != 2 || page.NextCursor == nil || *page.NextCursor != "3" {
		t.Fatalf("page 2: err=%v items=%d next=%v", err, len(page.Items), page.NextCursor)
	}
	// A past-the-end cursor: an empty page, no error.
	page, err = e.core.SearchTasks(e.ctx(), e.board, "paged", 2, 4)
	if err != nil || len(page.Items) != 1 || page.NextCursor != nil {
		t.Fatalf("tail: err=%v items=%d next=%v", err, len(page.Items), page.NextCursor)
	}
	// The clamp: a huge limit caps (all 5 fit, no next).
	page, err = e.core.SearchTasks(e.ctx(), e.board, "paged", 100000, 0)
	if err != nil || len(page.Items) != 5 || page.NextCursor != nil {
		t.Fatalf("clamped: err=%v items=%d next=%v", err, len(page.Items), page.NextCursor)
	}
}
