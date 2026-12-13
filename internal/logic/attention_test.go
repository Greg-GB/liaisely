// SPDX-License-Identifier: AGPL-3.0-only

// attention_test.go — the attention sweep (M11, LIA-120,
// docs/llm-surfaces.md §4b): the reaper-sibling tick that turns a
// silent wait into a board-visible mark.
//
// The law:
//   - ten mark classes, highest priority first, one mark per row:
//     merged-pr (a non-terminal row whose PR artifacts are ALL merged),
//     terminal-prs (a non-terminal row whose PR artifacts are all
//     terminal but not all merged), pr-stalled (an active merge-wait
//     row whose PR observation is unhealthy: unobserved, observing as
//     an error class, or no observation past the window — M13,
//     LIA-516), overdue (an active row past its due
//     — the task-owned schedule violation), due-overdue (OPT-IN: any
//     non-end-role row past its due — the general case of the active-
//     role overdue class, M13 LIA-350), reviewer-dead (a review row
//     whose reviewer is not alive on this board — per-board liveness),
//     reviewer-stale (the opt-in day-scale window, M13 LIA-340),
//     review-stale, blocked-stale, active-stale (the failing-wake
//     class, mention-unresolved, M13 LIA-348, is retired — LIA-713:
//     an unresolved name is unresolvable history, not a pending
//     decision; its durable event is the audit trail);
//   - thresholds are per-board workflow data (zero = the engine default);
//   - a mark is written exactly once per condition instance (the string is
//     deterministic, so a second sweep writes nothing) and cleared the
//     tick the condition resolves;
//   - the sweep never moves a row (no auto-moves) and writes the mark as
//     a task-patched event by the system actor "board".
//
// Clock: the fake clock starts at 2026-01-01T12:00:00Z; every pinned mark
// timestamp below is relative to it.
package logic

import (
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// longTTLWorkflow is W1 with a 24h claim TTL: the attention tests hold
// rows across multi-hour clock advances, and the lazy reaper (every
// engine write transaction) must not lapse the claim under them. The
// reaper's own law is pinned in the claim tests; here the row is held by
// a heartbeating agent, which is exactly the case active-stale exists for.
func longTTLWorkflow() model.Workflow {
	wf := model.W1Default
	wf.Claim.TTLMin = 1440
	return wf
}

// sweep runs the attention tick, failing the test on error.
func (e *env) sweep(t *testing.T) int {
	t.Helper()
	n, err := e.core.AttentionAll(e.ctx())
	if err != nil {
		t.Fatalf("attention sweep: %v", err)
	}
	return n
}

// attentionEvents returns the sweep's task-patched events with seq > since.
func (e *env) attentionEvents(t *testing.T, since int64) []model.Event {
	t.Helper()
	var out []model.Event
	for _, ev := range e.events(t, since) {
		if ev.Kind == model.EventTaskPatched {
			out = append(out, ev)
		}
	}
	return out
}

// holdActive puts a fresh row in the active role, all events at t0.
func (e *env) holdActive(t *testing.T, title, actor string) string {
	t.Helper()
	key := e.add(t, title, nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, actor)
	return key
}

// markOf safely renders a task's attention mark for failure messages.
func markOf(task *model.Task) string {
	if task == nil || task.AttentionReason == nil {
		return "<nil>"
	}
	return *task.AttentionReason
}

// setReviewer sets the task's reviewer to a fixed third party (a different
// agent than the actor, per the no-self-review law).
func setReviewer(t *testing.T, e *env, key, actor string) {
	t.Helper()
	dave := "dave"
	qualifyReviewer(t, e, dave) // LIA-441: the qualification law
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key,
		TaskPatch{Reviewer: &dave}, &v, actor); err != nil {
		t.Fatalf("patch reviewer: %v", err)
	}
}

// comments lists the row's comments (the wake is the only comment in the
// dead-reviewer fixtures, so ordering is irrelevant).
func (e *env) comments(t *testing.T, key string) []model.Comment {
	t.Helper()
	page, err := e.core.ListComments(e.ctx(), e.board, key, 100, 0)
	if err != nil {
		t.Fatalf("list comments %s: %v", key, err)
	}
	return page.Items
}

// TestAttentionActiveStale — class (a): an active row with no row events
// past the threshold is marked; the boundary is strict; the mark is
// written exactly once and cleared when the row gets activity.
func TestAttentionActiveStale(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "silent active row", "a1")

	// Exactly at the default threshold: not yet stale (strict >).
	e.clock.advance(4 * time.Hour)
	if n := e.sweep(t); n != 0 {
		t.Fatalf("at the threshold: %d mark changes, want 0", n)
	}

	// Past it: one mark.
	e.clock.advance(time.Minute)
	since := e.lastSeq(t)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("past the threshold: %d mark changes, want 1", n)
	}
	task := e.task(t, key)
	want := "active-stale: no row events since 2026-01-01T12:00:00Z (>=4h)"
	if task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
	wantSince := time.Date(2026, 1, 1, 16, 1, 0, 0, time.UTC)
	if task.AttentionSince == nil || !task.AttentionSince.Equal(wantSince) {
		t.Fatalf("attention_since = %v, want %v", task.AttentionSince, wantSince)
	}
	// The sweep never moves the row.
	if task.Status != "in_progress" {
		t.Fatalf("status = %s, want in_progress (no auto-moves)", task.Status)
	}
	// The mark is a task-patched event by the system actor.
	evs := e.attentionEvents(t, since)
	if len(evs) != 1 || evs[0].Actor != "board" {
		t.Fatalf("mark events = %+v, want one task-patched by board", evs)
	}
	fields, ok := evs[0].Data.(map[string]any)["fields"].(map[string]any)
	if !ok || fields["attention_reason"] != want {
		t.Fatalf("event data = %v, want fields.attention_reason = %q", evs[0].Data, want)
	}

	// Marked exactly once: a second sweep writes nothing.
	v := task.Version
	if n := e.sweep(t); n != 0 {
		t.Fatalf("second sweep: %d mark changes, want 0", n)
	}
	if v2 := e.task(t, key).Version; v2 != v {
		t.Fatalf("version moved %d -> %d: the standing mark must not rewrite", v, v2)
	}

	// A comment is row activity: the condition resolves, the mark clears.
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "still here", "", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	since = e.lastSeq(t)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after activity: %d mark changes, want 1 (the clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark after activity = %q, want cleared", *task.AttentionReason)
	}
	evs = e.attentionEvents(t, since)
	if len(evs) != 1 {
		t.Fatalf("clear events = %+v, want one", evs)
	}
	if fields, ok := evs[0].Data.(map[string]any)["fields"].(map[string]any); !ok || fields["attention_reason"] != nil {
		t.Fatalf("clear event data = %v, want attention_reason null", evs[0].Data)
	}
}

// TestAttentionReviewStale — class (c): a review row whose row state has
// not changed past the threshold is marked (the review-age gauge's clock);
// the mark carries the PR-fact suffix, and a patch clears it. The
// reviewer stays alive on the board: a DEAD reviewer is the separate
// reviewer-dead class, which outranks this one (the named cause wins).
func TestAttentionReviewStale(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "waiting in review", "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "7"}}, "a1")
	e.clock.advance(time.Hour)
	e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")
	// The open fact puts the row into the merge-wait state: the next
	// reap point sets the awaiting-merge mark (M12, LIA-218) — an
	// engine write that bumps the version. Run it before the
	// version-sensitive patch below, so that patch reads a fresh
	// version (the mark is part of the row's history: the optimistic
	// loop is re-read and retry).
	if n := e.tick(t); n != 0 {
		t.Fatalf("nothing is expired (24h TTL), tick reaped %d", n)
	}
	setReviewer(t, e, key, "a1")
	e.move(t, key, "review", "ready for review", "a1")

	// 12h into review (updated_at = 13:00), one minute past the threshold.
	e.clock.advance(12*time.Hour + time.Minute)
	// Keep the reviewer alive on this board at sweep time (dave's own
	// setup touch at 12:00 is long past the liveness window by now).
	if err := e.core.TouchAgent(e.ctx(), e.board, "dave"); err != nil {
		t.Fatalf("touch dave: %v", err)
	}
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1", n)
	}
	want := "review-stale: row state unchanged since 2026-01-01T13:00:00Z (>=12h); PR 7 open"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}

	// A patch while in review refreshes the row-state clock: clears.
	v := e.task(t, key).Version
	p3 := 3
	if _, err := e.core.PatchTask(e.ctx(), e.board, key,
		TaskPatch{Priority: &p3}, &v, "a1"); err != nil {
		t.Fatalf("patch priority: %v", err)
	}
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after patch: %d mark changes, want 1 (the clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark after patch = %q, want cleared", *task.AttentionReason)
	}
}

