// SPDX-License-Identifier: AGPL-3.0-only

// review_reflex_test.go — the review reflexes' engine law (the
// review-rules rollout, R3; LIA-727, docs/review-rules.md §3):
//
//   - the dead-named-reviewer re-pick: a review row whose named
//     reviewer is dead on this board re-picks a live qualified agent
//     (the LIA-441 candidate law), recorded through the R1 decision
//     path and pinged (the R1 wake);
//   - the candidate law's exclusions, each pinned (the assignee, the
//     operator, the unqualified, the dead, the non-idle);
//   - the no-candidate shape: today's behavior stands byte-for-byte
//     (the mark + the assignee wake, no field write, no decision);
//   - the class gates: a human-class row is never re-picked (a human
//     is needed), a none-class row never (no review is required);
//   - the 2x-stale escalation: the agent class re-picks a different
//     live qualified agent (the row state clock resets: the condition
//     clears in-tick) or re-pings the named reviewer (one per episode);
//     the human class escalates to the owner's queue (the mark and the
//     attention window's reason — no mutation); the none class never
//     escalates (the plain review-stale mark stands);
//   - the idempotency: a second sweep tick writes nothing new (one
//     ping per episode, the mark byte-identical);
//   - the roster change: a re-picked reviewer who dies re-picks again
//     (the reflex re-evaluates every tick; the pick is a pure function
//     of roster + row state — restart/replay converges);
//   - the terminal-row suppression: no reflex touches a terminal row.
package logic

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// --- helpers ---------------------------------------------------------

// rrClockNow is the engine's current instant (the tests' "now").
func rrClockNow(e *autoEnv) time.Time { return e.core.clock.Now() }

// rrRegisterAgent registers an agent-kind principal on the board.
// touch=true gives it a fresh per-board touch (alive on this board);
// touch=false leaves it untouched (dead on this board — the
// never-been-here arm of the WhoBoard law).
func rrRegisterAgent(t *testing.T, e *autoEnv, name string, touch bool) {
	t.Helper()
	now := rrClockNow(e)
	if _, err := store.SetAgentToken(e.ctx, e.db, name, string(model.AgentKindAgent), "tok-"+name, now); err != nil {
		t.Fatalf("register agent %s: %v", name, err)
	}
	if touch {
		if err := store.TouchAgentBoard(e.ctx, e.db, e.board, name, now); err != nil {
			t.Fatalf("touch %s: %v", name, err)
		}
	}
}

// rrMakeReviewer gives the agent the reviewer role.
func rrMakeReviewer(t *testing.T, e *autoEnv, name string) {
	t.Helper()
	if err := store.SetAgentRoles(e.ctx, e.db, name, []string{model.RoleReviewer}, rrClockNow(e)); err != nil {
		t.Fatalf("roles %s: %v", name, err)
	}
}

// rrToReview moves the row ready → claimed (a1) → review with the
// named reviewer (the assignee patches it before the move — the
// entry law requires a non-empty reviewer, the self-guard requires
// one that is not the assignee).
func rrToReview(t *testing.T, e *autoEnv, reviewer string) {
	t.Helper()
	if _, err := e.core.MoveTask(e.ctx, e.board, e.task, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move to ready: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx, e.board, e.task, "a1"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	r := reviewer
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if _, err := e.core.PatchTask(e.ctx, e.board, e.task,
		TaskPatch{Reviewer: &r}, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("name reviewer: %v", err)
	}
	st, err = e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, e.board, e.task, "review", "submit for review",
		&st.Task.Version, "a1"); err != nil {
		t.Fatalf("move to review: %v", err)
	}
}

// rrStaleBackdate sets the board's review-stale threshold to 1 minute
// (2x = 2 minutes) and backdates the row's row state clock by three
// minutes — the row is past twice the threshold.
func rrStaleBackdate(t *testing.T, e *autoEnv) {
	t.Helper()
	wf := model.W1Default
	wf.Attention.ReviewStaleMin = 1
	if _, err := e.core.SetWorkflow(e.ctx, e.board, wf, "owner", model.CallerOperator); err != nil {
		t.Fatalf("set workflow: %v", err)
	}
	old := rrClockNow(e).Add(-3 * time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := e.db.ExecContext(e.ctx,
		"UPDATE tasks SET updated_at = ? WHERE board = ? AND key = ?", old, e.board, e.task); err != nil {
		t.Fatalf("backdate: %v", err)
	}
}

// rrSeedPRFact seeds a pr-fact row straight to the store (the test's
// seeding tool — the engine's face path is pinned in prfacts_test.go).
func rrSeedPRFact(t *testing.T, e *autoEnv, r *store.PRFactRow) {
	t.Helper()
	r.Board = e.board
	r.TaskKey = e.task
	now := rrClockNow(e)
	if r.LastReported.IsZero() {
		r.LastReported = now
	}
	if r.ReportedBy == "" {
		r.ReportedBy = "test"
	}
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		return store.UpsertPRFactTx(e.ctx, tx, r)
	}); err != nil {
		t.Fatalf("seed pr fact: %v", err)
	}
}

