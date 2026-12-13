// SPDX-License-Identifier: AGPL-3.0-only

// review_wake_test.go — LIA-697: the reviewer wake. A move INTO the
// review role names the reviewer as the actor of the pending decision;
// the @-mention is the board's wake protocol (the comment path), so a
// review assignment is a mention: the engine emits the wake (the durable
// mentioned event + the observer hook) and the reviewer's loop acts on
// it when it arrives — not only when its claim pool is empty.
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// wakeObserver records the OnMention calls (the wakes the dispatcher
// would deliver to the named agents).
type wakeObserver struct {
	mentions []string
}

func (o *wakeObserver) OnClaim(board, agent string)         {}
func (o *wakeObserver) OnTransition(agent, from, to string) {}
func (o *wakeObserver) OnEvent(kind string)                 {}
func (o *wakeObserver) OnMention(agent string)              { o.mentions = append(o.mentions, agent) }

// wakeOf collects the mentioned events since seq (at, comment_id pairs).
func (e *env) mentionedSince(t *testing.T, since int64) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ev := range e.events(t, since) {
		if ev.Kind == model.EventMentioned {
			if d, ok := ev.Data.(map[string]any); ok {
				out = append(out, d)
			}
		}
	}
	return out
}

// TestReviewEntryWakesTheReviewer — a row with a named reviewer moves
// from the active role into review: exactly one mentioned event (the
// move, carrying comment_id 0) and exactly one observer wake for the
// reviewer.
func TestReviewEntryWakesTheReviewer(t *testing.T) {
	e := newEnv(t, model.W1Default)
	obs := &wakeObserver{}
	e.core.SetObserver(obs)

	k := e.add(t, "review wake", func(s *model.TaskSpec) { s.Reviewer = "rev" }).Key
	e.move(t, k, "ready", "", "setup")
	e.claim(t, "w1")
	since := e.lastSeq(t)
	v := e.task(t, k).Version
	if _, err := e.core.MoveTask(e.ctx(), e.board, k, "review", "", &v, "w1"); err != nil {
		t.Fatalf("move to review: %v", err)
	}
	if st := e.task(t, k).Status; st != "review" {
		t.Fatalf("status = %q, want review", st)
	}
	got := e.mentionedSince(t, since)
	if len(got) != 1 {
		t.Fatalf("mentioned events = %d, want 1 (the reviewer wake): %+v", len(got), got)
	}
	if got[0]["at"] != "rev" {
		t.Fatalf("wake at = %v, want rev", got[0]["at"])
	}
	if cid, _ := got[0]["comment_id"].(float64); cid != 0 {
		t.Fatalf("wake comment_id = %v, want 0 (the move is the carrier)", got[0]["comment_id"])
	}
	if len(obs.mentions) != 1 || obs.mentions[0] != "rev" {
		t.Fatalf("observer wakes = %v, want [rev]", obs.mentions)
	}
}

// TestReviewEntryWithoutReviewerIsRefused — a row without a reviewer can
// never enter review (the entry law, pinned by
// TestReviewEntryRequiresReviewer): the refusal is the no-wake case —
// there is no move, so there is no one to wake. The guard in
// applyMoveTx (t.Reviewer != "") is defense in depth behind this law.
func TestReviewEntryWithoutReviewerIsRefused(t *testing.T) {
	e := newEnv(t, model.W1Default)

	k := e.add(t, "no reviewer", nil).Key
	e.move(t, k, "ready", "", "setup")
	e.claim(t, "w1")
	v := e.task(t, k).Version
	_, err := e.core.MoveTask(e.ctx(), e.board, k, "review", "", &v, "w1")
	if err == nil {
		t.Fatal("move to review without a reviewer: want the entry-law refusal, got success")
	}
	if st := e.task(t, k).Status; st == "review" {
		t.Fatalf("row entered review without a reviewer: %q", st)
	}
}

// TestLeavingReviewIsQuiet — a move OUT of review (the reviewer's own
// approve) does not re-wake anyone: the wake belongs to entry, not exit.
func TestLeavingReviewIsQuiet(t *testing.T) {
	e := newEnv(t, model.W1Default)
	obs := &wakeObserver{}
	e.core.SetObserver(obs)

	k := e.add(t, "approve path", func(s *model.TaskSpec) { s.Reviewer = "rev" }).Key
	e.move(t, k, "ready", "", "setup")
	e.claim(t, "w1")
	v := e.task(t, k).Version
	if _, err := e.core.MoveTask(e.ctx(), e.board, k, "review", "", &v, "w1"); err != nil {
		t.Fatalf("move to review: %v", err)
	}
	obs.mentions = nil // clear the entry wake; the point is the exit
	since := e.lastSeq(t)
	v = e.task(t, k).Version
	if _, err := e.core.Approve(e.ctx(), e.board, k, "lgtm — verified on the merged tree", &v, "rev"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if got := e.mentionedSince(t, since); len(got) != 0 {
		t.Fatalf("mentioned events after approve = %d, want 0: %+v", len(got), got)
	}
	if len(obs.mentions) != 0 {
		t.Fatalf("observer wakes after approve = %v, want none", obs.mentions)
	}
}

// TestMergedPRAdvanceWakesTheReviewer — the LIA-703 reflex (a merged PR
// advances a ready row with a named reviewer into review) carries the
// wake too: the advance IS a move into review.
func TestMergedPRAdvanceWakesTheReviewer(t *testing.T) {
	e := newEnv(t, model.W1Default)
	obs := &wakeObserver{}
	e.core.SetObserver(obs)

	k := e.add(t, "advance wake", func(s *model.TaskSpec) { s.Reviewer = "rev" }).Key
	e.move(t, k, "ready", "", "setup")
	e.claim(t, "w1")
	arts := []model.Artifact{{Kind: "pr", Ref: "41"}}
	v := e.task(t, k).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, k, TaskPatch{Artifacts: &arts}, &v, "w1"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	v = e.task(t, k).Version
	if _, err := e.core.Release(e.ctx(), e.board, k, "", &v, "w1"); err != nil {
		t.Fatalf("release: %v", err)
	}
	since := e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, k, model.PRFactReport{
		PR: "41", State: model.PRStateMerged, MergedAt: &e.clock.now, MergeCommit: "c41",
	}); err != nil {
		t.Fatalf("report merged: %v", err)
	}
	if st := e.task(t, k).Status; st != "review" {
		t.Fatalf("status = %q, want review (the advance)", st)
	}
	got := e.mentionedSince(t, since)
	if len(got) != 1 || got[0]["at"] != "rev" {
		t.Fatalf("mentioned events = %+v, want one wake for rev", got)
	}
	if len(obs.mentions) != 1 || obs.mentions[0] != "rev" {
		t.Fatalf("observer wakes = %v, want [rev]", obs.mentions)
	}
}