// TestAttentionReviewerDead — class (c'): a review row whose reviewer is
// not alive on this board is marked (the LIA-145 class: a dead reviewer
// stalling a review row invisibly). Full lifecycle: the mark is written
// once, clears when the reviewer touches the board, returns when the
// reviewer lapses again (the mark then pins the last touch), and clears
// when the row leaves review.
func TestAttentionReviewerDead(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "reviewed by a dead agent", "a1")
	setReviewer(t, e, key, "a1") // reviewer dave: never touched this board
	e.move(t, key, "review", "ready for review", "a1")

	// No per-board touch row for dave: dead from the first tick.
	since := e.lastSeq(t)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1", n)
	}
	want := "reviewer-dead: reviewer dave has never touched this board (window 5m)"
	task := e.task(t, key)
	if task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
	if task.Status != "review" {
		t.Fatalf("status = %s, want review (no auto-moves)", task.Status)
	}
	// The mark is a task-patched event by the system actor.
	evs := e.attentionEvents(t, since)
	if len(evs) != 1 || evs[0].Actor != "board" {
		t.Fatalf("mark events = %+v, want one task-patched by board", evs)
	}
	if fields, ok := evs[0].Data.(map[string]any)["fields"].(map[string]any); !ok || fields["attention_reason"] != want {
		t.Fatalf("event data = %v, want fields.attention_reason = %q", evs[0].Data, want)
	}

	// Marked exactly once: a second sweep writes nothing.
	v := task.Version
	if n := e.sweep(t); n != 0 {
		t.Fatalf("second sweep: %d mark changes, want 0", n)
	}
	if v2 := e.task(t, key).Version; v2 != v {
		t.Fatalf("version moved %d -> %d: the standing mark must not rewrite", v, v2)
	}

	// The reviewer touches this board: alive, the mark clears.
	if err := e.core.TouchAgent(e.ctx(), e.board, "dave"); err != nil {
		t.Fatalf("touch dave: %v", err)
	}
	since = e.lastSeq(t)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after touch: %d mark changes, want 1 (the clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark after reviewer touch = %q, want cleared", *task.AttentionReason)
	}
	evs = e.attentionEvents(t, since)
	if len(evs) != 1 {
		t.Fatalf("clear events = %+v, want one", evs)
	}
	if fields, ok := evs[0].Data.(map[string]any)["fields"].(map[string]any); !ok || fields["attention_reason"] != nil {
		t.Fatalf("clear event data = %v, want attention_reason null", evs[0].Data)
	}

	// The reviewer lapses again (past the window): marked once more, and
	// the mark pins the last touch — deterministic while it stands.
	e.clock.advance(6 * time.Minute)
	since = e.lastSeq(t)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after lapse: %d mark changes, want 1", n)
	}
	want = "reviewer-dead: reviewer dave last touched this board 2026-01-01T12:00:00Z (window 5m)"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
	if n := e.sweep(t); n != 0 {
		t.Fatalf("second sweep: %d mark changes, want 0", n)
	}

	// The row leaves review (the assignee cancels): the mark clears.
	e.move(t, key, "cancelled", "cancelled by the assignee", "a1")
	since = e.lastSeq(t)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after cancel: %d mark changes, want 1 (the clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark on a cancelled row = %q, want cleared", *task.AttentionReason)
	}
}

// TestAttentionReviewerDeadWakesAssignee — the dead-reviewer wake:
// the first write of a reviewer-dead mark episode carries
// ONE board-actor comment mentioning the ASSIGNEE (the one non-operator
// who can re-name the reviewer — the patch surface is assignee-gated)
// with the fix named. Episode, not rewrite: a standing mark posts no
// new comment (text drift included — the same guard), a clear is
// silent, and a new episode (the reviewer lapses again after returning)
// posts a fresh comment.
func TestAttentionReviewerDeadWakesAssignee(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "reviewed by a dead agent", "a1")
	setReviewer(t, e, key, "a1") // reviewer dave: never touched this board
	e.move(t, key, "review", "ready for review", "a1")

	// Episode 1: the mark's first write carries the wake.
	since := e.lastSeq(t)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1", n)
	}
	comms := e.comments(t, key)
	if len(comms) != 1 {
		t.Fatalf("comments = %d, want 1 (the wake)", len(comms))
	}
	if comms[0].Author != "board" || comms[0].At == nil || *comms[0].At != "a1" {
		t.Fatalf("wake comment = %+v, want a board-actor comment mentioning a1", comms[0])
	}
	if !strings.Contains(comms[0].Body, "reviewer-dead") ||
		!strings.Contains(comms[0].Body, "task patch "+key+" --reviewer") {
		t.Fatalf("wake body = %q, want the mark plus the named fix", comms[0].Body)
	}
	// The wake rides the wake channel: one commented + one mentioned
	// event (the dispatcher's mention target is the assignee).
	kinds := map[string]int{}
	for _, ev := range e.events(t, since) {
		kinds[string(ev.Kind)]++
	}
	if kinds[string(model.EventCommented)] != 1 || kinds[string(model.EventMentioned)] != 1 {
		t.Fatalf("wake events = %v, want one commented and one mentioned", kinds)
	}

	// Episode stability: the standing mark (and any text drift it
	// carries) posts no new comment.
	if n := e.sweep(t); n != 0 {
		t.Fatalf("second sweep: %d mark changes, want 0", n)
	}
	if n := len(e.comments(t, key)); n != 1 {
		t.Fatalf("comments after stable sweeps = %d, want 1", n)
	}

	// The reviewer returns: the mark clears silently (no comment).
	if err := e.core.TouchAgent(e.ctx(), e.board, "dave"); err != nil {
		t.Fatalf("touch dave: %v", err)
	}
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after touch: %d mark changes, want 1 (the clear)", n)
	}
	if n := len(e.comments(t, key)); n != 1 {
		t.Fatalf("comments after the clear = %d, want 1 (the clear is silent)", n)
	}

	// The reviewer lapses again: a new episode posts a fresh comment.
	e.clock.advance(6 * time.Minute)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after lapse: %d mark changes, want 1", n)
	}
	if n := len(e.comments(t, key)); n != 2 {
		t.Fatalf("comments after the new episode = %d, want 2", n)
	}
}

