// SPDX-License-Identifier: AGPL-3.0-only

// premature_done_test.go — the premature-done law (M13, LIA-582, tightened
// by LIA-1211). A move to the primary end (done) is refused while the row
// carries a kind="pr" artifact whose observed PR fact is open, closed
// without a merge, or MISSING entirely: the engine-side twin of "the done
// note follows the merged wake, never the PR opening" (the 2026-11-26
// incident: LIA-572, LIA-576). The LIA-1211 tightening (2026-12-19): an
// unobserved PR is not an observed merge, so a ref with NO fact is refused
// too — the worker-side surface is task_pr_report (report the verified
// merge, then done passes). The operator's forced move stands over the
// gate by law.
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// prRow creates a row, moves it to ready, claims it as actor "a", sets a
// kind="pr" artifact on ref, and — when state is non-empty — reports that
// state on the ref. Returns the row key.
func prRow(t *testing.T, e *env, title, ref, state string) string {
	t.Helper()
	key := e.add(t, title, nil).Key
	e.move(t, key, "ready", "", "a")
	e.claim(t, "a")
	if ref != "" {
		arts := []model.Artifact{{Kind: model.ArtifactKindPr, Ref: ref}}
		v := e.task(t, key).Version
		if _, err := e.core.PatchTask(e.ctx(), e.board, key,
			TaskPatch{Artifacts: &arts}, &v, "a"); err != nil {
			t.Fatalf("patch artifacts: %v", err)
		}
	}
	if state != "" {
		rep := model.PRFactReport{PR: ref, State: state}
		if state == model.PRStateMerged {
			now := e.clock.Now()
			rep.MergedAt = &now
			rep.MergeCommit = "c1"
		}
		e.report(t, key, rep, "a")
	}
	return key
}

// TestPrematureDoneOpenFactRefuses — the LIA-576 shape: the artifact is
// recorded and the PR is observed open. The done is refused with the
// named key (the row unmoved); once the merge is observed, the done
// succeeds.
func TestPrematureDoneOpenFactRefuses(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := prRow(t, e, "pd: open", "7", model.PRStateOpen)
	if code := e.mustMove(t, key, "done", "evidence", "a"); code != model.CodePRNotMerged {
		t.Fatalf("done with an open PR fact: got %s", code)
	}
	if got := e.task(t, key); got.Status != "in_progress" {
		t.Fatalf("refused done must not move the row: got %s", got.Status)
	}
	now := e.clock.Now()
	e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &now, MergeCommit: "c1"}, "a")
	if out := e.done(t, key, "evidence", "a"); out.Status != "done" {
		t.Fatalf("done after the merge was observed: got %s", out.Status)
	}
}

// TestPrematureDoneMergedFactPasses — a merged fact is the observed
// merge: the done passes.
func TestPrematureDoneMergedFactPasses(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := prRow(t, e, "pd: merged", "8", model.PRStateMerged)
	if out := e.done(t, key, "evidence", "a"); out.Status != "done" {
		t.Fatalf("done with a merged PR fact: got %s", out.Status)
	}
}

// TestPrematureDoneNoFactRefuses — the LIA-1211 tightening: the artifact
// exists but no fact has been observed, and an unobserved PR is not an
// observed merge, so the done is refused with the named key (the row
// unmoved). The worker-side recovery (LIA-476's liveness, now explicit):
// the assignee who verified the merge on GitHub reports it with
// task_pr_report and the done then passes.
func TestPrematureDoneNoFactRefuses(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := prRow(t, e, "pd: unobserved", "9", "")
	if code := e.mustMove(t, key, "done", "evidence", "a"); code != model.CodePRNotMerged {
		t.Fatalf("done with no observed PR fact: got %s", code)
	}
	if got := e.task(t, key); got.Status != "in_progress" {
		t.Fatalf("refused done must not move the row: got %s", got.Status)
	}
	now := e.clock.Now()
	e.report(t, key, model.PRFactReport{PR: "9", State: model.PRStateMerged, MergedAt: &now, MergeCommit: "c1"}, "a")
	if out := e.done(t, key, "evidence", "a"); out.Status != "done" {
		t.Fatalf("done after reporting the verified merge: got %s", out.Status)
	}
}

