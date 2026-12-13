// SPDX-License-Identifier: AGPL-3.0-only

// review_test.go — U7 (review gate), U8 (evidence notes). See plan §25.1.
package logic

import (
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// U7 — the W2 review gate: a task with a reviewer cannot jump active→done;
// the path is active→review→approve→done (or reject→active). Only the
// reviewer may approve or reject; both moves carry a note.
func TestU7ReviewGate(t *testing.T) {
	t.Run("gated_direct_end_refused", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "g", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		if code := e.mustMove(t, key, "done", "ready!", "dave"); code != model.CodeReviewGate {
			t.Fatalf("got %s", code)
		}
	})

	t.Run("approve_reject_cycle", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "g", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		e.move(t, key, "review", "tests pass", "dave")

		// Non-reviewer cannot approve or reject.
		_, err := e.core.Approve(e.ctx(), e.board, key, "lgtm", nil, "dave")
		if code := e.code(t, err); code != model.CodeNotAssignee {
			t.Fatalf("non-reviewer approve: got %s", code)
		}
		_, err = e.core.Reject(e.ctx(), e.board, key, "why not", nil, "dave")
		if code := e.code(t, err); code != model.CodeNotAssignee {
			t.Fatalf("non-reviewer reject: got %s", code)
		}

		// Reject: back to active, assignee kept, fresh TTL.
		e.clock.advance(10 * time.Minute)
		back, err := e.core.Reject(e.ctx(), e.board, key, "add tests", nil, "carol")
		if err != nil {
			t.Fatalf("reject: %v", err)
		}
		if back.Status != "in_progress" || back.Assignee != "dave" || back.ClaimExpiresAt == nil {
			t.Fatalf("reject result: %+v", back)
		}
		if want := e.clock.now.Add(30 * time.Minute); !back.ClaimExpiresAt.Equal(want) {
			t.Fatalf("reject TTL must be fresh: got %v want %v", *back.ClaimExpiresAt, want)
		}

		// Re-submit and approve → done.
		e.move(t, key, "review", "v2", "dave")
		done, err := e.core.Approve(e.ctx(), e.board, key, "lgtm", nil, "carol")
		if err != nil {
			t.Fatalf("approve: %v", err)
		}
		if done.Status != "done" {
			t.Fatalf("approve result: %+v", done)
		}
	})

	t.Run("notes_required", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "g", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		e.move(t, key, "review", "v1", "dave")
		_, err := e.core.Approve(e.ctx(), e.board, key, "", nil, "carol")
		if code := e.code(t, err); code != model.CodeNoteRequired {
			t.Fatalf("approve without note: got %s", code)
		}
		_, err = e.core.Reject(e.ctx(), e.board, key, "", nil, "carol")
		if code := e.code(t, err); code != model.CodeNoteRequired {
			t.Fatalf("reject without note: got %s", code)
		}
	})

	t.Run("no_reviewer_ends_directly", func(t *testing.T) {
		// The gate only bites when the task carries a reviewer.
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "g", nil).Key
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		if out := e.move(t, key, "done", "verified", "dave"); out.Status != "done" {
			t.Fatalf("got %s", out.Status)
		}
	})

	t.Run("outside_review_role", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "g", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		_, err := e.core.Approve(e.ctx(), e.board, key, "n", nil, "carol")
		if code := e.code(t, err); code != model.CodeForbiddenTransition {
			t.Fatalf("approve outside review: got %s", code)
		}
		_, err = e.core.Reject(e.ctx(), e.board, key, "n", nil, "carol")
		if code := e.code(t, err); code != model.CodeForbiddenTransition {
			t.Fatalf("reject outside review: got %s", code)
		}
	})
}