// TestAttentionReviewerStale — class (c”): the opt-in day-scale window
// (M13, LIA-340): a review row with a reviewer and no row activity past
// the window is marked; a row touched within the window is not; a review
// row with NO reviewer is not (no one to point at — the row-state clock
// covers it); and approving the row clears the mark in the same event
// stream. All rows enter review at t0 (the fake clock's start).
func TestAttentionReviewerStale(t *testing.T) {
	wf := longTTLWorkflow()
	wf.Attention.ReviewerStaleDays = 1
	e := newEnv(t, wf)

	// A: untouched in review for 25h (past the 1d window and past 2x the
	// 12h review-stale default: the 2x escalation — the action — outranks
	// both stale observations).
	a := e.holdActive(t, "parked in review", "a1")
	setReviewer(t, e, a, "a1")
	e.move(t, a, "review", "ready for review", "a1")

	// B: touched within the window (a comment at t0+24h): the activity
	// clears the class — the row-state default takes over instead.
	b := e.holdActive(t, "discussed in review", "a1")
	setReviewer(t, e, b, "a1")
	e.move(t, b, "review", "ready for review", "a1")

	// The touch on B at t0+24h (within the 1d window), then the sweep at
	// t0+25h.
	e.clock.advance(24 * time.Hour)
	if _, err := e.core.AddComment(e.ctx(), e.board, b, "still looking", "", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	e.clock.advance(time.Hour)
	// Keep dave alive on this board at sweep time (the row moved into
	// review at t0, long past the 5m liveness window of dave's setup
	// touch — and dave's setup touch is as a1, not dave at all).
	if err := e.core.TouchAgent(e.ctx(), e.board, "dave"); err != nil {
		t.Fatalf("touch dave: %v", err)
	}

	since := e.lastSeq(t)
	if n := e.sweep(t); n != 2 {
		t.Fatalf("sweep changes = %d, want 2 (one per row)", n)
	}
	wantA := "review-escalated: agent-class row unchanged for 2x the review-stale threshold since 2026-01-01T12:00:00Z — re-pinged dave (the named reviewer is the only qualified pick)"
	if task := e.task(t, a); task.AttentionReason == nil || *task.AttentionReason != wantA {
		t.Fatalf("A mark = %q, want %q", markOf(task), wantA)
	}
	// B: touched within the window — the reviewer-stale class is off;
	// B's row state (the move at t0 — the comment is activity, not
	// state) is 25h old, past 2x: the same escalation, the same
	// re-ping (dave is B's named reviewer and the only qualified pick).
	wantB := wantA
	if task := e.task(t, b); task.AttentionReason == nil || *task.AttentionReason != wantB {
		t.Fatalf("B mark = %q, want %q", markOf(task), wantB)
	}
	// Marked exactly once for both marks: while A and B stay silent their
	// marks are stable tick after tick. A's clock is the row-events clock,
	// which excludes the sweep's own mark events; B's clock is the
	// row-state clock (updated_at), which a mark write no longer stamps
	// (the R3 flicker fix: the mark is board metadata, not row state —
	// before it, B's mark invalidated its own clock and self-cleared on
	// the next tick).
	va := e.task(t, a).Version
	vb := e.task(t, b).Version
	e.sweep(t)
	if task := e.task(t, a); task.AttentionReason == nil || *task.AttentionReason != wantA {
		t.Fatalf("A mark after second sweep = %q, want stable %q", markOf(task), wantA)
	}
	if task := e.task(t, b); task.AttentionReason == nil || *task.AttentionReason != wantB {
		t.Fatalf("B mark after second sweep = %q, want stable %q (the mark write must not stamp the row-state clock)", markOf(task), wantB)
	}
	if v2 := e.task(t, a).Version; v2 != va {
		t.Fatalf("A version moved %d -> %d: the standing reviewer-stale mark must not rewrite", va, v2)
	}
	if v2 := e.task(t, b).Version; v2 != vb {
		t.Fatalf("B version moved %d -> %d: the standing review-stale mark must not rewrite", vb, v2)
	}

	// Acceptance: approving the row clears the mark in the same event
	// stream. dave (the reviewer) approves A; the sweep then clears the
	// mark — the clear event lands in the stream after the approve.
	since = e.lastSeq(t)
	if _, err := e.core.Approve(e.ctx(), e.board, a, "lgtm", nil, "dave"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	approveSeq := int64(0)
	for _, ev := range e.events(t, since) {
		if ev.Kind == model.EventApproved {
			approveSeq = ev.Seq
		}
	}
	if approveSeq == 0 {
		t.Fatal("no approved event in the stream")
	}
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep after approve: %d mark changes, want 1 (A's clear)", n)
	}
	if task := e.task(t, a); task.AttentionReason != nil {
		t.Fatalf("A mark after approve = %q, want cleared", markOf(task))
	}
	clearSeen := false
	for _, ev := range e.events(t, since) {
		if ev.Seq <= approveSeq || ev.Kind != model.EventTaskPatched {
			continue
		}
		if fields, ok := ev.Data.(map[string]any)["fields"].(map[string]any); ok && fields["attention_reason"] == nil {
			clearSeen = true
		}
	}
	if !clearSeen {
		t.Fatal("no clear event after the approve in the stream")
	}
}

// TestAttentionReviewerStaleBoundary — the window boundary is strict (>),
// and the opt-in day-scale class outranks the 12h row-state default once
// it fires.
func TestAttentionReviewerStaleBoundary(t *testing.T) {
	wf := longTTLWorkflow()
	wf.Attention.ReviewerStaleDays = 1
	e := newEnv(t, wf)
	key := e.holdActive(t, "on the window edge", "a1")
	setReviewer(t, e, key, "a1")
	e.move(t, key, "review", "ready for review", "a1")

	// Exactly at the 1d window: not yet stale (strict >) — the row-state
	// default (12h) marks it instead.
	e.clock.advance(24 * time.Hour)
	if err := e.core.TouchAgent(e.ctx(), e.board, "dave"); err != nil {
		t.Fatalf("touch dave: %v", err)
	}
	if n := e.sweep(t); n != 1 {
		t.Fatalf("at the window: %d mark changes, want 1", n)
	}
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != "review-stale: row state unchanged since 2026-01-01T12:00:00Z (>=12h)" {
		t.Fatalf("at the window: mark = %q, want the review-stale default", markOf(task))
	}

	// One minute past: both the day-scale window and 2x the row-state
	// threshold are crossed; the escalation (the action) outranks both
	// stale observations.
	e.clock.advance(time.Minute)
	if err := e.core.TouchAgent(e.ctx(), e.board, "dave"); err != nil {
		t.Fatalf("touch dave: %v", err)
	}
	if n := e.sweep(t); n != 1 {
		t.Fatalf("past the window: %d mark changes, want 1", n)
	}
	wantEscalated := "review-escalated: agent-class row unchanged for 2x the review-stale threshold since 2026-01-01T12:00:00Z — re-pinged dave (the named reviewer is the only qualified pick)"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != wantEscalated {
		t.Fatalf("past the window: mark = %q, want %q", markOf(task), wantEscalated)
	}
}

// TestAttentionReviewerStaleOff — the 0=off acceptance: a board with no
// field carries no reviewer-stale marks at all (the class is absent; the
// row-state default governs the stale review row instead).
func TestAttentionReviewerStaleOff(t *testing.T) {
	e := newEnv(t, longTTLWorkflow()) // no ReviewerStaleDays
	key := e.holdActive(t, "parked, window off", "a1")
	setReviewer(t, e, key, "a1")
	e.move(t, key, "review", "ready for review", "a1")
	e.clock.advance(25 * time.Hour)
	if err := e.core.TouchAgent(e.ctx(), e.board, "dave"); err != nil {
		t.Fatalf("touch dave: %v", err)
	}
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1", n)
	}
	// 25h is past 2x the 12h row-state threshold: the escalation is
	// the strongest class (the reviewer-stale class is OFF — the day-
	// scale is opt-in and unset here; the row is the re-ping's).
	wantEscalated := "review-escalated: agent-class row unchanged for 2x the review-stale threshold since 2026-01-01T12:00:00Z — re-pinged dave (the named reviewer is the only qualified pick)"
	task := e.task(t, key)
	if task.AttentionReason == nil || *task.AttentionReason != wantEscalated {
		t.Fatalf("mark = %q, want %q (never reviewer-stale, never the plain review-stale)", markOf(task), wantEscalated)
	}
}

// TestAttentionReviewerLive — the liveness window boundary: a reviewer
// who touched this board within LivenessWindow keeps the mark off
// (exactly at the window is still alive; one second past, dead).
func TestAttentionReviewerLive(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "reviewed by a live agent", "a1")
	b1 := "b1"
	qualifyReviewer(t, e, b1) // LIA-441: the qualification law
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key,
		TaskPatch{Reviewer: &b1}, &v, "a1"); err != nil {
		t.Fatalf("patch reviewer: %v", err)
	}
	e.move(t, key, "review", "ready for review", "a1")
	if err := e.core.TouchAgent(e.ctx(), e.board, "b1"); err != nil {
		t.Fatalf("touch b1: %v", err)
	}

	// 4m after the touch: well inside the 5m window.
	e.clock.advance(4 * time.Minute)
	if n := e.sweep(t); n != 0 {
		t.Fatalf("inside the window: %d mark changes, want 0", n)
	}
	// Exactly at the window: still alive (the boundary is inclusive).
	e.clock.advance(time.Minute)
	if n := e.sweep(t); n != 0 {
		t.Fatalf("at the window: %d mark changes, want 0", n)
	}
	// One second past: dead, marked with the last touch pinned.
	e.clock.advance(time.Second)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("past the window: %d mark changes, want 1", n)
	}
	want := "reviewer-dead: reviewer b1 last touched this board 2026-01-01T12:00:00Z (window 5m)"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
}

// TestAttentionBlockedStale — class (b): a blocked row silent past the
// threshold is marked; a comment clears it.
func TestAttentionBlockedStale(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "waiting on a human", "a1")
	e.move(t, key, "blocked", "waiting on the owner", "a1")

	e.clock.advance(12*time.Hour + time.Minute)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1", n)
	}
	want := "blocked-stale: no row events since 2026-01-01T12:00:00Z (>=12h)"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
	// Still blocked — no auto-moves.
	if task := e.task(t, key); task.Status != "blocked" {
		t.Fatalf("status = %s, want blocked", task.Status)
	}

	// Activity (a comment) clears the mark the next tick.
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "nudge", "", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after comment: %d mark changes, want 1 (the clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark after comment = %q, want cleared", *task.AttentionReason)
	}
}

