// SPDX-License-Identifier: AGPL-3.0-only

// move_test.go — U1 (transition matrix), U11 (block/unblock), U12 (cancel),
// U13 (optimistic concurrency). See plan §25.1.
package logic

import (
	"fmt"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// U1 — the full from×to transition law, on both standard workflows.
//
// Conditions fixed for the matrix: no reviewer, a note is always supplied,
// and the blocked cell stores "ready" as its pre-block status. No reviewer
// means the review gate does not bite AND review entry is refused (the
// reviewer-required entry law) — in_progress→review is therefore illegal
// here; its legal form (reviewer set) is covered in review_test.go. The
// legal cells are exactly plan §5's rules; everything else is
// FORBIDDEN_TRANSITION (unknown targets: BAD_REQUEST).
var legalMoves = map[string]map[string]bool{
	"backlog":     {"ready": true, "done": true, "cancelled": true},
	"ready":       {"in_progress": true, "done": true, "blocked": true, "cancelled": true},
	"in_progress": {"in_progress": true, "done": true, "blocked": true, "cancelled": true},
	"review":      {"blocked": true, "cancelled": true},
	"blocked":     {"ready": true, "done": true, "cancelled": true},
	"done":        {},
	"cancelled":   {},
}

// placeInStatus creates a task and parks it in the given status. The blocked
// cell blocks from ready (the stored status the matrix tests against).
func placeInStatus(t *testing.T, e *env, from string) string {
	t.Helper()
	key := e.add(t, "task", nil).Key
	switch from {
	case "backlog":
	case "ready":
		e.move(t, key, "ready", "", "a")
	case "in_progress":
		e.move(t, key, "ready", "", "a")
		e.move(t, key, "in_progress", "", "a")
	case "review":
		e.move(t, key, "ready", "", "a")
		e.move(t, key, "in_progress", "", "a")
		rv := "carol"
		qualifyReviewer(t, e, rv) // LIA-441: the qualification law
		v := e.task(t, key).Version
		if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Reviewer: &rv}, &v, "z"); err != nil {
			t.Fatalf("set reviewer: %v", err)
		}
		e.move(t, key, "review", "", "a")
	case "done":
		e.move(t, key, "done", "note", "a")
	case "cancelled":
		e.move(t, key, "cancelled", "", "a")
	case "blocked":
		e.move(t, key, "ready", "", "a")
		e.move(t, key, "blocked", "waiting", "a")
	default:
		t.Fatalf("unknown status %q", from)
	}
	return key
}

// TestU1TransitionMatrix walks every from×to cell of the workflow law. Each
// cell gets a fresh environment because legal moves mutate state.
func TestU1TransitionMatrix(t *testing.T) {
	statuses := []string{"backlog", "ready", "in_progress", "review", "done", "blocked", "cancelled"}
	workflows := []struct {
		name string
		wf   model.Workflow
	}{
		{"w1", model.W1Default},
		{"w2", model.W2ReviewGated},
	}
	for _, w := range workflows {
		for _, from := range statuses {
			for _, to := range statuses {
				from, to := from, to
				t.Run(fmt.Sprintf("%s/%s->%s", w.name, from, to), func(t *testing.T) {
					e := newEnv(t, w.wf)
					key := placeInStatus(t, e, from)
					_, err := e.core.MoveTask(e.ctx(), e.board, key, to, "note", nil, "a")
					if legalMoves[from][to] {
						if err != nil {
							t.Fatalf("expected legal %s->%s, got %v", from, to, err)
						}
						return
					}
					if code := e.code(t, err); code != model.CodeForbiddenTransition {
						t.Fatalf("expected FORBIDDEN_TRANSITION for %s->%s, got %s", from, to, code)
					}
				})
			}
		}
	}
}

// TestU1UnknownTargetStatus — an unknown target status is a request error,
// not a silent pass (plan §5: "unknown or role-forbidden status → error").
func TestU1UnknownTargetStatus(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "x", nil).Key
	if code := e.mustMove(t, key, "nonsense", "n", "a"); code != model.CodeBadRequest {
		t.Fatalf("got %s", code)
	}
}