// TestSelfReviewForbidden — the reviewer identity law (LIA-7): PatchTask
// must refuse to set the reviewer to the acting agent or to the task's
// current assignee; a third-party reviewer and clearing the reviewer are
// plain field updates.
func TestSelfReviewForbidden(t *testing.T) {
	t.Run("actor_cannot_review_own_work", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "sr-actor", nil).Key
		rv := "dave"
		v := e.task(t, key).Version
		_, err := e.core.PatchTask(e.ctx(), e.board, key,
			TaskPatch{Reviewer: &rv}, &v, "dave")
		if code := e.code(t, err); code != model.CodeForbidden {
			t.Fatalf("actor self-review: got %s", code)
		}
	})

	t.Run("assignee_cannot_be_reviewer", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "sr-assignee", nil).Key
		e.move(t, key, "ready", "", "dave")
		e.claim(t, "dave") // assignee is now dave
		rv := "dave"
		v := e.task(t, key).Version
		_, err := e.core.PatchTask(e.ctx(), e.board, key,
			TaskPatch{Reviewer: &rv}, &v, "carol")
		if code := e.code(t, err); code != model.CodeForbidden {
			t.Fatalf("assignee as reviewer: got %s", code)
		}
	})

	t.Run("cross_reviewer_accepted", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "sr-cross", nil).Key
		e.move(t, key, "ready", "", "dave")
		e.claim(t, "dave")
		rv := "carol"
		qualifyReviewer(t, e, rv) // LIA-441: the qualification law
		v := e.task(t, key).Version
		// Actor erin ≠ reviewer carol ≠ assignee dave: a clean cross pick.
		out, err := e.core.PatchTask(e.ctx(), e.board, key,
			TaskPatch{Reviewer: &rv}, &v, "erin")
		if err != nil {
			t.Fatalf("cross reviewer: %v", err)
		}
		if out.Reviewer != "carol" {
			t.Fatalf("reviewer: %q", out.Reviewer)
		}
	})

	t.Run("clearing_reviewer_allowed", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "sr-clear", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
		rv := ""
		v := e.task(t, key).Version
		out, err := e.core.PatchTask(e.ctx(), e.board, key,
			TaskPatch{Reviewer: &rv}, &v, "dave")
		if err != nil {
			t.Fatalf("clear reviewer: %v", err)
		}
		if out.Reviewer != "" {
			t.Fatalf("reviewer after clear: %q", out.Reviewer)
		}
	})
}

// U8 — evidence notes: done requires a note (the requires_note end status);
// cancelled needs none; blocking requires a reason.
func TestU8EvidenceNotes(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "n", nil).Key
	if code := e.mustMove(t, key, "done", "", "a"); code != model.CodeNoteRequired {
		t.Fatalf("done without note: got %s", code)
	}
	// Cancelled needs no note.
	if out := e.move(t, key, "cancelled", "", "a"); out.Status != "cancelled" {
		t.Fatalf("got %s", out.Status)
	}

	// Blocking requires a reason.
	e2 := newEnv(t, model.W1Default)
	key2 := e2.add(t, "b", nil).Key
	e2.move(t, key2, "ready", "", "a")
	if code := e2.mustMove(t, key2, "blocked", "", "a"); code != model.CodeNoteRequired {
		t.Fatalf("block without reason: got %s", code)
	}
}

// Review entry law: a task without a reviewer cannot enter review. Exits
// from review are reviewer-only (approve/reject), so a reviewer-less row
// could never be completed — entry without one is refused on both
// workflows (the law does not depend on gated_by), and the error names the
// recovery. With a reviewer set, entry is legal.
func TestReviewEntryRequiresReviewer(t *testing.T) {
	for _, wf := range []model.Workflow{model.W1Default, model.W2ReviewGated} {
		e := newEnv(t, wf)
		key := e.add(t, "r", nil).Key
		e.move(t, key, "ready", "", "dave")
		e.claim(t, "dave")
		_, err := e.core.MoveTask(e.ctx(), e.board, key, "review", "submitted", nil, "dave")
		if code := e.code(t, err); code != model.CodeForbiddenTransition {
			t.Fatalf("reviewer-less review entry: got %s, want FORBIDDEN_TRANSITION", code)
		}
		if !strings.Contains(err.Error(), "reviewer") {
			t.Fatalf("error must name the recovery: %v", err)
		}
		// Set a reviewer (actor z, not the assignee or the reviewer), then
		// the entry is legal.
		rv := "carol"
		qualifyReviewer(t, e, rv) // LIA-441: the qualification law
		v := e.task(t, key).Version
		if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Reviewer: &rv}, &v, "z"); err != nil {
			t.Fatalf("set reviewer: %v", err)
		}
		if out := e.move(t, key, "review", "submitted", "dave"); out.Status != "review" {
			t.Fatalf("review entry with reviewer: got %s", out.Status)
		}
	}
}