// mergedPRSetup puts a row in the active role with a kind="pr" artifact
// whose fact is reported merged at the given time; the row's PR facts are
// otherwise all it carries.
func TestAttentionMergedPR(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "the merged-PR drift", "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "7"}}, "a1")

	e.clock.advance(time.Hour)
	mergedAt := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC)
	e.report(t, key, model.PRFactReport{
		PR: "7", State: model.PRStateMerged, MergedAt: &mergedAt, MergeCommit: "deadbeef",
	}, "a1")

	// Far past every stale threshold too: merged-pr must win (priority).
	e.clock.advance(12 * time.Hour)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1", n)
	}
	want := "merged-pr: PR 7 merged 2026-01-01T13:00:00Z (artifact set by assignee), row still in in_progress"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}

	// The row closes (terminal): the condition resolves, the mark clears.
	e.done(t, key, "PR merged", "a1")
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after done: %d mark changes, want 1 (the clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark on a done row = %q, want cleared", *task.AttentionReason)
	}
}

// TestAttentionMergedPRProvenanceAutoLinked — the same drift, but the
// artifact came from the poller's auto-link (the PR-body citation), not
// the assignee: the mark says so, and one read names the triage path
// (clear the link, not fix the done-before-merge drift; LIA-522).
func TestAttentionMergedPRProvenanceAutoLinked(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "auto-linked drift", "a1")
	// No assignee-set artifact: the poller's auto-link is the write event.
	if _, err := e.core.UpsertPRArtifact(e.ctx(), e.board, key, "7"); err != nil {
		t.Fatalf("auto-link: %v", err)
	}

	e.clock.advance(time.Hour)
	mergedAt := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC)
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, key, model.PRFactReport{
		PR: "7", State: model.PRStateMerged, MergedAt: &mergedAt, MergeCommit: "deadbeef",
	}); err != nil {
		t.Fatalf("poller report: %v", err)
	}

	e.clock.advance(12 * time.Hour)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1", n)
	}
	want := "merged-pr: PR 7 merged 2026-01-01T13:00:00Z (artifact auto-linked (PR-body citation)), row still in in_progress"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
}

// TestAttentionContainerReady — the re-entry signal (M13, LIA-524): a
// blocked container row whose children ALL went terminal is marked; a
// row with an open child is not; the mark clears when the row leaves
// blocked (re-entry stays the agent's/owner's act — no auto-move).
func TestAttentionContainerReady(t *testing.T) {
	wf := longTTLWorkflow()
	wf.Review.GatedBy = "reviewer" // the rollup reflex is gated: no auto-move
	e := newEnv(t, wf)
	// The parent carries a reviewer: the rollup reflex is GATED (the
	// rollup-ready event, no auto-move), so the blocked container can
	// actually sit with all children terminal — the LIA-524 instance.
	// (An un-gated blocked container auto-rolls to done the tick its
	// last child goes terminal and never reaches the mark.)
	parent := e.add(t, "container", func(s *model.TaskSpec) { s.Reviewer = "a2" }).Key
	c1 := e.add(t, "child 1", func(s *model.TaskSpec) { s.Parent = parent }).Key
	c2 := e.add(t, "child 2", func(s *model.TaskSpec) { s.Parent = parent }).Key

	// Park the parent with an open child: no container-ready mark (the
	// block-with-reason convention names the condition; nothing has come).
	e.move(t, parent, "ready", "", "a1")
	e.move(t, parent, "blocked", "waiting on the children", "a1")
	if n := e.sweep(t); n != 0 {
		t.Fatalf("sweep changes = %d, want 0 (open child)", n)
	}
	if task := e.task(t, parent); task.AttentionReason != nil {
		t.Fatalf("mark with an open child = %q, want none", *task.AttentionReason)
	}

	// Both children terminal (a cancelled child closes the container):
	// the re-entry has come — the sweep marks the row.
	e.move(t, c1, "cancelled", "out of scope", "a1")
	e.move(t, c2, "cancelled", "out of scope", "a1")
	e.clock.advance(time.Hour)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1", n)
	}
	want := "container-ready: all 2 children terminal — re-entry: ready, claim, close citing child states"
	if task := e.task(t, parent); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}

	// Re-armed (left blocked): the mark clears the next tick.
	e.move(t, parent, "ready", "re-entry: all children terminal", "a1")
	if n := e.sweep(t); n != 1 {
		t.Fatalf("clear changes = %d, want 1", n)
	}
	if task := e.task(t, parent); task.AttentionReason != nil {
		t.Fatalf("mark after re-arm = %q, want cleared", *task.AttentionReason)
	}
}

// TestAttentionMergedPRNeedsAll — a row with two PR artifacts is marked
// only when EVERY one has a merged fact; the mark lists them all, sorted.
func TestAttentionMergedPRNeedsAll(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "two PRs", "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "8"}, {Kind: "pr", Ref: "7"}}, "a1")

	e.clock.advance(time.Hour)
	m1 := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC)
	e.report(t, key, model.PRFactReport{
		PR: "7", State: model.PRStateMerged, MergedAt: &m1, MergeCommit: "aaaa",
	}, "a1")
	e.clock.advance(30 * time.Minute)
	e.report(t, key, model.PRFactReport{PR: "8", State: model.PRStateOpen}, "a1")

	// One open, one merged: "all merged" is undeterminable — no mark.
	if n := e.sweep(t); n != 0 {
		t.Fatalf("with an open PR: %d mark changes, want 0", n)
	}

	// The second merges: marked, both PRs listed sorted by ref.
	e.clock.advance(time.Hour)
	m2 := time.Date(2026, 1, 1, 15, 30, 0, 0, time.UTC)
	e.report(t, key, model.PRFactReport{
		PR: "8", State: model.PRStateMerged, MergedAt: &m2, MergeCommit: "bbbb",
	}, "a1")
	if n := e.sweep(t); n != 1 {
		t.Fatalf("all merged: %d mark changes, want 1", n)
	}
	want := "merged-pr: PR 7 merged 2026-01-01T13:00:00Z (artifact set by assignee), PR 8 merged 2026-01-01T15:30:00Z (artifact set by assignee), row still in in_progress"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
}

// TestAttentionMergedPRBeatsReviewStale — a review row with all PRs merged
// carries the merged-pr mark, not review-stale (highest priority wins).
func TestAttentionMergedPRBeatsReviewStale(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "merged and in review", "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "7"}}, "a1")
	e.clock.advance(time.Hour)
	mergedAt := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC)
	e.report(t, key, model.PRFactReport{
		PR: "7", State: model.PRStateMerged, MergedAt: &mergedAt, MergeCommit: "deadbeef",
	}, "a1")
	setReviewer(t, e, key, "a1")
	e.move(t, key, "review", "ready for review", "a1")
	// 12h+ into review: review-stale is true, but merged-pr wins.
	e.clock.advance(12*time.Hour + time.Minute)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1", n)
	}
	want := "merged-pr: PR 7 merged 2026-01-01T13:00:00Z (artifact set by assignee), row still in review"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
}

// TestAttentionReviewerDeadBeatsReviewStale — a review row past the
// review-stale threshold whose reviewer is dead carries the reviewer-dead
// mark (the more specific cause wins review-stale) and the PR-fact suffix.
func TestAttentionReviewerDeadBeatsReviewStale(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "stale and unreviewed", "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "7"}}, "a1")
	e.clock.advance(time.Hour)
	e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")
	// The open fact puts the row into the merge-wait state: the next
	// reap point sets the awaiting-merge mark (M12, LIA-218) — an
	// engine write that bumps the version, so the version-sensitive
	// writes below read it fresh.
	if n := e.tick(t); n != 0 {
		t.Fatalf("nothing is expired (24h TTL), tick reaped %d", n)
	}
	setReviewer(t, e, key, "a1") // dave: never touched this board
	e.move(t, key, "review", "ready for review", "a1")

	// 12h+ into review: review-stale is true too, but the dead reviewer
	// is the named cause.
	e.clock.advance(12*time.Hour + time.Minute)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1", n)
	}
	want := "reviewer-dead: reviewer dave has never touched this board (window 5m); PR 7 open"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
}

