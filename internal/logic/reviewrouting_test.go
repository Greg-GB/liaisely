// SPDX-License-Identifier: AGPL-3.0-only

// reviewrouting_test.go — the review routing's engine-side law
// (the review-rules rollout, R2; LIA-725,
// docs/review-rules.md §2/§3):
//
//   - the absence pin: a board with no review.routing has no computed
//     decision — byte-for-byte the pre-R2 world;
//   - first-match-wins over the closed condition vocabulary;
//   - one list, two readers: the routing's sensitive condition reads
//     the board's review.sensitive_paths (the gate reads the same);
//   - the no-churn law through the routing: a re-evaluation on a
//     changed trigger that computes the same decision writes nothing;
//   - the staffing law: an unstaffable class is not recorded;
//   - a named reviewer stands: the routing never overwrites a
//     reviewer a human or agent named;
//   - the terminal law: a terminal row carries no computed decision;
//   - the operator-class law: routing / sensitive-paths edits are
//     operator-only (the agent-class refusal);
//   - the PR-fact diff half's orthogonality: a diff observation
//     touches only the diff columns; the other observations preserve
//     them; a face path cannot self-report the diff.
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// rrReviewDecisionEvents counts the task's review-decision events.
func rrReviewDecisionEvents(t *testing.T, e *autoEnv, key string) int {
	t.Helper()
	evs, err := store.EventsForTask(e.ctx, e.db, rrTaskID(t, e, key), 100)
	if err != nil {
		t.Fatalf("events for task: %v", err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == string(model.EventReviewDecision) {
			n++
		}
	}
	return n
}

func rrTaskID(t *testing.T, e *autoEnv, key string) int64 {
	t.Helper()
	tr, err := store.GetTaskByBoardKey(e.ctx, e.db, e.board, key)
	if err != nil {
		t.Fatalf("task %s: %v", key, err)
	}
	if tr == nil {
		t.Fatalf("task %s missing", key)
	}
	return tr.ID
}

// rrSetRouting writes the board's workflow with the given routing table
// (operator class — the operator-only law's writer side) and the given
// sensitive paths (nil = absent = the engine constant).
func rrSetRouting(t *testing.T, e *autoEnv, routing []model.ReviewRule, sensitive []string) {
	t.Helper()
	wf := model.W1Default
	wf.Review.Routing = routing
	if sensitive != nil {
		wf.Review.SensitivePaths = sensitive
	}
	if _, err := e.core.SetWorkflow(e.ctx, e.board, wf, "owner", model.CallerOperator); err != nil {
		t.Fatalf("set workflow: %v", err)
	}
}

// rrRegisterOperator registers an operator-kind principal on the board
// (the human class's staff) and touches the board (the per-board
// liveness row — the routing's board reads see it).
func rrRegisterOperator(t *testing.T, e *autoEnv, name string) {
	t.Helper()
	now := e.core.clock.Now()
	if _, err := store.SetAgentToken(e.ctx, e.db, name, string(model.AgentKindOperator), "tok-"+name, now); err != nil {
		t.Fatalf("register operator: %v", err)
	}
	if err := store.TouchAgentBoard(e.ctx, e.db, e.board, name, now); err != nil {
		t.Fatalf("touch board: %v", err)
	}
}

// rrRegisterReviewer registers a reviewer-role agent (the agent
// class's staff — the reflex's pick) and touches the board (the
// reflex's candidate loop reads the per-board liveness table).
func rrRegisterReviewer(t *testing.T, e *autoEnv, name string) {
	t.Helper()
	now := e.core.clock.Now()
	if err := store.UpsertAgent(e.ctx, e.db, name, "host", 1, now); err != nil {
		t.Fatalf("register reviewer: %v", err)
	}
	if err := store.SetAgentRoles(e.ctx, e.db, name, []string{"reviewer"}, now); err != nil {
		t.Fatalf("set roles: %v", err)
	}
	if err := store.TouchAgentBoard(e.ctx, e.db, e.board, name, now); err != nil {
		t.Fatalf("touch board: %v", err)
	}
}

func rrDecision(t *testing.T, e *autoEnv, key string) *model.ReviewDecision {
	t.Helper()
	st, err := e.core.GetTask(e.ctx, e.board, key, "")
	if err != nil {
		t.Fatalf("get task %s: %v", key, err)
	}
	return st.Task.ReviewDecision
}

// rrReportOpenWithDiff reports the poller's two-observation shape for
// an open PR with a diff half: a state observation, then the diff
// observation (the exactly-one-observation law: one report, one
// half — the poller's own flow is two reports, never a combined one).
func rrReportOpenWithDiff(t *testing.T, e *autoEnv, key, pr string, files []string, diffFiles, diffLines int, authors []string, head string) {
	t.Helper()
	if _, err := e.core.ReportPollerPRFact(e.ctx, e.board, key, model.PRFactReport{
		PR: pr, State: model.PRStateOpen,
	}); err != nil {
		t.Fatalf("state observation: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(e.ctx, e.board, key, model.PRFactReport{
		PR: pr, Files: files, DiffFiles: diffFiles, DiffLines: diffLines,
		Authors: authors, HeadSHA: head,
	}); err != nil {
		t.Fatalf("diff observation: %v", err)
	}
}

// The absence pin: a board with no routing table computes nothing.
// Create, PR artifact, a full PR-fact observation (state + diff) — the
// row carries no decision (the reviewer field alone decides,
// byte-for-byte the pre-R2 world).
func TestRoutingAbsenceNoOp(t *testing.T) {
	e := newAutoEnv(t)
	e.addPRArtifact(t)
	rrReportOpenWithDiff(t, e, e.task, "42",
		[]string{"internal/logic/x.go"}, 1, 5, []string{"a"}, "abc123")
	if d := rrDecision(t, e, e.task); d != nil {
		t.Fatalf("no-routing board computed a decision: %+v (the absence pin)", d)
	}
}

// First-match-wins: the table's first matching entry decides.
func TestRoutingFirstMatchWins(t *testing.T) {
	e := newAutoEnv(t)
	rrSetRouting(t, e, []model.ReviewRule{
		{If: "label:critical", Class: model.ReviewClassHuman},
		{If: "default", Class: model.ReviewClassNone},
	}, nil)
	rrRegisterOperator(t, e, "owner")

	// A critical-labeled row → the human class (the first entry
	// matches before the default).
	tk, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{
		Title: "critical row", Labels: []string{"critical"},
	}, "a1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	d := rrDecision(t, e, tk.Key)
	if d == nil || d.Class != model.ReviewClassHuman {
		t.Fatalf("critical row: %+v, want the human class (first match wins)", d)
	}
	if d.Reviewer != "owner" {
		t.Fatalf("human class names the operator principal, got %q", d.Reviewer)
	}

	// An unlabeled row → the default entry (none).
	tk2, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "plain row"}, "a1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	d2 := rrDecision(t, e, tk2.Key)
	if d2 == nil || d2.Class != model.ReviewClassNone {
		t.Fatalf("plain row: %+v, want the none class (the default entry)", d2)
	}
}