// TestSelfApproveForbidden — no self-review (LIA-429, observed live on
// LIA-418; LIA-528 moved the first line to review entry): a row filed
// with reviewer=X, claimed by X — X's submit to review is refused at
// entry with the shape named, and the approve gate remains the last
// line for rows that reach review through the operator surface. The
// cross flow (a different agent approves) stays green.
func TestSelfApproveForbidden(t *testing.T) {
	t.Run("entry_refused_when_reviewer_is_assignee", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "self-approve", func(s *model.TaskSpec) { s.Reviewer = "dave" }).Key
		e.move(t, key, "ready", "", "dave")
		e.claim(t, "dave")
		_, err := e.core.MoveTask(e.ctx(), e.board, key, "review", "", nil, "dave")
		if code := e.code(t, err); code != model.CodeForbiddenTransition {
			t.Fatalf("self entry: got %s", code)
		}
		if st := e.task(t, key).Status; st != "in_progress" {
			t.Fatalf("row must stay in the active role after the refusal, got %s", st)
		}
	})

	t.Run("approve_gate_last_line_for_operator_entries", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "self-approve-op", func(s *model.TaskSpec) { s.Reviewer = "dave" }).Key
		e.move(t, key, "ready", "", "dave")
		e.claim(t, "dave")
		seedOperator(t, e, "boss")
		// The operator forces the entry the worker cannot make (LIA-282);
		// the self-approval refusal stands behind it.
		e.move(t, key, "review", "forced", "boss")
		_, err := e.core.Approve(e.ctx(), e.board, key, "lgtm", nil, "dave")
		if code := e.code(t, err); code != model.CodeForbidden {
			t.Fatalf("self-approve: got %s", code)
		}
		if st := e.task(t, key).Status; st != "review" {
			t.Fatalf("row must stay in review after the refusal, got %s", st)
		}
	})

	t.Run("cross_approve_still_passes", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "cross-approve", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
		e.move(t, key, "ready", "", "dave")
		e.claim(t, "dave")
		e.move(t, key, "review", "", "dave")
		out, err := e.core.Approve(e.ctx(), e.board, key, "lgtm", nil, "carol")
		if err != nil {
			t.Fatalf("cross approve: %v", err)
		}
		end, err := e.endStatus()
		if err != nil {
			t.Fatal(err)
		}
		if out.Status != end.Key {
			t.Fatalf("cross approve: status %s, want %s", out.Status, end.Key)
		}
	})

	// LIA-807 — the creator arm of the approve gate (the LIA-806
	// incident): a review row whose reviewer is its creator. The row is
	// claimed by ANOTHER agent, so the assignee arm passes (the
	// reviewer gate passes — the creator IS the named reviewer) and the
	// creator arm is the only door left. Pre-fix, the creator
	// self-approved an unclaimed row through exactly this gap.
	t.Run("approve_gate_refuses_the_creator", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.addOwned(t, "creator named reviewer", "dave")
		e.move(t, key, "ready", "", "setup")
		e.claim(t, "carol")
		// The reviewer field, set the way a pre-fix reflex set it: the
		// store directly (the patch surface now refuses the shape — the
		// row below is the pre-fix residue the gate must catch).
		if _, err := e.core.db.ExecContext(e.ctx(),
			"UPDATE tasks SET reviewer = ? WHERE board = ? AND key = ?", "dave", e.board, key); err != nil {
			t.Fatalf("seed reviewer: %v", err)
		}
		st := e.task(t, key)
		if _, err := e.core.MoveTask(e.ctx(), e.board, key, "review", "submit", &st.Version, "carol"); err != nil {
			t.Fatalf("move to review: %v", err)
		}
		_, err := e.core.Approve(e.ctx(), e.board, key, "lgtm", nil, "dave")
		if code := e.code(t, err); code != model.CodeForbidden {
			t.Fatalf("creator self-approve: got %s", code)
		}
		if st := e.task(t, key).Status; st != "review" {
			t.Fatalf("row must stay in review after the refusal, got %s", st)
		}
	})

	// LIA-807 — the patch surface's creator door: naming the creator as
	// reviewer of their own row is the LIA-806 deadlock shape filed
	// through a legal-looking write. FORBIDDEN, like the assignee and
	// actor doors beside it.
	t.Run("patch_refuses_naming_the_creator", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.addOwned(t, "creator patch", "dave")
		e.move(t, key, "ready", "", "setup")
		e.claim(t, "carol")
		st := e.task(t, key)
		r := "dave"
		_, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Reviewer: &r}, &st.Version, "carol")
		if code := e.code(t, err); code != model.CodeForbidden {
			t.Fatalf("patch naming the creator: got %s", code)
		}
	})

	// LIA-836 — the create door (the fifth naming surface, the
	// follow-up from LIA-807's review): a spec naming the creating
	// agent as reviewer is refused at create — the LIA-806 shape must
	// not be fivable. The same spec with a different reviewer is an
	// ordinary create.
	t.Run("create_refuses_naming_the_creator", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		_, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
			Title: "creator names self", Reviewer: "dave",
		}, "dave")
		if code := e.code(t, err); code != model.CodeForbidden {
			t.Fatalf("create naming the creator: got %s", code)
		}
		out, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
			Title: "creator names another", Reviewer: "carol",
		}, "dave")
		if err != nil {
			t.Fatalf("create naming another: %v", err)
		}
		if out.Reviewer != "carol" {
			t.Fatalf("reviewer = %q, want carol", out.Reviewer)
		}
	})
}