// TestAttentionThresholdOverride — a per-board workflow attention field
// overrides the engine defaults; the mark pins the overridden span.
func TestAttentionThresholdOverride(t *testing.T) {
	wf := longTTLWorkflow()
	wf.Attention = model.AttentionConf{ActiveStaleMin: 30}
	e := newEnv(t, wf)
	key := e.holdActive(t, "short-stale board", "a1")

	// 29 minutes: under even the override.
	e.clock.advance(29 * time.Minute)
	if n := e.sweep(t); n != 0 {
		t.Fatalf("at 29m: %d mark changes, want 0", n)
	}
	// 45 minutes: past the overridden 30m (the 4h default would not fire).
	e.clock.advance(16 * time.Minute)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("at 45m: %d mark changes, want 1", n)
	}
	want := "active-stale: no row events since 2026-01-01T12:00:00Z (>=30m)"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
}

// TestAttentionYoungAndTerminalRows — fresh rows and terminal rows are
// never marked, whatever the clock.
func TestAttentionYoungAndTerminalRows(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	e.holdActive(t, "young active row", "a1")
	doneKey := e.holdActive(t, "already done", "b1")
	e.done(t, doneKey, "done", "b1")
	readyKey := e.add(t, "young ready row", nil).Key
	e.move(t, readyKey, "ready", "", "setup")

	e.clock.advance(48 * time.Hour)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (only the young active row)", n)
	}
	if task := e.task(t, doneKey); task.AttentionReason != nil {
		t.Fatalf("mark on a done row = %q", *task.AttentionReason)
	}
	if task := e.task(t, readyKey); task.AttentionReason != nil {
		t.Fatalf("mark on a ready row = %q", *task.AttentionReason)
	}
	if task := e.task(t, e.add(t, "never touched", nil).Key); task.AttentionReason != nil {
		t.Fatalf("mark on a backlog row = %q", *task.AttentionReason)
	}
}

// LIA-530 — the stale-mark prune: a mark set while the row waited must
// not survive the row's move to a terminal status. The sweep computes
// no mark for an end-role row, so the first tick after the terminal
// move clears the stored one (the stats attention list then surfaces
// nothing for the row — the stats-side pin is
// TestStatsTerminalRowSurfacesNothing).
func TestAttentionStaleMarkClearsOnTerminal(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "silent active row", "a1")

	// A live mark: the row waits past the active-stale threshold.
	e.clock.advance(4*time.Hour + time.Minute)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (active-stale)", n)
	}
	if got := markOf(e.task(t, key)); !strings.HasPrefix(got, "active-stale") {
		t.Fatalf("mark = %q, want the active-stale class", got)
	}

	// The row goes terminal while the mark stands: the next sweep
	// clears it (a terminal row carries no pending decision, M13
	// LIA-530).
	e.done(t, key, "shipped", "a1")
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (the clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark on a done row = %q, want cleared", *task.AttentionReason)
	}
}

// terminal-prs fires on a non-terminal row whose referenced PRs all have
// terminal facts but not all are merged (the closed-unmerged twin, M12
// LIA-206): the merged ones already landed, the closed ones will never
// merge. The all-merged case stays the merged-pr class, and a still-open
// PR keeps both marks off (not everything is terminal yet).
func TestAttentionTerminalPRs(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "landed through a duplicate", "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "8"}, {Kind: "pr", Ref: "7"}}, "a1")
	ts := e.clock.now.Add(-time.Hour)
	e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "c1"}, "a1")
	e.report(t, key, model.PRFactReport{PR: "8", State: model.PRStateClosed}, "a1")

	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (terminal-prs)", n)
	}
	if got, want := markOf(e.task(t, key)),
		"terminal-prs: PR 7 merged "+ts.UTC().Format(time.RFC3339)+", PR 8 closed, row still in in_progress"; got != want {
		t.Fatalf("attention_reason = %q, want %q", got, want)
	}

	// All merged stays the merged-pr class (checked first).
	key2 := e.holdActive(t, "all merged", "a2")
	e.patchArtifacts(t, key2, []model.Artifact{{Kind: "pr", Ref: "9"}, {Kind: "pr", Ref: "10"}}, "a2")
	e.report(t, key2, model.PRFactReport{PR: "9", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "c2"}, "a2")
	e.report(t, key2, model.PRFactReport{PR: "10", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "c3"}, "a2")
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (merged-pr)", n)
	}
	if got := markOf(e.task(t, key2)); !strings.HasPrefix(got, "merged-pr: ") {
		t.Fatalf("attention_reason = %q, want the merged-pr class", got)
	}

	// One PR still open: neither mark fires.
	key3 := e.holdActive(t, "one still open", "a3")
	e.patchArtifacts(t, key3, []model.Artifact{{Kind: "pr", Ref: "11"}, {Kind: "pr", Ref: "12"}}, "a3")
	e.report(t, key3, model.PRFactReport{PR: "11", State: model.PRStateOpen}, "a3")
	e.report(t, key3, model.PRFactReport{PR: "12", State: model.PRStateClosed}, "a3")
	if n := e.sweep(t); n != 0 {
		t.Fatalf("sweep changes = %d, want 0 (one PR still open)", n)
	}
	if task := e.task(t, key3); task.AttentionReason != nil {
		t.Fatalf("attention_reason = %q, want none", *task.AttentionReason)
	}
}

// A stale mark on a row carrying kind="pr" artifacts renders the PR facts
// beside the threshold clause (M11 LIA-120); a fact with no observed
// state carries its error class instead (M12, LIA-206) — the blind-poller
// drift, where the poller's token lost access to the repo and every PR
// 404s, so the row sits parked on "owner merges PR N" without the mark
// saying the poller cannot see the PR at all.
func TestAttentionStaleMarkCarriesErrorClass(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "parked on a merge", "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "119"}}, "a1")
	e.report(t, key, model.PRFactReport{PR: "119", ErrorClass: model.PRErrorNotFound}, "a1")
	e.move(t, key, "blocked", "wait: owner merges PR 119", "a1")
	e.clock.advance(12*time.Hour + time.Minute)

	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (blocked-stale)", n)
	}
	got := markOf(e.task(t, key))
	if !strings.HasPrefix(got, "blocked-stale: no row events since ") ||
		!strings.HasSuffix(got, "(>=12h); PR 119 not-found") {
		t.Fatalf("attention_reason = %q, want the blocked-stale mark with the not-found suffix", got)
	}
}

// TestAttentionPRStalledUnobserved — the observation-stall class (M13,
// LIA-516), sub-condition 1: an active merge-wait row with a kind="pr"
// artifact and NO fact (the poller has never observed the ref) is marked
// the tick after the artifact lands — absence is the signal, no window —
// and the mark clears the tick the first observation lands.
func TestAttentionPRStalledUnobserved(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "merge wait, no eyes", "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "7"}}, "a1")

	e.clock.advance(time.Minute)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (pr-stalled)", n)
	}
	want := "pr-stalled: PR 7 unobserved, row still in in_progress"
	if got := markOf(e.task(t, key)); got != want {
		t.Fatalf("attention_reason = %q, want %q", got, want)
	}

	// The first observation lands: the condition resolves, the mark clears.
	e.clock.advance(5 * time.Minute)
	e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after the first observation: %d mark changes, want 1 (the clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark after a fresh observation = %q, want cleared", *task.AttentionReason)
	}
}

// TestAttentionPRStalledErrorClass — sub-condition 2: a fact carrying an
// error class (the poller is up and the last read failed — the rate-limit
// case, the 2026-11-24 instance) is marked "observing as <class>"
// immediately (the class is the signal, no window), stateful or
// stateless, and clears the tick a state observation lands (which also
// clears the stored class).
func TestAttentionPRStalledErrorClass(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "merge wait, budget exhausted", "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "7"}}, "a1")

	// The first read 403s: an error observation (row only, no event).
	e.report(t, key, model.PRFactReport{PR: "7", ErrorClass: model.PRErrorRateLimited}, "a1")
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (pr-stalled)", n)
	}
	want := "pr-stalled: PR 7 observing as rate-limited, row still in in_progress"
	if got := markOf(e.task(t, key)); got != want {
		t.Fatalf("attention_reason = %q, want %q", got, want)
	}

	// A state observation lands: the condition resolves, the mark clears.
	e.clock.advance(16 * time.Minute) // past the window: without the state it would go stale
	e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after the state observation: %d mark changes, want 1 (the clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark after a state observation = %q, want cleared", *task.AttentionReason)
	}
}