// U11 — blocking stores the pre-block status and a reason; unblocking returns
// EXACTLY there (ready: back to the open pool; active: claim re-armed with a
// fresh TTL). Blocking from start or a terminal is refused.
func TestU11BlockUnblock(t *testing.T) {
	t.Run("from_ready_restores_ready", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		key := placeInStatus(t, e, "ready")
		out := e.move(t, key, "blocked", "waiting on design", "a")
		if out.Status != "blocked" || out.BlockedStatus == nil || *out.BlockedStatus != "ready" ||
			out.BlockedReason == nil || *out.BlockedReason != "waiting on design" {
			t.Fatalf("bad blocked state: %+v", out)
		}
		back, err := e.core.Unblock(e.ctx(), e.board, key, "", nil, "a")
		if err != nil {
			t.Fatalf("unblock: %v", err)
		}
		if back.Status != "ready" || back.BlockedStatus != nil || back.BlockedReason != nil {
			t.Fatalf("expected back to ready, got %+v", back)
		}
	})

	t.Run("from_active_keeps_assignee_fresh_ttl", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		key := placeInStatus(t, e, "in_progress") // claimed by "a"
		e.move(t, key, "blocked", "waiting", "a")
		e.clock.advance(10 * time.Minute)
		back, err := e.core.Unblock(e.ctx(), e.board, key, "", nil, "a")
		if err != nil {
			t.Fatalf("unblock: %v", err)
		}
		if back.Status != "in_progress" || back.Assignee != "a" || back.ClaimExpiresAt == nil {
			t.Fatalf("expected the claim re-armed, got %+v", back)
		}
		if want := e.clock.now.Add(30 * time.Minute); !back.ClaimExpiresAt.Equal(want) {
			t.Fatalf("fresh TTL: got %v want %v", *back.ClaimExpiresAt, want)
		}
	})

	t.Run("from_review_restores_review", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		key := placeInStatus(t, e, "review")
		e.move(t, key, "blocked", "waiting", "a")
		back, err := e.core.Unblock(e.ctx(), e.board, key, "", nil, "a")
		if err != nil {
			t.Fatalf("unblock: %v", err)
		}
		if back.Status != "review" {
			t.Fatalf("expected back to review, got %+v", back)
		}
	})

	t.Run("unblock_note_rides_the_event", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		key := placeInStatus(t, e, "ready")
		e.move(t, key, "blocked", "waiting on design", "a")
		back, err := e.core.Unblock(e.ctx(), e.board, key, "design landed", nil, "a")
		if err != nil {
			t.Fatalf("unblock: %v", err)
		}
		if back.Status != "ready" {
			t.Fatalf("expected ready, got %+v", back)
		}
		evs := e.events(t, 0)
		// The unblock's task-moved carries the note; a fallback-fired
		// record follows (the unblocked row is unassigned — Ch 2), so
		// pick the row's task-moved, not the last event.
		var last model.Event
		for _, ev := range evs {
			if ev.Kind == model.EventTaskMoved && ev.Task != nil && *ev.Task == key {
				last = ev
			}
		}
		if last.Seq == 0 {
			t.Fatalf("no task-moved for %s", key)
		}
		data, ok := last.Data.(map[string]any)
		if !ok {
			t.Fatalf("task-moved data: %T", last.Data)
		}
		if data["note"] != "design landed" {
			t.Fatalf("note: %v", data["note"])
		}
		if data["unblock"] != true || data["to"] != "ready" {
			t.Fatalf("payload: %v", data)
		}

		// A note-less unblock leaves the event exactly as before: no
		// note field, the unblock flag still set.
		key2 := placeInStatus(t, e, "ready")
		e.move(t, key2, "blocked", "waiting", "a")
		if _, err := e.core.Unblock(e.ctx(), e.board, key2, "", nil, "a"); err != nil {
			t.Fatalf("unblock: %v", err)
		}
		evs = e.events(t, 0)
		var last2 model.Event
		for _, ev := range evs {
			if ev.Kind == model.EventTaskMoved && ev.Task != nil && *ev.Task == key2 {
				last2 = ev
			}
		}
		if last2.Seq == 0 {
			t.Fatalf("no task-moved for %s", key2)
		}
		data, _ = last2.Data.(map[string]any)
		if _, present := data["note"]; present {
			t.Fatalf("note field present on a note-less unblock: %v", data)
		}
		if data["unblock"] != true {
			t.Fatalf("unblock flag: %v", data["unblock"])
		}
	})

	t.Run("block_requires_reason", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		key := placeInStatus(t, e, "ready")
		if code := e.mustMove(t, key, "blocked", "", "a"); code != model.CodeNoteRequired {
			t.Fatalf("got %s", code)
		}
	})

	t.Run("block_from_start_forbidden", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		key := e.add(t, "x", nil).Key
		if code := e.mustMove(t, key, "blocked", "reason", "a"); code != model.CodeForbiddenTransition {
			t.Fatalf("got %s", code)
		}
	})

	t.Run("unblock_when_not_blocked", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		key := e.add(t, "x", nil).Key
		_, err := e.core.Unblock(e.ctx(), e.board, key, "", nil, "a")
		if code := e.code(t, err); code != model.CodeForbiddenTransition {
			t.Fatalf("got %s", code)
		}
	})

	t.Run("blocked_to_terminal", func(t *testing.T) {
		// cancelled from blocked needs no note
		e := newEnv(t, model.W1Default)
		key := placeInStatus(t, e, "blocked")
		if out := e.move(t, key, "cancelled", "", "a"); out.Status != "cancelled" {
			t.Fatalf("got %s", out.Status)
		}
		// done from blocked needs the evidence note
		e2 := newEnv(t, model.W1Default)
		key2 := placeInStatus(t, e2, "blocked")
		if out := e2.move(t, key2, "done", "bail out", "a"); out.Status != "done" {
			t.Fatalf("got %s", out.Status)
		}
	})
}