// LIA-528 — the review-entry self-guard: a row whose reviewer IS the
// working agent cannot complete — the review exits are reviewer-only and
// the self-approval law refuses the assignee's own approve, so entry
// would strand the row in review. Entry is refused with the fix named;
// the row stays in the active role. The patch law keeps the shape from
// arising after claim, so the creation-time pattern (reviewer named
// before claim) is the only way in — and it is refused here.
func TestU7ReviewEntrySelfGuard(t *testing.T) {
	t.Run("reviewer_is_assignee_refused_at_entry", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "self-guard", func(s *model.TaskSpec) { s.Reviewer = "dave" }).Key
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		_, err := e.core.MoveTask(e.ctx(), e.board, key, "review", "v1", nil, "dave")
		if code := e.code(t, err); code != model.CodeForbiddenTransition {
			t.Fatalf("got %s", code)
		}
		if !strings.Contains(err.Error(), "the reviewer (dave) is the working agent") {
			t.Fatalf("refusal must name the shape: %v", err)
		}
		if st := e.task(t, key); st.Status != "in_progress" || st.Reviewer != "dave" {
			t.Fatalf("row must stay in the active role untouched: %+v", st)
		}
	})

	t.Run("reassigned_reviewer_clears_the_guard", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "self-guard-fix", func(s *model.TaskSpec) { s.Reviewer = "dave" }).Key
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		qualifyReviewer(t, e, "carol")
		rev := "carol"
		v := e.task(t, key).Version
		if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Reviewer: &rev}, &v, "dave"); err != nil {
			t.Fatalf("reassign reviewer: %v", err)
		}
		e.move(t, key, "review", "v1", "dave")
	})
}