// TestAttentionPRStalledNoObservation — sub-condition 3: a fact whose
// last observation (state or error) is past the fixed window
// (PRStalledWindow — the dead-poller case: nothing refreshes
// last_reported) is marked with the absolute stamp; the boundary is
// strict; a fresh observation of ANY class changes the mark (a fresh
// error observation moves the row to the error-class instance).
func TestAttentionPRStalledNoObservation(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "merge wait, poller down", "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "7"}}, "a1")

	e.clock.advance(time.Hour)
	e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")
	reportedAt := e.clock.now

	// Exactly at the window: not yet stale (strict >).
	e.clock.advance(PRStalledWindow)
	if n := e.sweep(t); n != 0 {
		t.Fatalf("at the window: %d mark changes, want 0", n)
	}

	// One second past: marked, with the absolute last_reported stamp.
	e.clock.advance(time.Second)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("past the window: %d mark changes, want 1 (pr-stalled)", n)
	}
	want := "pr-stalled: PR 7 no observation since " + reportedAt.UTC().Format(time.RFC3339) +
		", row still in in_progress"
	if got := markOf(e.task(t, key)); got != want {
		t.Fatalf("attention_reason = %q, want %q", got, want)
	}

	// A fresh ERROR observation refreshes last_reported: the condition
	// instance changes (stale -> the error class), the mark is rewritten.
	e.clock.advance(5 * time.Minute)
	e.report(t, key, model.PRFactReport{PR: "7", ErrorClass: model.PRErrorUnreachable}, "a1")
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after the error observation: %d mark changes, want 1", n)
	}
	want2 := "pr-stalled: PR 7 observing as unreachable, row still in in_progress"
	if got := markOf(e.task(t, key)); got != want2 {
		t.Fatalf("attention_reason = %q, want %q", got, want2)
	}
}

// TestAttentionPRStalledActiveOnly — the role gate: the class is for
// merge-wait rows (the active role). A ready row with an unobserved PR
// artifact is not marked (the row is not yet waiting on the merge); the
// tick it claims, it is. The artifact rides the creation (the create
// surface's law, M13 LIA-504): the patch surface is assignee-gated, and
// an unclaimed ready row has no assignee to set it.
func TestAttentionPRStalledActiveOnly(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.add(t, "ready row with a PR", func(s *model.TaskSpec) {
		s.Artifacts = []model.Artifact{{Kind: "pr", Ref: "7"}}
	}).Key
	e.move(t, key, "ready", "", "setup")

	if n := e.sweep(t); n != 0 {
		t.Fatalf("ready role: %d mark changes, want 0 (active only)", n)
	}

	// The tick it claims: the wait begins, the mark lands.
	e.claim(t, "a1")
	e.clock.advance(time.Minute)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("claimed: %d mark changes, want 1 (pr-stalled)", n)
	}
	want := "pr-stalled: PR 7 unobserved, row still in in_progress"
	if got := markOf(e.task(t, key)); got != want {
		t.Fatalf("attention_reason = %q, want the unobserved mark", got)
	}
}

// TestAttentionPRStalledPriority — the class sits between the
// terminal-PR classes and the schedule classes: a merged fact (the board
// HAS seen the PR) tells the row's story better than the observation
// gap; an invisible wait outranks a schedule violation.
func TestAttentionPRStalledPriority(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())

	// A merged fact gone stale: merged-pr wins (checked first).
	key1 := e.holdActive(t, "merged and blind", "a1")
	e.patchArtifacts(t, key1, []model.Artifact{{Kind: "pr", Ref: "7"}}, "a1")
	e.clock.advance(time.Hour)
	mergedAt := e.clock.now.Add(-time.Minute)
	e.report(t, key1, model.PRFactReport{
		PR: "7", State: model.PRStateMerged, MergedAt: &mergedAt, MergeCommit: "c1",
	}, "a1")
	e.clock.advance(20 * time.Minute) // the merged fact is stale too
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (merged-pr)", n)
	}
	if got := markOf(e.task(t, key1)); !strings.HasPrefix(got, "merged-pr: ") {
		t.Fatalf("attention_reason = %q, want the merged-pr class", got)
	}

	// Past due AND unobserved: pr-stalled wins (checked before overdue).
	key2 := e.holdActive(t, "due and blind", "a2")
	e.patchArtifacts(t, key2, []model.Artifact{{Kind: "pr", Ref: "8"}}, "a2")
	dueS := "2026-01-01T13:00:00Z"
	v := e.task(t, key2).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key2, TaskPatch{Due: &dueS}, &v, "a2"); err != nil {
		t.Fatalf("patch due: %v", err)
	}
	e.clock.advance(2 * time.Hour)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (pr-stalled)", n)
	}
	if got := markOf(e.task(t, key2)); got != "pr-stalled: PR 8 unobserved, row still in in_progress" {
		t.Fatalf("attention_reason = %q, want the pr-stalled class", got)
	}
}

// TestAttentionPRStalledListsUnhealthyRefs — a row with two PRs: the
// mark lists only the unhealthy refs (a healthy ref's state is no reason
// for the class — the PR-fact suffix's job).
func TestAttentionPRStalledListsUnhealthyRefs(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "one blind, one seen", "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "8"}, {Kind: "pr", Ref: "7"}}, "a1")
	e.clock.advance(time.Hour)
	e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")

	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (pr-stalled)", n)
	}
	want := "pr-stalled: PR 8 unobserved, row still in in_progress"
	if got := markOf(e.task(t, key)); got != want {
		t.Fatalf("attention_reason = %q, want %q (PR 7 is healthy — not listed)", got, want)
	}
}

// TestAttentionOverdue — class (d”): an active row past its due date is
// marked (LIA-248): the task-owned schedule violation. Unlike the stale
// classes, recency never resolves it — a chatty row one minute past due
// is still overdue — and it clears when the due moves past now or the
// row leaves the active role. The sweep never moves the row.
func TestAttentionOverdue(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "scheduled row", "a1")

	// Due two hours from t0 (2026-01-01T12:00:00Z).
	dueS := "2026-01-01T14:00:00Z"
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Due: &dueS}, &v, "a1"); err != nil {
		t.Fatalf("patch due: %v", err)
	}

	// One minute before the due: not yet overdue (strict after), even
	// though the row is silent.
	e.clock.advance(1*time.Hour + 59*time.Minute)
	if n := e.sweep(t); n != 0 {
		t.Fatalf("before the due: %d mark changes, want 0", n)
	}

	// One minute past it (14:01, the strict `After` boundary): one
	// mark, with the exact byte contract.
	e.clock.advance(2 * time.Minute)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("past the due: %d mark changes, want 1", n)
	}
	task := e.task(t, key)
	want := "overdue: due 2026-01-01T14:00:00Z, row still in in_progress"
	if task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
	// The sweep never moves the row.
	if task.Status != "in_progress" {
		t.Fatalf("status = %s, want in_progress (no auto-moves)", task.Status)
	}
	// Marked exactly once: a second sweep writes nothing.
	if n := e.sweep(t); n != 0 {
		t.Fatalf("second sweep: %d mark changes, want 0", n)
	}

	// Recency never resolves a schedule violation: a comment (row
	// activity that would clear the stale classes) leaves the mark.
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "still on it", "", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if n := e.sweep(t); n != 0 {
		t.Fatalf("after activity, row still past due: %d mark changes, want 0", n)
	}
	if mark := markOf(e.task(t, key)); mark != want {
		t.Fatalf("mark after activity = %q, want %q (recency never resolves overdue)", mark, want)
	}

	// Moving the due past now resolves the condition: the mark clears.
	next := "2026-01-01T15:00:00Z"
	v = e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Due: &next}, &v, "a1"); err != nil {
		t.Fatalf("patch due again: %v", err)
	}
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after the due moved: %d mark changes, want 1 (the clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark after the due moved = %q, want cleared", *task.AttentionReason)
	}
}