// U12 — cancelled is reachable from any non-terminal status; terminal is
// final in both directions.
func TestU12Cancel(t *testing.T) {
	for _, from := range []string{"backlog", "ready", "in_progress", "review", "blocked"} {
		from := from
		t.Run("from_"+from, func(t *testing.T) {
			e := newEnv(t, model.W1Default)
			key := placeInStatus(t, e, from)
			if out := e.move(t, key, "cancelled", "", "a"); out.Status != "cancelled" {
				t.Fatalf("got %s", out.Status)
			}
		})
	}
	t.Run("terminal_final", func(t *testing.T) {
		for _, term := range []string{"done", "cancelled"} {
			e := newEnv(t, model.W1Default)
			key := placeInStatus(t, e, term)
			if code := e.mustMove(t, key, "cancelled", "", "a"); code != model.CodeForbiddenTransition {
				t.Fatalf("cancel from %s: got %s", term, code)
			}
			if code := e.mustMove(t, key, "done", "n", "a"); code != model.CodeForbiddenTransition {
				t.Fatalf("done from %s: got %s", term, code)
			}
		}
	})
}

// U13 — optimistic concurrency: a stale ifVersion is refused (VERSION_CONFLICT)
// and leaves the row untouched; every successful mutation bumps the version;
// the heartbeat bumps the version but writes no event.
func TestU13Version(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "v", nil).Key
	if got := e.task(t, key).Version; got != 1 {
		t.Fatalf("initial version: %d", got)
	}

	v := 1
	out, err := e.core.MoveTask(e.ctx(), e.board, key, "ready", "", &v, "a")
	if err != nil {
		t.Fatalf("move with matching version: %v", err)
	}
	if out.Version != 2 {
		t.Fatalf("version must bump: got %d", out.Version)
	}

	// Stale version → VERSION_CONFLICT, row untouched.
	_, err = e.core.MoveTask(e.ctx(), e.board, key, "in_progress", "", &v, "a")
	if code := e.code(t, err); code != model.CodeVersionConflict {
		t.Fatalf("got %s", code)
	}
	if got := e.task(t, key); got.Status != "ready" || got.Version != 2 {
		t.Fatalf("rejected move must not touch the row: %+v", got)
	}

	// Heartbeat (claim while holding) bumps the version, writes no event.
	v2 := 2
	if _, err = e.core.MoveTask(e.ctx(), e.board, key, "in_progress", "", &v2, "a"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	seq := e.lastSeq(t)
	if res := e.claim(t, "a"); !res.Held {
		t.Fatalf("expected held: %+v", res)
	}
	if got := e.task(t, key).Version; got != 4 {
		t.Fatalf("heartbeat must bump the version: got %d", got)
	}
	if got := e.lastSeq(t); got != seq {
		t.Fatalf("heartbeat must write no event: seq %d → %d", seq, got)
	}
}

