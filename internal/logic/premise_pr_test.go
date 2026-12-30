// SPDX-License-Identifier: AGPL-3.0-only

// premise_pr_test.go — the premise-pr attention mark class (the
// fossil class): a non-terminal row whose title or description
// names a PR ref the board holds a terminal fact for (merged or closed —
// observed on ANY row) but never recorded as its own kind-"pr" artifact.
// The premise the text names is gone; the mark is the board-visible
// signal (mark-only — the sweep never moves the row).
package logic

import (
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// premiseMergedAt is the fixed merge evidence the seeds report (distinct
// from the fake clock's now, so a formatting bug cannot hide).
var premiseMergedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// premiseSeed wires the fossil shape: a source row (T-1) claimed and
// carrying a kind-"pr" artifact with a terminal fact, and a premise row
// (T-2) whose title and description name the ref in both citation idioms
// ("PR #7" and "pull/7") with NO artifact. The premise row sits in
// ready. Returns the two keys.
func premiseSeed(t *testing.T, e *env, state string) (srcKey, premKey string) {
	t.Helper()
	src := e.add(t, "source row", nil).Key
	e.move(t, src, "ready", "", "setup")
	// The named claim: the board may carry more ready rows than one
	// (the multi-row tests), and the best-ready law picks by sort, not
	// by name.
	if _, err := e.core.ClaimTask(e.ctx(), e.board, src, "src-actor"); err != nil {
		t.Fatalf("claim source: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}}
	v := e.task(t, src).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, src, TaskPatch{Artifacts: &arts}, &v, "src-actor"); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	rep := model.PRFactReport{PR: "7", State: state}
	if state == model.PRStateMerged {
		rep.MergedAt = &premiseMergedAt
		rep.MergeCommit = "deadbeef"
	}
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, src, rep); err != nil {
		t.Fatalf("report fact (%s): %v", state, err)
	}
	prem := e.addAs(t, "Cross-review PR #7 — timer dedupe", "setup", func(s *model.TaskSpec) {
		s.Description = "PR: https://github.com/Greg-GB/liaisely/pull/7 — the 30s timer keeps only the attention badge."
	}).Key
	e.move(t, prem, "ready", "", "setup")
	return src, prem
}

func markText(t *testing.T, e *env, key string) string {
	t.Helper()
	tk := e.task(t, key)
	if tk.AttentionReason == nil {
		return ""
	}
	return *tk.AttentionReason
}

// The fossil shape, merged: the premise row marks with the exact text;
// the source row carries the merged-pr mark (its own artifact, all
// merged). A second sweep writes nothing (marked exactly once).
func TestPremisePRFires(t *testing.T) {
	e := newEnv(t, model.W1Default)
	src, prem := premiseSeed(t, e, model.PRStateMerged)

	n := e.sweep(t)
	if n == 0 {
		t.Fatal("the sweep marked nothing")
	}
	wantPrem := "premise-pr: PR 7 merged 2026-01-02T03:04:05Z (fact on row T-1), row still in ready" +
		" — text names it, no kind-pr artifact recorded: record the artifact or disposition the premise"
	if got := markText(t, e, prem); got != wantPrem {
		t.Fatalf("premise mark:\n got %q\nwant %q", got, wantPrem)
	}
	wantSrc := "merged-pr: PR 7 merged 2026-01-02T03:04:05Z (artifact set by assignee), row still in in_progress"
	if got := markText(t, e, src); got != wantSrc {
		t.Fatalf("source mark:\n got %q\nwant %q", got, wantSrc)
	}
	// Marked exactly once: the next tick is silent (byte-identical
	// conditions, byte-identical marks).
	if n2 := e.sweep(t); n2 != 0 {
		t.Fatalf("the second sweep wrote %d changes (the mark is not marked-exactly-once)", n2)
	}
	if got := markText(t, e, prem); got != wantPrem {
		t.Fatalf("the mark changed across ticks:\n got %q\nwant %q", got, wantPrem)
	}
}

// The closed twin: a closed fact marks without a merge stamp.
func TestPremisePRClosed(t *testing.T) {
	e := newEnv(t, model.W1Default)
	_, prem := premiseSeed(t, e, model.PRStateClosed)
	e.sweep(t)
	want := "premise-pr: PR 7 closed (fact on row T-1), row still in ready" +
		" — text names it, no kind-pr artifact recorded: record the artifact or disposition the premise"
	if got := markText(t, e, prem); got != want {
		t.Fatalf("closed mark:\n got %q\nwant %q", got, want)
	}
}

// The own-artifact law, family side: a ref the row's OWN artifacts cover
// AND carries a terminal fact of its own — the merged-pr family fires
// (the fact rides the row's own artifact) and premise-pr never marks.
// NOTE: this shape CANNOT see the own-skip break — the merged-pr class
// checks before premise-pr, so a broken skip is masked here. The skip
// itself is pinned by TestPremisePRReadyRowOwnArtifactAtCreation (the
// unmasked shape: the PR family silent, premise-pr the first class to
// compute).
func TestPremisePRSkipsOwnArtifacts(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "own row PR #7", func(s *model.TaskSpec) {
		s.Description = "see PR #7 and https://github.com/o/r/pull/7"
	}).Key
	e.move(t, key, "ready", "", "setup")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, "own-actor"); err != nil {
		t.Fatalf("claim own: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}}
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Artifacts: &arts}, &v, "own-actor"); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &premiseMergedAt, MergeCommit: "deadbeef"}); err != nil {
		t.Fatalf("report fact: %v", err)
	}
	e.sweep(t)
	got := markText(t, e, key)
	if strings.HasPrefix(got, MarkPremisePR) {
		t.Fatalf("premise-pr marked a row whose own artifact covers the ref: %q", got)
	}
	want := "merged-pr: PR 7 merged 2026-01-02T03:04:05Z (artifact set by assignee), row still in in_progress"
	if got != want {
		t.Fatalf("mark:\n got %q\nwant %q", got, want)
	}
}

