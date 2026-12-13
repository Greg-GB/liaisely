// SPDX-License-Identifier: AGPL-3.0-only

// input_cap_test.go — M13, LIA-318: the 64KB byte cap on the free-text
// mutation inputs (description, comment body, note). One test per field
// at the cap and over it, on every entry the note rides: the shared
// bound lives in the engine, so the refusal is the same error a face
// would surface.
package logic

import (
	"strconv"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

var (
	overInput = strings.Repeat("x", MaxInputLen+1) // 65537 bytes: over
	atInput   = strings.Repeat("x", MaxInputLen)   // 65536 bytes: the cap
)

// wantCap pins the canonical refusal: the BAD_REQUEST code, and a
// message that names the field and the bound (the named error).
func wantCap(t *testing.T, what, field string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: an over-cap %s must be refused", what, field)
	}
	if code := func() string {
		if ce, ok := model.As(err); ok {
			return ce.Code
		}
		return "non-canonical:" + err.Error()
	}(); code != model.CodeBadRequest {
		t.Fatalf("%s: got %s, want %s (%v)", what, code, model.CodeBadRequest, err)
	}
	want := field + " exceeds " + strconv.Itoa(MaxInputLen) + " bytes"
	ce, _ := model.As(err)
	if !strings.Contains(ce.Message, want) {
		t.Fatalf("%s: message %q must name the bound %q", what, ce.Message, want)
	}
}

// TestInputCapCommentBody — a comment body of MaxInputLen+1 is refused
// with the named error; MaxInputLen is accepted.
func TestInputCapCommentBody(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "cap comment", nil).Key

	_, err := e.core.AddComment(e.ctx(), e.board, key, overInput, "", "a")
	wantCap(t, "comment", "comment body", err)
	if c, err := e.core.AddComment(e.ctx(), e.board, key, atInput, "", "a"); err != nil {
		t.Fatalf("a cap-sized comment body must be accepted: %v", err)
	} else if c.Body != atInput {
		t.Fatalf("cap-sized comment body truncated")
	}
}