func rrTaskRow(t *testing.T, e *autoEnv) *store.TaskRow {
	t.Helper()
	tr, err := store.GetTaskByBoardKey(e.ctx, e.db, e.board, e.task)
	if err != nil || tr == nil {
		t.Fatalf("task row: %v", err)
	}
	return tr
}

func rrTaskEvents(t *testing.T, e *autoEnv) []*store.Event {
	t.Helper()
	evs, err := store.EventsForTask(e.ctx, e.db, rrTaskRow(t, e).ID, 200)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	return evs
}

func rrCountKind(evs []*store.Event, kind string) int {
	n := 0
	for _, ev := range evs {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

func rrMentionedAt(evs []*store.Event, who string) int {
	n := 0
	for _, ev := range evs {
		if ev.Kind != string(model.EventMentioned) || ev.DataJSON == "" {
			continue
		}
		var data map[string]any
		if json.Unmarshal([]byte(ev.DataJSON), &data) != nil {
			continue
		}
		if at, _ := data["at"].(string); at == who {
			n++
		}
	}
	return n
}

func rrBoardComments(t *testing.T, e *autoEnv) []*store.CommentRow {
	t.Helper()
	cms, err := store.CommentsForExport(e.ctx, e.db, e.board)
	if err != nil {
		t.Fatalf("comments: %v", err)
	}
	return cms
}

func rrSweep(t *testing.T, e *autoEnv) {
	t.Helper()
	if _, err := e.core.AttentionAll(e.ctx); err != nil {
		t.Fatalf("attention sweep: %v", err)
	}
}

// jsonUnmarshal decodes a nullable JSON string field into out.
func jsonUnmarshal(t *testing.T, raw *string, out any) error {
	t.Helper()
	if raw == nil {
		return fmt.Errorf("field is nil")
	}
	if err := json.Unmarshal([]byte(*raw), out); err != nil {
		return err
	}
	return nil
}

func stringsOrDefault(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// --- the dead-named-reviewer re-pick ---------------------------------

func TestSweepDeadReviewerRepick(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "dead1", false) // never touched: dead on this board (the role is the patch law's T-1; the liveness is what fails)
	rrMakeReviewer(t, e, "dead1")
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrToReview(t, e, "dead1")

	before := rrTaskRow(t, e)
	rrSweep(t, e)

	after := rrTaskRow(t, e)
	if after.Reviewer != "a2" {
		t.Fatalf("re-pick: reviewer = %q, want a2 (the live qualified agent)", after.Reviewer)
	}
	if after.Version <= before.Version {
		t.Fatalf("re-pick is a real mutation: version %d -> %d (must bump)", before.Version, after.Version)
	}
	// The R1 decision record (the rule names the reflex).
	var d model.ReviewDecision
	if jsonErr := jsonUnmarshal(t, after.ReviewDecisionJSON, &d); jsonErr != nil {
		t.Fatalf("decision: %v", jsonErr)
	}
	if d.Class != model.ReviewClassAgent || d.Reviewer != "a2" || d.Rule != "reflex:dead-reviewer" {
		t.Fatalf("decision = %+v, want the agent class / a2 / reflex:dead-reviewer", d)
	}
	// The R1 ping at the newly named reviewer (the wake).
	evs := rrTaskEvents(t, e)
	if n := rrMentionedAt(evs, "a2"); n != 1 {
		t.Fatalf("R1 ping: %d mentions of a2, want exactly 1", n)
	}
	if n := rrCountKind(evs, string(model.EventReviewDecision)); n != 1 {
		t.Fatalf("decision events: %d, want 1", n)
	}
	// The regression pin (LIA-755): the reflex's own writes are
	// byte-for-byte unchanged by the held-channel registry — the
	// task-patched (the reflex names itself), the R1 decision record,
	// and ONE ping at the re-picked reviewer. The ping's delivery
	// outcome is the seam's, not the reflex's: a2 holds no channel in
	// this test world, so the seam writes exactly ONE not-reached
	// record citing the ping's seq (the reachability law, Ch 1+3) —
	// and no delivered anywhere (no agent here holds a channel).
	var pingSeq int64
	for _, ev := range evs {
		if ev.Kind != string(model.EventMentioned) || ev.DataJSON == "" {
			continue
		}
		var data map[string]any
		if json.Unmarshal([]byte(ev.DataJSON), &data) != nil {
			continue
		}
		if at, _ := data["at"].(string); at == "a2" {
			pingSeq = ev.Seq
		}
	}
	if pingSeq == 0 {
		t.Fatal("the R1 ping is missing from the row's log")
	}
	if n := rrCountKind(evs, string(model.EventDelivered)); n != 0 {
		t.Fatalf("no held channel for a2: %d delivered records, want 0", n)
	}
	nr := 0
	for _, ev := range evs {
		if ev.Kind != string(model.EventNotReached) || ev.DataJSON == "" {
			continue
		}
		var data map[string]any
		if json.Unmarshal([]byte(ev.DataJSON), &data) != nil {
			continue
		}
		src, _ := data["source"].(float64)
		if int64(src) != pingSeq {
			continue // a setup record (a move's own outcome), not the ping's
		}
		nr++
		if tgt, _ := data["target"].(string); tgt != "a2" {
			t.Fatalf("the ping's not-reached targets %q, want a2", tgt)
		}
	}
	if nr != 1 {
		t.Fatalf("the ping's outcome: %d not-reached records citing the ping, want exactly 1", nr)
	}
	// The mark: the dead condition is resolved in-tick (the new
	// reviewer is alive, the row state clock is fresh), and the ping's
	// record lands only after this tick's mark computation (the
	// publish seam runs post-commit) — no mark this tick. The next
	// tick converges: the record is the row's latest engagement AND
	// its latest event, a2 is registered, the source is the board's
	// ping — the mark stands for the owner's queue.
	if after.AttentionReason != nil {
		t.Fatalf("mark after the re-pick tick = %q, want none (the record lands post-tick)", *after.AttentionReason)
	}
	rrSweep(t, e)
	after2 := rrTaskRow(t, e)
	if after2.AttentionReason == nil {
		t.Fatal("second tick: no mark, want the not-reached class (the ping never landed)")
	}
	if !strings.HasPrefix(*after2.AttentionReason, "not-reached: wake to a2 undelivered since ") {
		t.Fatalf("second tick mark = %q, want the not-reached class for a2", *after2.AttentionReason)
	}
}

// --- the candidate law's exclusions -----------------------------------

func TestSweepDeadReviewerCandidateLaw(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "dead1", false)
	rrMakeReviewer(t, e, "dead1")
	// Every exclusion shape, disqualified one way or another:
	// a1 (the task's ASSIGNEE) is made qualified + alive + idle — the
	// identity exclusion must still skip it (structural, not a
	// byproduct of the other laws):
	rrRegisterAgent(t, e, "a1", true)
	rrMakeReviewer(t, e, "a1")
	rrRegisterAgent(t, e, "z-operator", true) // an operator (authority is not a worker)
	rrMakeReviewer(t, e, "z-operator")
	if _, err := store.SetAgentToken(e.ctx, e.db, "z-operator", string(model.AgentKindOperator), "tok-z-operator", rrClockNow(e)); err != nil {
		t.Fatalf("operator kind: %v", err)
	}
	rrRegisterAgent(t, e, "z-norole", true) // no reviewer role
	rrRegisterAgent(t, e, "z-dead", false)  // dead (never touched)
	rrMakeReviewer(t, e, "z-dead")
	// z-busy: qualified + alive but holding a task (not idle):
	rrRegisterAgent(t, e, "z-busy", true)
	rrMakeReviewer(t, e, "z-busy")
	if _, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "z-busy's held row"}, "setup"); err != nil {
		t.Fatalf("held row: %v", err)
	}
	// (claim z-busy's row through the board's own verbs: move + claim)
	heldKey := "T-2"
	if _, err := e.core.MoveTask(e.ctx, e.board, heldKey, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("held ready: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx, e.board, heldKey, "z-busy"); err != nil {
		t.Fatalf("held claim: %v", err)
	}
	// The only clean candidate:
	rrRegisterAgent(t, e, "z-pick", true)
	rrMakeReviewer(t, e, "z-pick")

	rrToReview(t, e, "dead1")
	rrSweep(t, e)

	after := rrTaskRow(t, e)
	if after.Reviewer != "z-pick" {
		t.Fatalf("pick = %q, want z-pick (every other candidate is disqualified: a1 is the assignee, z-operator is an operator, z-norole has no role, z-dead is dead, z-busy is not idle)", after.Reviewer)
	}
}