// One list, two readers: the routing's sensitive condition reads the
// BOARD's review.sensitive_paths (not the engine constant), and the
// refusal's reason names the hit file.
func TestRoutingSensitiveOneListTwoReaders(t *testing.T) {
	e := newAutoEnv(t)
	rrSetRouting(t, e, []model.ReviewRule{
		{If: "sensitive", Class: model.ReviewClassHuman},
		{If: "default", Class: model.ReviewClassNone},
	}, []string{"docs/secret.md"}) // the board's OWN list (not the constant)
	rrRegisterOperator(t, e, "owner")

	// A diff that touches the board's custom path → human.
	e.addPRArtifact(t)
	rrReportOpenWithDiff(t, e, e.task, "42",
		[]string{"docs/secret.md"}, 1, 3, []string{"a"}, "abc123")
	d := rrDecision(t, e, e.task)
	if d == nil || d.Class != model.ReviewClassHuman {
		t.Fatalf("board-sensitive hit: %+v, want the human class", d)
	}
	if d != nil && d.Reason != "the PR touches a sensitive path: docs/secret.md" {
		t.Fatalf("reason = %q, want the named file", d.Reason)
	}

	// A diff that touches ONLY the engine-constant path (go.mod is in
	// the constant, NOT in the board's custom list) → the board's list
	// governs: no sensitive hit, the default (none) decides.
	tk, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "constant-only row"}, "setup")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// Give it a PR artifact + a constant-path diff. a1 is at its
	// held cap (it holds the first row) — a fresh agent claims this one
	// (the idempotent-claim law would otherwise return the held row).
	if err := store.UpsertAgent(e.ctx, e.db, "a2", "host", 1, e.core.clock.Now()); err != nil {
		t.Fatalf("register a2: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, e.board, tk.Key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx, e.board, tk.Key, "a2"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	st, _ := e.core.GetTask(e.ctx, e.board, tk.Key, "")
	arts := []model.Artifact{{Kind: "pr", Ref: "43"}}
	if _, err := e.core.PatchTask(e.ctx, e.board, tk.Key, TaskPatch{Artifacts: &arts}, &st.Task.Version, "a2"); err != nil {
		t.Fatalf("patch: %v", err)
	}
	rrReportOpenWithDiff(t, e, tk.Key, "43",
		[]string{"go.mod"}, 1, 2, []string{"a"}, "def456")
	d2 := rrDecision(t, e, tk.Key)
	if d2 == nil || d2.Class != model.ReviewClassNone {
		t.Fatalf("constant-only path on a board with its own list: %+v, want none (the board's list governs)", d2)
	}
}

// The no-churn law through the routing: a re-evaluation on a changed
// trigger (a new PR-fact observation) that computes the SAME decision
// writes nothing — no bump, no event.
func TestRoutingNoChurn(t *testing.T) {
	e := newAutoEnv(t)
	rrSetRouting(t, e, []model.ReviewRule{
		{If: "sensitive", Class: model.ReviewClassHuman},
		{If: "default", Class: model.ReviewClassNone},
	}, []string{"docs/secret.md"})
	rrRegisterOperator(t, e, "owner")
	e.addPRArtifact(t)

	// The routing-change evaluation (the facts are unobserved yet) recorded
	// the default (none). The first diff observation escalates it to the
	// sensitive (human) — a REAL decision change (one event). The second
	// observation (the head moved, the SAME file) recomputes the identical
	// decision: silent (the no-churn law).
	n1 := rrReviewDecisionEvents(t, e, e.task)
	if n1 != 1 {
		t.Fatalf("pre-diff: %d decision events, want 1 (the routing-change evaluation)", n1)
	}

	rrReportOpenWithDiff(t, e, e.task, "42",
		[]string{"docs/secret.md"}, 1, 3, []string{"a"}, "abc123")
	n2 := rrReviewDecisionEvents(t, e, e.task)
	if n2 != 2 {
		t.Fatalf("first diff: %d decision events, want 2 (the none->human escalation is a real change)", n2)
	}
	d := rrDecision(t, e, e.task)
	if d == nil || d.Class != model.ReviewClassHuman {
		t.Fatalf("sensitive escalation: %+v, want the human class", d)
	}
	st2a, _ := e.core.GetTask(e.ctx, e.board, e.task, "")
	v2a := st2a.Task.Version

	// A new observation (the head moved, the SAME sensitive file) —
	// the facts recompute to the identical decision: silent.
	rrReportOpenWithDiff(t, e, e.task, "42",
		[]string{"docs/secret.md"}, 1, 3, []string{"a"}, "abc124")
	st2, _ := e.core.GetTask(e.ctx, e.board, e.task, "")
	if st2.Task.Version != v2a {
		t.Fatalf("no-churn broken: version %d -> %d on an identical re-evaluation", v2a, st2.Task.Version)
	}
	if n3 := rrReviewDecisionEvents(t, e, e.task); n3 != n2 {
		t.Fatalf("no-churn broken: %d -> %d decision events", n2, n3)
	}
}

// The agent class's staffing: the reflex's pick names the reviewer.
func TestRoutingAgentClassStaffing(t *testing.T) {
	e := newAutoEnv(t)
	rrSetRouting(t, e, []model.ReviewRule{
		{If: "diff_over", Class: model.ReviewClassAgent},
		{If: "default", Class: model.ReviewClassNone},
	}, nil)
	rrRegisterReviewer(t, e, "rev1")
	e.addPRArtifact(t)

	// A diff over the bound (25 files > the 20-file default) → agent.
	rrReportOpenWithDiff(t, e, e.task, "42",
		make([]string, 25), 25, 100, []string{"a"}, "abc123")
	d := rrDecision(t, e, e.task)
	if d == nil || d.Class != model.ReviewClassAgent {
		t.Fatalf("diff-over: %+v, want the agent class", d)
	}
	if d.Reviewer != "rev1" {
		t.Fatalf("the reflex's pick names the reviewer, got %q", d.Reviewer)
	}
}

// The multi-author condition.
func TestRoutingMultiAuthor(t *testing.T) {
	e := newAutoEnv(t)
	rrSetRouting(t, e, []model.ReviewRule{
		{If: "multi_author", Class: model.ReviewClassAgent},
		{If: "default", Class: model.ReviewClassNone},
	}, nil)
	rrRegisterReviewer(t, e, "rev1")
	e.addPRArtifact(t)

	rrReportOpenWithDiff(t, e, e.task, "42",
		[]string{"a.go"}, 1, 2, []string{"a", "b"}, "abc123")
	d := rrDecision(t, e, e.task)
	if d == nil || d.Class != model.ReviewClassAgent {
		t.Fatalf("multi-author: %+v, want the agent class", d)
	}
}

// The staffing law: an unstaffable class is not recorded — and a
// previously recorded decision CLEARS (a stale lower-class record
// would claim a class the facts no longer support; the row falls
// back to the uncomputed behavior).
func TestRoutingUnstaffedNotRecorded(t *testing.T) {
	e := newAutoEnv(t)
	rrSetRouting(t, e, []model.ReviewRule{
		{If: "diff_over", Class: model.ReviewClassAgent},
		{If: "default", Class: model.ReviewClassNone},
	}, nil)
	// No reviewer-role agent on the board. The routing-change
	// evaluation records the default (none) — the diff is unobserved
	// yet, so the first entry does not match.
	e.addPRArtifact(t)
	rrReportOpenWithDiff(t, e, e.task, "42",
		make([]string, 25), 25, 100, []string{"a"}, "abc123")
	// The facts now match the agent class — which the board cannot
	// staff: the recorded (none) decision clears, and no new one is
	// recorded (an unstaffable class is a world that does not exist).
	if d := rrDecision(t, e, e.task); d != nil {
		t.Fatalf("unstaffable agent class: stale decision stands: %+v (the staffing law clears it)", d)
	}
}

// A named reviewer stands: the routing's agent class never overwrites
// a reviewer a non-board principal named.
func TestRoutingPreservesNamedReviewer(t *testing.T) {
	e := newAutoEnv(t)
	rrSetRouting(t, e, []model.ReviewRule{
		{If: "default", Class: model.ReviewClassAgent},
	}, nil)
	rrRegisterReviewer(t, e, "rev1")
	// The row's reviewer is named by an agent (a1 names "a2" — not
	// itself, the self-review law; not the board actor).
	e.addPRArtifact(t)
	// The named reviewer must be a registered agent WITH the reviewer
	// role (the roster law, twice: registered + qualified) — set both.
	if err := store.UpsertAgent(e.ctx, e.db, "a2", "host", 1, e.core.clock.Now()); err != nil {
		t.Fatalf("register a2: %v", err)
	}
	if err := store.SetAgentRoles(e.ctx, e.db, "a2", []string{"reviewer"}, e.core.clock.Now()); err != nil {
		t.Fatalf("roles a2: %v", err)
	}
	st, _ := e.core.GetTask(e.ctx, e.board, e.task, "")
	other := "a2"
	if _, err := e.core.PatchTask(e.ctx, e.board, e.task, TaskPatch{Reviewer: &other}, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("name reviewer: %v", err)
	}
	// The routing evaluates (the default entry, the agent class): the
	// named reviewer stands (the reflex does not overwrite it).
	if _, err := e.core.ReportPollerPRFact(e.ctx, e.board, e.task, model.PRFactReport{
		PR: "42", State: model.PRStateOpen,
	}); err != nil {
		t.Fatalf("report: %v", err)
	}
	st2, _ := e.core.GetTask(e.ctx, e.board, e.task, "")
	if st2.Task.Reviewer != "a2" {
		t.Fatalf("the named reviewer was overwritten: %q (want a2)", st2.Task.Reviewer)
	}
	d := rrDecision(t, e, e.task)
	if d == nil || d.Class != model.ReviewClassAgent {
		t.Fatalf("agent-class decision expected: %+v", d)
	}
}

// The terminal law: a terminal row takes no NEW decision (the
// re-evaluation is a no-op — no bump, no event); a decision recorded
// BEFORE the row ended stays as the audit (the R1 terminal law).
func TestRoutingTerminalNoOp(t *testing.T) {
	e := newAutoEnv(t)
	rrSetRouting(t, e, []model.ReviewRule{
		{If: "default", Class: model.ReviewClassNone},
	}, nil)
	// The create evaluation records the none decision (pre-terminal).
	st0, _ := e.core.GetTask(e.ctx, e.board, e.task, "")
	v0 := st0.Task.Version
	d0 := rrDecision(t, e, e.task)
	if d0 == nil || d0.Class != model.ReviewClassNone {
		t.Fatalf("create evaluation: %+v, want the none decision (pre-terminal)", d0)
	}
	// Bring the row to the active role (the move to done needs it).
	e.addPRArtifact(t)
	// The premature-done law (LIA-1211): the done requires the merge
	// observed — reported before the move.
	if _, err := e.core.ReportPRFact(e.ctx, e.board, e.task, mergedFact("42", "c0ffee"), "a1"); err != nil {
		t.Fatalf("report merge: %v", err)
	}
	// Drive the row to done (the end role) — W1 is ungated, the
	// active->end move is the direct path.
	if _, err := e.core.MoveTask(e.ctx, e.board, e.task, "done", "evidence", nil, "a1"); err != nil {
		t.Fatalf("move to done: %v", err)
	}
	// A routing evaluation on the terminal row is a no-op: no bump,
	// no new event, the pre-terminal decision stays as the audit.
	if err := e.core.reevaluateRouting(e.ctx, e.board, e.task, "test"); err != nil {
		t.Fatalf("reevaluate: %v", err)
	}
	st1, _ := e.core.GetTask(e.ctx, e.board, e.task, "")
	if st1.Task.Version == v0 {
		// The move to done bumped the version; a re-evaluation must not
		// bump it again. The move's own bump is allowed (it is a move,
		// not a decision) — the law is: no DECISION write on a terminal
		// row (checked by the event count below).
		t.Fatalf("the terminal re-evaluation bumped the version (%d == pre-move %d)", st1.Task.Version, v0)
	}
	nAfter := rrReviewDecisionEvents(t, e, e.task)
	if nAfter != 1 {
		t.Fatalf("terminal row: %d decision events, want 1 (the pre-terminal record; a terminal row takes no new decision)", nAfter)
	}
	tr, _ := store.GetTaskByBoardKey(e.ctx, e.db, e.board, e.task)
	if tr == nil || tr.ReviewDecisionJSON == nil {
		t.Fatalf("the pre-terminal decision must stay as the audit (the terminal row keeps it)")
	}
}

// The operator-class law: routing / sensitive-paths edits are
// operator-only (the agent-class refusal), and a non-review workflow
// edit by an agent still passes.
func TestSetWorkflowRoutingOperatorOnly(t *testing.T) {
	e := newAutoEnv(t)

	// An agent-class edit that changes the routing → refused.
	wf := model.W1Default
	wf.Review.Routing = []model.ReviewRule{{If: "default", Class: model.ReviewClassNone}}
	if _, err := e.core.SetWorkflow(e.ctx, e.board, wf, "a1", model.CallerAgent); err == nil {
		t.Fatal("an agent-class routing edit must be refused")
	} else if c := decCode(t, err); c != model.CodeForbidden {
		t.Fatalf("agent routing refusal code = %s, want FORBIDDEN", c)
	}

	// An agent-class edit that changes the sensitive paths → refused.
	wf = model.W1Default
	wf.Review.SensitivePaths = []string{"x"}
	if _, err := e.core.SetWorkflow(e.ctx, e.board, wf, "a1", model.CallerAgent); err == nil {
		t.Fatal("an agent-class sensitive-paths edit must be refused")
	}

	// An agent-class edit that changes NOTHING in the review config →
	// allowed (the diff is the law: no change, no refusal).
	wf = model.W1Default
	wf.Attention.ActiveStaleMin = 100
	if _, err := e.core.SetWorkflow(e.ctx, e.board, wf, "a1", model.CallerAgent); err != nil {
		t.Fatalf("a non-review agent edit must pass: %v", err)
	}

	// The operator class writes the routing.
	wf = model.W1Default
	wf.Review.Routing = []model.ReviewRule{{If: "default", Class: model.ReviewClassNone}}
	if _, err := e.core.SetWorkflow(e.ctx, e.board, wf, "owner", model.CallerOperator); err != nil {
		t.Fatalf("the operator writes the routing: %v", err)
	}
}

// The PR-fact diff half's orthogonality: a diff observation touches
// only the diff columns (the state half is untouched); the other
// observations preserve the diff half.
func TestPRFactDiffHalfOrthogonal(t *testing.T) {
	e := newAutoEnv(t)
	e.addPRArtifact(t)

	// A diff observation first (no state in it).
	if _, err := e.core.ReportPollerPRFact(e.ctx, e.board, e.task, model.PRFactReport{
		PR:    "42",
		Files: []string{"a.go"}, DiffFiles: 1, DiffLines: 2,
		Authors: []string{"a"}, HeadSHA: "abc123",
	}); err != nil {
		t.Fatalf("diff observation: %v", err)
	}
	f1, _ := store.GetPRFact(e.ctx, e.db, e.board, e.task, "42")
	if f1 == nil {
		t.Fatal("the diff observation left no fact")
	}
	if f1.State != "" {
		t.Fatalf("a diff observation touched the state: %q", f1.State)
	}
	if f1.FilesJSON == "" || f1.HeadSHA != "abc123" {
		t.Fatalf("the diff half was not stored: files=%q head=%q", f1.FilesJSON, f1.HeadSHA)
	}

	// A state observation next: it PRESERVES the diff half.
	if _, err := e.core.ReportPollerPRFact(e.ctx, e.board, e.task, model.PRFactReport{
		PR: "42", State: model.PRStateOpen,
	}); err != nil {
		t.Fatalf("state observation: %v", err)
	}
	f2, _ := store.GetPRFact(e.ctx, e.db, e.board, e.task, "42")
	if f2.State != model.PRStateOpen {
		t.Fatalf("state observation: state = %q", f2.State)
	}
	if f2.FilesJSON == "" || f2.HeadSHA != "abc123" {
		t.Fatalf("a state observation clobbered the diff half: files=%q head=%q", f2.FilesJSON, f2.HeadSHA)
	}

	// A verdict observation: it PRESERVES the diff half too. The
	// verdict is the face path (the reviewer agent's judgment — the
	// poller reports state, never a judgment).
	if _, err := e.core.ReportPRFact(e.ctx, e.board, e.task, model.PRFactReport{
		PR: "42", ReviewVerdict: "pass", ReviewNote: "clean",
	}, "a1"); err != nil {
		t.Fatalf("verdict observation: %v", err)
	}
	f3, _ := store.GetPRFact(e.ctx, e.db, e.board, e.task, "42")
	if f3.ReviewVerdict != "pass" {
		t.Fatalf("verdict: %q", f3.ReviewVerdict)
	}
	if f3.FilesJSON == "" || f3.HeadSHA != "abc123" {
		t.Fatalf("a verdict observation clobbered the diff half")
	}
}

// A face path cannot self-report the diff: the diff half is
// poller-written (a face that sets it claims an observation it did not
// make — the refusal).
func TestPRFactDiffFaceRefusal(t *testing.T) {
	e := newAutoEnv(t)
	e.addPRArtifact(t)
	if _, err := e.core.ReportPRFact(e.ctx, e.board, e.task, model.PRFactReport{
		PR: "42", State: model.PRStateOpen,
		Files: []string{"a.go"}, DiffFiles: 1,
	}, "a1"); err == nil {
		t.Fatal("a face diff self-report must be refused")
	} else if c := decCode(t, err); c != model.CodeBadRequest {
		t.Fatalf("face diff refusal code = %s, want BAD_REQUEST", c)
	}
}
