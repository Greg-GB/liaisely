// SPDX-License-Identifier: AGPL-3.0-only

// reviewmoot_test.go — the terminal-PR review surfacing (M12, LIA-184,
// docs/github-integration.md §3): when a PR fact goes terminal
// (merged, or closed-unmerged), every review task (label "review") that
// references that PR as a kind="pr" artifact gets the board's surfacing
// comment — plus a wake to its assignee when there is one — exactly once
// per terminal transition.
//
// The instance: LIA-170/173/174 (2026-11-11) — three stale review rows,
// for PRs #110/#111/#113, hand-surfaced by comment after the PRs went
// terminal. These tests pin the machine surfacing:
//
//   - a terminal transition on a PR fact → the review row gets the
//     comment + wake exactly once
//   - a second report of the same state → no repeat (the surfacing rides
//     the transition event, which a re-observation does not write)
//   - a merged PR closing is not a new "closed unmerged" (the R9 shape):
//     no re-surface on the merged → closed transition
//   - a review row without the pr artifact → not matched (a convention
//     gap, not an error); a terminal review row is left alone
//
// The convention (AGENTS.md cross-review section): a review row records
// the reviewed PR as a kind="pr" artifact. The patch surface is
// assignee-gated and an unclaimed row cannot be patched, so the record
// lands at claim — the reviewer's first act is to patch the artifact on
// their own row. The tests build the reachable states that way
// (claim → patch → [release]).

package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// The pinned surfacing bodies, one per terminal state (the task's pinned
// text, the state filled in).
const (
	mootMergedBody = "the PR fact is merged — this review is moot or post-merge: close with a verdict note"
	mootClosedBody = "the PR fact is closed — this review is moot or post-merge: close with a verdict note"
)

// reviewTask adds a cross-review row in the start role (label "review").
// Returns the key.
func reviewTask(t *testing.T, e *env, title string) string {
	t.Helper()
	return e.add(t, title, func(s *model.TaskSpec) {
		s.Labels = []string{"review"}
	}).Key
}

// reviewTaskReady moves a review row into the ready pool.
func reviewTaskReady(t *testing.T, e *env, title string) string {
	t.Helper()
	key := reviewTask(t, e, title)
	e.move(t, key, "ready", "", "setup")
	return key
}

// recordPR is the convention: the reviewer's first act after claiming —
// record the reviewed PR as a kind="pr" artifact on the row (the patch
// surface is assignee-gated, so the record lands at claim, not create).
func recordPR(t *testing.T, e *env, key, prRef, reviewer string) {
	t.Helper()
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, reviewer); err != nil {
		t.Fatalf("claim %s (%s): %v", key, reviewer, err)
	}
	if _, err := e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: prRef}}, reviewer); err != nil {
		t.Fatalf("record PR %s on %s: %v", prRef, key, err)
	}
}

// releaseReview returns a recorded review row to the ready pool (the
// claim lapsed, or the reviewer stepped away): unclaimed, artifact kept.
func releaseReview(t *testing.T, e *env, key, reviewer string) {
	t.Helper()
	if _, err := e.core.Release(e.ctx(), e.board, key, "stepping away", nil, reviewer); err != nil {
		t.Fatalf("release %s (%s): %v", key, reviewer, err)
	}
}

// authorTask puts a row in the active role carrying the PR as an
// artifact (the PR's own row — the one the fact is reported on).
func authorTask(t *testing.T, e *env, prRef string) string {
	t.Helper()
	key := e.holdActive(t, "the PR's row", "a1")
	e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: prRef}}, "a1")
	return key
}

// boardComments returns the row's comments by the board actor (the
// surfacing's author), oldest first.
func boardComments(t *testing.T, e *env, key string) []model.Comment {
	st, err := e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	var out []model.Comment
	for _, c := range st.Comments { // newest first
		if c.Author == "board" {
			out = append([]model.Comment{c}, out...)
		}
	}
	return out
}

// surfacingEvents returns the row's comment/mention events with seq >
// since (the surfacing's event trace).
func surfacingEvents(t *testing.T, e *env, key string, since int64) []model.Event {
	t.Helper()
	var out []model.Event
	for _, ev := range e.events(t, since) {
		if ev.Task == nil || *ev.Task != key {
			continue
		}
		if ev.Kind == model.EventCommented || ev.Kind == model.EventMentioned {
			out = append(out, ev)
		}
	}
	return out
}

// mergedFact is a terminal merged report fixture (a fixed stamp).
func mergedFact(pr, commit string) model.PRFactReport {
	ts := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC)
	return model.PRFactReport{PR: pr, State: model.PRStateMerged, MergedAt: &ts, MergeCommit: commit}
}