// TestInputCapNote — every entry the note rides: move, done, patch
// (status + note), handover, subtree move, approve, reject.
func TestInputCapNote(t *testing.T) {
	e := newEnv(t, model.W1Default)

	// move: backlog -> ready with the over-cap note.
	key := e.add(t, "cap move", nil).Key
	if _, err := e.core.MoveTask(e.ctx(), e.board, key, "ready", overInput, nil, "a"); err == nil {
		t.Fatal("move: an over-cap note must be refused")
	} else {
		wantCap(t, "move note", "note", err)
	}
	if _, err := e.core.MoveTask(e.ctx(), e.board, key, "ready", atInput, nil, "a"); err != nil {
		t.Fatalf("move: a cap-sized note must be accepted: %v", err)
	}

	// done (the active role -> the end role) with a PER-KEY claim (the board-level
	// claim would take the best ready task, not necessarily this one).
	dk := e.add(t, "cap done", nil).Key
	e.move(t, dk, "ready", "", "setup")
	if res, err := e.core.ClaimTask(e.ctx(), e.board, dk, "alice"); err != nil || res.Task.Key != dk {
		t.Fatalf("claim %s: %+v err=%v", dk, res, err)
	}
	if _, err := e.core.Done(e.ctx(), e.board, dk, overInput, nil, "alice"); err == nil {
		t.Fatal("done: an over-cap note must be refused")
	} else {
		wantCap(t, "done note", "note", err)
	}
	if _, err := e.core.Done(e.ctx(), e.board, dk, atInput, nil, "alice"); err != nil {
		t.Fatalf("done: a cap-sized note must be accepted: %v", err)
	}

	// patch: a status + note patch (the field-only-patch path).
	pk := e.add(t, "cap patch", nil).Key
	v := e.task(t, pk).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, pk, TaskPatch{Status: "ready", Note: overInput}, &v, "a"); err == nil {
		t.Fatal("patch: an over-cap note must be refused")
	} else {
		wantCap(t, "patch note", "note", err)
	}
	if _, err := e.core.PatchTask(e.ctx(), e.board, pk, TaskPatch{Status: "ready", Note: atInput}, &v, "a"); err != nil {
		t.Fatalf("patch: a cap-sized note must be accepted: %v", err)
	}

	// handover: a held task to a successor (per-key claim).
	hk := e.add(t, "cap handover", nil).Key
	e.move(t, hk, "ready", "", "setup")
	if res, err := e.core.ClaimTask(e.ctx(), e.board, hk, "alice"); err != nil || res.Task.Key != hk {
		t.Fatalf("claim %s: %+v err=%v", hk, res, err)
	}
	// Law 4: the successor must be a named agent — register "bob" with a
	// touch (a comment), then Law 2: the initiator is not the assignee —
	// "setup" hands it over.
	if _, err := e.core.AddComment(e.ctx(), e.board, hk, "bob here", "", "bob"); err != nil {
		t.Fatalf("register bob: %v", err)
	}
	if _, err := e.core.Handover(e.ctx(), e.board, hk, "bob", overInput, nil, "setup"); err == nil {
		t.Fatal("handover: an over-cap note must be refused")
	} else {
		wantCap(t, "handover note", "note", err)
	}
	if _, err := e.core.Handover(e.ctx(), e.board, hk, "bob", atInput, nil, "setup"); err != nil {
		t.Fatalf("handover: a cap-sized note must be accepted: %v", err)
	}

	// subtree move: root -> ready.
	sk := e.add(t, "cap subtree", nil).Key
	if _, err := e.core.SubtreeMove(e.ctx(), e.board, sk, "ready", overInput, "a"); err == nil {
		t.Fatal("subtree: an over-cap note must be refused")
	} else {
		wantCap(t, "subtree note", "note", err)
	}
	if _, err := e.core.SubtreeMove(e.ctx(), e.board, sk, "ready", atInput, "a"); err != nil {
		t.Fatalf("subtree: a cap-sized note must be accepted: %v", err)
	}

	// approve / reject: the review role, the actor is the reviewer
	// (per-key claim).
	rk := e.add(t, "cap review", func(s *model.TaskSpec) { s.Reviewer = "rev" }).Key
	e.move(t, rk, "ready", "", "setup")
	if res, err := e.core.ClaimTask(e.ctx(), e.board, rk, "alice"); err != nil || res.Task.Key != rk {
		t.Fatalf("claim %s: %+v err=%v", rk, res, err)
	}
	e.move(t, rk, "review", "", "alice")
	if _, err := e.core.Approve(e.ctx(), e.board, rk, overInput, nil, "rev"); err == nil {
		t.Fatal("approve: an over-cap note must be refused")
	} else {
		wantCap(t, "approve note", "note", err)
	}
	if _, err := e.core.Reject(e.ctx(), e.board, rk, overInput, nil, "rev"); err == nil {
		t.Fatal("reject: an over-cap note must be refused")
	} else {
		wantCap(t, "reject note", "note", err)
	}
	if _, err := e.core.Reject(e.ctx(), e.board, rk, atInput, nil, "rev"); err != nil {
		t.Fatalf("reject: a cap-sized note must be accepted: %v", err)
	}
}

// TestInputCapReviewNote — the PR-fact report's review_note is a
// free-text mutation field like every other.
func TestInputCapReviewNote(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "cap prfact", nil).Key
	// Artifacts are assignee-settable: claim the row first (the artifact
	// patch is the test setup, not the subject).
	e.move(t, key, "ready", "", "setup")
	if res, err := e.core.ClaimTask(e.ctx(), e.board, key, "a"); err != nil || res.Task.Key != key {
		t.Fatalf("claim %s: %+v err=%v", key, res, err)
	}
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key,
		TaskPatch{Artifacts: &[]model.Artifact{{Kind: "pr", Ref: "1", URL: "http://127.0.0.1:1/pull/1"}}}, &v, "a"); err != nil {
		t.Fatalf("artifact: %v", err)
	}
	rep := model.PRFactReport{PR: "1", ReviewVerdict: "pass", ReviewNote: overInput}
	if _, err := e.core.ReportPRFact(e.ctx(), e.board, key, rep, "setup"); err == nil {
		t.Fatal("report: an over-cap review_note must be refused")
	} else {
		wantCap(t, "review_note", "review_note", err)
	}
	rep.ReviewNote = atInput
	if _, err := e.core.ReportPRFact(e.ctx(), e.board, key, rep, "setup"); err != nil {
		t.Fatalf("report: a cap-sized review_note must be accepted: %v", err)
	}
}