// --- the creator exclusion (LIA-807) --------------------------------------

// rrCreatorRow files a fresh row BY the named creator (the creator
// controls the row — the LIA-806 shape is the reflex re-picking the
// row's creator), walks it to the review role with dead1 (dead, never
// touched) named reviewer — the reflex's trigger — and returns the key.
func rrCreatorRow(t *testing.T, e *autoEnv, creator string) string {
	t.Helper()
	tk, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: creator + "'s row", Priority: 2}, creator)
	if err != nil {
		t.Fatalf("create as %s: %v", creator, err)
	}
	key := tk.Key
	if _, err := e.core.MoveTask(e.ctx, e.board, key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move to ready: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx, e.board, key, "a1"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	r := "dead1"
	st, err := e.core.GetTask(e.ctx, e.board, key, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if _, err := e.core.PatchTask(e.ctx, e.board, key, TaskPatch{Reviewer: &r}, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("name reviewer: %v", err)
	}
	st, err = e.core.GetTask(e.ctx, e.board, key, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, e.board, key, "review", "submit for review", &st.Task.Version, "a1"); err != nil {
		t.Fatalf("move to review: %v", err)
	}
	return key
}

func rrTaskRowKey(t *testing.T, e *autoEnv, key string) *store.TaskRow {
	t.Helper()
	tr, err := store.GetTaskByBoardKey(e.ctx, e.db, e.board, key)
	if err != nil || tr == nil {
		t.Fatalf("task row %s: %v", key, err)
	}
	return tr
}

// TestSweepDeadReviewerCreatorExclusion pins the LIA-807 creator
// exclusion in the sweep's dead-reviewer reflex (the LIA-806 incident
// shape): the reflex's candidate pool never includes the row's creator.
//
// Shape 1: the creator is the only qualified live agent — the reflex
// names NOBODY (the no-candidate shape stands: the mark and the
// assignee wake are the whole reaction). Pre-fix, the creator was
// picked — an unresolvable self-review loop (the creator could never
// approve their own row: the claim refusal, the approve gate).
//
// Shape 2: creator + another qualified live idle agent — the pick is
// the other agent, never the creator.
func TestSweepDeadReviewerCreatorExclusion(t *testing.T) {
	t.Run("creator_only_live_agent_no_pick", func(t *testing.T) {
		e := newAutoEnv(t)
		rrRegisterAgent(t, e, "creator1", true) // live, qualified, idle
		rrMakeReviewer(t, e, "creator1")
		rrRegisterAgent(t, e, "dead1", false) // the named reviewer: dead
		rrMakeReviewer(t, e, "dead1")

		key := rrCreatorRow(t, e, "creator1")
		rrSweep(t, e)

		after := rrTaskRowKey(t, e, key)
		if after.Reviewer != "dead1" {
			t.Fatalf("pick = %q, want no re-pick (the creator is excluded; no other candidate): the reviewer stays dead1", after.Reviewer)
		}
	})

	t.Run("creator_plus_other_the_other_is_picked", func(t *testing.T) {
		e := newAutoEnv(t)
		rrRegisterAgent(t, e, "creator1", true)
		rrMakeReviewer(t, e, "creator1")
		rrRegisterAgent(t, e, "dead1", false)
		rrMakeReviewer(t, e, "dead1")
		rrRegisterAgent(t, e, "z-pick", true) // the other qualified live agent
		rrMakeReviewer(t, e, "z-pick")

		key := rrCreatorRow(t, e, "creator1")
		rrSweep(t, e)

		after := rrTaskRowKey(t, e, key)
		if after.Reviewer != "z-pick" {
			t.Fatalf("pick = %q, want z-pick (never the creator)", after.Reviewer)
		}
	})
}

// --- the no-candidate shape (today's behavior, byte-for-byte) --------

func TestSweepDeadReviewerNoCandidate(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "dead1", false) // the only agent besides the assignee
	rrMakeReviewer(t, e, "dead1")
	rrToReview(t, e, "dead1")

	before := rrTaskRow(t, e)
	mentionsBefore := rrMentionedAt(rrTaskEvents(t, e), "dead1") // the entry ping
	rrSweep(t, e)

	after := rrTaskRow(t, e)
	if after.Reviewer != "dead1" {
		t.Fatalf("no candidate: reviewer must not change (got %q)", after.Reviewer)
	}
	// No mutation at all: the mark is board metadata (no version,
	// no updated_at), no field write, no decision, no ping.
	if after.Version != before.Version {
		t.Fatalf("no candidate: version %d -> %d (the mark write is non-mutating)", before.Version, after.Version)
	}
	if after.ReviewDecisionJSON != nil {
		t.Fatalf("no candidate: no decision is recorded")
	}
	if n := rrMentionedAt(rrTaskEvents(t, e), "dead1") - mentionsBefore; n != 0 {
		t.Fatalf("no candidate: no ping at the dead reviewer (got %d new mentions)", n)
	}
	if after.AttentionReason == nil || !strings.HasPrefix(*after.AttentionReason, MarkReviewerDead) {
		t.Fatalf("no candidate: the reviewer-dead mark stands (got %v)", after.AttentionReason)
	}
	// The assignee wake (today's reaction, preserved): one comment
	// at the assignee naming the fix.
	var woke int
	for _, cm := range rrBoardComments(t, e) {
		if cm.Author == boardActor && cm.At != nil && *cm.At == "a1" {
			woke++
		}
	}
	if woke != 1 {
		t.Fatalf("assignee wake: %d comments, want 1 (the no-candidate shape keeps today's whole reaction)", woke)
	}
}