// TestAttentionDueOverdue — class (d”'): the opt-in bool (M13,
// LIA-350): any NON-END-ROLE row past its due date is marked — the
// general case of the active-role overdue class. The ready role has no
// stale class at all, so a ready row past due with no traffic was
// invisible on every attention surface before this mark.
func TestAttentionDueOverdue(t *testing.T) {
	wf := longTTLWorkflow()
	wf.Attention.DueOverdue = true
	e := newEnv(t, wf)

	due := time.Date(2026, 1, 1, 14, 0, 0, 0, time.UTC)

	// A: a ready row past due — the general case.
	a := e.add(t, "ready past due", func(s *model.TaskSpec) { s.Due = &due }).Key
	e.move(t, a, "ready", "", "setup")
	// B: a closed row past due — the end role is out of scope.
	b := e.add(t, "closed past due", func(s *model.TaskSpec) { s.Due = &due }).Key
	e.move(t, b, "ready", "", "setup")
	e.done(t, b, "closed", "setup")
	// C: a ready row with no due — there is no schedule to read.
	c := e.add(t, "no due", nil).Key
	e.move(t, c, "ready", "", "setup")
	// D: a ready row whose due is still one hour ahead — strict after.
	future := time.Date(2026, 1, 1, 16, 0, 0, 0, time.UTC)
	d := e.add(t, "due in four hours", func(s *model.TaskSpec) { s.Due = &future }).Key
	e.move(t, d, "ready", "", "setup")

	// 15:00Z: A is one hour past due; D is one hour short.
	e.clock.advance(3 * time.Hour)
	since := e.lastSeq(t)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep: %d mark changes, want 1 (only A)", n)
	}
	want := "due-overdue: due 2026-01-01T14:00:00Z, row still in ready"
	task := e.task(t, a)
	if task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
	// The sweep never moves the row.
	if task.Status != "ready" {
		t.Fatalf("status = %s, want ready (no auto-moves)", task.Status)
	}
	// The mark is a task-patched event by the system actor.
	evs := e.attentionEvents(t, since)
	if len(evs) != 1 || evs[0].Actor != "board" {
		t.Fatalf("mark events = %+v, want one task-patched by board", evs)
	}
	// The other three rows carry no mark.
	for _, k := range []string{b, c, d} {
		if mark := markOf(e.task(t, k)); mark != "<nil>" {
			t.Fatalf("mark on %s = %q, want none", k, mark)
		}
	}
	// Marked exactly once: the mark is absolute (the due instant), so a
	// second sweep writes nothing.
	if n := e.sweep(t); n != 0 {
		t.Fatalf("second sweep: %d mark changes, want 0", n)
	}
}

// TestAttentionDueOverdueOff — the class is opt-in: with the config
// ABSENT (a byte-for-byte board today) a ready row past its due date is
// not marked; an explicit false is the same value on the wire
// (omitempty).
func TestAttentionDueOverdueOff(t *testing.T) {
	due := time.Date(2026, 1, 1, 14, 0, 0, 0, time.UTC)

	// Absent — today's board.
	e := newEnv(t, longTTLWorkflow())
	key := e.add(t, "ready past due, window absent", func(s *model.TaskSpec) { s.Due = &due }).Key
	e.move(t, key, "ready", "", "setup")
	e.clock.advance(3 * time.Hour)
	if n := e.sweep(t); n != 0 {
		t.Fatalf("absent config: %d mark changes, want 0 (byte-for-byte today)", n)
	}
	if mark := markOf(e.task(t, key)); mark != "<nil>" {
		t.Fatalf("absent config: mark = %q, want none", mark)
	}

	// Explicit false — the wire form a client sends (omitempty).
	wf := longTTLWorkflow()
	wf.Attention.DueOverdue = false
	e2 := newEnv(t, wf)
	key2 := e2.add(t, "ready past due, window false", func(s *model.TaskSpec) { s.Due = &due }).Key
	e2.move(t, key2, "ready", "", "setup")
	e2.clock.advance(3 * time.Hour)
	if n := e2.sweep(t); n != 0 {
		t.Fatalf("false config: %d mark changes, want 0", n)
	}
	if mark := markOf(e2.task(t, key2)); mark != "<nil>" {
		t.Fatalf("false config: mark = %q, want none", mark)
	}
}

// TestAttentionDueOverdueReassert — the mark is STATE, not a one-shot:
// activity on the row (a comment — the resolver of the stale family)
// never resolves a schedule violation; the mark survives the activity
// and the next tick byte-identical, and the version is stable (the
// sweep rewrites nothing while the mark stands).
func TestAttentionDueOverdueReassert(t *testing.T) {
	wf := longTTLWorkflow()
	wf.Attention.DueOverdue = true
	e := newEnv(t, wf)
	due := time.Date(2026, 1, 1, 14, 0, 0, 0, time.UTC)
	key := e.add(t, "ready row, recency", func(s *model.TaskSpec) { s.Due = &due }).Key
	e.move(t, key, "ready", "", "setup")
	e.clock.advance(3 * time.Hour)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep: %d mark changes, want 1", n)
	}
	want := "due-overdue: due 2026-01-01T14:00:00Z, row still in ready"
	if mark := markOf(e.task(t, key)); mark != want {
		t.Fatalf("mark = %q, want %q", mark, want)
	}
	v := e.task(t, key).Version
	if n := e.sweep(t); n != 0 {
		t.Fatalf("second sweep: %d mark changes, want 0", n)
	}
	// A comment is row activity (it would clear the stale classes): the
	// schedule violation stands, the mark is not rewritten, and the
	// version does not move.
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "still on it", "", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if n := e.sweep(t); n != 0 {
		t.Fatalf("after activity, row still past due: %d mark changes, want 0", n)
	}
	if mark := markOf(e.task(t, key)); mark != want {
		t.Fatalf("mark after activity = %q, want %q (recency never resolves a schedule)", mark, want)
	}
	if v2 := e.task(t, key).Version; v2 != v {
		t.Fatalf("version moved %d -> %d: the standing mark must not rewrite", v, v2)
	}
}

// TestAttentionDueOverdueCleared — the condition resolves on the
// EXISTING surface: pushing the due past now (the due field is
// patchable today, LIA-248 — no new patch field in this row) clears
// the mark the next tick, and closing the row clears it too.
func TestAttentionDueOverdueCleared(t *testing.T) {
	wf := longTTLWorkflow()
	wf.Attention.DueOverdue = true
	e := newEnv(t, wf)
	due := time.Date(2026, 1, 1, 14, 0, 0, 0, time.UTC)

	// k1: the due gets pushed past now.
	k1 := e.add(t, "ready row, due pushed", func(s *model.TaskSpec) { s.Due = &due }).Key
	e.move(t, k1, "ready", "", "setup")
	// k2: the row gets closed.
	k2 := e.add(t, "ready row, closed", func(s *model.TaskSpec) { s.Due = &due }).Key
	e.move(t, k2, "ready", "", "setup")

	// 15:00Z: both rows are one hour past due.
	e.clock.advance(3 * time.Hour)
	if n := e.sweep(t); n != 2 {
		t.Fatalf("sweep: %d mark changes, want 2 (k1 and k2)", n)
	}
	want := "due-overdue: due 2026-01-01T14:00:00Z, row still in ready"
	for _, k := range []string{k1, k2} {
		if mark := markOf(e.task(t, k)); mark != want {
			t.Fatalf("mark on %s = %q, want %q", k, mark, want)
		}
	}

	// k1: the due moves past now — the condition resolves.
	next := "2026-01-01T16:00:00Z"
	v := e.task(t, k1).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, k1, TaskPatch{Due: &next}, &v, "a1"); err != nil {
		t.Fatalf("patch due: %v", err)
	}
	since := e.lastSeq(t)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after the due moved: %d mark changes, want 1 (the k1 clear)", n)
	}
	if mark := markOf(e.task(t, k1)); mark != "<nil>" {
		t.Fatalf("mark after the due moved = %q, want cleared", mark)
	}
	evs := e.attentionEvents(t, since)
	if len(evs) != 1 {
		t.Fatalf("clear events = %+v, want one", evs)
	}
	if f, ok := evs[0].Data.(map[string]any)["fields"].(map[string]any); !ok || f["attention_reason"] != nil {
		t.Fatalf("clear event data = %v, want attention_reason null", evs[0].Data)
	}

	// k2: the row ends (done is the end role) — the mark clears.
	e.done(t, k2, "closed", "a1")
	since = e.lastSeq(t)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after done: %d mark changes, want 1 (the k2 clear)", n)
	}
	if mark := markOf(e.task(t, k2)); mark != "<nil>" {
		t.Fatalf("mark on a done row = %q, want cleared", mark)
	}
}