// TestPRTerminalSurfacesReviewUnclaimed — the deliverable case: a
// terminal transition on a PR fact comments the review row that
// references it, exactly once, and a same-state re-report repeats
// nothing. An unclaimed row gets the comment but no mention (the R8
// "owner if unassigned" degradation: the visible comment + the event log).
func TestPRTerminalSurfacesReviewUnclaimed(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	author := authorTask(t, e, "7")
	rev := reviewTaskReady(t, e, "Cross-review PR #7")
	recordPR(t, e, rev, "7", "b1")
	releaseReview(t, e, rev, "b1") // ready again, unclaimed, artifact kept

	// An open observation: not terminal — nothing surfaces.
	e.report(t, author, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")
	if got := boardComments(t, e, rev); len(got) != 0 {
		t.Fatalf("after an open observation: %d board comments on the review row, want 0", len(got))
	}

	// The terminal transition: one comment, the pinned body, by the board,
	// and one comment event — no mention (the row is unclaimed).
	since := e.lastSeq(t)
	e.report(t, author, mergedFact("7", "deadbeef"), "a1")
	got := boardComments(t, e, rev)
	if len(got) != 1 {
		t.Fatalf("after the merge: %d board comments on the review row, want 1: %+v", len(got), got)
	}
	if got[0].Body != mootMergedBody {
		t.Fatalf("comment body = %q, want %q", got[0].Body, mootMergedBody)
	}
	if got[0].At != nil {
		t.Fatalf("unclaimed row: mention = %q, want none", *got[0].At)
	}
	evs := surfacingEvents(t, e, rev, since)
	if len(evs) != 1 || evs[0].Kind != model.EventCommented {
		t.Fatalf("surfacing events = %+v, want one commented", evs)
	}
	if data, ok := evs[0].Data.(map[string]any); !ok || data["comment_id"] != float64(got[0].ID) {
		t.Fatalf("commented event data = %v, want comment_id %d", evs[0].Data, got[0].ID)
	}

	// Re-report the same state: no repeat (the surfacing rides the
	// transition event, which a re-observation does not write).
	if got := boardComments(t, e, rev); len(got) != 1 {
		t.Fatalf("after re-report: %d board comments on the review row, want 1: %+v", len(got), got)
	}
}

// TestPRTerminalSurfacesReviewClaimed — a claimed review row wakes its
// assignee: the comment carries the mention, and the mention event is
// written (the sanctioned wake — durable to a dead reviewer).
func TestPRTerminalSurfacesReviewClaimed(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	author := authorTask(t, e, "7")
	rev := reviewTaskReady(t, e, "Cross-review PR #7")
	recordPR(t, e, rev, "7", "b1") // claimed, recorded — stays in_progress

	since := e.lastSeq(t)
	e.report(t, author, mergedFact("7", "deadbeef"), "a1")
	got := boardComments(t, e, rev)
	if len(got) != 1 {
		t.Fatalf("after the merge: %d board comments, want 1: %+v", len(got), got)
	}
	if got[0].Body != mootMergedBody || got[0].At == nil || *got[0].At != "b1" {
		t.Fatalf("comment = %+v, want body %q mentioning b1", got[0], mootMergedBody)
	}
	var mentioned []model.Event
	for _, ev := range surfacingEvents(t, e, rev, since) {
		if ev.Kind == model.EventMentioned {
			mentioned = append(mentioned, ev)
		}
	}
	if len(mentioned) != 1 {
		t.Fatalf("mentioned events = %+v, want one", mentioned)
	}
	if data, ok := mentioned[0].Data.(map[string]any); !ok || data["at"] != "b1" {
		t.Fatalf("mentioned event data = %v, want at=b1", mentioned[0].Data)
	}
}

// TestPRTerminalReviewMatch — what is matched: label "review" AND a
// kind="pr" artifact with the same ref, on a non-terminal row. Everything
// else is left alone — a convention gap, not an error.
func TestPRTerminalReviewMatch(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	author := authorTask(t, e, "7")

	// A terminal review row (done) carrying the PR: nothing left to
	// attend to. Its done rides the premature-done law (LIA-1211): the
	// merge must be observed BEFORE the row ends. The fact is reported
	// while no review row references PR 7 yet (this row is set up first,
	// and the review label lands only AFTER the report — the surfacing
	// law's match), so the row's own merge observation surfaces nothing;
	// every count below measures the author's merge alone.
	doneRow := e.add(t, "Cross-review PR #7 (already done)", nil).Key
	e.move(t, doneRow, "ready", "", "setup")
	recordPR(t, e, doneRow, "7", "b4")
	e.report(t, doneRow, mergedFact("7", "b4c0ffee"), "b4")
	rl := []string{"review"}
	v := e.task(t, doneRow).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, doneRow, TaskPatch{Labels: &rl}, &v, "b4"); err != nil {
		t.Fatalf("label doneRow: %v", err)
	}
	e.done(t, doneRow, "reviewed and closed", "b4")

	// The match: label + artifact, non-terminal.
	match := reviewTaskReady(t, e, "Cross-review PR #7 (the match)")
	recordPR(t, e, match, "7", "b1")
	releaseReview(t, e, match, "b1")

	// A review row referencing a different PR.
	other := reviewTaskReady(t, e, "Cross-review PR #9")
	recordPR(t, e, other, "9", "b2")
	releaseReview(t, e, other, "b2")

	// A review row that never recorded the artifact (the convention gap).
	bare := reviewTaskReady(t, e, "Cross-review PR #7 (no artifact)")

	// A non-review row carrying the same PR.
	work := e.add(t, "the other task", func(s *model.TaskSpec) {
		s.Labels = []string{"improvement"}
	}).Key
	e.move(t, work, "ready", "", "setup")
	recordPR(t, e, work, "7", "b3")
	releaseReview(t, e, work, "b3")

	since := e.lastSeq(t)
	e.report(t, author, mergedFact("7", "deadbeef"), "a1")

	for key, want := range map[string]int{match: 1, other: 0, bare: 0, work: 0, doneRow: 0} {
		if got := len(boardComments(t, e, key)); got != want {
			t.Errorf("row %s: %d board comments after the merge, want %d", key, got, want)
		}
	}
	if evs := surfacingEvents(t, e, match, since); len(evs) != 1 {
		t.Fatalf("match row: %d surfacing events, want 1", len(evs))
	}
}

