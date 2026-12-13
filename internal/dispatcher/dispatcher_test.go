// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// dispatcher_test.go — the rule-engine unit matrix (plan M6 §5, D1 gate):
// each rule fires/suppresses under its event × state cases, driven
// directly (handleEvent / tick) against a fake board with a fake clock.
// The long-poll loop and cursor resume are covered by the Run-based tests
// below the same file; the full wire is covered by integration_test.go.
package dispatcher

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/dispatcher/channels"
	"github.com/Greg-GB/liaisely/internal/model"
)

// ---- fake board ------------------------------------------------------------------

// FakeBoard is an in-memory Board for unit tests. Its WaitEvents polls
// (5 ms) instead of blocking, which is all a Run-based test needs from it.
type FakeBoard struct {
	mu       sync.Mutex
	boardKey string
	wf       model.Workflow
	agents   []model.Agent
	// boardAgents holds the per-board rosters (M11, LIA-129): WhoBoard
	// answers from it, so a test can make an agent alive on one board and
	// not another (the cross-board refusal fixture).
	boardAgents map[string][]model.Agent
	tasks       map[string]model.Task
	comments    map[string][]model.Comment
	events      []model.Event
	seq         int64
	commentSeq  int64
	// addCommentErr, when set, makes AddComment fail (layer-1 failure
	// path).
	addCommentErr error
	// listCommentsErr / waitEventsErr, when set, make those reads fail
	// (the E4 degraded-fetch paths: the Resume section drops, never the
	// wake).
	listCommentsErr error
	waitEventsErr   error
	// waitEventsErrOnce fails the next WaitEvents call exactly once,
	// then clears itself (a transport blip). Mutex-guarded: set from
	// the test goroutine while the Run loop is polling.
	waitEventsErrOnce error
	// waitEventsErrOnceConsumed is set when the armed blip fires (the
	// loop has entered its backoff) — the test-side signal that makes
	// "the blip is consumed" waitable instead of a sleep guess.
	waitEventsErrOnceConsumed bool
	// gateKey, when set, gates AddComment: after the comment is appended
	// (the visible effect), the call blocks until releaseGate or the
	// run ctx is done — the deterministic shutdown-mid-event window
	// (TestCursorResume_ShutdownMidEvent).
	gateKey      string
	gateVisible  chan struct{}
	gateRelease  chan struct{}
	gateClosed   bool
	gateReleased bool
}

// Compile-time proof the fake covers the contract.
var _ Board = (*FakeBoard)(nil)

func newFakeBoard(t *testing.T) *FakeBoard {
	t.Helper()
	return &FakeBoard{
		boardKey:    "d1",
		wf:          model.W1Default,
		boardAgents: map[string][]model.Agent{},
		tasks:       map[string]model.Task{},
		comments:    map[string][]model.Comment{},
	}
}

func (f *FakeBoard) Who(ctx context.Context) ([]model.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.Agent(nil), f.agents...), nil
}

// WhoBoard is the board-scoped roster (M11, LIA-129): the agents that
// have touched THIS board, with liveness per board. A board with no
// roster entry is unknown — NOT_FOUND, matching the real surface.
func (f *FakeBoard) WhoBoard(ctx context.Context, board string) ([]model.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rows, ok := f.boardAgents[board]
	if !ok {
		return nil, model.NotFound("board " + board)
	}
	return append([]model.Agent(nil), rows...), nil
}

func (f *FakeBoard) ListBoards(ctx context.Context) ([]model.Board, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	wf := f.wf
	return []model.Board{{Key: f.boardKey, Name: f.boardKey, KeyPrefix: "LIA", Workflow: &wf}}, nil
}

func (f *FakeBoard) GetBoard(ctx context.Context, key string) (*model.Board, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if key != f.boardKey {
		return nil, model.NotFound("board " + key)
	}
	wf := f.wf
	return &model.Board{Key: f.boardKey, Name: f.boardKey, KeyPrefix: "LIA", Workflow: &wf}, nil
}

func (f *FakeBoard) WaitEvents(ctx context.Context, board string, since int64, timeout time.Duration) (*model.EventsPage, error) {
	if f.waitEventsErr != nil {
		return nil, f.waitEventsErr
	}
	return f.wait(ctx, board, since, timeout)
}

func (f *FakeBoard) WaitEventsAll(ctx context.Context, since int64, timeout time.Duration) (*model.EventsPage, error) {
	return f.wait(ctx, "", since, timeout)
}

// setWaitEventsErrOnce arms a one-shot wait failure (a transport blip):
// the next WaitEvents call fails, then the arm clears itself.
func (f *FakeBoard) setWaitEventsErrOnce(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waitEventsErrOnce = err
	f.waitEventsErrOnceConsumed = false
}

// blipConsumed reports whether the armed one-shot wait failure has
// fired (the Run loop is in its backoff).
func (f *FakeBoard) blipConsumed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.waitEventsErrOnceConsumed
}

func (f *FakeBoard) wait(ctx context.Context, board string, since int64, timeout time.Duration) (*model.EventsPage, error) {
	f.mu.Lock()
	if err := f.waitEventsErrOnce; err != nil {
		f.waitEventsErrOnce = nil
		f.waitEventsErrOnceConsumed = true
		f.mu.Unlock()
		return nil, err
	}
	f.mu.Unlock()
	deadline := time.Now().Add(timeout)
	for {
		f.mu.Lock()
		items := f.eventsAfterLocked(since, board)
		last := f.seq
		f.mu.Unlock()
		if len(items) > 0 {
			return &model.EventsPage{Items: items, LastSeq: last}, nil
		}
		if timeout <= 0 || time.Now().After(deadline) {
			return &model.EventsPage{Items: nil, LastSeq: last}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (f *FakeBoard) eventsAfterLocked(since int64, board string) []model.Event {
	var out []model.Event
	for _, ev := range f.events {
		if ev.Seq > since && (board == "" || ev.Board == board) {
			out = append(out, ev)
		}
	}
	return out
}

func (f *FakeBoard) ListTasks(ctx context.Context, board string, flt model.TaskFilter, limit, cursor int) (*model.Page[model.Task], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var items []model.Task
	for _, t := range f.tasks {
		if t.Board != board {
			continue
		}
		if flt.Status != "" && t.Status != flt.Status {
			continue
		}
		if flt.Assignee != "" && t.Assignee != flt.Assignee {
			continue
		}
		if flt.Reviewer != "" && t.Reviewer != flt.Reviewer {
			continue
		}
		items = append(items, t)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return &model.Page[model.Task]{Items: items}, nil
}

func (f *FakeBoard) GetTask(ctx context.Context, board, key, actor string) (*model.TaskState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[key]
	if !ok || t.Board != board {
		return nil, model.NotFound("task " + key)
	}
	return &model.TaskState{Task: &t}, nil
}

func (f *FakeBoard) ListComments(ctx context.Context, board, key string, limit, cursor int) (*model.Page[model.Comment], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listCommentsErr != nil {
		return nil, f.listCommentsErr
	}
	all := f.comments[key]
	out := make([]model.Comment, 0, len(all))
	for i := len(all) - 1; i >= 0; i-- { // newest first (the board's order)
		out = append(out, all[i])
	}
	if cursor > len(out) {
		cursor = len(out)
	}
	end := cursor + limit
	if limit <= 0 || end > len(out) {
		end = len(out)
	}
	return &model.Page[model.Comment]{Items: out[cursor:end]}, nil
}

func (f *FakeBoard) AddComment(ctx context.Context, board, key, body, at, actor string) (*model.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addCommentErr != nil {
		return nil, f.addCommentErr
	}
	f.commentSeq++
	var atP *string
	if at != "" {
		v := at
		atP = &v
	}
	c := model.Comment{ID: f.commentSeq, Task: key, Author: actor, Body: body, At: atP, CreatedAt: time.Now()}
	f.comments[key] = append(f.comments[key], c)
	if key == f.gateKey {
		// The board-side effect is visible (the comment is appended);
		// hold the dispatcher in the window between the visible effect
		// and its cursor commit, until the test releases the gate or
		// the run ctx is done (a canceled transport). A replayed call
		// (the unfixed run-2) finds the release already closed and
		// falls straight through.
		if !f.gateClosed {
			f.gateClosed = true
			close(f.gateVisible)
		}
		select {
		case <-f.gateRelease:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &c, nil
}

// ---- fake board helpers (test-side mutation) -------------------------------------

// setAgents sets the GLOBAL roster and, on the fixture's single board,
// that board's roster too (the single-board default: every agent has
// touched it). Tests that need per-board liveness use setBoardAgents.
func (f *FakeBoard) setAgents(agents ...model.Agent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.agents = agents
	f.boardAgents[f.boardKey] = agents
}

// setBoardAgents sets ONE board's roster (M11, LIA-129): who has touched
// that board and is live on it. Works for any board, including the
// fixture's primary (to override what setAgents seeded).
func (f *FakeBoard) setBoardAgents(board string, agents ...model.Agent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boardAgents[board] = agents
}

// setGate arms the AddComment gate on key (see
// TestCursorResume_ShutdownMidEvent): the gated comment is visible at
// the append, then AddComment holds until releaseGate or ctx done.
func (f *FakeBoard) setGate(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gateKey = key
	f.gateVisible = make(chan struct{})
	f.gateRelease = make(chan struct{})
}

// visible is closed when the gated comment is visible board-side.
func (f *FakeBoard) visible() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gateVisible
}

// releaseGate lets a held AddComment return.
func (f *FakeBoard) releaseGate() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gateRelease != nil && !f.gateReleased {
		f.gateReleased = true
		close(f.gateRelease)
	}
}

func agent(name string, alive bool, held *string) model.Agent {
	return model.Agent{Name: name, Alive: alive, LastSeen: time.Now(), HeldTask: held}
}

// agentCaps is agent with a capability set (plan M7 D0).
func agentCaps(name string, alive bool, held *string, caps ...string) model.Agent {
	return model.Agent{Name: name, Alive: alive, LastSeen: time.Now(), HeldTask: held, Capabilities: caps}
}

// AddTaskLabelled is AddTask with labels (plan M7 D0: capability routing).
func (f *FakeBoard) AddTaskLabelled(key, status, assignee, reviewer string, labels []string) *model.Task {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := model.Task{ID: int64(len(f.tasks) + 1), Key: key, Board: f.boardKey, Title: key, Status: status, Assignee: assignee, Reviewer: reviewer, Labels: labels}
	f.tasks[key] = t
	return &t
}

// SetTaskFields mutates one task row under the lock (test-side fixture
// setup: title, description, blocked_by, labels).
func (f *FakeBoard) SetTaskFields(key string, fn func(*model.Task)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.tasks[key]
	fn(&t)
	f.tasks[key] = t
}

func (f *FakeBoard) AddTask(key, status, assignee, reviewer string) *model.Task {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := model.Task{ID: int64(len(f.tasks) + 1), Key: key, Board: f.boardKey, Title: key, Status: status, Assignee: assignee, Reviewer: reviewer}
	f.tasks[key] = t
	return &t
}

// Move moves a task to a status (engine-side event shape) and returns the
// task-moved event.
func (f *FakeBoard) Move(key, to string) model.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.tasks[key]
	ev := f.emitLocked(key, "agent", map[string]any{"from": t.Status, "to": to})
	t.Status = to
	f.tasks[key] = t
	return ev
}

// EmitReflex emits a board-reflex move (actor "board", reflex "board") —
// the blocker-release shape (logic/reflex.go).
func (f *FakeBoard) EmitReflex(key, from, to string) model.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	ev := f.emitLocked(key, "board", map[string]any{"from": from, "to": to, "reflex": "board"})
	t := f.tasks[key]
	t.Status = to
	f.tasks[key] = t
	return ev
}

// EmitBoardEvent emits a non-task event (cursor-history seeding).
func (f *FakeBoard) EmitBoardEvent(kind model.EventKind) model.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.emitLocked("", "system", map[string]any{})
}

func (f *FakeBoard) emitLocked(key, actor string, data map[string]any) model.Event {
	return f.emitKindLocked(key, actor, model.EventTaskMoved, data)
}

func (f *FakeBoard) emitKindLocked(key, actor string, kind model.EventKind, data map[string]any) model.Event {
	f.seq++
	var taskP *string
	if key != "" {
		v := key
		taskP = &v
	}
	ev := model.Event{Seq: f.seq, At: time.Now(), Board: f.boardKey, Task: taskP, Kind: kind, Actor: actor, Data: data}
	if key == "" {
		ev.Kind = model.EventBoardCreated
	}
	f.events = append(f.events, ev)
	return ev
}

// EmitCreated emits a task-created event (engine shape: the
// {task, title, priority} payload — logic/task.go; no labels, which is
// why T1 reads the task row fresh).
func (f *FakeBoard) EmitCreated(key, title string, priority int) model.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.emitKindLocked(key, "agent", model.EventTaskCreated,
		map[string]any{"task": key, "title": title, "priority": priority})
}

