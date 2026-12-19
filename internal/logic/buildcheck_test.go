// SPDX-License-Identifier: AGPL-3.0-only

// buildcheck_test.go — the post-merge build check's engine law
// (LIA-1213, docs/github-integration.md §9.1): the broken record's
// event + mark shape (actor board-poller, the sweep's mark text, no
// version bump, the row never moved), the clean record's episode-end
// (the standing mark clears; an unmarked row writes the event and
// nothing else), LastBuildCheck's event-derived state (the latest of
// either kind wins; nil on a board with no check), and the sweep's
// build-broken mark class (top priority — it beats merged-pr on the
// same row, applies only to the recorded task, and terminal rows carry
// no mark).
package logic

import (
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// brokenPR is the fixture row's PR ref.
const brokenPR = "42"

// holdBrokenPRTask puts a fresh row in the active role carrying the PR
// artifact the build records name.
func holdBrokenPRTask(t *testing.T, e *env, title string) string {
	t.Helper()
	key := e.holdActive(t, title, "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: brokenPR}}, "a1")
	return key
}

// buildEvents returns the board's build-check events (either kind).
func buildEvents(t *testing.T, e *env) []model.Event {
	t.Helper()
	var out []model.Event
	for _, ev := range e.events(t, 0) {
		if ev.Kind == model.EventBuildBroken || ev.Kind == model.EventBuildClean {
			out = append(out, ev)
		}
	}
	return out
}

// TestRecordBuildBroken — the failure record's three writes: the
// build-broken event (the audit trail), the build-broken mark (the
// owner-visible signal), and the task-patched event that carries the
// mark (the owner-push delivery shape). The row is NEVER moved and its
// version never bumped (the record is an observation, the sweep's mark
// law: SetAttention's version-bump-free write).
func TestRecordBuildBroken(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := holdBrokenPRTask(t, e, "the merge that broke the tree")
	before := e.task(t, key)

	err := e.core.RecordBuildBroken(e.ctx(), e.board, key, model.BuildBrokenRecord{
		PR: brokenPR, MergeCommit: "abc1234def", Detail: "error: could not compile `cursus`",
	})
	if err != nil {
		t.Fatalf("record: %v", err)
	}

	// The audit event: kind build-broken, actor board-poller (the
	// board's own observation, the RecordAutoMergeFailed precedent),
	// the data triple.
	var broken *model.Event
	for _, ev := range buildEvents(t, e) {
		if ev.Kind == model.EventBuildBroken {
			broken = &ev
			break
		}
	}
	if broken == nil {
		t.Fatal("no build-broken event")
	}
	if broken.Actor != model.PollerActor {
		t.Errorf("actor = %q, want %q", broken.Actor, model.PollerActor)
	}
	if broken.Task == nil || *broken.Task != key {
		t.Errorf("event task = %v, want %s", broken.Task, key)
	}
	d, _ := broken.Data.(map[string]any)
	if d["pr"] != brokenPR || d["merge_commit"] != "abc1234def" || d["detail"] != "error: could not compile `cursus`" {
		t.Errorf("data = %v, want the pr/merge_commit/detail triple", d)
	}

	// The mark: the sweep's text shape (the shared builder — byte-
	// identical to what desiredMark recomputes every tick).
	task := e.task(t, key)
	want := "build-broken: abc1234def: error: could not compile `cursus`"
	if task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q", markOf(task), want)
	}

	// The mark's activity record: the task-patched event under the
	// system actor (the owner-push channel's delivery shape).
	var patched bool
	for _, ev := range e.events(t, 0) {
		if ev.Kind != model.EventTaskPatched || ev.Actor != boardActor {
			continue
		}
		if fd, ok := ev.Data.(map[string]any); ok {
			if fields, ok := fd["fields"].(map[string]any); ok {
				if fields["attention_reason"] == want {
					patched = true
				}
			}
		}
	}
	if !patched {
		t.Error("no task-patched event carrying the mark (the owner-push delivery shape)")
	}

	// No mutation: the version is untouched and the row has not moved
	// (the check is detection, never gating — acceptance 3).
	after := e.task(t, key)
	if after.Version != before.Version {
		t.Errorf("version = %d, want %d (the record never bumps the row)", after.Version, before.Version)
	}
	if after.Status != before.Status {
		t.Errorf("status = %q, want %q (the row is never moved by the check)", after.Status, before.Status)
	}
}

// TestRecordBuildBrokenRefusals — the record's validation: the PR ref
// and the merge commit are required, the PR must be a kind="pr"
// artifact on the row (the identity law, mirrored), and the task must
// exist.
func TestRecordBuildBrokenRefusals(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := holdBrokenPRTask(t, e, "refusal target")

	cases := []struct {
		name string
		rec  model.BuildBrokenRecord
		code string
	}{
		{"no pr", model.BuildBrokenRecord{MergeCommit: "abc"}, model.CodeBadRequest},
		{"no merge commit", model.BuildBrokenRecord{PR: brokenPR}, model.CodeBadRequest},
		{"pr not an artifact", model.BuildBrokenRecord{PR: "99", MergeCommit: "abc"}, model.CodeBadRequest},
		{"unknown task", model.BuildBrokenRecord{PR: brokenPR, MergeCommit: "abc"}, model.CodeNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k := key
			if c.name == "unknown task" {
				k = "T-99999"
			}
			err := e.core.RecordBuildBroken(e.ctx(), e.board, k, c.rec)
			if err == nil {
				t.Fatal("expected refusal, got nil")
			}
			if got := e.code(t, err); got != c.code {
				t.Fatalf("code = %q, want %q (%v)", got, c.code, err)
			}
		})
	}
	// A refused record writes nothing: no event, no mark.
	if n := len(buildEvents(t, e)); n != 0 {
		t.Fatalf("build events after refusals = %d, want 0", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark after refusals = %q, want none", *task.AttentionReason)
	}
}

// TestRecordBuildBrokenDetailCapped — the recorded detail is the TAIL
// of the output at the engine's cap (the diagnostic end: the error
// summary lands last).
func TestRecordBuildBrokenDetailCapped(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := holdBrokenPRTask(t, e, "the long log")
	long := strings.Repeat("x", 3000) + "ERROR: final line"

	if err := e.core.RecordBuildBroken(e.ctx(), e.board, key, model.BuildBrokenRecord{
		PR: brokenPR, MergeCommit: "abc", Detail: long,
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	evs := buildEvents(t, e)
	if len(evs) != 1 || evs[0].Kind != model.EventBuildBroken {
		t.Fatalf("events = %d, want 1 build-broken", len(evs))
	}
	d, _ := evs[0].Data.(map[string]any)
	detail, _ := d["detail"].(string)
	if !strings.HasSuffix(detail, "ERROR: final line") {
		t.Errorf("detail does not end at the diagnostic end: %q", detail[max(0, len(detail)-40):])
	}
	if len([]rune(detail)) > buildDetailCap {
		t.Errorf("detail = %d runes, want <= %d", len([]rune(detail)), buildDetailCap)
	}
}

// TestRecordBuildClean — the success record: the build-clean event
// always; the standing build-broken mark clears (the episode's end)
// with a task-patched clear event — and an UNMARKED row writes the
// event and nothing else (no-churn).
func TestRecordBuildClean(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := holdBrokenPRTask(t, e, "episode target")

	// The standing episode: broken first.
	if err := e.core.RecordBuildBroken(e.ctx(), e.board, key, model.BuildBrokenRecord{
		PR: brokenPR, MergeCommit: "abc", Detail: "error",
	}); err != nil {
		t.Fatalf("record broken: %v", err)
	}
	if task := e.task(t, key); task.AttentionReason == nil {
		t.Fatal("mark not standing after the broken record")
	}
	seqAfterBroken := e.lastSeq(t)

	// The clean record: the event, the mark's clear, the clear event.
	if err := e.core.RecordBuildClean(e.ctx(), e.board, key, model.BuildCleanRecord{
		PR: brokenPR, MergeCommit: "abc",
	}); err != nil {
		t.Fatalf("record clean: %v", err)
	}
	task := e.task(t, key)
	if task.AttentionReason != nil {
		t.Fatalf("mark = %q, want cleared (the episode ends green)", markOf(task))
	}
	var clean, cleared bool
	for _, ev := range e.events(t, seqAfterBroken) {
		if ev.Kind == model.EventBuildClean {
			clean = true
		}
		if ev.Kind == model.EventTaskPatched {
			if fd, ok := ev.Data.(map[string]any); ok {
				if fields, ok := fd["fields"].(map[string]any); ok {
					if v, ok := fields["attention_reason"]; ok && v == nil {
						cleared = true
					}
				}
			}
		}
	}
	if !clean {
		t.Error("no build-clean event")
	}
	if !cleared {
		t.Error("no task-patched event carrying the mark's clear")
	}

	// No-churn: a clean record on an UNMARKED row writes the event and
	// nothing else (no clear event — there is nothing to clear).
	other := e.holdActive(t, "unmarked row", "a2")
	e.patchArtifacts(t, other, []model.Artifact{{Kind: "pr", Ref: brokenPR}}, "a2")
	seqBefore := e.lastSeq(t)
	if err := e.core.RecordBuildClean(e.ctx(), e.board, other, model.BuildCleanRecord{
		PR: brokenPR, MergeCommit: "def",
	}); err != nil {
		t.Fatalf("record clean (unmarked): %v", err)
	}
	var events int
	for _, ev := range e.events(t, seqBefore) {
		events++
		if ev.Kind == model.EventTaskPatched {
			t.Error("unmarked row got a task-patched clear event (churn)")
		}
	}
	if events != 1 {
		t.Errorf("events after the unmarked clean = %d, want 1 (the event only)", events)
	}
}

// TestLastBuildCheck — the event-derived state: nil on a board with no
// check (the mark class is OFF); the LATEST of either kind wins (a
// clean after a broken ends the episode; a broken after a clean
// re-opens it); the state names the recorded task and the merge.
func TestLastBuildCheck(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := holdBrokenPRTask(t, e, "state target")

	st, err := e.core.LastBuildCheck(e.ctx(), e.core.db, e.board)
	if err != nil {
		t.Fatalf("last check: %v", err)
	}
	if st != nil {
		t.Fatalf("state on a board with no check = %+v, want nil", st)
	}

	if err := e.core.RecordBuildBroken(e.ctx(), e.board, key, model.BuildBrokenRecord{
		PR: brokenPR, MergeCommit: "abc1234", Detail: "error: boom",
	}); err != nil {
		t.Fatalf("record broken: %v", err)
	}
	st, err = e.core.LastBuildCheck(e.ctx(), e.core.db, e.board)
	if err != nil {
		t.Fatalf("last check: %v", err)
	}
	if st == nil || !st.Broken || st.Task != key || st.PR != brokenPR || st.Commit != "abc1234" || st.Detail != "error: boom" {
		t.Fatalf("state = %+v, want the broken check named", st)
	}

	if err := e.core.RecordBuildClean(e.ctx(), e.board, key, model.BuildCleanRecord{
		PR: brokenPR, MergeCommit: "abc1234",
	}); err != nil {
		t.Fatalf("record clean: %v", err)
	}
	st, err = e.core.LastBuildCheck(e.ctx(), e.core.db, e.board)
	if err != nil {
		t.Fatalf("last check: %v", err)
	}
	if st == nil || st.Broken {
		t.Fatalf("state = %+v, want the clean check to win (the latest of either kind)", st)
	}
}

// TestSweepBuildBrokenMark — the sweep's mark class: the recorded task
// carries the build-broken mark while the latest check is broken; the
// mark is written exactly once (the second sweep writes nothing); the
// class outranks merged-pr on the same row (the tree comes first); a
// terminal row carries no mark; a clean check ends the episode.
func TestSweepBuildBrokenMark(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := holdBrokenPRTask(t, e, "the marked merge")

	// The merged-pr drift ALSO stands (the PR's fact is merged) — the
	// build-broken class must win (top priority).
	mergedAt := e.clock.Now()
	e.report(t, key, model.PRFactReport{
		PR: brokenPR, State: model.PRStateMerged, MergedAt: &mergedAt, MergeCommit: "abc1234",
	}, "a1")

	if err := e.core.RecordBuildBroken(e.ctx(), e.board, key, model.BuildBrokenRecord{
		PR: brokenPR, MergeCommit: "abc1234", Detail: "error: boom",
	}); err != nil {
		t.Fatalf("record broken: %v", err)
	}

	// First sweep: the mark stands (the direct write already placed
	// it — the sweep's recompute is byte-identical, so the sweep
	// changes NOTHING: marked exactly once).
	if n := e.sweep(t); n != 0 {
		t.Fatalf("sweep changes = %d, want 0 (the direct write already marked; the recompute is identical)", n)
	}
	want := "build-broken: abc1234: error: boom"
	if task := e.task(t, key); task.AttentionReason == nil || *task.AttentionReason != want {
		t.Fatalf("mark = %q, want %q (build-broken outranks merged-pr)", markOf(task), want)
	}

	// The episode ends: the clean record clears the mark directly;
	// the sweep then writes what the row's OTHER standing condition
	// asks for — the merged-pr drift the build class was outranking
	// (the tree comes first; when the tree is green again, the row's
	// own state reads).
	if err := e.core.RecordBuildClean(e.ctx(), e.board, key, model.BuildCleanRecord{
		PR: brokenPR, MergeCommit: "abc1234",
	}); err != nil {
		t.Fatalf("record clean: %v", err)
	}
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes after the clean = %d, want 1 (the merged-pr mark takes over)", n)
	}
	if task := e.task(t, key); task.AttentionReason == nil ||
		!strings.HasPrefix(*task.AttentionReason, "merged-pr:") {
		t.Fatalf("mark after the episode = %q, want the merged-pr class", markOf(task))
	}

	// The terminal law: a broken record on a DONE row writes the
	// event, but the sweep never leaves a mark on a terminal row.
	e.done(t, key, "landed", "a1")
	if err := e.core.RecordBuildBroken(e.ctx(), e.board, key, model.BuildBrokenRecord{
		PR: brokenPR, MergeCommit: "abc1234", Detail: "error: boom",
	}); err != nil {
		t.Fatalf("record broken (terminal row): %v", err)
	}
	// The direct write DID place the mark (the write-time delivery is
	// the signal in that shape); the sweep's next tick clears it (the
	// terminal law).
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (the terminal clear)", n)
	}
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark on a done row = %q, want cleared", markOf(task))
	}
}