// TestPRTerminalClosedSurfaces — the closed shape: open → closed
// (unmerged) surfaces the "closed" body once, and a re-report repeats
// nothing. A merged PR closing is not a new closed-unmerged (the R9
// shape): the merged → closed transition re-surfaces nothing.
func TestPRTerminalClosedSurfaces(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	author := authorTask(t, e, "7")
	e.patchArtifacts(t, author, []model.Artifact{
		{Kind: "pr", Ref: "7"}, {Kind: "pr", Ref: "8"},
	}, "a1")
	rev := reviewTaskReady(t, e, "Cross-review PR #7")
	recordPR(t, e, rev, "7", "b1")
	releaseReview(t, e, rev, "b1")

	// open → closed (unmerged): the R9 shape, surfaced once.
	e.report(t, author, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")
	e.report(t, author, model.PRFactReport{PR: "7", State: model.PRStateClosed}, "a1")
	got := boardComments(t, e, rev)
	if len(got) != 1 {
		t.Fatalf("after closed: %d board comments, want 1: %+v", len(got), got)
	}
	if got[0].Body != mootClosedBody {
		t.Fatalf("comment body = %q, want %q", got[0].Body, mootClosedBody)
	}

	// Re-report closed: no repeat.
	if got := boardComments(t, e, rev); len(got) != 1 {
		t.Fatalf("after re-report: %d board comments, want 1: %+v", len(got), got)
	}

	// A merged PR closing is not a new closed-unmerged (the R9 shape):
	// PR 8 goes open → merged → closed; the second review row is surfaced
	// on the merge only.
	rev2 := reviewTaskReady(t, e, "Cross-review PR #8")
	recordPR(t, e, rev2, "8", "b5")
	releaseReview(t, e, rev2, "b5")
	e.report(t, author, model.PRFactReport{PR: "8", State: model.PRStateOpen}, "a1")
	e.report(t, author, mergedFact("8", "beef"), "a1")
	if got := boardComments(t, e, rev2); len(got) != 1 || got[0].Body != mootMergedBody {
		t.Fatalf("after merged: comments = %+v, want one merged surface", got)
	}
	since := e.lastSeq(t)
	e.report(t, author, model.PRFactReport{PR: "8", State: model.PRStateClosed}, "a1")
	if got := boardComments(t, e, rev2); len(got) != 1 {
		t.Fatalf("after merged→closed: %d board comments, want 1 (no re-surface): %+v", len(got), got)
	}
	if evs := surfacingEvents(t, e, rev2, since); len(evs) != 0 {
		t.Fatalf("merged→closed: %d surfacing events, want 0 (the R9 shape)", len(evs))
	}
}