// U20 — release (M10, LIA-93): the assignee's voluntary release of a held
// row back to the ready pool. The row is re-armed for any agent (assignee
// and claim TTL cleared, mirroring the unblock-to-ready path), one
// task-moved event carries the release flag and the optional note (no new
// event kind), and the target is the workflow's ready status regardless of
// its key. NOT_ASSIGNEE for anyone else on a held row; FORBIDDEN_TRANSITION
// for the other roles — including a row blocked from ready, which must NOT
// be treated as its own unblock.
func TestU20Release(t *testing.T) {
	t.Run("held_row_back_to_pool", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		key := placeInStatus(t, e, "in_progress") // claimed by "a"
		seq := e.lastSeq(t)
		out, err := e.core.Release(e.ctx(), e.board, key, "lost the context", nil, "a")
		if err != nil {
			t.Fatalf("release: %v", err)
		}
		if out.Status != "ready" || out.Assignee != "" || out.ClaimExpiresAt != nil {
			t.Fatalf("release must re-arm the row for any agent: %+v", out)
		}
		evs := e.events(t, seq)
		// The release writes the task-moved (release flag, note) and —
		// the released row is unassigned, so the unassigned ready entry
		// fires the fallback rung (Ch 2) — a fallback-fired record, and
		// the delivery outcome for the pick (Ch 1+3, LIA-755).
		if len(evs) != 3 || evs[0].Kind != model.EventTaskMoved || evs[1].Kind != model.EventFallbackFired || evs[2].Kind != model.EventDelivered {
			t.Fatalf("release must write the move + the fallback record: %+v", evs)
		}
		ev := evs[0]
		if ev.Kind != model.EventTaskMoved || ev.Actor != "a" {
			t.Fatalf("event kind/actor: %+v", ev)
		}
		d, ok := ev.Data.(map[string]any)
		if !ok || d["from"] != "in_progress" || d["to"] != "ready" ||
			d["release"] != true || d["note"] != "lost the context" {
			t.Fatalf("event data: %+v", ev.Data)
		}
	})

	t.Run("no_note_is_legal", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		key := placeInStatus(t, e, "in_progress")
		if _, err := e.core.Release(e.ctx(), e.board, key, "", nil, "a"); err != nil {
			t.Fatalf("release without a note: %v", err)
		}
	})

	t.Run("target_is_the_workflow_ready_status", func(t *testing.T) {
		// A workflow whose ready role carries a non-default key: the
		// wrapper must resolve the target from the workflow (Claim.From),
		// not from a hardcoded status name.
		wf := model.W1Default
		wf.Statuses = append([]model.Status(nil), wf.Statuses...)
		for i := range wf.Statuses {
			if wf.Statuses[i].Key == "ready" {
				wf.Statuses[i].Key = "queue"
			}
		}
		wf.Claim.From = "queue"
		e := newEnv(t, wf)
		key := e.add(t, "x", nil).Key
		e.move(t, key, "queue", "", "a")
		e.move(t, key, "in_progress", "", "a")
		out, err := e.core.Release(e.ctx(), e.board, key, "", nil, "a")
		if err != nil {
			t.Fatalf("release: %v", err)
		}
		if out.Status != "queue" || out.Assignee != "" {
			t.Fatalf("release target: got %+v", out)
		}
	})

	t.Run("non_assignee_refused", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		key := placeInStatus(t, e, "in_progress")
		_, err := e.core.Release(e.ctx(), e.board, key, "", nil, "b")
		if code := e.code(t, err); code != model.CodeNotAssignee {
			t.Fatalf("got %s", code)
		}
		if got := e.task(t, key); got.Status != "in_progress" || got.Assignee != "a" {
			t.Fatalf("refused release must not touch the row: %+v", got)
		}
	})

	t.Run("version_precondition", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		key := placeInStatus(t, e, "in_progress")
		stale := 1 // the row sits at version 3 after add + two moves
		_, err := e.core.Release(e.ctx(), e.board, key, "", &stale, "a")
		if code := e.code(t, err); code != model.CodeVersionConflict {
			t.Fatalf("got %s", code)
		}
	})

	t.Run("only_active_rows_are_releasable", func(t *testing.T) {
		// Every non-active role refuses release. "blocked" is the sharp
		// case: blocked from ready it stores the release target as its
		// pre-block status — the release must be refused, not silently
		// executed as the row's own unblock.
		for _, from := range []string{"backlog", "ready", "review", "blocked", "done", "cancelled"} {
			from := from
			t.Run(from, func(t *testing.T) {
				e := newEnv(t, model.W1Default)
				key := placeInStatus(t, e, from)
				_, err := e.core.Release(e.ctx(), e.board, key, "", nil, "a")
				if code := e.code(t, err); code != model.CodeForbiddenTransition {
					t.Fatalf("release from %s: got %s", from, code)
				}
				if got := e.task(t, key); got.Status != from {
					t.Fatalf("refused release must not move nothing: got %s", got.Status)
				}
			})
		}
	})
}