// The own-artifact law, UNMASKED shape (the cross-review idiom): a
// READY row created WITH its own kind-"pr" artifact (artifact at
// creation — the review-row shape), its text naming the same ref, and
// the terminal fact riding ANOTHER row. The PR family is silent here:
// the row's own artifact carries no fact (the fact lives on the source
// row), and pr-stalled computes only for active rows — so premise-pr is
// the FIRST class to compute, and the own-skip is the only guard. The
// row must not mark: a false mark would tell the owner to record an
// artifact the row already holds. This is the only pin that sees the
// skip break (drill: drop the own-skip and this test goes red; the
// family-side test above stays green — the merged-pr class masks the
// break there).
func TestPremisePRReadyRowOwnArtifactAtCreation(t *testing.T) {
	e := newEnv(t, model.W1Default)
	// The fact holder: a source row with the terminal fact on ref 7.
	src := e.add(t, "source row", nil).Key
	e.move(t, src, "ready", "", "setup")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, src, "src-actor"); err != nil {
		t.Fatalf("claim source: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}}
	v := e.task(t, src).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, src, TaskPatch{Artifacts: &arts}, &v, "src-actor"); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, src,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &premiseMergedAt, MergeCommit: "deadbeef"}); err != nil {
		t.Fatalf("report fact: %v", err)
	}
	// The review-row shape: created WITH the artifact (never claimed,
	// ready throughout), text naming the same ref in both idioms.
	rev := e.addAs(t, "Cross-review PR #7 — the gate", "setup", func(s *model.TaskSpec) {
		s.Description = "PR: https://github.com/Greg-GB/liaisely/pull/7 — see also PR #7 in prose."
		s.Artifacts = []model.Artifact{{Kind: "pr", Ref: "7"}}
	}).Key
	e.move(t, rev, "ready", "", "setup")

	e.sweep(t)
	if got := markText(t, e, rev); got != "" {
		t.Fatalf("a ready row holding its own artifact must not premise-mark (the own-skip is the only guard in this shape): %q", got)
	}
	// The source row's family mark stands (its own artifact merged).
	want := "merged-pr: PR 7 merged 2026-01-02T03:04:05Z (artifact set by assignee), row still in in_progress"
	if got := markText(t, e, src); got != want {
		t.Fatalf("source mark:\n got %q\nwant %q", got, want)
	}
}