// --- the class gates ---------------------------------------------------

func TestSweepDeadReviewerHumanClassNotRepicked(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "dead1", false)
	rrMakeReviewer(t, e, "dead1")
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrToReview(t, e, "dead1")
	// The human class: a human is needed — a dead owner is the
	// owner's problem, not a re-pick.
	d := model.ReviewDecision{Class: model.ReviewClassHuman, Reviewer: "dead1",
		Reason: "the owner named this row", Rule: "r2-routing"}
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task, d, "owner"); err != nil {
		t.Fatalf("record decision: %v", err)
	}
	rrSweep(t, e)

	after := rrTaskRow(t, e)
	if after.Reviewer != "dead1" {
		t.Fatalf("human class: the row is never re-picked (got %q)", after.Reviewer)
	}
	if after.AttentionReason == nil || !strings.HasPrefix(*after.AttentionReason, MarkReviewerDead) {
		t.Fatalf("human class: the reviewer-dead mark stands (got %v)", after.AttentionReason)
	}
}

func TestSweepDeadReviewerNoneClassNotRepicked(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "dead1", false)
	rrMakeReviewer(t, e, "dead1")
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrToReview(t, e, "dead1")
	// The none class: no review is required — a dead reviewer is not
	// a stall the reflex repairs (the row's exit is the record law's
	// business, not a re-pick).
	d := model.ReviewDecision{Class: model.ReviewClassNone,
		Reason: "the no-review label", Rule: "r2-routing"}
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task, d, "owner"); err != nil {
		t.Fatalf("record decision: %v", err)
	}
	rrSweep(t, e)

	after := rrTaskRow(t, e)
	if after.Reviewer != "dead1" {
		t.Fatalf("none class: the row is never re-picked (got %q)", after.Reviewer)
	}
}

