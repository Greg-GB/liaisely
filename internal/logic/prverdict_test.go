// SPDX-License-Identifier: AGPL-3.0-only

// prverdict_test.go — the review-verdict engine law (M11, LIA-128,
// docs/github-integration.md §8): the third observation class on
// the PR-fact report surface.
//
// The law: a verdict is the REVIEWER AGENT's judgment — face path only
// (the board's own poller reports state, never a judgment); it needs its
// note reference and carries no state data; the observations are
// ORTHOGONAL (a report touches exactly one half of the fact — a state or
// error observation never touches the verdict, a verdict never touches
// the state, so a FAIL survives the merge it warns about); one pr-fact
// event per verdict transition (the first verdict, or a change; a
// same-verdict re-report is not one); a report never mutates the task.
package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// verdictVerdict is a convenience for a verdict report (a failing report
// is a test failure).
func (e *env) verdict(t *testing.T, key string, rep model.PRFactReport, actor string) *model.PRFact {
	t.Helper()
	e.holdAllChannels(t)
	f, err := e.core.ReportPRFact(e.ctx(), e.board, key, rep, actor)
	if err != nil {
		t.Fatalf("verdict %+v (%s): %v", rep, actor, err)
	}
	return f
}

// prTask creates a claimed task with one PR artifact (the claimer is the
// assignee and the registered reporter) and returns its key.
func (e *env) prTask(t *testing.T, agent, prRef string) string {
	t.Helper()
	key := e.add(t, "task "+prRef, nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, agent)
	arts := []model.Artifact{{Kind: "pr", Ref: prRef}}
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key,
		TaskPatch{Artifacts: &arts}, &v, agent); err != nil {
		t.Fatalf("patch artifacts %s: %v", key, err)
	}
	return key
}

// U30 — the board-wide fact read: every fact on the board (by task key
// then PR ref, each carrying its task key), and the unknown-board refusal.
func TestU30BoardPRFacts(t *testing.T) {
	e := newEnv(t, model.W1Default)
	k1 := e.prTask(t, "a1", "7")
	k2 := e.prTask(t, "a2", "8")

	e.report(t, k1, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")
	ts := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	e.report(t, k1, model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "abc"}, "a1")
	e.verdict(t, k1, model.PRFactReport{PR: "7", ReviewVerdict: model.PRVerdictFail, ReviewNote: "n1"}, "a1")
	e.report(t, k2, model.PRFactReport{PR: "8", State: model.PRStateOpen}, "a2")
	e.verdict(t, k2, model.PRFactReport{PR: "8", ReviewVerdict: model.PRVerdictPass, ReviewNote: "n2"}, "a2")

	page, err := e.core.ListBoardPRFacts(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("list board pr facts: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("board facts: %+v", page.Items)
	}
	if got := page.Items[0]; got.Task != k1 || got.PR != "7" || got.ReviewVerdict != model.PRVerdictFail || got.State != model.PRStateMerged {
		t.Fatalf("first fact: %+v", got)
	}
	if got := page.Items[1]; got.Task != k2 || got.PR != "8" || got.ReviewVerdict != model.PRVerdictPass {
		t.Fatalf("second fact: %+v", got)
	}

	// An unknown board is a refusal, not an empty page.
	if _, err := e.core.ListBoardPRFacts(e.ctx(), "nope"); e.code(t, err) != model.CodeNotFound {
		t.Fatalf("unknown board: %v", err)
	}
}

// U30 — the stats fail_pending member: the FAIL verdicts beside an
// open-or-merged PR, sorted; a FAIL on a closed-unmerged PR is stale (the
// PR is gone) and a PASS never marks.
func TestU30StatsFailPending(t *testing.T) {
	e := newEnv(t, model.W1Default)
	k1 := e.prTask(t, "a1", "7") // FAIL beside merged → the mark
	k2 := e.prTask(t, "a2", "8") // FAIL beside closed-unmerged → stale
	k3 := e.prTask(t, "a3", "9") // PASS beside open → no mark
	ts := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)

	e.report(t, k1, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")
	e.report(t, k1, model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "abc"}, "a1")
	e.verdict(t, k1, model.PRFactReport{PR: "7", ReviewVerdict: model.PRVerdictFail, ReviewNote: "n1"}, "a1")
	e.report(t, k2, model.PRFactReport{PR: "8", State: model.PRStateOpen}, "a2")
	e.verdict(t, k2, model.PRFactReport{PR: "8", ReviewVerdict: model.PRVerdictFail, ReviewNote: "n2"}, "a2")
	e.report(t, k2, model.PRFactReport{PR: "8", State: model.PRStateClosed}, "a2")
	e.report(t, k3, model.PRFactReport{PR: "9", State: model.PRStateOpen}, "a3")
	e.verdict(t, k3, model.PRFactReport{PR: "9", ReviewVerdict: model.PRVerdictPass, ReviewNote: "n3"}, "a3")

	st, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if len(st.FailPending) != 1 || st.FailPending[0] != k1 {
		t.Fatalf("fail_pending = %v, want [%s] (stale %s and pass %s stay out)",
			st.FailPending, k1, k2, k3)
	}
}