// Undeterminable marks nothing: no fact, an open fact, and an error
// fact all keep the mark off (the premise may still be alive).
func TestPremisePRUndeterminable(t *testing.T) {
	e := newEnv(t, model.W1Default)
	// An open fact on another row (the seed's shape, open state).
	src, _ := premiseSeed(t, e, model.PRStateOpen)
	// No fact at all.
	noFact := e.addAs(t, "Cross-review PR #9 — nothing observed", "setup", func(s *model.TaskSpec) {
		s.Description = "waiting on PR #9"
	}).Key
	e.move(t, noFact, "ready", "", "setup")
	// An error-class fact (no state) on a third row.
	errRow := e.add(t, "error fact row", nil).Key
	e.move(t, errRow, "ready", "", "setup")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, errRow, "err-actor"); err != nil {
		t.Fatalf("claim error row: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: "11"}}
	v := e.task(t, errRow).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, errRow, TaskPatch{Artifacts: &arts}, &v, "err-actor"); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, errRow,
		model.PRFactReport{PR: "11", ErrorClass: "rate-limited"}); err != nil {
		t.Fatalf("report error fact: %v", err)
	}
	// The citing row for the error fact: its text names the ref, it
	// holds NO artifact — so the class computes, the fact lookup runs,
	// and the error-class fact (no state) must keep the mark off (the
	// error facet, exercised on a citing row: the skip branch is shared
	// with the open facet, but the error fact's shape is its own).
	citeErr := e.addAs(t, "waiting on PR #11", "setup", func(s *model.TaskSpec) {
		s.Description = "PR #11 has not been observed yet"
	}).Key
	e.move(t, citeErr, "ready", "", "setup")
	e.sweep(t)
	if got := markText(t, e, noFact); got != "" {
		t.Fatalf("a ref with no fact must not mark: %q", got)
	}
	if got := markText(t, e, src); got != "" {
		t.Fatalf("an open fact must not mark: %q", got)
	}
	if got := markText(t, e, citeErr); got != "" {
		t.Fatalf("an error-class fact is not a terminal observation — a citing row must not mark: %q", got)
	}
}

// The terminal-row law: an end-role row is never marked.
func TestPremisePRTerminalRow(t *testing.T) {
	e := newEnv(t, model.W1Default)
	_, prem := premiseSeed(t, e, model.PRStateMerged)
	// Claim the premise row (named) so it can walk to done.
	if _, err := e.core.ClaimTask(e.ctx(), e.board, prem, "prem-actor"); err != nil {
		t.Fatalf("claim premise: %v", err)
	}
	e.done(t, prem, "the premise dissolved — cancelling the gate", "prem-actor")
	e.sweep(t)
	if got := markText(t, e, prem); got != "" {
		t.Fatalf("a terminal row must not mark: %q", got)
	}
}

// The clear law: recording the artifact clears the mark (the ref leaves
// the class — the merged-pr family owns it from there, once a fact rides
// the row's own artifact).
func TestPremisePRClearsOnArtifact(t *testing.T) {
	e := newEnv(t, model.W1Default)
	_, prem := premiseSeed(t, e, model.PRStateMerged)
	e.sweep(t)
	if got := markText(t, e, prem); !strings.HasPrefix(got, MarkPremisePR) {
		t.Fatalf("the mark must stand before the artifact: %q", got)
	}
	// Claim the row and record the artifact.
	if _, err := e.core.ClaimTask(e.ctx(), e.board, prem, "prem-actor"); err != nil {
		t.Fatalf("claim premise: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}}
	v := e.task(t, prem).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, prem, TaskPatch{Artifacts: &arts}, &v, "prem-actor"); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	e.sweep(t)
	// The fact rides the SOURCE row's key — the row's own artifact has
	// no observation yet, so the mark is no longer premise-pr (the ref
	// left the class: the own-artifact law) and whatever the PR family
	// computes next stands (pr-stalled: the row's own artifact is
	// unobserved — the poller has not seen it).
	if got := markText(t, e, prem); strings.HasPrefix(got, MarkPremisePR) {
		t.Fatalf("the mark must clear when the artifact is recorded: %q", got)
	}
	// A fact on the row's OWN artifact now completes the family: the
	// merged-pr mark takes over.
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, prem,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &premiseMergedAt, MergeCommit: "deadbeef"}); err != nil {
		t.Fatalf("report own fact: %v", err)
	}
	e.sweep(t)
	want := "merged-pr: PR 7 merged 2026-01-02T03:04:05Z (artifact set by assignee), row still in in_progress"
	if got := markText(t, e, prem); got != want {
		t.Fatalf("the merged-pr family must take over:\n got %q\nwant %q", got, want)
	}
}

