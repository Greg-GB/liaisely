// SPDX-License-Identifier: AGPL-3.0-only

// amend_test.go — the text amend law (M13, LIA-345): title and
// description are editable ONLY while the row is unclaimed (no assignee)
// and carries no artifacts. The moment a claim or an artifact lands, the
// text locks — text an agent can read while working must not move under
// it. One event per amend (task-amended, data = the fields changed,
// names only); the amendment is a version-guarded patch on the existing
// route, so every face amends through the same engine law.
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// amendPatch applies a text-amend patch at the row's current version.
// title / desc nil = leave that field alone; actor is the amender.
func (e *env) amendPatch(t *testing.T, key string, title, desc *string, actor string) (*model.Task, error) {
	t.Helper()
	v := e.task(t, key).Version
	return e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Title: title, Description: desc}, &v, actor)
}

// TestAmendUnclaimedSucceeds — an unclaimed, artifact-free row amends
// title + description: the response and a second GET carry the new text,
// the row keeps its identity (key, created_by), and the event log carries one
// task-amended naming the fields changed (names only — the row carries
// the truth). The filed history (the task-created event) is intact.
func TestAmendUnclaimedSucceeds(t *testing.T) {
	e := newEnv(t, model.W1Default)
	created := e.add(t, "garbled filing", func(s *model.TaskSpec) {
		s.Description = "original description text"
	})
	since := e.lastSeq(t)

	tit, desc := "corrected title", "corrected description text"
	out, err := e.amendPatch(t, created.Key, &tit, &desc, "alice")
	if err != nil {
		t.Fatalf("amend unclaimed row: %v", err)
	}
	if out.Title != tit || out.Description != desc {
		t.Fatalf("amend response: title=%q desc=%q", out.Title, out.Description)
	}
	// Identity: the amendment edits text, not the row's record.
	if out.Key != created.Key || out.CreatedBy != created.CreatedBy {
		t.Fatalf("identity moved: key=%q created_by=%q (want %q / %q)",
			out.Key, out.CreatedBy, created.Key, created.CreatedBy)
	}
	if out.Version != created.Version+1 {
		t.Fatalf("version = %d, want %d (one guarded patch)", out.Version, created.Version+1)
	}

	// The second GET shows the new text.
	cur := e.task(t, created.Key)
	if cur.Title != tit || cur.Description != desc {
		t.Fatalf("second GET: title=%q desc=%q", cur.Title, cur.Description)
	}

	// One task-amended event, naming the fields changed.
	var amended []model.Event
	for _, ev := range e.events(t, since) {
		if ev.Kind == model.EventTaskAmended {
			amended = append(amended, ev)
		}
	}
	if len(amended) != 1 {
		t.Fatalf("amended events = %d, want 1: %+v", len(amended), amended)
	}
	ev := amended[0]
	if ev.Actor != "alice" || ev.Task == nil || *ev.Task != created.Key {
		t.Fatalf("amended event: actor=%s task=%v", ev.Actor, ev.Task)
	}
	data, ok := ev.Data.(map[string]any)
	if !ok {
		t.Fatalf("amended event data: %T", ev.Data)
	}
	fields, ok := data["fields"].([]any)
	if !ok || len(fields) != 2 || fields[0] != "title" || fields[1] != "description" {
		t.Fatalf("amended fields = %v, want [title description]", data["fields"])
	}

	// The filed history is intact: the create event is still in the log.
	for _, ev := range e.events(t, 0) {
		if ev.Kind == model.EventTaskCreated && ev.Task != nil && *ev.Task == created.Key {
			return
		}
	}
	t.Fatal("the task-created event must survive the amend")
}

// TestAmendClaimedRefused — a claimed row refuses the amend with
// AMEND_FORBIDDEN: not retryable (the state, not a concurrent write, is
// the refusal), the row unmoved (version and text untouched), and no
// amend event written.
func TestAmendClaimedRefused(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "held row", nil).Key
	e.move(t, key, "ready", "", "setup")
	if res := e.claim(t, "bob"); res.Task == nil || res.Task.Key != key {
		t.Fatalf("claim: %+v", res)
	}
	before := e.task(t, key)
	since := e.lastSeq(t)

	tit := "sneaky change"
	_, err := e.amendPatch(t, key, &tit, nil, "carol")
	if e.code(t, err) != model.CodeAmendForbidden {
		t.Fatalf("code = %s, want AMEND_FORBIDDEN", e.code(t, err))
	}
	if me, ok := model.As(err); !ok || me.Retryable {
		t.Fatalf("AMEND_FORBIDDEN must be a non-retryable canonical error: %v", err)
	}
	// The row is unmoved: version and text untouched.
	after := e.task(t, key)
	if after.Version != before.Version || after.Title != before.Title {
		t.Fatalf("refused amend moved the row: version %d→%d title %q→%q",
			before.Version, after.Version, before.Title, after.Title)
	}
	for _, ev := range e.events(t, since) {
		if ev.Kind == model.EventTaskAmended {
			t.Fatalf("refused amend wrote an event: %+v", ev)
		}
	}
}