// --- the recorded-verdict gate (LIA-857) ------------------------------
//
// The reflexes must not spend a reviewer assignment when the review is
// already settled by a recorded verdict: the row needs a CLOSER (the
// creator's cancel law / the assignee's exit), not a reviewer. The
// LIA-847 instance is the regression shape — the named reviewer's PASS
// was on the record, the PR merged, the reviewer died before closing;
// the re-pick bought a redundant full review.

func TestSweepDeadReviewerVerdictRecordedNotRepicked(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "dead1", false) // never touched: dead on this board
	rrMakeReviewer(t, e, "dead1")
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrToReview(t, e, "dead1")
	// The reviewer's verdict is on the record (the face path's pass
	// report) — the review is settled before the reviewer dies.
	rrSeedPRFact(t, e, &store.PRFactRow{
		PRRef: "42", State: model.PRStateOpen,
		ReviewVerdict: model.PRVerdictPass, ReviewNote: "the cross-review PASS",
	})

	before := rrTaskRow(t, e)
	rrSweep(t, e)
	after := rrTaskRow(t, e)

	if after.Reviewer != "dead1" {
		t.Fatalf("reviewer = %q, want dead1 — the verdict settles the review: no re-pick (LIA-857)", after.Reviewer)
	}
	if after.Version != before.Version {
		t.Fatalf("a gated reflex mutates nothing: version %d -> %d", before.Version, after.Version)
	}
	if after.ReviewDecisionJSON != nil {
		t.Fatal("a gated reflex records no decision")
	}
	if n := rrMentionedAt(rrTaskEvents(t, e), "a2"); n != 0 {
		t.Fatalf("R1 ping: %d mentions of a2, want 0 (no reviewer spent)", n)
	}
	// The closer route stands: the reviewer-dead mark (the owner's
	// queue signal) and the assignee wake — the no-candidate shape.
	if after.AttentionReason == nil || !strings.HasPrefix(*after.AttentionReason, MarkReviewerDead) {
		t.Fatalf("the reviewer-dead mark stands (got %v)", after.AttentionReason)
	}
	var woke int
	for _, cm := range rrBoardComments(t, e) {
		if cm.Author == boardActor && cm.At != nil && *cm.At == "a1" {
			woke++
		}
	}
	if woke != 1 {
		t.Fatalf("assignee wake: %d comments, want 1 (the closer route keeps today's whole reaction)", woke)
	}
}

func TestSweepDeadReviewerMergedPRNotRepicked(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "dead1", false)
	rrMakeReviewer(t, e, "dead1")
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrToReview(t, e, "dead1")
	// The LIA-847 shape: the PR merged (the review is moot or
	// post-merge — the reviewmoot law's shape), the named reviewer's
	// PASS was a free-form comment (not a machine-readable verdict),
	// and the reviewer died before closing. The terminal PR state
	// settles the review: the re-pick must not fire.
	now := rrClockNow(e)
	rrSeedPRFact(t, e, &store.PRFactRow{
		PRRef: "42", State: model.PRStateMerged,
		MergedAt: &now, MergeCommit: "4a97238",
	})
	tid := rrTaskRow(t, e).ID
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		_, err := store.AddComment(e.ctx, tx, tid, "dead1",
			"Cross-review verification: PASS on all 7 criteria", "", now)
		return err
	}); err != nil {
		t.Fatalf("comment: %v", err)
	}

	before := rrTaskRow(t, e)
	rrSweep(t, e)
	after := rrTaskRow(t, e)

	if after.Reviewer != "dead1" {
		t.Fatalf("reviewer = %q, want dead1 — the merged PR settles the review: no re-pick (LIA-857)", after.Reviewer)
	}
	if after.Version != before.Version {
		t.Fatalf("a gated reflex mutates nothing: version %d -> %d", before.Version, after.Version)
	}
	if n := rrMentionedAt(rrTaskEvents(t, e), "a2"); n != 0 {
		t.Fatalf("R1 ping: %d mentions of a2, want 0 (no reviewer spent)", n)
	}
}