// The done gate's hard-evidence half (M13, LIA-341): the end-role
// status's requires_artifact flag. A row carrying no artifact row is
// refused with the named key (ARTIFACT_REQUIRED) at the SAME choke point
// as requires_note — identically on every path into the end role: the
// done verb, the reviewer's approve, a blocked row's terminal exit, and
// the operator's forced move. Absent flag = today, byte-for-byte.

// artifactGateWorkflow is W1 with its done status demanding the
// hard-evidence half: requires_artifact alongside requires_note. The
// statuses slice is copied (the cloneW1 pattern) — a flag set in the
// copy must never touch the W1Default backing array.
func artifactGateWorkflow() model.Workflow {
	wf := model.W1Default
	wf.Statuses = append([]model.Status(nil), model.W1Default.Statuses...)
	for i := range wf.Statuses {
		if wf.Statuses[i].Key == "done" {
			wf.Statuses[i].RequiresArtifact = true
		}
	}
	return wf
}

// A non-PR artifact: the gate under test is the ARTIFACT gate (a row
// carrying ANY artifact satisfies it); a PR artifact would drag the
// premature-done law (LIA-1211) into these tests as well. The issue
// kind needs no external state — unlike doc (a board document key,
// validated at write) it's settable on any board.
var artifactGateIssue = []model.Artifact{{Kind: "issue", Ref: "31"}}

// TestArtifactRequiredDoneVerb — a requires_artifact board: done with a
// note and no artifact is refused with the named key; done with a note +
// one artifact succeeds.
func TestArtifactRequiredDoneVerb(t *testing.T) {
	e := newEnv(t, artifactGateWorkflow())
	key := e.add(t, "gate: the done verb", nil).Key
	e.move(t, key, "ready", "", "a")
	e.move(t, key, "in_progress", "", "a")
	_, err := e.core.Done(e.ctx(), e.board, key, "evidence", nil, "a")
	if code := e.code(t, err); code != model.CodeArtifactRequired {
		t.Fatalf("done without artifact: got %s", code)
	}
	if got := e.task(t, key); got.Status != "in_progress" {
		t.Fatalf("refused done must not move the row: got %s", got.Status)
	}
	if _, err := e.patchArtifacts(t, key, artifactGateIssue, "a"); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	if out := e.done(t, key, "evidence", "a"); out.Status != "done" {
		t.Fatalf("done with note + artifact: got %s", out.Status)
	}
}