// LIA-559 — the superseded-review cancel law: a review-gated row whose
// PR merged before the review produced a verdict is a record, not a
// gate — the assignee cancels it from the active role with a note
// recording the override. The primary end stays gated (a merge never
// substitutes for the reviewer's judgment), and every non-merged shape
// keeps the gate byte for byte.
func TestSupersededReviewEnd(t *testing.T) {
	// base: review-gated W2 row, claimed by dave, reviewer carol,
	// kind-pr artifact 7, and a MERGED fact for 7 observed.
	base := func(t *testing.T) (*env, string) {
		t.Helper()
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "superseded", func(s *model.TaskSpec) {
			s.Reviewer = "carol"
			s.Artifacts = []model.Artifact{{Kind: model.ArtifactKindPr, Ref: "7"}}
		}).Key
		qualifyReviewer(t, e, "carol") // registers carol for the fact report
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		ts := e.clock.Now()
		e.report(t, key, model.PRFactReport{
			PR: "7", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "abc1234",
		}, "carol")
		return e, key
	}

	t.Run("exempt_cancel_with_merged_fact", func(t *testing.T) {
		e, key := base(t)
		note := "superseded: PR 7 merged (abc1234) before the review produced a verdict"
		out := e.move(t, key, "cancelled", note, "dave")
		if out.Status != "cancelled" {
			t.Fatalf("status %q, want cancelled", out.Status)
		}
		// The record keeps the named reviewer (no patch-cleanup needed —
		// the de-facto workaround the law replaces).
		if out.Reviewer != "carol" {
			t.Fatalf("reviewer must survive the cancel: %+v", out.Reviewer)
		}
		// The override is the durable record: the move event carries the note.
		var gotNote string
		for _, ev := range e.events(t, 0) {
			if ev.Kind == "task-moved" {
				if data, _ := ev.Data.(map[string]any); data["note"] == note {
					gotNote = note
				}
			}
		}
		if gotNote == "" {
			t.Fatalf("the task-moved event must carry the override note")
		}
	})

	t.Run("exempt_done_with_merged_fact", func(t *testing.T) {
		// LIA-711: the primary end gets the same record exit as cancel —
		// a merged PR on a review-gated row is a record of judgment, not
		// a pending one; the assignee closes it with the note.
		e, key := base(t)
		note := "superseded: PR 7 merged (abc1234) before the review produced a verdict"
		out := e.move(t, key, "done", note, "dave")
		if out.Status != "done" {
			t.Fatalf("status %q, want done", out.Status)
		}
		// The record keeps the named reviewer (the gate's verdict is on
		// the move note, not a patch-cleanup of the row).
		if out.Reviewer != "carol" {
			t.Fatalf("reviewer must survive the done: %+v", out.Reviewer)
		}
	})

	t.Run("open_fact_done_gate_stands", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "open-done", func(s *model.TaskSpec) {
			s.Reviewer = "carol"
			s.Artifacts = []model.Artifact{{Kind: model.ArtifactKindPr, Ref: "7"}}
		}).Key
		qualifyReviewer(t, e, "carol")
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "carol")
		// An open fact is refused by the more specific premature-done law
		// (LIA-582) before the review gate is reached — the gate stands
		// either way; no-fact and no-artifact rows hit the gate itself.
		if code := e.mustMove(t, key, "done", "the merge is the verdict", "dave"); code != model.CodePRNotMerged {
			t.Fatalf("got %s, want PR_NOT_MERGED", code)
		}
	})

	t.Run("no_artifact_done_gate_stands", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "no-artifact-done", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
		qualifyReviewer(t, e, "carol")
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		if code := e.mustMove(t, key, "done", "evidence", "dave"); code != model.CodeReviewGate {
			t.Fatalf("got %s, want REVIEW_GATE", code)
		}
	})

	t.Run("review_done_exempt_with_merged_fact", func(t *testing.T) {
		// The record exit from the review role: a merged row parked in
		// review is a record, not a gate — the assignee closes it out of
		// review with the note (the anti-trap law already let it cancel).
		e, key := base(t)
		e.move(t, key, "review", "submitted", "dave")
		note := "superseded: PR 7 merged (abc1234) before the review produced a verdict"
		out := e.move(t, key, "done", note, "dave")
		if out.Status != "done" {
			t.Fatalf("status %q, want done", out.Status)
		}
	})

	t.Run("review_done_gated_without_merged_fact", func(t *testing.T) {
		// The normal path stands: an unmerged row in review exits only
		// through the reviewer's approval (the record exit needs the
		// merged facts). The open fact is refused by the premature-done
		// law (the more specific refusal) — the gate stands either way.
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "review-open", func(s *model.TaskSpec) {
			s.Reviewer = "carol"
			s.Artifacts = []model.Artifact{{Kind: model.ArtifactKindPr, Ref: "7"}}
		}).Key
		qualifyReviewer(t, e, "carol")
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "carol")
		e.move(t, key, "review", "submitted", "dave")
		if code := e.mustMove(t, key, "done", "evidence", "dave"); code != model.CodePRNotMerged {
			t.Fatalf("got %s, want PR_NOT_MERGED", code)
		}
	})

	t.Run("open_fact_gate_stands", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "open", func(s *model.TaskSpec) {
			s.Reviewer = "carol"
			s.Artifacts = []model.Artifact{{Kind: model.ArtifactKindPr, Ref: "7"}}
		}).Key
		qualifyReviewer(t, e, "carol")
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "carol")
		if code := e.mustMove(t, key, "cancelled", "note", "dave"); code != model.CodeReviewGate {
			t.Fatalf("got %s, want REVIEW_GATE", code)
		}
	})

	t.Run("closed_fact_gate_stands", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "closed", func(s *model.TaskSpec) {
			s.Reviewer = "carol"
			s.Artifacts = []model.Artifact{{Kind: model.ArtifactKindPr, Ref: "7"}}
		}).Key
		qualifyReviewer(t, e, "carol")
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateClosed}, "carol")
		if code := e.mustMove(t, key, "cancelled", "note", "dave"); code != model.CodeReviewGate {
			t.Fatalf("got %s, want REVIEW_GATE", code)
		}
	})

	t.Run("unobserved_fact_gate_stands", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "unobserved", func(s *model.TaskSpec) {
			s.Reviewer = "carol"
			s.Artifacts = []model.Artifact{{Kind: model.ArtifactKindPr, Ref: "7"}}
		}).Key
		qualifyReviewer(t, e, "carol")
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		// No fact reported: the engine never observed a merge.
		if code := e.mustMove(t, key, "cancelled", "note", "dave"); code != model.CodeReviewGate {
			t.Fatalf("got %s, want REVIEW_GATE", code)
		}
	})

	t.Run("no_artifact_gate_stands", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "no-artifact", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
		qualifyReviewer(t, e, "carol")
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		if code := e.mustMove(t, key, "cancelled", "note", "dave"); code != model.CodeReviewGate {
			t.Fatalf("got %s, want REVIEW_GATE", code)
		}
	})

	t.Run("second_pr_open_gate_stands", func(t *testing.T) {
		e := newEnv(t, model.W2ReviewGated)
		key := e.add(t, "two-prs", func(s *model.TaskSpec) {
			s.Reviewer = "carol"
			s.Artifacts = []model.Artifact{
				{Kind: model.ArtifactKindPr, Ref: "7"},
				{Kind: model.ArtifactKindPr, Ref: "8"},
			}
		}).Key
		qualifyReviewer(t, e, "carol")
		e.move(t, key, "ready", "", "dave")
		e.move(t, key, "in_progress", "", "dave")
		ts := e.clock.Now()
		e.report(t, key, model.PRFactReport{
			PR: "7", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "abc1234",
		}, "carol")
		e.report(t, key, model.PRFactReport{PR: "8", State: model.PRStateOpen}, "carol")
		if code := e.mustMove(t, key, "cancelled", "note", "dave"); code != model.CodeReviewGate {
			t.Fatalf("got %s, want REVIEW_GATE", code)
		}
	})

	t.Run("merged_fact_empty_note_refused", func(t *testing.T) {
		e, key := base(t)
		if code := e.mustMove(t, key, "cancelled", "", "dave"); code != model.CodeNoteRequired {
			t.Fatalf("got %s, want NOTE_REQUIRED", code)
		}
		// The row is untouched by the refusal.
		if st := e.task(t, key); st.Status != "in_progress" {
			t.Fatalf("row must stay in the active role: %+v", st)
		}
	})
}