func TestSweepDeadReviewerOpenPRNoVerdictRepicked(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "dead1", false)
	rrMakeReviewer(t, e, "dead1")
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrToReview(t, e, "dead1")
	// An open PR with no recorded verdict: the review is NOT settled —
	// the reviewer-died-before-reviewing shape stands, the re-pick fires.
	rrSeedPRFact(t, e, &store.PRFactRow{PRRef: "42", State: model.PRStateOpen})

	rrSweep(t, e)

	after := rrTaskRow(t, e)
	if after.Reviewer != "a2" {
		t.Fatalf("reviewer = %q, want a2 (no verdict recorded: the re-pick stands)", after.Reviewer)
	}
}

func TestSweepStaleVerdictRecordedNotRepicked(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrRegisterAgent(t, e, "a3", true)
	rrMakeReviewer(t, e, "a3")
	rrToReview(t, e, "a3")
	rrStaleBackdate(t, e)
	// The verdict is on the record and the row sat 2x stale: the stale
	// escalation must not re-pick either. (A skipped dead-branch re-pick
	// leaves the row state clock standing, so the same tick's stale
	// branch would otherwise re-pick the very row the verdict protected.)
	rrSeedPRFact(t, e, &store.PRFactRow{
		PRRef: "42", State: model.PRStateOpen,
		ReviewVerdict: model.PRVerdictFail, ReviewNote: "findings in the review comment",
	})

	before := rrTaskRow(t, e)
	rrSweep(t, e)
	after := rrTaskRow(t, e)

	if after.Reviewer != "a3" {
		t.Fatalf("reviewer = %q, want a3 — the verdict settles the review: no re-pick (LIA-857)", after.Reviewer)
	}
	if after.Version != before.Version {
		t.Fatalf("a gated reflex mutates nothing: version %d -> %d", before.Version, after.Version)
	}
	if n := rrMentionedAt(rrTaskEvents(t, e), "a2"); n != 0 {
		t.Fatalf("stale re-ping: %d mentions of a2, want 0 (no reviewer spent)", n)
	}
}

// --- the 2x-stale escalation ------------------------------------------

func TestSweepStaleAgentRepick(t *testing.T) {
	e := newAutoEnv(t)
	// Two live qualified agents: a2 (the lexicographic first pick) and
	// a3 (the NAMED reviewer — the pick is not the named one).
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrRegisterAgent(t, e, "a3", true)
	rrMakeReviewer(t, e, "a3")
	rrToReview(t, e, "a3")
	rrStaleBackdate(t, e)

	before := rrTaskRow(t, e)
	rrSweep(t, e)

	after := rrTaskRow(t, e)
	if after.Reviewer != "a2" {
		t.Fatalf("2x-stale agent class: re-pick = %q, want a2 (the pick is not the named reviewer)", after.Reviewer)
	}
	var d model.ReviewDecision
	if jsonErr := jsonUnmarshal(t, after.ReviewDecisionJSON, &d); jsonErr != nil {
		t.Fatalf("decision: %v", jsonErr)
	}
	if d.Class != model.ReviewClassAgent || d.Reviewer != "a2" || d.Rule != "reflex:stale" {
		t.Fatalf("decision = %+v, want the agent class / a2 / reflex:stale", d)
	}
	if n := rrMentionedAt(rrTaskEvents(t, e), "a2"); n != 1 {
		t.Fatalf("R1 ping: %d mentions of a2, want 1", n)
	}
	// The row state clock reset: the 2x condition clears in-tick — no
	// escalated mark (the re-pick is the record, in the events).
	if after.AttentionReason != nil {
		t.Fatalf("after the re-pick the mark is cleared (got %q)", *after.AttentionReason)
	}
	if after.Version <= before.Version {
		t.Fatalf("re-pick bumps the version (%d -> %d)", before.Version, after.Version)
	}
}