// TestAttentionDueOverduePriority — the schedule family outranks the
// reviewer/stale families, but the more specific active-role class
// wins inside the family: an ACTIVE row past due keeps the overdue
// mark (it is checked first), while a REVIEW row past due carries the
// due-overdue mark instead of any stale-family diagnosis.
func TestAttentionDueOverduePriority(t *testing.T) {
	wf := longTTLWorkflow()
	wf.Attention.DueOverdue = true
	e := newEnv(t, wf)
	due := time.Date(2026, 1, 1, 14, 0, 0, 0, time.UTC)

	// a: an active row past due — the more specific active-role class.
	a := e.add(t, "active past due", func(s *model.TaskSpec) { s.Due = &due }).Key
	e.move(t, a, "ready", "", "setup")
	e.claim(t, "a1")

	// b: a review row past due — due-overdue must outrank the
	// reviewer/stale families (row state unchanged since t0: 3h later
	// it is nowhere near the 12h review-stale default, but the class
	// must still win on priority, not on the threshold).
	b := e.add(t, "review past due", func(s *model.TaskSpec) { s.Due = &due }).Key
	e.move(t, b, "ready", "", "setup")
	e.claim(t, "a2")
	setReviewer(t, e, b, "a2") // the fixed third-party reviewer
	e.move(t, b, "review", "ready for review", "a2")
	// Keep the reviewer alive on this board at sweep time (a dead
	// reviewer would be the named cause the schedule mark is tested
	// against — due-overdue outranks it, but the test is about the
	// schedule-vs-stale priority, not liveness).
	if err := e.core.TouchAgent(e.ctx(), e.board, "dave"); err != nil {
		t.Fatalf("touch dave: %v", err)
	}

	e.clock.advance(3 * time.Hour)
	if n := e.sweep(t); n != 2 {
		t.Fatalf("sweep: %d mark changes, want 2", n)
	}
	wantA := "overdue: due 2026-01-01T14:00:00Z, row still in in_progress"
	if mark := markOf(e.task(t, a)); mark != wantA {
		t.Fatalf("mark on the active row = %q, want %q (the active-role class wins inside the family)", mark, wantA)
	}
	wantB := "due-overdue: due 2026-01-01T14:00:00Z, row still in review"
	if mark := markOf(e.task(t, b)); mark != wantB {
		t.Fatalf("mark on the review row = %q, want %q (the schedule outranks the stale families)", mark, wantB)
	}
}

// TestAttentionReviewUnclaimed — class (b”): a [review] row unclaimed
// in ready with no row events past the threshold is marked (the
// AGENTS.md review-row-stall convention's engine twin, LIA-594). The
// boundary is strict; the mark is written exactly once; activity
// restarts the wait (the mark clears, then returns pinned to the new
// anchor); a label-less ready row and a backlog row are untouched; and
// the mark clears when the row is claimed — the sweep itself never
// moves the row.
func TestAttentionReviewUnclaimed(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.addAs(t, "cross-review row", "a1", reviewSpec()).Key
	e.move(t, key, "ready", "", "setup")
	// A label-less ready row and a [review] row parked in the backlog
	// sit beside it: neither is a stalled unclaimed review row, no
	// matter how the clock runs.
	plain := e.add(t, "plain ready row", nil).Key
	e.move(t, plain, "ready", "", "setup")
	parked := e.add(t, "parked review row", reviewSpec()).Key

	// 1h59m: one minute under the 2h default.
	e.clock.advance(119 * time.Minute)
	if n := e.sweep(t); n != 0 {
		t.Fatalf("at 1h59m: %d mark changes, want 0", n)
	}
	// 2h+1m: past the threshold (strict — exactly 2h would not fire).
	e.clock.advance(2 * time.Minute)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("at 2h+1m: %d mark changes, want 1", n)
	}
	want := "review-unclaimed: no row events since 2026-01-01T12:00:00Z (>=2h), unclaimed in ready"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
	if task := e.task(t, plain); task.AttentionReason != nil {
		t.Fatalf("mark on a label-less ready row = %q", *task.AttentionReason)
	}
	if task := e.task(t, parked); task.AttentionReason != nil {
		t.Fatalf("mark on a backlog row = %q", *task.AttentionReason)
	}

	// Marked exactly once: a second sweep writes nothing.
	if n := e.sweep(t); n != 0 {
		t.Fatalf("second sweep: %d mark changes, want 0", n)
	}

	// Activity restarts the wait: a comment clears the mark the next
	// tick, and the clock then runs from the comment.
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "is anyone there?", "", "a2"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	e.clock.advance(time.Hour) // 1h past the comment: under the threshold
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after the comment: %d mark changes, want 1 (the clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark after the comment = %q, want cleared", *task.AttentionReason)
	}
	// 2h+1m past the comment: marked again, pinned to the comment.
	e.clock.advance(time.Hour + time.Minute)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("at 2h+1m past the comment: %d mark changes, want 1", n)
	}
	wantRe := "review-unclaimed: no row events since 2026-01-01T14:01:00Z (>=2h), unclaimed in ready"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != wantRe {
		t.Fatalf("mark after the comment age-out = %q, want %q", markOf(task), wantRe)
	}

	// The claim clears it: the row leaves ready, and the sweep never
	// moved it there — the claim did.
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, "a2"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if task := e.task(t, key); task.Status != "in_progress" {
		t.Fatalf("status = %s, want in_progress (the claim moves it, not the sweep)", task.Status)
	}
	if n := e.sweep(t); n != 1 {
		t.Fatalf("after the claim: %d mark changes, want 1 (the clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark on a claimed row = %q, want cleared", *task.AttentionReason)
	}
}

// TestAttentionReviewUnclaimedOverride — the threshold rides the
// board-setting surface: a board with attention.review_unclaimed_min
// set marks at that window, not the engine default (configuration.md
// drift-guard keeps the doc row honest).
func TestAttentionReviewUnclaimedOverride(t *testing.T) {
	wf := longTTLWorkflow()
	wf.Attention = model.AttentionConf{ReviewUnclaimedMin: 30}
	e := newEnv(t, wf)
	key := e.addAs(t, "short-stall board", "a1", reviewSpec()).Key
	e.move(t, key, "ready", "", "setup")

	// 29 minutes: under even the override.
	e.clock.advance(29 * time.Minute)
	if n := e.sweep(t); n != 0 {
		t.Fatalf("at 29m: %d mark changes, want 0", n)
	}
	// 31 minutes: past the overridden 30m (the 2h default would not
	// fire).
	e.clock.advance(2 * time.Minute)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("at 31m: %d mark changes, want 1", n)
	}
	want := "review-unclaimed: no row events since 2026-01-01T12:00:00Z (>=30m), unclaimed in ready"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}
}

// TestAttentionReviewClass — R5's visibility (the review-rules
// rollout, LIA-729): the attention entry carries the row's recorded
// review class (R1's decision) — the human-class row reads as the
// one-click approval, the agent-class row as the machine's lane, the
// uncomputed row with no class at all (the pre-routing world).
func TestAttentionReviewClass(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "a row with a recorded class", "a1")
	setReviewer(t, e, key, "a1") // dave: never touched this board
	e.move(t, key, "review", "ready for review", "a1")
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (the reviewer-dead mark)", n)
	}

	// The agent class: the entry carries it (the machine's lane).
	if err := e.core.RecordReviewDecision(e.ctx(), e.board, key,
		model.ReviewDecision{Class: model.ReviewClassAgent, Reviewer: "dave", Reason: "the r5 pin", Rule: "r5"}, "owner"); err != nil {
		t.Fatalf("record agent decision: %v", err)
	}
	page, err := e.core.Attention(e.ctx(), e.board, "", 50, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("entries = %d, want 1", len(page.Items))
	}
	if got := page.Items[0].Task.ReviewClass; got != "agent" {
		t.Fatalf("entry review_class = %q, want agent", got)
	}

	// The human class: the owner's verdict is the pending decision.
	if err := e.core.RecordReviewDecision(e.ctx(), e.board, key,
		model.ReviewDecision{Class: model.ReviewClassHuman, Reviewer: "owner", Reason: "the r5 pin", Rule: "r5"}, "owner"); err != nil {
		t.Fatalf("record human decision: %v", err)
	}
	page, _ = e.core.Attention(e.ctx(), e.board, "", 50, 0)
	if got := page.Items[0].Task.ReviewClass; got != "human" {
		t.Fatalf("entry review_class = %q, want human", got)
	}

	// The cleared decision: the uncomputed reading stands (no class).
	if err := e.core.ClearReviewDecision(e.ctx(), e.board, key, "owner"); err != nil {
		t.Fatalf("clear decision: %v", err)
	}
	page, _ = e.core.Attention(e.ctx(), e.board, "", 50, 0)
	if got := page.Items[0].Task.ReviewClass; got != "" {
		t.Fatalf("entry review_class = %q, want empty (cleared)", got)
	}
}
