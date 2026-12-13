// SPDX-License-Identifier: AGPL-3.0-only

package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// TestPRFactOrphanCorrection — an orphan fact (its PR removed from the
// artifact set) stays correctable: the report surface accepts an
// existing fact's ref, so stale data written before the ref left the
// artifact set can still be fixed (M13, LIA-521 — the LIA-373
// instance: a fact reported 'open' eight minutes before the PR closed
// unmerged, the ref later dropped from the artifact set). The
// done_open_pr flag this law first guarded is RETIRED (M13, LIA-530:
// terminal rows carry no pending decision) — the correction path is
// independent of it and stands on its own.
func TestPRFactOrphanCorrection(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.holdActive(t, "orphan drift", "a1")

	// Both refs are on the wire: a live open fact and a merged one.
	if _, err := e.patchArtifacts(t, key, []model.Artifact{
		{Kind: "pr", Ref: "245"}, {Kind: "pr", Ref: "246"},
	}, "a1"); err != nil {
		t.Fatalf("first patch: %v", err)
	}
	e.report(t, key, model.PRFactReport{PR: "245", State: model.PRStateOpen}, "a1")
	mergedAt := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	e.report(t, key, model.PRFactReport{
		PR: "246", State: model.PRStateMerged, MergedAt: &mergedAt, MergeCommit: "deadbeef",
	}, "a1")

	// 245 is dropped from the artifact set: its fact is now an orphan
	// (the poller's observation set is artifact refs alone). The open
	// fact makes the row awaiting-merge-eligible; the mark is committed
	// by ANY intervening board write (the universal lazy point — here a
	// comment), after which the patch converges (the sync pass finds the
	// mark already set: no in-tx version bump).
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "waiting on 246's merge", "", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if _, err := e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "246"}}, "a1"); err != nil {
		t.Fatalf("artifact swap: %v", err)
	}

	// The row closes.
	e.done(t, key, "the deliverable is PR 246", "a1")

	// The correction path: the report surface accepts the orphan's ref
	// (an existing fact), and the stale data is corrected.
	e.report(t, key, model.PRFactReport{PR: "245", State: model.PRStateClosed}, "a1")
	fact, err := store.GetPRFact(e.ctx(), e.core.db, e.board, key, "245")
	if err != nil {
		t.Fatal(err)
	}
	if fact == nil || fact.State != model.PRStateClosed {
		t.Fatalf("orphan fact after correction = %+v, want closed", fact)
	}
}