func TestSweepStaleAgentReping(t *testing.T) {
	e := newAutoEnv(t)
	// The named reviewer is the ONLY qualified agent: the pick is the
	// named one — the re-ping, not a re-pick.
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrToReview(t, e, "a2")
	rrStaleBackdate(t, e)

	before := rrTaskRow(t, e)
	mentionsBefore := rrMentionedAt(rrTaskEvents(t, e), "a2") // the entry ping
	rrSweep(t, e)

	after := rrTaskRow(t, e)
	if after.Reviewer != "a2" {
		t.Fatalf("re-ping: the reviewer is unchanged (got %q)", after.Reviewer)
	}
	// No version bump at all: the mark is board metadata (no version,
	// no updated_at) and the re-ping comment is not a field mutation.
	if after.Version != before.Version {
		t.Fatalf("re-ping tick 1: version %d -> %d (the mark write is non-mutating)", before.Version, after.Version)
	}
	if after.AttentionReason == nil || !strings.HasPrefix(*after.AttentionReason, MarkReviewEscalated) {
		t.Fatalf("re-ping: the escalated mark stands (got %v)", after.AttentionReason)
	}
	evs := rrTaskEvents(t, e)
	if n := rrMentionedAt(evs, "a2") - mentionsBefore; n != 1 {
		t.Fatalf("re-ping: %d new mentions, want exactly 1 (one per episode)", n)
	}
	var pinged int
	for _, cm := range rrBoardComments(t, e) {
		if cm.Author == boardActor && cm.At != nil && *cm.At == "a2" {
			pinged++
		}
	}
	if pinged != 1 {
		t.Fatalf("re-ping: %d wake comments, want 1", pinged)
	}
	// The idempotency: a second sweep tick (the mark stands, the row
	// is still past 2x) writes nothing new — no second ping, no
	// second mark write (the mark is byte-identical: no version bump).
	rrSweep(t, e)
	after2 := rrTaskRow(t, e)
	evs = rrTaskEvents(t, e)
	if n := rrMentionedAt(evs, "a2") - mentionsBefore; n != 1 {
		t.Fatalf("second tick: %d new mentions, want still 1 (the episode law)", n)
	}
	if after2.Version != after.Version {
		t.Fatalf("second tick: version %d -> %d (the mark is byte-identical: no rewrite)", after.Version, after2.Version)
	}
	var second int
	for _, cm := range rrBoardComments(t, e) {
		if cm.Author == boardActor && cm.At != nil && *cm.At == "a2" {
			second++
		}
	}
	if second != 1 {
		t.Fatalf("second tick: %d wake comments, want still 1", second)
	}
}