// The multi-ref law: only the terminal refs mark, in numeric order; an
// open ref beside a terminal one stays out of the mark.
func TestPremisePRMultiRef(t *testing.T) {
	e := newEnv(t, model.W1Default)
	src := e.add(t, "source row", nil).Key
	e.move(t, src, "ready", "", "setup")
	e.claim(t, "src-actor")
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}, {Kind: "pr", Ref: "9"}}
	v := e.task(t, src).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, src, TaskPatch{Artifacts: &arts}, &v, "src-actor"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, src,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &premiseMergedAt, MergeCommit: "deadbeef"}); err != nil {
		t.Fatalf("report 7: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, src,
		model.PRFactReport{PR: "9", State: model.PRStateOpen}); err != nil {
		t.Fatalf("report 9: %v", err)
	}
	prem := e.addAs(t, "Cross-review PR #7 and PR #9", "setup", func(s *model.TaskSpec) {
		s.Description = "PR #7 landed; PR #9 is still open."
	}).Key
	e.move(t, prem, "ready", "", "setup")

	e.sweep(t)
	want := "premise-pr: PR 7 merged 2026-01-02T03:04:05Z (fact on row T-1), row still in ready" +
		" — text names it, no kind-pr artifact recorded: record the artifact or disposition the premise"
	if got := markText(t, e, prem); got != want {
		t.Fatalf("multi-ref mark:\n got %q\nwant %q", got, want)
	}
}

// The blocked-row shape (the row's ask (a)): the existing merged-pr
// family already surfaces a BLOCKED row whose own artifact merged — the
// premise re-validation extends the visibility, it does not replace the
// family. Pinned so the corpus law ("blocked rows with terminal facts
// surface") cannot regress silently.
func TestPremisePRBlockedRowFamilyCovers(t *testing.T) {
	e := newEnv(t, model.W1Default)
	src, _ := premiseSeed(t, e, model.PRStateMerged)
	// Move the source row (own artifact, merged fact) to blocked.
	if _, err := e.core.MoveTask(e.ctx(), e.board, src, "blocked", "the merge landed — blocked on the owner's disposition", nil, "src-actor"); err != nil {
		t.Fatalf("move blocked: %v", err)
	}
	e.sweep(t)
	got := markText(t, e, src)
	if !strings.HasPrefix(got, MarkMergedPR) {
		t.Fatalf("a blocked row with an all-merged artifact family must mark merged-pr: %q", got)
	}
}

// The extraction unit: the citation idioms, the dedupe, the numeric
// order (the mark is a pure function of the text).
func TestPRRefsInText(t *testing.T) {
	cases := []struct {
		text string
		want []string
	}{
		{"Cross-review PR #7 — timer dedupe", []string{"7"}},
		{"PR: https://github.com/Greg-GB/liaisely/pull/42", []string{"42"}},
		{"PR #7 and pull/7 and PR #10", []string{"7", "10"}},
		{"no refs here", nil},
		{"pr #3 lowercase citation", []string{"3"}},
		{"PR #100 before PR #9", []string{"9", "100"}},
		{"see PULL/5 in caps", []string{"5"}},
		{"PR # — no number", nil},
	}
	for _, c := range cases {
		got := prRefsInText(c.text)
		if len(got) == 0 && len(c.want) == 0 {
			continue
		}
		if len(got) != len(c.want) {
			t.Fatalf("prRefsInText(%q) = %v, want %v", c.text, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("prRefsInText(%q) = %v, want %v", c.text, got, c.want)
			}
		}
	}
}