// TestArtifactRequiredApprove — the reviewer's approve is the same choke
// point: a review row with no artifact row is refused with the named
// key; approve succeeds once the row carries one.
func TestArtifactRequiredApprove(t *testing.T) {
	e := newEnv(t, artifactGateWorkflow())
	key := e.add(t, "gate: the approve", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
	e.move(t, key, "ready", "", "dave")
	e.move(t, key, "in_progress", "", "dave")
	e.move(t, key, "review", "v1", "dave")
	_, err := e.core.Approve(e.ctx(), e.board, key, "lgtm", nil, "carol")
	if code := e.code(t, err); code != model.CodeArtifactRequired {
		t.Fatalf("approve without artifact: got %s", code)
	}
	if got := e.task(t, key); got.Status != "review" {
		t.Fatalf("refused approve must not move the row: got %s", got.Status)
	}
	if _, err := e.patchArtifacts(t, key, artifactGateIssue, "dave"); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	if out, err := e.core.Approve(e.ctx(), e.board, key, "lgtm", nil, "carol"); err != nil {
		t.Fatalf("approve with artifact: %v", err)
	} else if out.Status != "done" {
		t.Fatalf("approve with artifact: got %s", out.Status)
	}
}

// TestArtifactRequiredBlockedExit — a blocked row's terminal exit is the
// same choke point: blocked → done without an artifact row is refused
// with the named key; the exit succeeds once the row carries one.
func TestArtifactRequiredBlockedExit(t *testing.T) {
	e := newEnv(t, artifactGateWorkflow())
	key := e.add(t, "gate: the blocked exit", nil).Key
	e.move(t, key, "ready", "", "a")
	e.move(t, key, "in_progress", "", "a")
	e.move(t, key, "blocked", "waiting on ops", "a")
	if code := e.mustMove(t, key, "done", "evidence", "a"); code != model.CodeArtifactRequired {
		t.Fatalf("blocked→done without artifact: got %s", code)
	}
	if _, err := e.patchArtifacts(t, key, artifactGateIssue, "a"); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	if out := e.move(t, key, "done", "evidence", "a"); out.Status != "done" {
		t.Fatalf("blocked→done with artifact: got %s", out.Status)
	}
}

// TestArtifactRequiredOperator — the operator's forced move is the same
// choke point (the evidence laws bind the operator): a forced move into
// the gated end status without an artifact row is refused with the named
// key; it succeeds once the row carries one.
func TestArtifactRequiredOperator(t *testing.T) {
	e := newEnv(t, artifactGateWorkflow())
	seedOperator(t, e, "boss")
	key := e.add(t, "gate: the operator", nil).Key
	e.move(t, key, "ready", "", "a")
	e.move(t, key, "in_progress", "", "a")
	if code := e.mustMove(t, key, "done", "evidence", "boss"); code != model.CodeArtifactRequired {
		t.Fatalf("operator forced done without artifact: got %s", code)
	}
	if _, err := e.patchArtifacts(t, key, artifactGateIssue, "a"); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	if out := e.move(t, key, "done", "evidence", "boss"); out.Status != "done" {
		t.Fatalf("operator forced done with artifact: got %s", out.Status)
	}
}

// TestArtifactRequiredAbsentByteForByte — a board with no field behaves
// exactly as today: a done move with a note and no artifact succeeds
// (the gate is opt-in). And the note half stands independent of the
// artifact half: a row carrying an artifact but missing its evidence
// note is still NOTE_REQUIRED (the gate is note, then artifact).
func TestArtifactRequiredAbsentByteForByte(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "no flag: today's law", nil).Key
	e.move(t, key, "ready", "", "a")
	e.move(t, key, "in_progress", "", "a")
	if out := e.done(t, key, "evidence", "a"); out.Status != "done" {
		t.Fatalf("no-flag done without artifact: got %s", out.Status)
	}

	e2 := newEnv(t, artifactGateWorkflow())
	key2 := e2.add(t, "gate: the note half stands", nil).Key
	e2.move(t, key2, "ready", "", "a")
	e2.move(t, key2, "in_progress", "", "a")
	if _, err := e2.patchArtifacts(t, key2, artifactGateIssue, "a"); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	_, err2 := e2.core.Done(e2.ctx(), e2.board, key2, "", nil, "a")
	if code := e2.code(t, err2); code != model.CodeNoteRequired {
		t.Fatalf("artifact row without note: got %s", code)
	}
}