// TestAmendArtifactRowRefused — an unclaimed row that carries an
// artifact refuses the amend the same way: the artifact landed once, so
// the text is locked (here via claim → artifact → release; the poller's
// PR link produces the same shape without a claim).
func TestAmendArtifactRowRefused(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "artifact row", nil).Key
	e.move(t, key, "ready", "", "setup")
	if res := e.claim(t, "bob"); res.Task == nil || res.Task.Key != key {
		t.Fatalf("claim: %+v", res)
	}
	if _, err := e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "29"}}, "bob"); err != nil {
		t.Fatalf("set artifact: %v", err)
	}
	// The release leaves the row unclaimed but keeps its artifact.
	if _, err := e.core.Release(e.ctx(), e.board, key, "back to the pool", nil, "bob"); err != nil {
		t.Fatalf("release: %v", err)
	}
	cur := e.task(t, key)
	if cur.Assignee != "" || len(cur.Artifacts) != 1 {
		t.Fatalf("post-release row: assignee=%q artifacts=%d", cur.Assignee, len(cur.Artifacts))
	}

	tit := "must not land"
	if _, err := e.amendPatch(t, key, &tit, nil, "carol"); e.code(t, err) != model.CodeAmendForbidden {
		t.Fatalf("code = %s, want AMEND_FORBIDDEN", e.code(t, err))
	}
	if got := e.task(t, key).Title; got != "artifact row" {
		t.Fatalf("refused amend moved the text: %q", got)
	}
}

// TestAmendEmptyTitleBadRequest — a task with no title is broken (create
// requires one), so an amend to an empty title is a client error: the
// row is untouched.
func TestAmendEmptyTitleBadRequest(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "row", nil).Key
	empty := ""
	if _, err := e.amendPatch(t, key, &empty, nil, "alice"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("code = %s, want BAD_REQUEST", e.code(t, err))
	}
	if got := e.task(t, key).Title; got != "row" {
		t.Fatalf("refused amend moved the title: %q", got)
	}
}

// TestAmendClearDescription — an empty description clears the text
// (the only field the amend may empty); the title bound stays.
func TestAmendClearDescription(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "row", func(s *model.TaskSpec) {
		s.Description = "to be cleared"
	}).Key
	empty := ""
	out, err := e.amendPatch(t, key, nil, &empty, "alice")
	if err != nil {
		t.Fatalf("clear description: %v", err)
	}
	if out.Description != "" || e.task(t, key).Description != "" {
		t.Fatalf("description not cleared: %+v", out)
	}
	// A description over the board's input cap (the LIA-318/LIA-339
	// entry bound) is refused like every other free-text mutation.
	big := make([]byte, 64*1024+1)
	for i := range big {
		big[i] = 'y'
	}
	if _, err := e.amendPatch(t, key, nil, ptr(string(big)), "alice"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("over-cap description: code = %s, want BAD_REQUEST", e.code(t, err))
	}
}

// TestAmendTitleBound — a title over the create's bound (MaxTitleLen)
// is refused; the title stays the filed one.
func TestAmendTitleBound(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "row", nil).Key
	long := make([]byte, MaxTitleLen+1)
	for i := range long {
		long[i] = 'x'
	}
	if _, err := e.amendPatch(t, key, ptr(string(long)), nil, "alice"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("code = %s, want BAD_REQUEST", e.code(t, err))
	}
	if got := e.task(t, key).Title; got != "row" {
		t.Fatalf("refused amend moved the title: %q", got)
	}
}

// TestAmendWithMoveWritesBothEvents — a patch that amends and moves at
// once records both events: the task-moved for the transition and its
// own task-amended for the text change (the audit log is
// reconstructable; the move event carries no text fields of its own).
func TestAmendWithMoveWritesBothEvents(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "row", nil).Key
	since := e.lastSeq(t)
	tit := "moved and amended"
	v := e.task(t, key).Version
	out, err := e.core.PatchTask(e.ctx(), e.board, key,
		TaskPatch{Title: &tit, Status: "ready"}, &v, "alice")
	if err != nil {
		t.Fatalf("amend + move: %v", err)
	}
	if out.Status != "ready" || out.Title != tit {
		t.Fatalf("amend + move: status=%s title=%q", out.Status, out.Title)
	}
	kinds := map[string]int{}
	for _, ev := range e.events(t, since) {
		if ev.Task != nil && *ev.Task == key {
			kinds[string(ev.Kind)]++
		}
	}
	if kinds["task-moved"] != 1 || kinds["task-amended"] != 1 {
		t.Fatalf("event kinds = %v, want one task-moved and one task-amended", kinds)
	}
}

func ptr(s string) *string { return &s }