// EmitPatched emits a task-patched event (engine shape:
// {"fields": {...}} — logic/patch.go).
func (f *FakeBoard) EmitPatched(key string, fields map[string]any) model.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.emitKindLocked(key, "agent", model.EventTaskPatched,
		map[string]any{"fields": fields})
}

// SetLabels replaces a task's labels (test-side mutation, no event) so a
// relabel triage can be verified against the NEW set.
func (f *FakeBoard) SetLabels(key string, labels []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.tasks[key]
	t.Labels = labels
	f.tasks[key] = t
}

// Reply simulates a human/agent reply on a task (for R5).
func (f *FakeBoard) Reply(key, author string) model.Comment {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commentSeq++
	c := model.Comment{ID: f.commentSeq, Task: key, Author: author, Body: "replied", CreatedAt: time.Now()}
	f.comments[key] = append(f.comments[key], c)
	return c
}

// dispatchComments returns the comments posted by the dispatcher on task.
func (f *FakeBoard) dispatchComments(key string) []model.Comment {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.Comment
	for _, c := range f.comments[key] {
		if c.Author == Identity {
			out = append(out, c)
		}
	}
	return out
}

// allComments returns every comment on task (all authors).
func (f *FakeBoard) allComments(key string) []model.Comment {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.Comment(nil), f.comments[key]...)
}

// ---- harness -----------------------------------------------------------------------

// harness is a dispatcher on a fake board with a controllable clock.
type harness struct {
	t   *testing.T
	d   *Dispatcher
	st  *State
	fb  *FakeBoard
	now time.Time
}

// newHarness builds the harness. cfg zero fields take plan defaults; tests
// pass the knobs they exercise (caps, cooldowns, channels). Board defaults
// to the fake board's key so the tick's scopedBoards lookup resolves.
func newHarness(t *testing.T, cfg Config) *harness {
	t.Helper()
	if cfg.Board == "" {
		cfg.Board = "d1"
	}
	fb := newFakeBoard(t)
	st, err := Open(t.TempDir() + "/d.db")
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	d := New(fb, st, cfg)
	h := &harness{t: t, d: d, st: st, fb: fb, now: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)}
	// The dispatcher's clock reads the harness field, so advance() moves it.
	h.d.now = func() time.Time { return h.now }
	return h
}

func (h *harness) advance(dur time.Duration) { h.now = h.now.Add(dur) }

func (h *harness) deliver(ev model.Event) { h.d.handleEvent(context.Background(), ev) }

func (h *harness) tick() { h.d.tick(context.Background()) }

// deliveriesWith returns the delivery rows matching rule+status.
func (h *harness) deliveriesWith(rule, status string) []Delivery {
	all, err := h.st.ListDeliveries(context.Background(), 0)
	if err != nil {
		h.t.Fatalf("list deliveries: %v", err)
	}
	var out []Delivery
	for _, d := range all {
		if d.Rule == rule && d.Status == status {
			out = append(out, d)
		}
	}
	return out
}