// TestPrematureDoneClosedFactRefuses — a PR observed closed without a
// merge is not a merged deliverable: the done is refused.
func TestPrematureDoneClosedFactRefuses(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := prRow(t, e, "pd: closed", "10", model.PRStateClosed)
	if code := e.mustMove(t, key, "done", "evidence", "a"); code != model.CodePRNotMerged {
		t.Fatalf("done with a closed (unmerged) PR fact: got %s", code)
	}
	if got := e.task(t, key); got.Status != "in_progress" {
		t.Fatalf("refused done must not move the row: got %s", got.Status)
	}
}

// TestPrematureDoneNoArtifactPasses — no kind="pr" artifact: nothing to
// have merged, the gate is vacuous.
func TestPrematureDoneNoArtifactPasses(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := prRow(t, e, "pd: no artifact", "", "")
	if out := e.done(t, key, "evidence", "a"); out.Status != "done" {
		t.Fatalf("done on a row with no PR artifact: got %s", out.Status)
	}
}

// TestPrematureDoneBlockedExit — a blocked row's terminal exit to the
// primary end rides the same gate.
func TestPrematureDoneBlockedExit(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := prRow(t, e, "pd: blocked exit", "11", model.PRStateOpen)
	e.move(t, key, "blocked", "waiting on ops", "a")
	if code := e.mustMove(t, key, "done", "evidence", "a"); code != model.CodePRNotMerged {
		t.Fatalf("blocked->done with an open PR fact: got %s", code)
	}
	now := e.clock.Now()
	e.report(t, key, model.PRFactReport{PR: "11", State: model.PRStateMerged, MergedAt: &now, MergeCommit: "c1"}, "a")
	if out := e.done(t, key, "evidence", "a"); out.Status != "done" {
		t.Fatalf("blocked->done after the merge was observed: got %s", out.Status)
	}
}

// TestPrematureDoneApprove — the reviewer's approve is the same choke
// point: refused while the PR fact is open, succeeds once the merge is
// observed.
func TestPrematureDoneApprove(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	key := e.add(t, "pd: approve", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
	e.move(t, key, "ready", "", "a")
	e.claim(t, "a")
	arts := []model.Artifact{{Kind: model.ArtifactKindPr, Ref: "12"}}
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key,
		TaskPatch{Artifacts: &arts}, &v, "a"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	e.report(t, key, model.PRFactReport{PR: "12", State: model.PRStateOpen}, "a")
	e.move(t, key, "review", "v1", "a")
	if _, err := e.core.Approve(e.ctx(), e.board, key, "lgtm", nil, "carol"); e.code(t, err) != model.CodePRNotMerged {
		t.Fatalf("approve with an open PR fact: wrong code")
	}
	if got := e.task(t, key); got.Status != "review" {
		t.Fatalf("refused approve must not move the row: got %s", got.Status)
	}
	now := e.clock.Now()
	e.report(t, key, model.PRFactReport{PR: "12", State: model.PRStateMerged, MergedAt: &now, MergeCommit: "c1"}, "a")
	if out, err := e.core.Approve(e.ctx(), e.board, key, "lgtm", nil, "carol"); err != nil {
		t.Fatalf("approve after the merge was observed: %v", err)
	} else if out.Status != "done" {
		t.Fatalf("approve after the merge was observed: got %s", out.Status)
	}
}

// TestPrematureDoneOperatorStandsOver — the operator's forced move is
// the escape: an open PR fact does not bind the operator (the gate is
// for the agent paths only).
func TestPrematureDoneOperatorStandsOver(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedOperator(t, e, "boss")
	key := prRow(t, e, "pd: operator", "13", model.PRStateOpen)
	if out := e.move(t, key, "done", "operator override: the PR ref was a stale artifact", "boss"); out.Status != "done" {
		t.Fatalf("operator forced done over an open PR fact: got %s", out.Status)
	}
}