func TestSweepStaleHumanEscalation(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrToReview(t, e, "a2")
	// The human class: the escalation is the owner's queue, not a
	// re-pick or a re-ping.
	d := model.ReviewDecision{Class: model.ReviewClassHuman, Reviewer: "a2",
		Reason: "the owner named this row", Rule: "r2-routing"}
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task, d, "owner"); err != nil {
		t.Fatalf("record decision: %v", err)
	}
	rrStaleBackdate(t, e)

	before := rrTaskRow(t, e)
	mentionsBefore := rrMentionedAt(rrTaskEvents(t, e), "a2") // the entry ping
	rrSweep(t, e)

	after := rrTaskRow(t, e)
	if after.Reviewer != "a2" {
		t.Fatalf("human class: no re-pick (got %q)", after.Reviewer)
	}
	// No version bump: the escalation is the mark (board metadata — no
	// version, no updated_at) and the attention window's reason; the
	// row itself is untouched (the owner's one-click signal).
	if after.Version != before.Version {
		t.Fatalf("human class: version %d -> %d (the mark write is non-mutating)", before.Version, after.Version)
	}
	if after.AttentionReason == nil || !strings.HasPrefix(*after.AttentionReason, MarkReviewEscalated) {
		t.Fatalf("human class: the escalated mark stands (got %v)", after.AttentionReason)
	}
	if !strings.Contains(*after.AttentionReason, "owner decision required") {
		t.Fatalf("human class: the mark is the one-click signal (got %q)", *after.AttentionReason)
	}
	if n := rrMentionedAt(rrTaskEvents(t, e), "a2") - mentionsBefore; n != 0 {
		t.Fatalf("human class: no re-ping (got %d new mentions)", n)
	}
	// The owner's queue: the attention window carries the reason
	// (actor-independent — the owner's one-click signal).
	page, err := e.core.Attention(e.ctx, e.board, "", 50, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	found := false
	for _, en := range page.Items {
		if en.Key != e.task {
			continue
		}
		for _, r := range en.Reasons {
			if r.Reason == model.AttentionReviewEscalated {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("the attention window carries the review-escalated reason for the human-class row")
	}
}

func TestSweepStaleNoneNoEscalation(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrToReview(t, e, "a2")
	// The none class: no review is required — the row's stall is not
	// a review stall; the plain review-stale mark stands, no
	// escalation, no ping.
	d := model.ReviewDecision{Class: model.ReviewClassNone,
		Reason: "the no-review label", Rule: "r2-routing"}
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task, d, "owner"); err != nil {
		t.Fatalf("record decision: %v", err)
	}
	rrStaleBackdate(t, e)

	mentionsBefore := rrMentionedAt(rrTaskEvents(t, e), "a2") // the entry ping
	rrSweep(t, e)

	after := rrTaskRow(t, e)
	if after.AttentionReason == nil || !strings.HasPrefix(*after.AttentionReason, MarkReviewStale) {
		t.Fatalf("none class: the plain review-stale mark stands (got %v)", after.AttentionReason)
	}
	if strings.HasPrefix(stringsOrDefault(after.AttentionReason), MarkReviewEscalated) {
		t.Fatalf("none class: never escalates")
	}
	if n := rrMentionedAt(rrTaskEvents(t, e), "a2") - mentionsBefore; n != 0 {
		t.Fatalf("none class: no re-ping (got %d new mentions)", n)
	}
}

// --- the roster change (the pick is a pure function) -------------------

func TestSweepDeadReviewerRosterChange(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "dead1", false)
	rrMakeReviewer(t, e, "dead1")
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrRegisterAgent(t, e, "a3", true)
	rrMakeReviewer(t, e, "a3")
	rrToReview(t, e, "dead1")
	// The first sweep re-picks a2 (the lexicographic first).
	rrSweep(t, e)
	if got := rrTaskRow(t, e).Reviewer; got != "a2" {
		t.Fatalf("first re-pick = %q, want a2", got)
	}
	// a2 dies (its per-board touch goes stale) while the row sits in
	// review with the re-picked reviewer: the next sweep re-picks
	// again — a2 is now the dead named reviewer, a3 is the only
	// candidate.
	old := rrClockNow(e).Add(-10 * time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := e.db.ExecContext(e.ctx,
		"UPDATE board_agents SET last_touch = ? WHERE board = ? AND name = ?",
		old, e.board, "a2"); err != nil {
		t.Fatalf("kill a2: %v", err)
	}
	rrSweep(t, e)
	if got := rrTaskRow(t, e).Reviewer; got != "a3" {
		t.Fatalf("second re-pick = %q, want a3 (a2 is now the dead named reviewer)", got)
	}
	var d model.ReviewDecision
	if jsonErr := jsonUnmarshal(t, rrTaskRow(t, e).ReviewDecisionJSON, &d); jsonErr != nil {
		t.Fatalf("decision: %v", jsonErr)
	}
	if d.Reviewer != "a3" || d.Rule != "reflex:dead-reviewer" {
		t.Fatalf("decision = %+v, want a3 / reflex:dead-reviewer", d)
	}
}

// --- the terminal-row suppression --------------------------------------

func TestSweepReflexTerminalSuppressed(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "dead1", false)
	rrMakeReviewer(t, e, "dead1")
	rrRegisterAgent(t, e, "a2", true)
	rrMakeReviewer(t, e, "a2")
	rrToReview(t, e, "dead1")
	// The owner ends the row (the forced move stands over the gate).
	rrRegisterOperator(t, e, "owner")
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, e.board, e.task, "done", "the owner's forced move",
		&st.Task.Version, "owner"); err != nil {
		t.Fatalf("done: %v", err)
	}
	// A terminal row past any threshold with a dead named reviewer:
	// no reflex touches it.
	wf := model.W1Default
	wf.Attention.ReviewStaleMin = 1
	if _, err := e.core.SetWorkflow(e.ctx, e.board, wf, "owner", model.CallerOperator); err != nil {
		t.Fatalf("workflow: %v", err)
	}
	old := rrClockNow(e).Add(-3 * time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := e.db.ExecContext(e.ctx,
		"UPDATE tasks SET updated_at = ? WHERE board = ? AND key = ?", old, e.board, e.task); err != nil {
		t.Fatalf("backdate: %v", err)
	}
	before := rrTaskRow(t, e)
	evsBefore := len(rrTaskEvents(t, e))
	rrSweep(t, e)

	after := rrTaskRow(t, e)
	if after.Reviewer != "dead1" {
		t.Fatalf("terminal row: the reviewer is untouched (got %q)", after.Reviewer)
	}
	if after.Version != before.Version {
		t.Fatalf("terminal row: no version bump (%d -> %d)", before.Version, after.Version)
	}
	if n := len(rrTaskEvents(t, e)); n != evsBefore {
		t.Fatalf("terminal row: no new events (%d -> %d)", evsBefore, n)
	}
}

// --- a live reviewer is never re-picked (the alive predicate) ---------

func TestSweepLiveReviewerNotTouched(t *testing.T) {
	e := newAutoEnv(t)
	rrRegisterAgent(t, e, "a2", true) // alive on this board
	rrMakeReviewer(t, e, "a2")
	e.core.RegisterChannel(e.board, "a2") // a2 is connected: the move-to-review is delivered, not not-reached
	rrToReview(t, e, "a2")
	// Fresh, alive, unmarked: the sweep finds nothing to do.
	evsBefore := len(rrTaskEvents(t, e))
	rrSweep(t, e)

	after := rrTaskRow(t, e)
	if after.Reviewer != "a2" {
		t.Fatalf("alive reviewer: untouched (got %q)", after.Reviewer)
	}
	if after.AttentionReason != nil {
		t.Fatalf("alive reviewer, fresh row: no mark (got %q)", *after.AttentionReason)
	}
	if n := len(rrTaskEvents(t, e)); n != evsBefore {
		t.Fatalf("alive reviewer: no events written (%d -> %d)", evsBefore, n)
	}
}
