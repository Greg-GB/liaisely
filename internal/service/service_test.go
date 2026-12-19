// SPDX-License-Identifier: AGPL-3.0-only

package service_test

// Service contract pins (M14, LIA-608): the Service interface is the
// face-facing contract every transport rides — local Core and remote
// Remote. This file pins the Core implementation against a real engine
// (a temp-DB store) over the interface itself: every verb is called
// through the contract, so a renamed, re-wired, or dropped method is
// red here before it reaches a face.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/service"
	"github.com/Greg-GB/liaisely/internal/store"
)

func newTestService(t *testing.T) (service.Service, context.Context) {
	t.Helper()
	db, err := store.Open(t.TempDir() + "/boards.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return service.NewCore(logic.New(db)), context.Background()
}

// seed makes the fixture the whole contract test runs on: two boards
// (W1 free, W2 review-gated), a PR-artifact row with a blocker chain
// and a child, and a second agent (b) registered by writing on w2.
func seed(t *testing.T, svc service.Service, ctx context.Context) (model.Task, model.Task, model.Task, model.Task) {
	t.Helper()
	mk := func(board, title string, spec func(*model.TaskSpec)) model.Task {
		s := model.TaskSpec{Title: title}
		if spec != nil {
			spec(&s)
		}
		got, err := svc.CreateTask(ctx, board, s, "op")
		if err != nil {
			t.Fatalf("create %s on %s: %v", title, board, err)
		}
		return *got
	}
	ready := func(key string) {
		if _, err := svc.MoveTask(ctx, "w1", key, "ready", "to the queue", nil, "op"); err != nil {
			t.Fatalf("move %s to ready: %v", key, err)
		}
	}
	_, err := svc.CreateBoard(ctx, model.BoardSpec{Name: "W1", Key: "w1", Prefix: "W1", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create w1: %v", err)
	}
	if _, err := svc.CreateBoard(ctx, model.BoardSpec{Name: "W2", Key: "w2", Prefix: "W2", Workflow: model.W2ReviewGated}, "op"); err != nil {
		t.Fatalf("create w2: %v", err)
	}
	t1 := mk("w1", "t1 needle", func(s *model.TaskSpec) {
		s.Priority = 3
		s.Artifacts = []model.Artifact{{Kind: "pr", Ref: "42"}}
	})
	t2 := mk("w1", "t2 needle", func(s *model.TaskSpec) { s.BlockedBy = []string{t1.Key} })
	t3 := mk("w1", "t3 child", func(s *model.TaskSpec) { s.Parent = t2.Key })
	ready(t1.Key)
	ready(t3.Key)
	// t2 stays in backlog: the engine refuses a ready move while its
	// blocker (t1) is not done.
	// Agent b writes on w2 (registers the agent) and claims a row there
	// (the handover source). The reviewer is b, not the creator (op):
	// the self-review law (LIA-807/LIA-836) — the reviewer must differ
	// from the row's creator, create-time included.
	rw := mk("w2", "w2 row", func(s *model.TaskSpec) { s.Reviewer = "b" })
	if _, err := svc.MoveTask(ctx, "w2", rw.Key, "ready", "to the queue", nil, "b"); err != nil {
		t.Fatalf("move rw to ready: %v", err)
	}
	if _, err := svc.ClaimTask(ctx, "w2", rw.Key, "b"); err != nil {
		t.Fatalf("claim rw: %v", err)
	}
	return t1, t2, t3, rw
}

// TestServiceContract — every Service verb, called through the
// the interface, once on a real engine.
func TestServiceContract(t *testing.T) {
	svc, ctx := newTestService(t)
	t1, t2, t3, rw := seed(t, svc, ctx)

	// ---- identity / observation
	who, err := svc.Who(ctx)
	if err != nil {
		t.Fatalf("who: %v", err)
	}
	if len(who) < 2 { // op and b, both wrote
		t.Fatalf("who = %d agents, want op and b", len(who))
	}
	whoB, err := svc.WhoBoard(ctx, "w1")
	if err != nil {
		t.Fatalf("who board: %v", err)
	}
	if len(whoB) < 1 {
		t.Fatalf("who board w1 = %d agents, want >= 1 (op wrote there)", len(whoB))
	}
	// WhoPage — the roster WITH the server's identity (LIA-1065). The
	// embedded face leaves Server empty (the caller fills the local build
	// stamp); the roster matches Who/WhoBoard.
	whoPage, err := svc.WhoPage(ctx, "")
	if err != nil {
		t.Fatalf("who page: %v", err)
	}
	if whoPage.Server != "" {
		t.Fatalf("embedded WhoPage.Server = %q, want empty (the caller fills the local identity)", whoPage.Server)
	}
	if len(whoPage.Items) != len(who) {
		t.Fatalf("WhoPage items = %d, want %d (same roster as Who)", len(whoPage.Items), len(who))
	}
	whoPageB, err := svc.WhoPage(ctx, "w1")
	if err != nil {
		t.Fatalf("who page board: %v", err)
	}
	if len(whoPageB.Items) != len(whoB) {
		t.Fatalf("WhoPage board items = %d, want %d (same roster as WhoBoard)", len(whoPageB.Items), len(whoB))
	}
	if _, err := svc.BoardHealth(ctx, "w1"); err != nil {
		t.Fatalf("board health: %v", err)
	}
	if _, err := svc.Roster(ctx, "w1"); err != nil {
		t.Fatalf("roster: %v", err)
	}
	if _, err := svc.Stats(ctx); err != nil {
		t.Fatalf("stats: %v", err)
	}
	if _, err := svc.StatsAll(ctx, "op"); err != nil {
		t.Fatalf("stats all: %v", err)
	}
	exp, err := svc.Export(ctx, "w1")
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if len(exp.Tasks) < 3 {
		t.Fatalf("export w1 = %d tasks, want >= 3", len(exp.Tasks))
	}
	ev, err := svc.WaitEvents(ctx, "w1", 0, 2*time.Second)
	if err != nil {
		t.Fatalf("wait events: %v", err)
	}
	if len(ev.Items) < 1 {
		t.Fatalf("wait events: no items for a board with writes")
	}
	evAll, err := svc.WaitEventsAll(ctx, 0, 2*time.Second)
	if err != nil {
		t.Fatalf("wait events all: %v", err)
	}
	if len(evAll.Items) < 1 {
		t.Fatalf("wait events all: no items for a non-empty log")
	}
	evF, err := svc.WaitEventsFiltered(ctx, "", 0, 2*time.Second, model.EventFilter{Kind: "task-created"})
	if err != nil {
		t.Fatalf("wait events filtered: %v", err)
	}
	if len(evF.Items) < 3 {
		t.Fatalf("wait events filtered = %d items, want >= 3 task-created events", len(evF.Items))
	}
	snap, err := svc.EventsSnapshot(ctx, model.EventFilter{Tail: 10})
	if err != nil {
		t.Fatalf("events snapshot: %v", err)
	}
	if len(snap.Items) < 1 || len(snap.Items) > 10 {
		t.Fatalf("events snapshot = %d items, want 1..10 (tail 10)", len(snap.Items))
	}
	h, err := svc.Health(ctx)
	if err != nil || !h.OK {
		t.Fatalf("health = (%+v, %v), want ok", h, err)
	}

	// ---- boards
	boards, err := svc.ListBoards(ctx)
	if err != nil {
		t.Fatalf("list boards: %v", err)
	}
	if len(boards) != 2 {
		t.Fatalf("list boards = %d, want 2", len(boards))
	}
	got, err := svc.GetBoard(ctx, "w1")
	if err != nil || got.Key != "w1" {
		t.Fatalf("get board w1 = (%v, %v)", got, err)
	}
	if _, err := svc.GetBoard(ctx, "nope"); err == nil {
		t.Fatal("get board nope: want NOT_FOUND")
	}
	if _, err := svc.SetWorkflow(ctx, "w1", model.W1Default, "op", model.CallerOperator); err != nil {
		t.Fatalf("set workflow: %v", err)
	}
	b, err := svc.SetAutoMergeBounds(ctx, "w1", 5, 200, "op", model.CallerOperator)
	if err != nil {
		t.Fatalf("set auto-merge bounds: %v", err)
	}
	if b.AutoMergeMaxFiles != 5 || b.AutoMergeMaxLines != 200 {
		t.Fatalf("auto-merge after set = (%d, %d), want 5 files / 200 lines", b.AutoMergeMaxFiles, b.AutoMergeMaxLines)
	}
	if b, err = svc.SetAutoMergeBounds(ctx, "w1", 0, 0, "op", model.CallerOperator); err != nil {
		t.Fatalf("clear auto-merge bounds: %v", err)
	}

	// ---- tasks
	st, err := svc.GetTask(ctx, "w1", t1.Key, "")
	if err != nil || st.Task.Key != t1.Key {
		t.Fatalf("get task = (%v, %v)", st, err)
	}
	brief, err := svc.TaskBriefing(ctx, "w1", t2.Key)
	if err != nil {
		t.Fatalf("task briefing: %v", err)
	}
	if len(brief.Blockers) != 1 || brief.Blockers[0].Key != t1.Key {
		t.Fatalf("briefing blockers = %+v, want t1 as the single blocker", brief.Blockers)
	}
	if len(brief.Blockees) != 0 {
		t.Fatalf("briefing blockees = %+v, want none (t3 links by parent, not blocked_by)", brief.Blockees)
	}
	if _, err := svc.TaskBriefing(ctx, "w1", "nope"); err == nil {
		t.Fatal("task briefing nope: want NOT_FOUND")
	}
	page, err := svc.ListTasks(ctx, "w1", model.TaskFilter{Status: "ready"}, 200, 0)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	if len(page.Items) < 2 {
		t.Fatalf("list tasks ready = %d, want >= 2 (t1 and t3)", len(page.Items))
	}
	union, err := svc.ListTasksUnion(ctx, "op", model.TaskFilter{}, 200, 0)
	if err != nil {
		t.Fatalf("list tasks union: %v", err)
	}
	if len(union.Items) < 4 { // the three w1 rows + the w2 row
		t.Fatalf("list tasks union = %d items, want >= 4", len(union.Items))
	}
	if _, err := svc.Attention(ctx, "w1", "op", 50, 0); err != nil {
		t.Fatalf("attention: %v", err)
	}
	sumNone, err := svc.Summary(ctx, "w1", "")
	if err != nil {
		t.Fatalf("summary empty actor: %v", err)
	}
	if len(sumNone.Me) != 0 {
		t.Fatalf("summary empty actor me = %d rows, want 0 (no me section)", len(sumNone.Me))
	}
	if _, err := svc.Summary(ctx, "nope", "op"); err == nil {
		t.Fatal("summary nope: want NOT_FOUND (fail-closed)")
	}
	found, err := svc.SearchTasks(ctx, "w1", "needle", 200, 0)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(found.Items) < 2 {
		t.Fatalf("search needle = %d items, want t1 and t2", len(found.Items))
	}
	empty, err := svc.SearchTasks(ctx, "w1", "   ", 200, 0)
	if err != nil || len(empty.Items) != 0 {
		t.Fatalf("search whitespace q = (%d items, %v), want an empty page", len(empty.Items), err)
	}
	now := time.Now().UTC()
	if _, err := svc.ReportPRFact(ctx, "w1", t1.Key, model.PRFactReport{PR: "42", State: "merged", MergedAt: &now, MergeCommit: "abc123"}, "op"); err != nil {
		t.Fatalf("report pr fact: %v", err)
	}
	facts, err := svc.ListPRFacts(ctx, "w1", t1.Key)
	if err != nil || len(facts.Items) != 1 {
		t.Fatalf("list pr facts = (%d, %v), want the one merged fact", len(facts.Items), err)
	}
	boardFacts, err := svc.ListBoardPRFacts(ctx, "w1")
	if err != nil || len(boardFacts.Items) != 1 {
		t.Fatalf("list board pr facts = (%d, %v), want the one fact", len(boardFacts.Items), err)
	}
	if _, err := svc.MoveTask(ctx, "w1", t3.Key, "blocked", "waiting on the owner", nil, "op"); err != nil {
		t.Fatalf("move t3 blocked: %v", err)
	}
	rep, err := svc.SubtreeMove(ctx, "w1", t1.Key, "blocked", "re-parked", "op")
	if err != nil {
		t.Fatalf("subtree move: %v", err)
	}
	if rep.Succeeded != 1 || rep.Refused != 0 {
		t.Fatalf("subtree move report = %+v, want 1 succeeded / 0 refused", rep)
	}
	pri := 1
	if _, err := svc.PatchTask(ctx, "w1", t2.Key, logic.TaskPatch{Priority: &pri}, &t2.Version, "op"); err != nil {
		t.Fatalf("patch task: %v", err)
	}
	stale := t2.Version + 5
	if _, err := svc.PatchTask(ctx, "w1", t2.Key, logic.TaskPatch{Priority: &pri}, &stale, "op"); err == nil {
		t.Fatal("patch with a stale version: want VERSION_CONFLICT")
	}
	if _, err := svc.Unblock(ctx, "w1", t3.Key, "owner answered", nil, "op"); err != nil {
		t.Fatalf("unblock: %v", err)
	}
	un, err := svc.GetTask(ctx, "w1", t3.Key, "")
	if err != nil || un.Task.Status != "ready" {
		t.Fatalf("unblocked t3 = (%v, %v), want back in ready", un, err)
	}

	// ---- comments
	if _, err := svc.AddComment(ctx, "w1", t1.Key, "a note", "", "op"); err != nil {
		t.Fatalf("add comment: %v", err)
	}
	comments, err := svc.ListComments(ctx, "w1", t1.Key, 200, 0)
	if err != nil || len(comments.Items) != 1 {
		t.Fatalf("list comments = (%d, %v), want the one comment", len(comments.Items), err)
	}

	// ---- the work loop
	// b holds rw on w2: op (not the assignee) initiates the handover to
	// op. The self-handover refusal is pinned below.
	if _, err := svc.Handover(ctx, "w2", rw.Key, "op", "passing it on", nil, "b"); err == nil {
		t.Fatal("handover initiated by the assignee: want the self-handover refusal")
	}
	if _, err := svc.Handover(ctx, "w2", rw.Key, "op", "passing it on", nil, "op"); err != nil {
		t.Fatalf("handover: %v", err)
	}
	held, err := svc.GetTask(ctx, "w2", rw.Key, "")
	if err != nil || held.Task.Assignee != "op" {
		t.Fatalf("after handover = (%v, %v), want assignee op", held, err)
	}
	// Claim: the best ready row on w1 (t2 or t3 — t1 was re-parked).
	cr, err := svc.Claim(ctx, "w1", "op", "", nil)
	if err != nil || cr.Task == nil {
		t.Fatalf("claim = (%+v, %v), want a ready row", cr, err)
	}
	// The actor's summary: the claimed row is in the me section now.
	sum, err := svc.Summary(ctx, "w1", "op")
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if len(sum.Me) != 1 || sum.Me[0].Key != cr.Task.Key {
		t.Fatalf("summary me = %+v, want the claimed row", sum.Me)
	}
	if len(sum.Counts.ByStatus) < 3 {
		t.Fatalf("summary counts = %+v, want per-status counts", sum.Counts)
	}
	// A label filter with no match is an empty pool (task nil, no error).
	// Agent b: holding nothing on w1, so the held-row idempotency can't
	// mask the filter.
	cr2, err := svc.Claim(ctx, "w1", "b", "nolabel", nil)
	if err != nil || cr2.Task != nil {
		t.Fatalf("claim with an unmatched label = (%+v, %v), want task nil", cr2, err)
	}
	// ClaimTask is idempotent: the held row comes back.
	cr3, err := svc.ClaimTask(ctx, "w2", rw.Key, "op")
	if err != nil || cr3.Task == nil || cr3.Task.Key != rw.Key {
		t.Fatalf("claim task = (%+v, %v), want the held rw row", cr3, err)
	}
	// Release: the held rw row goes back to the ready pool.
	if _, err := svc.Release(ctx, "w2", rw.Key, "back to the pool", nil, "op"); err != nil {
		t.Fatalf("release: %v", err)
	}
	rel, err := svc.GetTask(ctx, "w2", rw.Key, "")
	if err != nil || rel.Task.Status != "ready" {
		t.Fatalf("after release = (%v, %v), want ready", rel, err)
	}
	// ResetAttemptCeiling: operator-class only, reason required.
	if _, err := svc.ResetAttemptCeiling(ctx, "w2", rw.Key, "", "op", model.CallerOperator); err == nil {
		t.Fatal("reset attempt ceiling with no reason: want a refusal")
	}
	if _, err := svc.ResetAttemptCeiling(ctx, "w2", rw.Key, "restarting the count", "op", model.CallerOperator); err != nil {
		t.Fatalf("reset attempt ceiling: %v", err)
	}
	// NextTask: a ready row exists on w1 (the unclaimed one).
	if _, err := svc.NextTask(ctx, "w1", "op"); err != nil {
		t.Fatalf("next task: %v", err)
	}
	// Done: the claimed row (cr.Task) finishes with the evidence note.
	if _, err := svc.Done(ctx, "w1", cr.Task.Key, "the work is done", nil, "op"); err != nil {
		t.Fatalf("done: %v", err)
	}
	fin, err := svc.GetTask(ctx, "w1", cr.Task.Key, "")
	if err != nil || fin.Task.Status != "done" {
		t.Fatalf("after done = (%v, %v), want status done", fin, err)
	}

	// ---- the review gate (w2, reviewer op)
	rw2 := model.TaskSpec{Title: "w2 row two", Reviewer: "op"}
	rr, err := svc.CreateTask(ctx, "w2", rw2, "b")
	if err != nil {
		t.Fatalf("create rw2: %v", err)
	}
	if _, err := svc.MoveTask(ctx, "w2", rr.Key, "ready", "queue", nil, "b"); err != nil {
		t.Fatalf("rw2 ready: %v", err)
	}
	if _, err := svc.ClaimTask(ctx, "w2", rr.Key, "b"); err != nil {
		t.Fatalf("rw2 claim: %v", err)
	}
	if _, err := svc.MoveTask(ctx, "w2", rr.Key, "review", "tests pass", nil, "b"); err != nil {
		t.Fatalf("rw2 to review: %v", err)
	}
	if _, err := svc.Reject(ctx, "w2", rr.Key, "the note is missing", nil, "op"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	back, err := svc.GetTask(ctx, "w2", rr.Key, "")
	if err != nil || back.Task.Status != "in_progress" {
		t.Fatalf("after reject = (%v, %v), want back in in_progress", back, err)
	}
	if _, err := svc.MoveTask(ctx, "w2", rr.Key, "review", "tests pass", nil, "b"); err != nil {
		t.Fatalf("rw2 back to review: %v", err)
	}
	if _, err := svc.Approve(ctx, "w2", rr.Key, "ship it", nil, "op"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	app, err := svc.GetTask(ctx, "w2", rr.Key, "")
	if err != nil || app.Task.Status != "done" {
		t.Fatalf("after approve = (%v, %v), want done", app, err)
	}
}

// TestServiceRelatedWork — the briefing's Related work section (the
// note entity's delivery, LIA-748 PR 2, docs/engine-features.md): the note
// the engine writes at t1's done (inside the done move's transaction)
// reaches the briefing of a task whose text names t1 (the
// cross-reference relation); a task with no relation to the note gets
// the empty section. The 30-day window is the service's read — the
// note is fresh, so it is in; per-board only — the read is
// board-scoped.
func TestServiceRelatedWork(t *testing.T) {
	svc, ctx := newTestService(t)
	t1, t2, _, _ := seed(t, svc, ctx)
	if _, err := svc.ClaimTask(ctx, "w1", t1.Key, "op"); err != nil {
		t.Fatalf("claim t1: %v", err)
	}
	// The premature-done law (LIA-1211): t1's done rides its PR's
	// observed merge — reported before the row ends.
	mergedAt := time.Now().UTC()
	if _, err := svc.ReportPRFact(ctx, "w1", t1.Key, model.PRFactReport{PR: "42", State: "merged", MergedAt: &mergedAt, MergeCommit: "abc123"}, "op"); err != nil {
		t.Fatalf("report merge for t1: %v", err)
	}
	if _, err := svc.Done(ctx, "w1", t1.Key, "the evidence", nil, "op"); err != nil {
		t.Fatalf("done t1: %v", err)
	}
	t4, err := svc.CreateTask(ctx, "w1", model.TaskSpec{Title: "t4 refs " + t1.Key}, "op")
	if err != nil {
		t.Fatalf("create t4: %v", err)
	}
	brief4, err := svc.TaskBriefing(ctx, "w1", t4.Key)
	if err != nil {
		t.Fatalf("task briefing t4: %v", err)
	}
	if len(brief4.RelatedWork) != 1 || brief4.RelatedWork[0].Task != t1.Key {
		t.Fatalf("t4 related work = %+v, want t1's note (cross-referenced)", brief4.RelatedWork)
	}
	if brief4.RelatedWork[0].Key == "" || brief4.RelatedWork[0].Body == "" {
		t.Fatalf("t4 related work entry is incomplete: %+v", brief4.RelatedWork[0])
	}
	if !strings.Contains(brief4.RelatedWork[0].Body, "the evidence") {
		t.Fatalf("t4 related work body missing the evidence note:\n%s", brief4.RelatedWork[0].Body)
	}
	brief2, err := svc.TaskBriefing(ctx, "w1", t2.Key)
	if err != nil {
		t.Fatalf("task briefing t2: %v", err)
	}
	if brief2.RelatedWork == nil || len(brief2.RelatedWork) != 0 {
		t.Fatalf("t2 related work = %+v, want the empty slice (no relation)", brief2.RelatedWork)
	}
}