// U30 — the review-verdict law, end to end.
func TestU30PRVerdict(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()

	key := e.add(t, "the reviewed PR task", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "a1")
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}}
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(ctx, e.board, key,
		TaskPatch{Artifacts: &arts}, &v, "a1"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}

	// --- validation: the verdict shape ------------------------------------
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", ReviewVerdict: "pass"}, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("a verdict without its note reference must be refused: %v", err)
	}
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", ReviewVerdict: "maybe"}, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("unknown verdict must be refused: %v", err)
	}
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, ReviewVerdict: "fail", ReviewNote: "n"}, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("verdict + state must be refused: %v", err)
	}
	ts := time.Date(2026, 11, 8, 9, 0, 0, 0, time.UTC)
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", ReviewVerdict: "fail", ReviewNote: "n",
			MergedAt: &ts, MergeCommit: "abc"}, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("a verdict carrying merged evidence must be refused: %v", err)
	}
	// The artifact join applies to verdicts like everything else.
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "9", ReviewVerdict: "fail", ReviewNote: "n"}, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("a verdict on a non-artifact ref must be refused: %v", err)
	}

	// --- the poller path is state-only (face path only) --------------------
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", ReviewVerdict: "fail", ReviewNote: "n"}); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("the poller must never report a judgment: %v", err)
	}

	// --- the task is not mutated by verdict reports ------------------------
	before := e.task(t, key)

	// --- first verdict: fail — sets the fields, one event (from null) -----
	since := e.lastSeq(t)
	f := e.verdict(t, key, model.PRFactReport{
		PR: "7", ReviewVerdict: model.PRVerdictFail, ReviewNote: "comment 222 on LIA-63",
	}, "a1")
	if f.Task != key || f.ReviewVerdict != model.PRVerdictFail || f.ReviewNote != "comment 222 on LIA-63" {
		t.Fatalf("fact after first verdict: %+v", f)
	}
	evs := e.prFactEvents(t, since)
	if len(evs) != 1 {
		t.Fatalf("first verdict must append exactly one event, got %d", len(evs))
	}
	data, _ := evs[0].Data.(map[string]any)
	if data["pr"] != "7" || data["from"] != nil || data["to"] != model.PRVerdictFail ||
		data["note"] != "comment 222 on LIA-63" {
		t.Fatalf("verdict event data: %v", data)
	}

	// --- same-verdict re-report: the row moves, no event -------------------
	e.clock.advance(time.Minute)
	f2 := e.verdict(t, key, model.PRFactReport{
		PR: "7", ReviewVerdict: model.PRVerdictFail, ReviewNote: "comment 224 on LIA-63",
	}, "a1")
	if !f2.LastReported.After(f.LastReported) {
		t.Fatalf("re-report must bump last_reported: %v -> %v", f.LastReported, f2.LastReported)
	}
	if got := len(e.prFactEvents(t, since)); got != 1 {
		t.Fatalf("same-verdict re-report must not append an event (now %d)", got)
	}
	if f2.ReviewNote != "comment 224 on LIA-63" {
		t.Fatalf("re-report must update the note: %+v", f2)
	}

	// --- a state report preserves the verdict (incl. the merge) -----------
	since = e.lastSeq(t)
	mergeTS := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	f = e.report(t, key, model.PRFactReport{
		PR: "7", State: model.PRStateMerged, MergedAt: &mergeTS, MergeCommit: "abc1234",
	}, "a1")
	if f.ReviewVerdict != model.PRVerdictFail || f.ReviewNote != "comment 224 on LIA-63" {
		t.Fatalf("the merge must not clear the FAIL: %+v", f)
	}
	if f.State != model.PRStateMerged || f.MergedAt == nil || !f.MergedAt.Equal(mergeTS) || f.MergeCommit != "abc1234" {
		t.Fatalf("state report: %+v", f)
	}
	if got := len(e.prFactEvents(t, since)); got != 1 {
		t.Fatalf("a state transition appends its own single event (now %d)", got)
	}

	// --- an error report preserves the verdict and the state ---------------
	f = e.report(t, key, model.PRFactReport{PR: "7", ErrorClass: model.PRErrorRateLimited}, "a1")
	if f.ReviewVerdict != model.PRVerdictFail || f.State != model.PRStateMerged || f.ErrorClass != model.PRErrorRateLimited {
		t.Fatalf("error report must keep verdict + state, record the class: %+v", f)
	}

	// --- a verdict report preserves the state and clears the class --------
	f = e.verdict(t, key, model.PRFactReport{
		PR: "7", ReviewVerdict: model.PRVerdictPass, ReviewNote: "re-review clean, comment 230",
	}, "a1")
	if f.State != model.PRStateMerged || f.MergedAt == nil || !f.MergedAt.Equal(mergeTS) || f.MergeCommit != "abc1234" {
		t.Fatalf("a verdict must not touch the state: %+v", f)
	}
	if f.ErrorClass != "" {
		t.Fatalf("a verdict clears the failure class: %+v", f)
	}

	// --- fail -> pass: one event, from = fail ------------------------------
	since = e.lastSeq(t)
	f = e.verdict(t, key, model.PRFactReport{
		PR: "7", ReviewVerdict: model.PRVerdictPass, ReviewNote: "re-review clean, comment 230",
	}, "a1")
	if got := len(e.prFactEvents(t, since)); got != 0 {
		t.Fatalf("a same-verdict re-report appends no event (now %d)", got)
	}
	f = e.verdict(t, key, model.PRFactReport{
		PR: "7", ReviewVerdict: model.PRVerdictFail, ReviewNote: "regressed, comment 231",
	}, "a1")
	evs = e.prFactEvents(t, since)
	if len(evs) != 1 {
		t.Fatalf("fail transition must append exactly one event, got %d", len(evs))
	}
	data, _ = evs[0].Data.(map[string]any)
	if data["pr"] != "7" || data["from"] != model.PRVerdictPass || data["to"] != model.PRVerdictFail {
		t.Fatalf("fail transition event data: %v", data)
	}

	// --- the task stayed untouched through every report --------------------
	after := e.task(t, key)
	if after.Version != before.Version || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("a report must not mutate the task: version %d->%d, updated_at %v->%v",
			before.Version, after.Version, before.UpdatedAt, after.UpdatedAt)
	}
}