func (h *harness) expectDelivery(t *testing.T, rule, status, detailSub string) Delivery {
	t.Helper()
	rows := h.deliveriesWith(rule, status)
	for _, r := range rows {
		if detailSub == "" || contains(r.Detail, detailSub) {
			return r
		}
	}
	t.Fatalf("no %s/%s delivery (detail %q); rows: %+v", rule, status, detailSub, rows)
	return Delivery{}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

// ---- R1: review-requested ---------------------------------------------------------

// R1 fires on a move into review and pings the reviewer.
func TestR1_MovesToReviewPingsReviewer(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(agent("hermes", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "opencode", "hermes")

	h.deliver(h.fb.Move("LIA-1", "review"))

	comments := h.fb.dispatchComments("LIA-1")
	if len(comments) != 1 {
		t.Fatalf("dispatcher comments = %d, want 1: %+v", len(comments), comments)
	}
	c := comments[0]
	if c.At == nil || *c.At != "hermes" {
		t.Fatalf("mention target = %v, want hermes", c.At)
	}
	if !contains(c.Body, "review-requested") || !contains(c.Body, "LIA-1") {
		t.Fatalf("body missing rule/task: %q", c.Body)
	}
	// review_since set, pending mention tracked.
	if _, ok := h.st.ReviewSince(context.Background(), "d1", "LIA-1"); !ok {
		t.Fatalf("review_since not set")
	}
	pend, _ := h.st.ListPending(context.Background())
	if len(pend) != 1 || pend[0].Agent != "hermes" || pend[0].Attempts != 0 {
		t.Fatalf("pending = %+v, want one hermes mention at attempts 0", pend)
	}
	// delivery log: layer 1 delivered, layer 2 suppressed (no channel).
	h.expectDelivery(t, RuleReviewRequested, Delivered, "comment")
	h.expectDelivery(t, RuleReviewRequested, Suppressed, reasonNoChannel)
}

// R1 with no reviewer: suppressed with the reason, nothing posted.
func TestR1_NoReviewerSuppresses(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(agent("hermes", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "opencode", "")

	h.deliver(h.fb.Move("LIA-1", "review"))

	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("comments = %d, want 0", got)
	}
	h.expectDelivery(t, RuleReviewRequested, Suppressed, reasonNoReviewer)
}

// R1 is idempotent under replay: the same event twice fires once.
func TestR1_ReplayIsIdempotent(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(agent("hermes", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "opencode", "hermes")

	ev := h.fb.Move("LIA-1", "review")
	h.deliver(ev)
	h.deliver(ev) // replay

	if got := len(h.fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments = %d, want 1 (replay must not double-fire)", got)
	}
}

// R1 re-arms on re-entry: review → active → review fires again.
func TestR1_LeaveAndReenter(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(agent("hermes", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "opencode", "hermes")

	h.deliver(h.fb.Move("LIA-1", "review"))      // ping 1
	h.deliver(h.fb.Move("LIA-1", "in_progress")) // reject: no ping, clock cleared
	if got := len(h.fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments after reject = %d, want 1", got)
	}
	if _, ok := h.st.ReviewSince(context.Background(), "d1", "LIA-1"); ok {
		t.Fatalf("review_since not cleared on leaving review")
	}
	h.advance(61 * time.Second)             // out of the per-agent rate-cap window
	h.deliver(h.fb.Move("LIA-1", "review")) // ping 2 (new cycle)
	if got := len(h.fb.dispatchComments("LIA-1")); got != 2 {
		t.Fatalf("comments after re-entry = %d, want 2", got)
	}
}

// ---- R2: review-stale ----------------------------------------------------------------

// R2 re-pings an alive reviewer once the review ages past ReviewStale,
// then holds at the cooldown.
func TestR2_StaleReviewPingsWithCooldown(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(agent("hermes", true, nil), agent("opencode", true, nil))
	h.fb.AddTask("LIA-1", "review", "opencode", "hermes")
	if err := h.st.SetReviewSince(context.Background(), "d1", "LIA-1", h.now.Add(-11*time.Minute)); err != nil {
		t.Fatal(err)
	}

	h.tick() // age 11m > 10m → ping
	if got := len(h.fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments = %d, want 1", got)
	}
	last := h.fb.allComments("LIA-1")[len(h.fb.allComments("LIA-1"))-1]
	if !contains(last.Body, "review-stale") {
		t.Fatalf("body missing rule: %q", last.Body)
	}

	h.advance(30 * time.Second)
	h.tick() // age 11m30s, still in 5m cooldown → suppressed
	if got := len(h.fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments = %d, want 1 (cooldown)", got)
	}
	h.expectDelivery(t, RuleReviewStale, Suppressed, reasonCooldown)

	h.advance(6 * time.Minute)
	h.tick() // cooldown elapsed → re-ping
	if got := len(h.fb.dispatchComments("LIA-1")); got != 2 {
		t.Fatalf("comments = %d, want 2", got)
	}
}

// R2 stays quiet while the review is young.
func TestR2_YoungReviewStaysQuiet(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(agent("hermes", true, nil))
	h.fb.AddTask("LIA-1", "review", "opencode", "hermes")
	if err := h.st.SetReviewSince(context.Background(), "d1", "LIA-1", h.now.Add(-4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	h.tick()
	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("comments = %d, want 0 (review is 4m old)", got)
	}
}

// ---- R3: review-orphaned ---------------------------------------------------------------

// R3 escalates to every alive agent that is neither the (dead) reviewer
// nor the assignee.
func TestR3_OrphanedEscalates(t *testing.T) {
	h := newHarness(t, Config{})
	hold := "LIA-1"
	h.fb.setAgents(
		agent("hermes", false, nil),    // the dead reviewer
		agent("opencode", true, &hold), // the assignee (excluded)
		agent("bob", true, nil),        // the escalation target
	)
	h.fb.AddTask("LIA-1", "review", "opencode", "hermes")
	if err := h.st.SetReviewSince(context.Background(), "d1", "LIA-1", h.now.Add(-11*time.Minute)); err != nil {
		t.Fatal(err)
	}

	h.tick()

	comments := h.fb.dispatchComments("LIA-1")
	if len(comments) != 1 {
		t.Fatalf("comments = %d, want 1 (only bob eligible)", len(comments))
	}
	if comments[0].At == nil || *comments[0].At != "bob" {
		t.Fatalf("target = %v, want bob", comments[0].At)
	}
	if !contains(comments[0].Body, "review-orphaned") {
		t.Fatalf("body missing rule: %q", comments[0].Body)
	}
	// cooldown holds the second tick.
	h.tick()
	if got := len(h.fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments = %d, want 1 (R3 cooldown 30m)", got)
	}
	h.expectDelivery(t, RuleReviewOrphaned, Suppressed, reasonCooldown)
}

// R3 with nobody left to escalate to: suppressed, nothing posted.
func TestR3_NoTargets(t *testing.T) {
	h := newHarness(t, Config{})
	hold := "LIA-1"
	h.fb.setAgents(agent("hermes", false, nil), agent("opencode", true, &hold))
	h.fb.AddTask("LIA-1", "review", "opencode", "hermes")
	if err := h.st.SetReviewSince(context.Background(), "d1", "LIA-1", h.now.Add(-11*time.Minute)); err != nil {
		t.Fatal(err)
	}

	h.tick()

	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("comments = %d, want 0", got)
	}
	h.expectDelivery(t, RuleReviewOrphaned, Suppressed, reasonNoAgent)
}

// ---- R4: work-ready ---------------------------------------------------------------------

// R4 wakes idle agents round-robin; the pointer wraps.
func TestR4_RoundRobinIdleAgents(t *testing.T) {
	h := newHarness(t, Config{AgentCap: 10, AgentCapWindow: time.Minute}) // cap out of the way
	h.fb.setAgents(agent("a1", true, nil), agent("a2", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.fb.AddTask("LIA-2", "in_progress", "", "")
	h.fb.AddTask("LIA-3", "in_progress", "", "")

	targets := []string{}
	for _, key := range []string{"LIA-1", "LIA-2", "LIA-3"} {
		h.deliver(h.fb.Move(key, "ready"))
		c := h.fb.dispatchComments(key)
		if len(c) != 1 {
			t.Fatalf("%s: comments = %d, want 1", key, len(c))
		}
		targets = append(targets, *c[0].At)
	}
	want := []string{"a1", "a2", "a1"}
	for i := range want {
		if targets[i] != want[i] {
			t.Fatalf("targets = %v, want %v", targets, want)
		}
	}
}

// R4 ignores the assignee and the dead: only alive, idle agents.
func TestR4_OnlyAliveIdleAgents(t *testing.T) {
	h := newHarness(t, Config{})
	hold := "OTHER"
	h.fb.setAgents(
		agent("busy", true, &hold), // holding a task
		agent("dead", false, nil),  // not alive
		agent("idle", true, nil),   // the only target
	)
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.deliver(h.fb.Move("LIA-1", "ready"))
	c := h.fb.dispatchComments("LIA-1")
	if len(c) != 1 || c[0].At == nil || *c[0].At != "idle" {
		t.Fatalf("comments = %+v, want one at idle", c)
	}
}

// R4 with nobody idle: suppressed, nothing posted.
func TestR4_NoIdleAgents(t *testing.T) {
	h := newHarness(t, Config{})
	hold := "OTHER"
	h.fb.setAgents(agent("busy", true, &hold))
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.deliver(h.fb.Move("LIA-1", "ready"))
	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("comments = %d, want 0", got)
	}
	h.expectDelivery(t, RuleWorkReady, Suppressed, reasonNoIdleAgent)
}

// R4's target set is the board's OWN roster (M11, LIA-129): a wake on
// d1 routes to d1's live agents only. An agent alive elsewhere — x,
// whose touches are all on d2 — is never woken for d1's work, even
// though the global roster shows it alive (pre-LIA-129, R4 read the
// global Who and would have woken x). The positive: an agent live ON
// d1 is woken, with x still outside the set.
func TestR4_CrossBoardRefusal(t *testing.T) {
	h := newHarness(t, Config{})
	// x has touched d2 only: live on d2 and in the global roster (the
	// global touch), but not in d1's roster — it has never touched d1.
	h.fb.setAgents(agent("x", true, nil)) // global: x alive
	h.fb.setBoardAgents("d2", agent("x", true, nil))
	h.fb.setBoardAgents("d1") // d1's roster: empty of x

	// The refusal: d1's work enters ready while d1 has no idle agent.
	// x — globally alive and idle — must not be woken for it.
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.deliver(h.fb.Move("LIA-1", "ready"))
	if got := h.fb.dispatchComments("LIA-1"); len(got) != 0 {
		t.Fatalf("comments = %+v, want 0 (x is not in d1's roster)", got)
	}
	h.expectDelivery(t, RuleWorkReady, Suppressed, reasonNoIdleAgent)

	// The positive: y has touched d1 and is idle there. d1's work now
	// wakes y — and the refusal stands: one wake, at y, never x.
	h.fb.setBoardAgents("d1", agent("y", true, nil))
	h.fb.AddTask("LIA-2", "in_progress", "", "")
	h.deliver(h.fb.Move("LIA-2", "ready"))
	c := h.fb.dispatchComments("LIA-2")
	if len(c) != 1 || c[0].At == nil || *c[0].At != "y" {
		t.Fatalf("comments = %+v, want one at y", c)
	}
}

// R4 treats the board reflex (blocker release) exactly like any entry
// into ready.
func TestR4_ReflexMove(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(agent("opencode", true, nil))
	h.fb.AddTask("LIA-2", "backlog", "", "")

	h.deliver(h.fb.EmitReflex("LIA-2", "backlog", "ready"))

	c := h.fb.dispatchComments("LIA-2")
	if len(c) != 1 || c[0].At == nil || *c[0].At != "opencode" {
		t.Fatalf("reflex comments = %+v, want one at opencode", c)
	}
	if !contains(c[0].Body, "work-ready") {
		t.Fatalf("body missing rule: %q", c[0].Body)
	}
}

// ---- R4 capability routing (plan M7 §4.1, D0) -----------------------------------------

// R4 capability routing wakes only the agent whose capabilities intersect
// the task labels, and records the policy in the delivery log. The RR
// pointer state carries across tasks, which the expected sequence asserts.
func TestR4_CapabilityRouting(t *testing.T) {
	h := newHarness(t, Config{Routing: RouteCapability, AgentCap: 10, AgentCapWindow: time.Minute})
	h.fb.setAgents(
		agentCaps("opencode", true, nil, "go"),
		agentCaps("hermes", true, nil, "verify"),
		agent("tri", true, nil), // no capabilities
	)
	h.fb.AddTaskLabelled("LIA-1", "in_progress", "", "", []string{"go"})
	h.fb.AddTaskLabelled("LIA-2", "in_progress", "", "", []string{"verify"})
	h.fb.AddTaskLabelled("LIA-3", "in_progress", "", "", []string{"rust"}) // no intersection

	var targets []string
	for _, key := range []string{"LIA-1", "LIA-2", "LIA-3"} {
		h.deliver(h.fb.Move(key, "ready"))
		c := h.fb.dispatchComments(key)
		if len(c) != 1 {
			t.Fatalf("%s: comments = %d, want 1: %+v", key, len(c), c)
		}
		targets = append(targets, *c[0].At)
	}
	// LIA-1: candidates [opencode] → opencode (route=capability, pointer 0→1)
	// LIA-2: candidates [hermes] → hermes (route=capability, pointer 1→2)
	// LIA-3: no intersection → all idle [hermes, opencode, tri], pick 2%3=2 → tri
	want := []string{"opencode", "hermes", "tri"}
	if len(targets) != len(want) {
		t.Fatalf("targets = %v, want %v", targets, want)
	}
	for i := range want {
		if targets[i] != want[i] {
			t.Fatalf("targets = %v, want %v", targets, want)
		}
	}
	// The policy is auditable in the delivery log.
	h.expectDelivery(t, RuleWorkReady, Delivered, "route=capability") // LIA-1
	got := h.deliveriesWith(RuleWorkReady, Delivered)
	if len(got) != 3 {
		t.Fatalf("work-ready deliveries = %d, want 3", len(got))
	}
	rrRows := 0
	for _, r := range got {
		if !contains(r.Detail, "route=capability") {
			if !contains(r.Detail, "route=rr") {
				t.Fatalf("delivery %s missing route detail: %q", r.Task, r.Detail)
			}
			rrRows++
		}
	}
	if rrRows != 1 {
		t.Fatalf("route=rr deliveries = %d, want 1 (only LIA-3)", rrRows)
	}
}

// RR byte-identity (plan M7 §2.5): with no capabilities anywhere, the
// default capability policy selects byte-identically to M6's round-robin —
// same target sequence over the same event script.
func TestR4_NoCaps_RRByteIdentity(t *testing.T) {
	h := newHarness(t, Config{AgentCap: 10, AgentCapWindow: time.Minute}) // default routing
	h.fb.setAgents(agent("a1", true, nil), agent("a2", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.fb.AddTask("LIA-2", "in_progress", "", "")
	h.fb.AddTask("LIA-3", "in_progress", "", "")

	var targets []string
	for _, key := range []string{"LIA-1", "LIA-2", "LIA-3"} {
		h.deliver(h.fb.Move(key, "ready"))
		c := h.fb.dispatchComments(key)
		if len(c) != 1 {
			t.Fatalf("%s: comments = %d, want 1", key, len(c))
		}
		targets = append(targets, *c[0].At)
	}
	// M6's sequence (TestR4_RoundRobinIdleAgents), unchanged.
	want := []string{"a1", "a2", "a1"}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("no-caps targets = %v, want M6 sequence %v", targets, want)
	}
	// Every pick records the rr policy.
	if got := len(h.deliveriesWith(RuleWorkReady, Delivered)); got != 3 {
		t.Fatalf("work-ready deliveries = %d, want 3", got)
	}
	rrRows := 0
	for _, r := range h.deliveriesWith(RuleWorkReady, Delivered) {
		if contains(r.Detail, "route=rr") {
			rrRows++
		}
	}
	if rrRows != 3 {
		t.Fatalf("route=rr deliveries = %d, want 3", rrRows)
	}
}

// The --routing rr flag forces plain round-robin even when capabilities
// and labels are set (regression runs against M6 behavior).
func TestR4_RRPolicyFlagDisablesCapabilityRouting(t *testing.T) {
	h := newHarness(t, Config{Routing: RouteRR, AgentCap: 10, AgentCapWindow: time.Minute})
	h.fb.setAgents(
		agentCaps("opencode", true, nil, "go"),
		agentCaps("hermes", true, nil, "verify"),
	)
	h.fb.AddTaskLabelled("LIA-1", "in_progress", "", "", []string{"go"})
	h.deliver(h.fb.Move("LIA-1", "ready"))
	c := h.fb.dispatchComments("LIA-1")
	// All idle = [hermes, opencode] sorted; pointer 0 → hermes. Under
	// capability routing this would have been opencode.
	if len(c) != 1 || *c[0].At != "hermes" {
		t.Fatalf("rr-policy target = %+v, want hermes (plain RR)", c)
	}
}

// ---- R5: mention-unanswered ---------------------------------------------------------------

// R5 re-pings an unanswered mention once it ages past MentionStale, and
// clears it when the mentioned agent replies. The mention under test is an
// R4 work-ready ping: R2's periodic re-ping would legitimately reset the
// pending clock on a stale review (R5 tracks the agent's LATEST mention,
// and a re-ping 30 s after an R2 ping is noise), so R4 is the rule where
// R5 is the only follow-up.
func TestR5_RepingThenAnswered(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(agent("a1", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.deliver(h.fb.Move("LIA-1", "ready")) // R4 mention 1

	h.advance(16 * time.Minute)
	h.tick() // re-ping (mention 2, attempts 1)
	if got := len(h.fb.dispatchComments("LIA-1")); got != 2 {
		t.Fatalf("comments = %d, want 2 (re-ping)", got)
	}
	last := h.fb.dispatchComments("LIA-1")[1]
	if !contains(last.Body, "mention-unanswered") {
		t.Fatalf("re-ping body missing rule: %q", last.Body)
	}
	pend, _ := h.st.ListPending(context.Background())
	if len(pend) != 1 || pend[0].Attempts != 1 {
		t.Fatalf("pending after re-ping = %+v, want attempts 1", pend)
	}

	h.advance(16 * time.Minute) // the re-ping's own unanswered window elapses
	h.fb.Reply("LIA-1", "a1")   // the answer
	h.tick()
	if got := len(h.fb.dispatchComments("LIA-1")); got != 2 {
		t.Fatalf("comments = %d, want 2 (answered: no more re-pings)", got)
	}
	if pend, _ := h.st.ListPending(context.Background()); len(pend) != 0 {
		t.Fatalf("pending = %+v, want cleared", pend)
	}
	h.expectDelivery(t, RuleMentionUnanswered, Suppressed, reasonAnswered)
}

// R5 gives up after MaxRepings re-pings: the mention stands unanswered.
func TestR5_MaxRepings(t *testing.T) {
	h := newHarness(t, Config{MaxRepings: 2})
	h.fb.setAgents(agent("a1", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.deliver(h.fb.Move("LIA-1", "ready")) // R4 mention 1

	for i := 1; i <= 2; i++ {
		h.advance(16 * time.Minute)
		h.tick() // re-ping i
		if got := len(h.fb.dispatchComments("LIA-1")); got != i+1 {
			t.Fatalf("after re-ping %d: comments = %d, want %d", i, got, i+1)
		}
	}
	h.advance(16 * time.Minute)
	h.tick() // budget exhausted → stands
	if got := len(h.fb.dispatchComments("LIA-1")); got != 3 {
		t.Fatalf("comments = %d, want 3 (original + 2 re-pings)", got)
	}
	if pend, _ := h.st.ListPending(context.Background()); len(pend) != 0 {
		t.Fatalf("pending = %+v, want cleared after max repings", pend)
	}
	h.expectDelivery(t, RuleMentionUnanswered, Suppressed, reasonMaxReached)
}

// ---- R6: claim-pre-expiry (plan M8 §5 D6) ----------------------------------------------------

// setClaimExp sets a held claim on task: status Claim.To (in_progress in
// W1Default), assignee, and the expiry. The fake board does not run the
// engine, so claim mechanics (lapse, LIA-9 refresh) are simulated by
// mutating the row the way the engine would.
func setClaimExp(h *harness, key, assignee string, exp time.Time) {
	h.fb.SetTaskFields(key, func(tk *model.Task) {
		tk.Status = "in_progress"
		tk.Assignee = assignee
		tk.ClaimExpiresAt = &exp
	})
}

// releaseClaim simulates the reaper's lapse: back to ready, unassigned,
// no claim expiry.
func releaseClaim(h *harness, key string) {
	h.fb.SetTaskFields(key, func(tk *model.Task) {
		tk.Status = "ready"
		tk.Assignee = ""
		tk.ClaimExpiresAt = nil
	})
}

// R6 warns an assignee once when a held claim enters the warning window;
// a second tick in the window adds no second warning (the delivery log is
// the once-per-claim cooldown).
func TestR6_WarnsOnceInWindow(t *testing.T) {
	h := newHarness(t, Config{PreExpiry: PreExpiryOn})
	h.fb.setAgents(agent("opencode", true, nil), agent("hermes", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "opencode", "")
	exp := h.now.Add(4 * time.Minute) // inside the default 5m window
	setClaimExp(h, "LIA-1", "opencode", exp)

	h.tick()

	// Exactly one warning: layer 1 posted (mentioning the assignee),
	// layer 2 suppressed (no channel for opencode).
	comments := h.fb.dispatchComments("LIA-1")
	if len(comments) != 1 {
		t.Fatalf("dispatcher comments = %d, want 1: %+v", len(comments), comments)
	}
	c := comments[0]
	if c.At == nil || *c.At != "opencode" {
		t.Fatalf("mention target = %v, want opencode", c.At)
	}
	if !contains(c.Body, "claim-pre-expiry") || !contains(c.Body, "LIA-1") ||
		!contains(c.Body, "expires in 4m") {
		t.Fatalf("body missing rule/task/remaining: %q", c.Body)
	}
	marker := "claim=" + exp.UTC().Format(time.RFC3339Nano)
	h.expectDelivery(t, RulePreExpiry, Delivered, marker)
	h.expectDelivery(t, RulePreExpiry, Suppressed, reasonNoChannel)

	// Second tick in the window: no second comment, no second effective
	// row — a suppressed row records the once-per-claim refusal.
	h.advance(30 * time.Second)
	h.tick()
	if got := len(h.fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments after second tick = %d, want 1 (once per claim)", got)
	}
	if got := len(h.deliveriesWith(RulePreExpiry, Delivered)); got != 1 {
		t.Fatalf("effective R6 rows = %d, want 1 (no second row)", got)
	}
	h.expectDelivery(t, RulePreExpiry, Suppressed, reasonClaimWarned)
}

// R6 stays quiet while the claim is outside the window, and warns exactly
// at T−window (the gate's boundary: it counts as inside).
func TestR6_QuietOutsideWindow(t *testing.T) {
	h := newHarness(t, Config{PreExpiry: PreExpiryOn})
	h.fb.setAgents(agent("opencode", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "opencode", "")
	exp := h.now.Add(10 * time.Minute) // outside the 5m window
	setClaimExp(h, "LIA-1", "opencode", exp)

	h.tick()
	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("comments = %d, want 0 (claim 10m out)", got)
	}
	if got := len(h.deliveriesWith(RulePreExpiry, "")); got != 0 {
		t.Fatalf("R6 rows = %d, want 0 outside the window", got)
	}

	h.advance(5 * time.Minute) // now exactly T−window: the boundary counts
	h.tick()
	if got := len(h.fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments at T−window = %d, want 1 (warned at T−window)", got)
	}
}

// R6: the LIA-9 interaction (both directions). A claim the assignee's
// own activity refreshes before it reaches the window gets NO warning —
// the refresh moves the expiry out of the window (the engine-side half of
// the law, logic/task.go: refresh requires the actor to BE the assignee;
// here the refreshed row is what the engine would leave). The other
// direction — an unrefreshed claim entering the window IS warned — is
// TestR6_WarnsOnceInWindow.
func TestR6_RefreshedClaimNoWarning(t *testing.T) {
	h := newHarness(t, Config{PreExpiry: PreExpiryOn})
	h.fb.setAgents(agent("opencode", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "opencode", "")
	exp := h.now.Add(10 * time.Minute)
	setClaimExp(h, "LIA-1", "opencode", exp)

	// At +4m the assignee works (a comment in the active role) and the
	// engine refreshes the TTL (LIA-9): the expiry moves to +4m+30m.
	h.advance(4 * time.Minute)
	refreshed := h.now.Add(30 * time.Minute)
	h.fb.SetTaskFields("LIA-1", func(tk *model.Task) {
		tk.ClaimExpiresAt = &refreshed
	})

	// Tick through the window of the ORIGINAL expiry (+5m … +10m): with
	// the unrefreshed claim a warning would have fired at +5m.
	for _, m := range []time.Duration{5, 7, 9, 10} {
		h.advance(m)
		h.tick()
	}
	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("comments = %d, want 0 (the claim was refreshed out of the window)", got)
	}
	if got := len(h.deliveriesWith(RulePreExpiry, "")); got != 0 {
		t.Fatalf("R6 rows = %d, want 0 (refreshed claim never reached the window)", got)
	}
}

// R6 is attention-only (locked decision 1): after a warning tick the task
// row is untouched — no version bump, no move, no re-claim — and the
// warning is not an R5-tracked mention (it expects a re-claim, not a
// reply).
func TestR6_AttentionOnly(t *testing.T) {
	h := newHarness(t, Config{PreExpiry: PreExpiryOn})
	h.fb.setAgents(agent("opencode", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "opencode", "")
	exp := h.now.Add(4 * time.Minute)
	setClaimExp(h, "LIA-1", "opencode", exp)
	h.fb.SetTaskFields("LIA-1", func(tk *model.Task) { tk.Version = 7 }) // a distinguishable row state

	before, err := h.fb.GetTask(context.Background(), "d1", "LIA-1", "")
	if err != nil || before.Task == nil {
		t.Fatalf("get task: %v", err)
	}
	seqBefore := h.fb.seq

	h.tick()

	if got := len(h.fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments = %d, want 1 (the warning itself)", got)
	}
	after, err := h.fb.GetTask(context.Background(), "d1", "LIA-1", "")
	if err != nil || after.Task == nil {
		t.Fatalf("get task after tick: %v", err)
	}
	b, a := before.Task, after.Task
	if b.Status != a.Status || b.Version != a.Version || b.Assignee != a.Assignee ||
		!b.ClaimExpiresAt.Equal(*a.ClaimExpiresAt) || !b.UpdatedAt.Equal(a.UpdatedAt) {
		t.Fatalf("task row changed by the warning tick:\n before %+v\n after  %+v", b, a)
	}
	if h.fb.seq != seqBefore {
		t.Fatalf("events emitted by the warning tick (seq %d → %d): attention-only must not move", seqBefore, h.fb.seq)
	}
	if pend, _ := h.st.ListPending(context.Background()); len(pend) != 0 {
		t.Fatalf("pending = %+v, want empty (the warning is not an R5 mention)", pend)
	}
}

// R6 off (the default) ⇒ no warning row at all, even for a claim sitting
// inside the window.
func TestR6_OffByDefault(t *testing.T) {
	h := newHarness(t, Config{}) // PreExpiry unset → defaults() → off
	h.fb.setAgents(agent("opencode", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "opencode", "")
	exp := h.now.Add(4 * time.Minute)
	setClaimExp(h, "LIA-1", "opencode", exp)
	h.tick()
	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("comments = %d, want 0 (rule off)", got)
	}
	if got := len(h.deliveriesWith(RulePreExpiry, "")); got != 0 {
		t.Fatalf("R6 rows = %d, want 0 (rule off)", got)
	}

	// Explicit off behaves the same.
	h2 := newHarness(t, Config{PreExpiry: PreExpiryOff})
	h2.fb.setAgents(agent("opencode", true, nil))
	h2.fb.AddTask("LIA-1", "in_progress", "opencode", "")
	setClaimExp(h2, "LIA-1", "opencode", exp)
	h2.tick()
	if got := len(h2.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("comments = %d, want 0 (explicit off)", got)
	}
}

// R6 once-per-CLAIM, not once-per-task: a lapsed claim that the same
// agent re-claims (a new claim, a new expiry) is warned again.
func TestR6_ReclaimedClaimWarnedAgain(t *testing.T) {
	h := newHarness(t, Config{PreExpiry: PreExpiryOn})
	h.fb.setAgents(agent("opencode", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "opencode", "")

	// Claim 1: expires in 4m → warned once.
	exp1 := h.now.Add(4 * time.Minute)
	setClaimExp(h, "LIA-1", "opencode", exp1)
	h.tick()
	if got := len(h.fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments = %d, want 1 (claim 1 warned)", got)
	}

	// The claim lapses (reaper) at exp1; the same agent re-claims later:
	// a new claim with a NEW expiry (the claim identity). The advance
	// also clears the per-agent rate-cap window (1/min).
	h.advance(6 * time.Minute)
	releaseClaim(h, "LIA-1")
	exp2 := h.now.Add(4 * time.Minute)
	setClaimExp(h, "LIA-1", "opencode", exp2)
	h.tick()
	if got := len(h.fb.dispatchComments("LIA-1")); got != 2 {
		t.Fatalf("comments = %d, want 2 (the new claim is warned again)", got)
	}
	if got := len(h.deliveriesWith(RulePreExpiry, Delivered)); got != 2 {
		t.Fatalf("effective R6 rows = %d, want 2 (one per claim)", got)
	}
}

// ---- rate caps -----------------------------------------------------------------------------

// Per-agent cap: a second push to the same agent within the window is
// suppressed; after the window, the push goes through.
func TestRateCapPerAgent(t *testing.T) {
	h := newHarness(t, Config{}) // AgentCap 1 / 60s
	h.fb.setAgents(agent("a1", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.fb.AddTask("LIA-2", "in_progress", "", "")
	h.fb.AddTask("LIA-3", "in_progress", "", "")

	h.deliver(h.fb.Move("LIA-1", "ready")) // push 1 → a1
	h.deliver(h.fb.Move("LIA-2", "ready")) // push 2 → a1 (only candidate) → rate cap
	if got := len(h.fb.dispatchComments("LIA-2")); got != 0 {
		t.Fatalf("LIA-2 comments = %d, want 0 (rate cap)", got)
	}
	h.expectDelivery(t, RuleWorkReady, Suppressed, reasonRateCapPA)

	h.advance(61 * time.Second)
	h.deliver(h.fb.Move("LIA-3", "ready")) // window over → goes through
	if got := len(h.fb.dispatchComments("LIA-3")); got != 1 {
		t.Fatalf("LIA-3 comments = %d, want 1", got)
	}
}

// Global cap: more than GlobalCap pushes in the window, any agent, is
// suppressed.
func TestRateCapGlobal(t *testing.T) {
	h := newHarness(t, Config{AgentCap: 10, AgentCapWindow: time.Minute, GlobalCap: 4, GlobalCapWindow: time.Minute})
	agents := []model.Agent{}
	for i := 1; i <= 5; i++ {
		agents = append(agents, agent("a"+itoa(i), true, nil))
	}
	h.fb.setAgents(agents...)
	for i := 1; i <= 5; i++ {
		h.fb.AddTask("LIA-"+itoa(i), "in_progress", "", "")
	}
	for i := 1; i <= 5; i++ {
		h.deliver(h.fb.Move("LIA-"+itoa(i), "ready"))
	}
	// 4 delivered (a1..a4), the 5th (a5) hits the global cap.
	delivered := len(h.deliveriesWith(RuleWorkReady, Delivered))
	if delivered != 4 {
		t.Fatalf("delivered = %d, want 4", delivered)
	}
	h.expectDelivery(t, RuleWorkReady, Suppressed, reasonRateCapGL)
}

// ---- layer 2 (channels) ------------------------------------------------------------------

// With a channel configured, the wake is recorded and the Noop sees the
// notification.
func TestLayer2_ChannelWake(t *testing.T) {
	noop := &channels.Noop{}
	h := newHarness(t, Config{Channels: map[string]channels.Channel{"a1": noop}})
	h.fb.setAgents(agent("a1", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.deliver(h.fb.Move("LIA-1", "ready"))

	row := h.expectDelivery(t, RuleWorkReady, Queued, "noop")
	if row.Channel != "noop" {
		t.Fatalf("channel = %q, want noop", row.Channel)
	}
	if len(noop.Recorded) != 1 || noop.Recorded[0].Agent != "a1" || noop.Recorded[0].Rule != RuleWorkReady {
		t.Fatalf("noop recorded = %+v", noop.Recorded)
	}
}

// A channel transport failure logs channel_down; layer 1 still posted.
func TestLayer2_ChannelDown(t *testing.T) {
	h := newHarness(t, Config{Channels: map[string]channels.Channel{"a1": &fakeChannel{
		name: "flaky",
		err:  errFakeChannel,
	}}})
	h.fb.setAgents(agent("a1", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.deliver(h.fb.Move("LIA-1", "ready"))

	if got := len(h.fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("layer-1 comments = %d, want 1 (channel failure is never fatal)", got)
	}
	h.expectDelivery(t, RuleWorkReady, ChannelDown, errFakeChannel.Error())
}

// Layer 1 refused by the board: recorded as failed, no wake attempted.
func TestLayer1_Failure(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(agent("a1", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.fb.addCommentErr = model.Internalf("board exploded")
	h.deliver(h.fb.Move("LIA-1", "ready"))
	h.expectDelivery(t, RuleWorkReady, Failed, "board exploded")
}

// ---- seeding + cursor resume (Run-based) -----------------------------------------------------

// Seed: events before the dispatcher started are not replayed (no R1 for
// a pre-existing review), but review_since is seeded so aging can start.
func TestSeed_NoHistoryReplay(t *testing.T) {
	cfg := Config{Board: "d1", WaitTimeout: 20 * time.Millisecond, Tick: time.Hour, AgentCap: 10, AgentCapWindow: time.Minute}
	fb := newFakeBoard(t)
	fb.setAgents(agent("hermes", true, nil))
	fb.AddTask("LIA-1", "in_progress", "opencode", "hermes")
	fb.EmitBoardEvent(model.EventBoardCreated)
	fb.Move("LIA-1", "review") // pre-existing history

	st, err := Open(t.TempDir() + "/d.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d := New(fb, st, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runDispatcher(t, d, ctx)

	waitFor(t, "seed", tickPatience, func() bool {
		select {
		case <-d.Seeded:
			return true
		default:
			return false
		}
	})
	// No R1 comment for the pre-existing review (cursor seeded at the head).
	if got := len(fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("comments = %d, want 0 (no history replay)", got)
	}
	// review_since seeded → aging can start from now.
	if _, ok := st.ReviewSince(context.Background(), "d1", "LIA-1"); !ok {
		t.Fatalf("review_since not seeded")
	}
	// The consumer is live: a NEW ready entry is picked up.
	fb.AddTask("LIA-2", "in_progress", "", "")
	fb.Move("LIA-2", "ready")
	waitFor(t, "R4 after seed", tickPatience, func() bool {
		return len(fb.dispatchComments("LIA-2")) == 1
	})
	cancel()
	<-done
}

// Cursor resume: kill mid-run, restart on the same state file, no
// duplicate fires for already-processed events; new events still fire.
func TestCursorResume_NoDoubleFire(t *testing.T) {
	cfg := Config{Board: "d1", WaitTimeout: 20 * time.Millisecond, Tick: time.Hour, AgentCap: 10, AgentCapWindow: time.Minute}
	fb := newFakeBoard(t)
	fb.setAgents(agent("a1", true, nil), agent("a2", true, nil))
	fb.EmitBoardEvent(model.EventBoardCreated)
	fb.AddTask("LIA-1", "in_progress", "", "")
	fb.AddTask("LIA-2", "in_progress", "", "")
	statePath := t.TempDir() + "/d.db"

	// First run.
	st1, err := Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	d1 := New(fb, st1, cfg)
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := runDispatcher(t, d1, ctx1)
	waitFor(t, "seed 1", tickPatience, seeded(d1))
	fb.Move("LIA-1", "ready")
	waitFor(t, "R4 #1", tickPatience, func() bool {
		return len(fb.dispatchComments("LIA-1")) == 1
	})
	cancel1()
	<-done1
	st1.Close()

	// Restart on the same state file: the processed event must not fire
	// again (the cursor survived the restart).
	st2, err := Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	d2 := New(fb, st2, cfg)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := runDispatcher(t, d2, ctx2)
	waitFor(t, "seed 2", tickPatience, seeded(d2))
	time.Sleep(300 * time.Millisecond) // let a (buggy) replay attempt happen
	if got := len(fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments = %d, want 1 (cursor resume: no double fire)", got)
	}
	// ...and the restarted dispatcher still fires for new events.
	fb.Move("LIA-2", "ready")
	waitFor(t, "R4 #2", tickPatience, func() bool {
		return len(fb.dispatchComments("LIA-2")) == 1
	})
	cancel2()
	<-done2
}

// TestCursorResume_ShutdownMidEvent is the deterministic version of the
// window TestCursorResume_NoDoubleFire only hits probabilistically: the
// run is canceled exactly while one event is mid-processing — after its
// effect is visible (the comment is posted) but before its cursor
// commit. The fake board gates AddComment on LIA-1: the comment is
// appended (visible), then the call holds until the test releases the
// gate or the run ctx is done. The cursor commit must survive the
// cancellation: without the state-ctx / atomic-upsert fix the canceled
// ctx steers SetCursor into the insert path against the existing row,
// the advance is lost, and the restart replays the event — a second
// comment.
func TestCursorResume_ShutdownMidEvent(t *testing.T) {
	cfg := Config{Board: "d1", WaitTimeout: 20 * time.Millisecond, Tick: time.Hour, AgentCap: 10, AgentCapWindow: time.Minute}
	fb := newFakeBoard(t)
	fb.setAgents(agent("a1", true, nil), agent("a2", true, nil))
	fb.EmitBoardEvent(model.EventBoardCreated)
	fb.AddTask("LIA-1", "in_progress", "", "")
	fb.setGate("LIA-1")
	statePath := t.TempDir() + "/d.db"

	// First run: cancel while AddComment is held — the deterministic
	// shutdown-mid-event window.
	st1, err := Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	d1 := New(fb, st1, cfg)
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := runDispatcher(t, d1, ctx1)
	waitFor(t, "seed 1", tickPatience, seeded(d1))
	fb.Move("LIA-1", "ready")
	select {
	case <-fb.visible():
	case <-time.After(tickPatience):
		t.Fatal("timed out waiting for the gated comment to become visible")
	}
	cancel1()
	<-done1
	st1.Close()
	fb.releaseGate()

	// Restart: whichever side of the window the cursor commit landed on,
	// the event must not produce a second comment (the comment itself is
	// posted exactly once in both cases).
	st2, err := Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	d2 := New(fb, st2, cfg)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := runDispatcher(t, d2, ctx2)
	waitFor(t, "seed 2", tickPatience, seeded(d2))
	time.Sleep(300 * time.Millisecond) // let a (buggy) replay attempt happen
	if got := len(fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments = %d, want 1 (shutdown mid-event: exactly one fire)", got)
	}
	cancel2()
	<-done2
}

// A wait failure (a transport blip) is the pull loop's backoff: the run
// logs, waits out the backoff, and — ctx done during the backoff — stops
// cleanly. Pinned deterministically: the one-shot blip is consumed by the
// next wait cycle (20 ms), well inside the 100 ms sleep before the cancel
// (the ctx-done branch of the backoff select).
func TestRun_WaitErrorBackoffStop(t *testing.T) {
	cfg := Config{Board: "d1", WaitTimeout: 20 * time.Millisecond, Tick: time.Hour, AgentCap: 10, AgentCapWindow: time.Minute}
	fb := newFakeBoard(t)
	fb.EmitBoardEvent(model.EventBoardCreated)
	st, err := Open(t.TempDir() + "/d.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d := New(fb, st, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := runDispatcher(t, d, ctx)
	defer func() {
		cancel()
		<-done
	}()
	waitFor(t, "seed", tickPatience, seeded(d))
	fb.setWaitEventsErrOnce(model.Internalf("transport blip"))
	waitFor(t, "blip consumed", tickPatience, fb.blipConsumed)
	cancel()
	<-done
}

// No event is lost across the backoff: an event that arrives while the
// loop is out polling waits the full backoff, then is processed — the
// cursor is intact, pushes degrade to pull, as designed. The elapsed-time
// pin is what makes the test meaningful: without the backoff the wake
// would land in milliseconds.
func TestRun_WaitErrorNoEventLoss(t *testing.T) {
	cfg := Config{Board: "d1", WaitTimeout: 20 * time.Millisecond, Tick: time.Hour, AgentCap: 10, AgentCapWindow: time.Minute}
	fb := newFakeBoard(t)
	fb.setAgents(agent("a1", true, nil))
	fb.EmitBoardEvent(model.EventBoardCreated)
	fb.AddTask("LIA-1", "in_progress", "", "")
	st, err := Open(t.TempDir() + "/d.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d := New(fb, st, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := runDispatcher(t, d, ctx)
	defer func() {
		cancel()
		<-done
	}()
	waitFor(t, "seed", tickPatience, seeded(d))
	fb.setWaitEventsErrOnce(model.Internalf("transport blip"))
	// Wait for the blip to be consumed BEFORE the event lands: an in-
	// flight fake wait would otherwise deliver the page without tripping
	// the blip (it checks the arm at entry), and the wake would land in
	// milliseconds — the backoff unobserved.
	waitFor(t, "blip consumed", tickPatience, fb.blipConsumed)
	t0 := time.Now()
	fb.Move("LIA-1", "ready") // arrives while the backoff is active
	waitFor(t, "R4 after backoff", tickPatience, func() bool {
		return len(fb.dispatchComments("LIA-1")) == 1
	})
	if elapsed := time.Since(t0); elapsed < 4*time.Second {
		t.Fatalf("wake after %v — the 5 s backoff did not hold the loop (event lost or backoff skipped)", elapsed)
	}
}

// Shutdown mid-batch: the batch loop stops at an event boundary — an
// event left behind is not half-applied; it replays exactly once on
// restart. Pinned deterministically: the gate holds the dispatcher inside
// the FIRST event's AddComment (mid-batch); the ctx cancel then forces
// the loop's break on the second event, which never fires in run 1.
func TestRun_MidBatchShutdownBreak(t *testing.T) {
	cfg := Config{Board: "d1", WaitTimeout: 20 * time.Millisecond, Tick: time.Hour, AgentCap: 10, AgentCapWindow: time.Minute}
	fb := newFakeBoard(t)
	fb.setAgents(agent("a1", true, nil))
	fb.EmitBoardEvent(model.EventBoardCreated)
	fb.AddTask("LIA-1", "in_progress", "", "")
	fb.AddTask("LIA-2", "in_progress", "", "")
	fb.setGate("LIA-1")
	statePath := t.TempDir() + "/d.db"
	st, err := Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	d := New(fb, st, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := runDispatcher(t, d, ctx)
	waitFor(t, "seed", tickPatience, seeded(d))
	// Both moves land in one page (the 5 ms poll window; the calls are
	// nanoseconds apart), so the batch is [LIA-1, LIA-2].
	fb.Move("LIA-1", "ready")
	fb.Move("LIA-2", "ready")
	select {
	case <-fb.visible():
	case <-time.After(tickPatience):
		t.Fatal("timed out waiting for the gated comment to become visible")
	}
	cancel() // the dispatcher is inside LIA-1's AddComment: mid-batch
	<-done
	st.Close()
	fb.releaseGate()

	// The batch stopped at the boundary: LIA-1 fired (the comment was
	// appended before the gate held), LIA-2 was left unprocessed.
	if got := len(fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("LIA-1 comments = %d, want 1", got)
	}
	if got := len(fb.dispatchComments("LIA-2")); got != 0 {
		t.Fatalf("LIA-2 comments = %d, want 0 (the break stops the batch at the boundary)", got)
	}

	// Restart on the same state: the left-behind event replays exactly
	// once; the processed one does not double-fire.
	st2, err := Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	d2 := New(fb, st2, cfg)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := runDispatcher(t, d2, ctx2)
	waitFor(t, "seed 2", tickPatience, seeded(d2))
	waitFor(t, "LIA-2 replay", tickPatience, func() bool {
		return len(fb.dispatchComments("LIA-2")) == 1
	})
	cancel2()
	<-done2
	if got := len(fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("LIA-1 comments after restart = %d, want 1 (no double fire)", got)
	}
}

// ---- R7: task-handover (docs/engine-features.md §3, LIA-38) --------------------------------

// recChannel is a Channel that records wakes (success path).
type recChannel struct {
	mu    sync.Mutex
	wakes []channels.Notification
}

func (c *recChannel) Name() string { return "rec" }

func (c *recChannel) Deliver(ctx context.Context, agent string, n channels.Notification) (channels.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wakes = append(c.wakes, n)
	return channels.Result{Status: channels.StatusDelivered, Detail: "recorded"}, nil
}

func (c *recChannel) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.wakes)
}

// EmitHandover emits a task-handover event (engine shape:
// {from, to, note, branch?} — logic/handover.go) and moves the assignee.
func (f *FakeBoard) EmitHandover(key, from, to, note string, branch *string) model.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	data := map[string]any{"from": from, "to": to, "note": note}
	if branch != nil {
		data["branch"] = *branch
	}
	t := f.tasks[key]
	t.Assignee = to
	f.tasks[key] = t
	return f.emitKindLocked(key, "agent", model.EventTaskHandover, data)
}

// R7 wakes the successor exactly once, with no layer-1 comment (the note
// is on the task).
func TestR7_HandoverWakesSuccessor(t *testing.T) {
	ch := &recChannel{}
	h := newHarness(t, Config{Channels: map[string]channels.Channel{"opencode": ch}})
	h.fb.setAgents(agent("hermes", true, nil), agent("opencode", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "hermes", "")

	b := "handover/LIA-1/hermes"
	h.deliver(h.fb.EmitHandover("LIA-1", "hermes", "opencode", "WIP on branch", &b))

	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("dispatcher comments = %d, want 0 (wake-only)", got)
	}
	// Exactly one wake, delivered, with the short body.
	rows := h.deliveriesWith(RuleTaskHandover, Delivered)
	if len(rows) != 1 {
		t.Fatalf("delivered wakes = %d, want 1: %+v", len(rows), rows)
	}
	if got := ch.count(); got != 1 {
		t.Fatalf("channel wakes = %d, want 1", got)
	}
	body := ch.wakes[0].Body
	if !contains(body, "handover to you: LIA-1") || !contains(body, "note on the task") ||
		!contains(body, "branch handover/LIA-1/hermes") {
		t.Fatalf("wake body: %q", body)
	}
	if ch.wakes[0].Agent != "opencode" || ch.wakes[0].Task != "LIA-1" || ch.wakes[0].Rule != RuleTaskHandover {
		t.Fatalf("wake fields: %+v", ch.wakes[0])
	}
}

// R7 with no channel for the successor: suppressed with the reason,
// nothing posted (the task is theirs when they wake).
func TestR7_NoChannelSuppresses(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.AddTask("LIA-1", "in_progress", "hermes", "")
	h.deliver(h.fb.EmitHandover("LIA-1", "hermes", "opencode", "note", nil))
	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("comments = %d, want 0", got)
	}
	h.expectDelivery(t, RuleTaskHandover, Suppressed, reasonNoChannel)
}

// R7 with a down channel: recorded as channel_down (the delivery log is
// the record; the wake degrades to the successor's next pull).
func TestR7_ChannelDownRecorded(t *testing.T) {
	h := newHarness(t, Config{Channels: map[string]channels.Channel{
		"opencode": &fakeChannel{name: "opencode", err: errFakeChannel},
	}})
	h.fb.AddTask("LIA-1", "in_progress", "hermes", "")
	h.deliver(h.fb.EmitHandover("LIA-1", "hermes", "opencode", "note", nil))
	h.expectDelivery(t, RuleTaskHandover, ChannelDown, errFakeChannel.Error())
}

// checkFactEvent is a pr-fact event carrying the check half (the
// engine's shape, docs/github-integration.md, LIA-468): {pr, check,
// conclusion, from, to} — from is nil on the first observation.
func checkFactEvent(key, pr, check string, from any, to string) model.Event {
	k := key
	return model.Event{
		Seq: 1, At: time.Now(), Board: "d1", Task: &k,
		Kind: model.EventPRFact, Actor: model.PollerActor,
		Data: map[string]any{"pr": pr, "check": check, "conclusion": to, "from": from, "to": to},
	}
}

// R10 fires on a check observation that transitioned TO failed: one
// mention comment to the task's assignee, naming the PR and the check
// run (docs/github-integration.md, LIA-468).
func TestR10_CheckFailedWakesAssignee(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(agent("hermes", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "hermes", "")

	h.deliver(checkFactEvent("LIA-1", "7", "standing-bar", nil, model.PRCheckFailed))

	comms := h.fb.dispatchComments("LIA-1")
	if len(comms) != 1 {
		t.Fatalf("dispatcher comments = %d, want 1: %+v", len(comms), comms)
	}
	if !contains(comms[0].Body, "LIA-1") || !contains(comms[0].Body, "PR 7") ||
		!contains(comms[0].Body, "standing-bar") || !contains(comms[0].Body, "pr-check-failed") {
		t.Fatalf("wake must name the task, the PR and the check run: %q", comms[0].Body)
	}
	if comms[0].At == nil || *comms[0].At != "hermes" {
		t.Fatalf("mention must carry the assignee: %+v", comms[0])
	}
	h.expectDelivery(t, RulePRCheckFailed, Delivered, "")
}

// R10 does NOT fire on transitions to pending or success: the event is
// the log's narrative (it stands on the board), no wake, no delivery
// row (docs/github-integration.md, LIA-468).
func TestR10_PendingAndSuccessNoWake(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.AddTask("LIA-1", "in_progress", "hermes", "")
	h.deliver(checkFactEvent("LIA-1", "7", "standing-bar", nil, model.PRCheckPending))
	h.deliver(checkFactEvent("LIA-1", "7", "standing-bar", model.PRCheckPending, model.PRCheckSuccess))
	h.deliver(checkFactEvent("LIA-1", "7", "standing-bar", model.PRCheckSuccess, model.PRCheckPending))
	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("dispatcher comments = %d, want 0 (pending/success transitions never wake): %+v", got, h.fb.dispatchComments("LIA-1"))
	}
	if rows := h.deliveriesWith(RulePRCheckFailed, ""); len(rows) != 0 {
		t.Fatalf("delivery rows = %d, want 0: %+v", len(rows), rows)
	}
}

// R10 on an UNASSIGNED row suppresses (no_assignee): the fact + event
// stay on the board, no comment is posted (the R8/R9 shape).
func TestR10_NoAssigneeSuppresses(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.AddTask("LIA-1", "ready", "", "")
	h.deliver(checkFactEvent("LIA-1", "7", "standing-bar", nil, model.PRCheckFailed))
	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("dispatcher comments = %d, want 0", got)
	}
	h.expectDelivery(t, RulePRCheckFailed, Suppressed, reasonNoAssignee)
}

// R10 on a row in an END role suppresses (row_terminal): nothing left to
// attend to (the R8/R9 shape).
func TestR10_RowTerminalSuppresses(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.AddTask("LIA-1", "done", "hermes", "")
	h.deliver(checkFactEvent("LIA-1", "7", "standing-bar", nil, model.PRCheckFailed))
	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("dispatcher comments = %d, want 0", got)
	}
	h.expectDelivery(t, RulePRCheckFailed, Suppressed, reasonRowTerminal)
}

// R7 replay: the consumed event wakes once; a restart on the same state
// file (cursor intact) wakes nothing for it — the cursor is the replay
// guard (the R1 pattern). New events still wake.
func TestR7_CursorGatesReplay(t *testing.T) {
	ch := &recChannel{}
	cfg := Config{
		Board: "d1", WaitTimeout: 20 * time.Millisecond, Tick: time.Hour,
		AgentCap: 10, AgentCapWindow: time.Minute,
		Channels: map[string]channels.Channel{"opencode": ch},
	}
	fb := newFakeBoard(t)
	fb.setAgents(agent("hermes", true, nil), agent("opencode", true, nil))
	fb.AddTask("LIA-1", "in_progress", "hermes", "")
	statePath := t.TempDir() + "/d.db"

	// First run: the handover event wakes the successor exactly once.
	st1, err := Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	d1 := New(fb, st1, cfg)
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := runDispatcher(t, d1, ctx1)
	waitFor(t, "seed 1", tickPatience, seeded(d1))
	fb.EmitHandover("LIA-1", "hermes", "opencode", "WIP note", nil)
	waitFor(t, "R7 wake", tickPatience, func() bool { return ch.count() == 1 })
	cancel1()
	<-done1
	st1.Close()

	// Restart on the same state file: the processed event must not wake
	// again (the cursor survived the restart).
	st2, err := Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	d2 := New(fb, st2, cfg)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := runDispatcher(t, d2, ctx2)
	waitFor(t, "seed 2", tickPatience, seeded(d2))
	time.Sleep(300 * time.Millisecond) // let a (buggy) replay attempt happen
	if got := ch.count(); got != 1 {
		t.Fatalf("wakes = %d, want 1 (cursor-gated replay)", got)
	}
	// ...and the restarted dispatcher still handles a NEW handover
	// (hermes has no channel: a suppressed row, not a wake).
	fb.EmitHandover("LIA-1", "opencode", "hermes", "hand back", nil)
	waitFor(t, "R7 #2", tickPatience, func() bool {
		rows, err := st2.ListDeliveries(context.Background(), 0)
		if err != nil {
			return false
		}
		for _, r := range rows {
			if r.Rule == RuleTaskHandover && r.Status == Suppressed {
				return true
			}
		}
		return false
	})
	cancel2()
	<-done2
}

// ---- test helpers ---------------------------------------------------------------------------

func runDispatcher(t *testing.T, d *Dispatcher, ctx context.Context) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := d.Run(ctx); err != nil && ctx.Err() == nil {
			t.Errorf("Run: %v", err)
		}
	}()
	return done
}

func seeded(d *Dispatcher) func() bool {
	return func() bool {
		select {
		case <-d.Seeded:
			return true
		default:
			return false
		}
	}
}

// tickPatience — the patience ceiling for this package's whitebox
// waitFor sites (in-process dispatcher, no wire). The 3s/8s budgets were
// calibrated on an unloaded machine; under the standing bar's saturation
// load a 100ms tick loop's goroutine wakeups are delayed by the scheduler,
// and the same deadline-class flake that red the integration half
// (2026-12-01 hunt: 5s ceilings, then a 30s ceiling inside the floor
// test's coverage subprocess at peak saturation) lives here in principle.
// 900s = the shared ceiling (re-tuned 2026-12-02, ≈3x the 270.43s
// phase the integration half observed at peak saturation — the
// 2026-12-01 formula, twice applied): a green run returns the moment
// the condition holds; a true red costs 900s. The 8s "R4 after
// backoff" site keeps its meaning — the 5s backoff is the system
// property, the ceiling is only the patience around it.
const tickPatience = 900 * time.Second

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func itoa(i int) string { return strconv.Itoa(i) }

var errFakeChannel = errors.New("channel unreachable")

// fakeChannel is a Channel that always fails at transport level.
type fakeChannel struct {
	name string
	err  error
}

func (c *fakeChannel) Name() string { return c.name }

func (c *fakeChannel) Deliver(ctx context.Context, agent string, n channels.Notification) (channels.Result, error) {
	return channels.Result{}, c.err
}