// TestSweepBuildBrokenOnlyTheRecordedTask — the class applies ONLY to
// the task of the board's latest broken check: a sibling row in the
// same condition class (merged-pr drift) keeps its own mark.
func TestSweepBuildBrokenOnlyTheRecordedTask(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := holdBrokenPRTask(t, e, "the broken merge")
	sibling := e.holdActive(t, "the sibling drift", "a2")
	e.patchArtifacts(t, sibling, []model.Artifact{{Kind: "pr", Ref: "77"}}, "a2")

	mergedAt := e.clock.Now()
	e.report(t, sibling, model.PRFactReport{
		PR: "77", State: model.PRStateMerged, MergedAt: &mergedAt, MergeCommit: "s1",
	}, "a2")

	if err := e.core.RecordBuildBroken(e.ctx(), e.board, key, model.BuildBrokenRecord{
		PR: brokenPR, MergeCommit: "abc", Detail: "error",
	}); err != nil {
		t.Fatalf("record broken: %v", err)
	}
	e.clock.advance(time.Hour)
	if n := e.sweep(t); n != 1 {
		t.Fatalf("sweep changes = %d, want 1 (the sibling's merged-pr mark; the broken row is already marked)", n)
	}
	if task := e.task(t, sibling); task.AttentionReason == nil ||
		!strings.HasPrefix(*task.AttentionReason, "merged-pr:") {
		t.Fatalf("sibling mark = %q, want the merged-pr class", markOf(task))
	}
	if task := e.task(t, key); task.AttentionReason == nil ||
		!strings.HasPrefix(*task.AttentionReason, MarkBuildBroken) {
		t.Fatalf("broken row mark = %q, want the build-broken class", markOf(task))
	}
}
