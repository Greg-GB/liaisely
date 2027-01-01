// SPDX-License-Identifier: AGPL-3.0-only

// prfacts_test.go — U21: the PR-fact engine law (M10, LIA-60,
// docs/github-integration.md §1/§2).
//
// The law: a REGISTERED agent reports the state of a PR whose ref matches
// a kind="pr" artifact on the task (two writers, two fields, never mixed);
// a report is exactly one of a state observation (open/merged/closed —
// merged needs the merged evidence) or an error observation (a class,
// never the message; no state change, no wake); one pr-fact event per
// state transition (the first observation included, from null); no event
// on a same-state re-observation; and a report NEVER mutates the task
// (version and updated_at untouched — facts are a separate field).
package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// report is a convenience wrapper (a failing report is a test failure).
// The board's roster is modeled as connected (see holdAllChannels).
func (e *env) report(t *testing.T, key string, rep model.PRFactReport, actor string) *model.PRFact {
	t.Helper()
	e.holdAllChannels(t)
	f, err := e.core.ReportPRFact(e.ctx(), e.board, key, rep, actor)
	if err != nil {
		t.Fatalf("report %+v (%s): %v", rep, actor, err)
	}
	return f
}

// prFacts reloads a task's facts straight from the store (the engine's
// read path is pinned separately through GetTask / ListPRFacts).
func (e *env) prFacts(t *testing.T, key string) []*store.PRFactRow {
	t.Helper()
	rows, err := store.ListPRFacts(e.ctx(), e.core.db, e.board, key)
	if err != nil {
		t.Fatalf("list pr facts: %v", err)
	}
	return rows
}

// prFactEvents returns the pr-fact events with seq > since.
func (e *env) prFactEvents(t *testing.T, since int64) []model.Event {
	t.Helper()
	var out []model.Event
	for _, ev := range e.events(t, since) {
		if ev.Kind == model.EventPRFact {
			out = append(out, ev)
		}
	}
	return out
}

// U21 — the PR-fact law, end to end.
func TestU21PRFacts(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()

	key := e.add(t, "the PR task", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "a1")

	// The artifact law: the assignee (a1, registered by the claim) sets
	// the PR identity — two PRs, to pin their independence.
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}, {Kind: "pr", Ref: "8"}}
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(ctx, e.board, key,
		TaskPatch{Artifacts: &arts}, &v, "a1"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}

	// --- the reporter must be registered (NOT_FOUND; nothing written) ----
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen}, "ghost"); e.code(t, err) != model.CodeNotFound {
		t.Fatalf("unregistered reporter: %v", err)
	}
	for _, a := range mustWho(t, e) {
		if a.Name == "ghost" {
			t.Fatal("a refused reporter must not be registered on the roster")
		}
	}

	// --- the ref must join an artifact (two writers, two fields) ---------
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "9", State: model.PRStateOpen}, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("unknown ref: %v", err)
	}
	if len(e.prFacts(t, key)) != 0 {
		t.Fatalf("refusals must not write rows: %+v", e.prFacts(t, key))
	}

	// --- the report shape: exactly one observation ------------------------
	bad := model.PRFactReport{PR: "7", State: model.PRStateOpen, ErrorClass: model.PRErrorRateLimited}
	if _, err := e.core.ReportPRFact(ctx, e.board, key, bad, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("state + error must be refused: %v", err)
	}
	neither := model.PRFactReport{PR: "7"}
	if _, err := e.core.ReportPRFact(ctx, e.board, key, neither, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("no observation must be refused: %v", err)
	}
	mergedNoEvidence := model.PRFactReport{PR: "7", State: model.PRStateMerged}
	if _, err := e.core.ReportPRFact(ctx, e.board, key, mergedNoEvidence, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("merged without the evidence must be refused: %v", err)
	}
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: "shipped"}, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("unknown state: %v", err)
	}
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", ErrorClass: "flaky"}, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("unknown error class: %v", err)
	}

	// --- the task is not mutated by a report (facts are a separate field) -
	before := e.task(t, key)

	// --- first observation: open — one event, from null -------------------
	since := e.lastSeq(t)
	f := e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")
	if f.State != model.PRStateOpen || f.PR != "7" || f.ReportedBy != "a1" {
		t.Fatalf("fact after first report: %+v", f)
	}
	evs := e.prFactEvents(t, since)
	if len(evs) != 1 {
		t.Fatalf("first observation must append exactly one event, got %d", len(evs))
	}
	data, _ := evs[0].Data.(map[string]any)
	if data["pr"] != "7" || data["from"] != nil || data["to"] != model.PRStateOpen {
		t.Fatalf("first event data: %v", data)
	}
	if evs[0].Actor != "a1" || evs[0].Task == nil || *evs[0].Task != key {
		t.Fatalf("first event routing: %+v", evs[0])
	}

	// --- same-state re-observation: the row moves, no event ---------------
	e.clock.advance(time.Minute)
	f2 := e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")
	if !f2.LastReported.After(f.LastReported) {
		t.Fatalf("re-observation must bump last_reported: %v -> %v", f.LastReported, f2.LastReported)
	}
	if got := len(e.prFactEvents(t, since)); got != 1 {
		t.Fatalf("same-state re-observation must not append an event (now %d)", got)
	}

	// --- the task stayed untouched through both reports -------------------
	after := e.task(t, key)
	if after.Version != before.Version || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("a report must not mutate the task: version %d->%d, updated_at %v->%v",
			before.Version, after.Version, before.UpdatedAt, after.UpdatedAt)
	}

	// --- an error observation: no state change, no wake, class recorded ---
	since = e.lastSeq(t)
	f = e.report(t, key, model.PRFactReport{PR: "7", ErrorClass: model.PRErrorRateLimited}, "a1")
	if f.State != model.PRStateOpen || f.ErrorClass != model.PRErrorRateLimited {
		t.Fatalf("error observation: %+v", f)
	}
	// ...on a PR with NO fact yet: a stateless row, still no event.
	f = e.report(t, key, model.PRFactReport{PR: "8", ErrorClass: model.PRErrorUnreachable}, "a1")
	if f.State != "" || f.ErrorClass != model.PRErrorUnreachable {
		t.Fatalf("stateless error row: %+v", f)
	}
	if got := len(e.prFactEvents(t, since)); got != 0 {
		t.Fatalf("error observations must not append events (now %d)", got)
	}

	// --- a merged report: the evidence rides the row AND the event --------
	since = e.lastSeq(t)
	ts := time.Date(2026, 11, 6, 9, 30, 0, 0, time.UTC)
	f = e.report(t, key, model.PRFactReport{
		PR: "7", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "abc1234",
	}, "a1")
	if f.State != model.PRStateMerged || f.MergedAt == nil || !f.MergedAt.Equal(ts) || f.MergeCommit != "abc1234" ||
		f.ErrorClass != "" {
		t.Fatalf("merged fact (the error class must clear): %+v", f)
	}
	evs = e.prFactEvents(t, since)
	if len(evs) != 1 {
		t.Fatalf("merged transition must append exactly one event, got %d", len(evs))
	}
	data, _ = evs[0].Data.(map[string]any)
	if data["pr"] != "7" || data["from"] != model.PRStateOpen || data["to"] != model.PRStateMerged {
		t.Fatalf("merged event data: %v", data)
	}
	if v, _ := data["merge_commit"].(string); v != "abc1234" {
		t.Fatalf("merged event commit: %v", data)
	}
	if v, ok := data["merged_at"]; !ok || v == nil {
		t.Fatalf("merged event must carry merged_at: %v", data)
	}

	// --- two PRs are independent facts ------------------------------------
	f = e.report(t, key, model.PRFactReport{PR: "8", State: model.PRStateOpen}, "a1")
	if f.State != model.PRStateOpen {
		t.Fatalf("second PR: %+v", f)
	}
	rows := e.prFacts(t, key)
	if len(rows) != 2 {
		t.Fatalf("facts: want 2 rows (one per PR), got %d", len(rows))
	}

	// --- closed-unmerged: a transition with its own event ------------------
	since = e.lastSeq(t)
	f = e.report(t, key, model.PRFactReport{PR: "8", State: model.PRStateClosed}, "a1")
	if f.State != model.PRStateClosed {
		t.Fatalf("closed fact: %+v", f)
	}
	evs = e.prFactEvents(t, since)
	if len(evs) != 1 {
		t.Fatalf("closed transition must append exactly one event, got %d", len(evs))
	}
	data, _ = evs[0].Data.(map[string]any)
	if data["from"] != model.PRStateOpen || data["to"] != model.PRStateClosed {
		t.Fatalf("closed event data: %v", data)
	}

	// --- the read surfaces: the context pack + the list -------------------
	st, err := e.core.GetTask(ctx, e.board, key, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if len(st.PRFacts) != 2 {
		t.Fatalf("context pack pr_facts: %+v", st.PRFacts)
	}
	if st.PRFacts[0].PR != "7" || st.PRFacts[0].State != model.PRStateMerged {
		t.Fatalf("pack fact 7: %+v", st.PRFacts[0])
	}
	if st.PRFacts[1].PR != "8" || st.PRFacts[1].State != model.PRStateClosed {
		t.Fatalf("pack fact 8: %+v", st.PRFacts[1])
	}
	page, err := e.core.ListPRFacts(ctx, e.board, key)
	if err != nil {
		t.Fatalf("list pr facts: %v", err)
	}
	if len(page.Items) != 2 || page.Items[0].PR != "7" {
		t.Fatalf("list: %+v", page.Items)
	}

	// --- the cascade: a deleted task takes its facts -----------------------
	// The row tracks PR 8 observed closed (unmerged): the assignee's done
	// is refused by the premature-done gate (M13, LIA-582) — the operator's
	// forced move stands over the gate, which is the path this test needs.
	seedOperator(t, e, "tester")
	e.move(t, key, "done", "the work shipped", "tester")
	if err := store.DeleteTask(ctx, e.core.db, e.board, key, "tester"); err != nil {
		t.Fatalf("delete task: %v", err)
	}
	if rows, err := store.ListPRFacts(ctx, e.core.db, e.board, key); err != nil || len(rows) != 0 {
		t.Fatalf("deleted task's facts must be gone: %+v (err %v)", rows, err)
	}
}

// mustWho lists the roster (failing the test on error).
func mustWho(t *testing.T, e *env) []model.Agent {
	t.Helper()
	agents, err := e.core.Who(e.ctx())
	if err != nil {
		t.Fatalf("who: %v", err)
	}
	return agents
}

// U21b — the poller's report path (M10 Phase 2,
// docs/github-integration.md §2): the board reports its own
// observation as PollerActor. No roster gate: the poller is not an agent
// — it must not be registered, and the report must leave no roster row
// (no liveness touch: a ghost agent in the roster would be a lie). The
// rest of the law is identical: the artifact join, one event per
// transition, merged evidence required, no task mutation.
func TestU21PollerPath(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()

	key := e.add(t, "the poller row", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "a1")
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}}
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(ctx, e.board, key,
		TaskPatch{Artifacts: &arts}, &v, "a1"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}

	// The poller reports as itself, unregistered — and it passes.
	ts := time.Now().UTC().Truncate(time.Second)
	f, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "c1"})
	if err != nil {
		t.Fatalf("poller report: %v", err)
	}
	if f.ReportedBy != model.PollerActor {
		t.Fatalf("reported_by = %q, want %q", f.ReportedBy, model.PollerActor)
	}

	// No roster side effect: no row for the poller, nothing new on the
	// roster beyond a1 (the claimer).
	ag, err := store.GetAgent(ctx, e.core.db, model.PollerActor)
	if err != nil {
		t.Fatalf("get agent: %v", err)
	}
	if ag != nil {
		t.Fatalf("the poller left a roster row: %+v", ag)
	}
	for _, a := range mustWho(t, e) {
		if a.Name == model.PollerActor {
			t.Fatal("the poller must not appear on the roster")
		}
	}

	// The event carries the poller's identity (R8/R9 are
	// actor-independent: they key off the event data, not the actor).
	evs := e.prFactEvents(t, 0)
	if len(evs) != 1 {
		t.Fatalf("pr-fact events = %d, want 1", len(evs))
	}
	if evs[0].Actor != model.PollerActor {
		t.Fatalf("event actor = %q", evs[0].Actor)
	}

	// The rest of the law holds on the poller path: merged needs the
	// merged evidence, the ref must join an artifact.
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateMerged}); e.code(t, err) != model.CodeBadRequest {
		t.Fatal("merged without evidence must be refused")
	}
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "9", State: model.PRStateOpen}); e.code(t, err) != model.CodeBadRequest {
		t.Fatal("a ref without a kind=\"pr\" artifact must be refused")
	}

	// The face path stayed gated: the refactor must not have loosened
	// the registered-agent rule.
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen}, "ghost"); e.code(t, err) != model.CodeNotFound {
		t.Fatal("an unregistered face reporter must be refused")
	}
}

// The fact's repo (LIA-1453, LIA-1449 layer 2 — pi's note 2,
// the forge-law thread): the board poller's observation of the
// forge the ref lives on. The Gitea path stamps it on a state
// observation; the face path refuses it (poller path only — a face
// reporter claiming the stamp claims an observation it did not make);
// it rides a state observation (an error observation carries no state
// data and preserves the stored stamp); the stamp survives every report
// that is not a Gitea state observation (the orthogonality law — the
// diff/check/verdict halves preserve it as observed).
func TestPRFactRepoStamp(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()

	key := e.add(t, "the repo-stamp row", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "a1")
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}}
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(ctx, e.board, key,
		TaskPatch{Artifacts: &arts}, &v, "a1"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}

	// The poller stamps the observed forge on a state observation — and
	// the stamp rides the wire (the read surface).
	ts := time.Now().UTC().Truncate(time.Second)
	f, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &ts,
			MergeCommit: "c1", Repo: "o/r"})
	if err != nil {
		t.Fatalf("poller report: %v", err)
	}
	if f.Repo != "o/r" {
		t.Fatalf("wire repo = %q, want %q", f.Repo, "o/r")
	}

	// An error observation preserves the stored stamp (it carries no
	// stamp of its own — the orthogonality law).
	f2, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", ErrorClass: model.PRErrorNotFound})
	if err != nil {
		t.Fatalf("error report: %v", err)
	}
	if f2.Repo != "o/r" {
		t.Fatalf("stamp lost across an error observation: wire repo = %q, want %q", f2.Repo, "o/r")
	}

	// A verdict/check/diff report preserves it too (the face that
	// re-observes without the forge).
	f3, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen})
	if err != nil {
		t.Fatalf("state report without a repo: %v", err)
	}
	if f3.Repo != "o/r" {
		t.Fatalf("stamp lost across a repo-less state observation: wire repo = %q, want %q", f3.Repo, "o/r")
	}

	// The face path refuses the stamp (poller path only — the check
	// half's law mirrored; a1 is registered, so the registration gate
	// passes and the repo law is what answers).
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, Repo: "o/r"}, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatal("the face path must not claim the forge stamp (poller path only)")
	}

	// A poller error observation carrying a repo is refused: the stamp
	// rides a state observation (the forge is observed WITH the state).
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", ErrorClass: model.PRErrorNotFound, Repo: "o/r"}); e.code(t, err) != model.CodeBadRequest {
		t.Fatal("a repo stamp without a state observation must be refused")
	}
}

// U21c — the check observation (docs/github-integration.md, LIA-468): the
// FOURTH observation class. The poller's reading of the bar check run
// beside the state: one event per transition (the first observation,
// from null, or a change of conclusion or name), none on a same-value
// re-observation; orthogonal to the other halves (a state report
// preserves the check half, a check report preserves state and verdict);
// poller path only (the face path refuses with the named refusal); the
// closed vocabulary; no task mutation.
func TestU21CheckObservation(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()

	key := e.add(t, "the check row", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "a1")
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}}
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(ctx, e.board, key,
		TaskPatch{Artifacts: &arts}, &v, "a1"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	before := e.task(t, key)

	// --- first observation (pending): one event, from null --------------
	f, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "standing-bar", CheckConclusion: model.PRCheckPending})
	if err != nil {
		t.Fatalf("check report: %v", err)
	}
	if f.CheckName != "standing-bar" || f.CheckConclusion != model.PRCheckPending || f.State != "" || f.ReportedBy != model.PollerActor {
		t.Fatalf("fact after first check observation: %+v", f)
	}
	evs := e.prFactEvents(t, 0)
	if len(evs) != 1 {
		t.Fatalf("first check observation must append exactly one event, got %d", len(evs))
	}
	data, _ := evs[0].Data.(map[string]any)
	if data["pr"] != "7" || data["check"] != "standing-bar" || data["conclusion"] != model.PRCheckPending ||
		data["from"] != nil || data["to"] != model.PRCheckPending {
		t.Fatalf("first check event data: %v", data)
	}

	// --- same-value re-observation: the row moves, no event --------------
	e.clock.advance(time.Minute)
	f2, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "standing-bar", CheckConclusion: model.PRCheckPending})
	if err != nil {
		t.Fatalf("re-report: %v", err)
	}
	if !f2.LastReported.After(f.LastReported) {
		t.Fatalf("re-observation must bump last_reported")
	}
	if got := len(e.prFactEvents(t, 0)); got != 1 {
		t.Fatalf("same-value re-observation must not append an event (now %d)", got)
	}

	// --- transition to failed: one event naming the transition -----------
	since := e.lastSeq(t)
	f, err = e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "standing-bar", CheckConclusion: model.PRCheckFailed})
	if err != nil {
		t.Fatalf("failed report: %v", err)
	}
	if f.CheckConclusion != model.PRCheckFailed {
		t.Fatalf("failed fact: %+v", f)
	}
	evs = e.prFactEvents(t, since)
	if len(evs) != 1 {
		t.Fatalf("failed transition must append exactly one event, got %d", len(evs))
	}
	data, _ = evs[0].Data.(map[string]any)
	if data["from"] != model.PRCheckPending || data["to"] != model.PRCheckFailed {
		t.Fatalf("failed event data: %v", data)
	}

	// --- re-observing the same failure: nothing ---------------------------
	since = e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "standing-bar", CheckConclusion: model.PRCheckFailed}); err != nil {
		t.Fatalf("re-report: %v", err)
	}
	if got := len(e.prFactEvents(t, since)); got != 0 {
		t.Fatalf("same-value re-observation must not append an event (now %d)", got)
	}

	// --- recovery and re-failure: each transition is its own event --------
	// (failed -> success -> failed re-fires: a new failure episode).
	since = e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "standing-bar", CheckConclusion: model.PRCheckSuccess}); err != nil {
		t.Fatalf("success report: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "standing-bar", CheckConclusion: model.PRCheckFailed}); err != nil {
		t.Fatalf("re-failure report: %v", err)
	}
	if got := len(e.prFactEvents(t, since)); got != 2 {
		t.Fatalf("success + re-failure must append two events, got %d", got)
	}

	// --- orthogonality: a state report preserves the check half -----------
	f, err = e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen})
	if err != nil {
		t.Fatalf("state report: %v", err)
	}
	if f.State != model.PRStateOpen || f.CheckName != "standing-bar" || f.CheckConclusion != model.PRCheckFailed {
		t.Fatalf("a state report must preserve the check half: %+v", f)
	}

	// --- a check report preserves the state and the verdict ---------------
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", ReviewVerdict: model.PRVerdictFail, ReviewNote: "the findings"}, "a1"); err != nil {
		t.Fatalf("verdict report: %v", err)
	}
	since = e.lastSeq(t)
	f, err = e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "standing-bar", CheckConclusion: model.PRCheckPending})
	if err != nil {
		t.Fatalf("check report: %v", err)
	}
	if f.State != model.PRStateOpen || f.ReviewVerdict != model.PRVerdictFail || f.ReviewNote != "the findings" {
		t.Fatalf("a check report must preserve state and verdict: %+v", f)
	}
	// ...and the error class clears (a completed observation is not a
	// failed query — the state/verdict law, mirrored).
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", ErrorClass: model.PRErrorRateLimited}); err != nil {
		t.Fatalf("error report: %v", err)
	}
	f, err = e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "standing-bar", CheckConclusion: model.PRCheckPending})
	if err != nil {
		t.Fatalf("check report: %v", err)
	}
	if f.ErrorClass != "" {
		t.Fatalf("a check report must clear the error class: %+v", f)
	}
	if got := len(e.prFactEvents(t, since)); got != 1 {
		t.Fatalf("one transition (failed->pending) must append one event; the error report and the same-value pending re-observation must append none (got %d)", got)
	}

	// --- the face path refuses a check observation ------------------------
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "standing-bar", CheckConclusion: model.PRCheckFailed}, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatal("the face path must refuse a check observation")
	}

	// --- the closed vocabulary and the shape gates ------------------------
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "standing-bar", CheckConclusion: "red"}); e.code(t, err) != model.CodeBadRequest {
		t.Fatal("an unknown conclusion must be refused")
	}
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckConclusion: model.PRCheckFailed}); e.code(t, err) != model.CodeBadRequest {
		t.Fatal("a check observation without the run's name must be refused")
	}
	ts := time.Now().UTC()
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "standing-bar", CheckConclusion: model.PRCheckFailed, MergedAt: &ts}); e.code(t, err) != model.CodeBadRequest {
		t.Fatal("a check observation with state data must be refused")
	}

	// --- the task stayed untouched ----------------------------------------
	after := e.task(t, key)
	if after.Version != before.Version || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("a report must not mutate the task: version %d->%d", before.Version, after.Version)
	}
}

// LIA-703 — the merged-PR advance: when a linked PR merges, a ready row
// with a named reviewer advances to the review role (the board's reflex —
// the gate is preserved, the reviewer still approves); an in_progress row
// stays with its assignee (they own the closeout); a ready row without a
// named reviewer does not move (no gate to enter; the advance names no
// one). The move event carries the reason.
//
// The artifact is the assignee's to set (the artifact law), so each row
// is claimed first, the PR identity set, and — for the ready cases —
// released back to the pool: the merge is observed while the row sits in
// the ready role. The rows run sequentially (one claimer at a time, the
// board-level claim takes the best ready row), so every claim sees its
// own row alone in the pool.
func TestMergedPRAdvance(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()
	when := e.clock.now

	// row 1: ready + named reviewer -> advances to review on merge.
	k1 := e.add(t, "ready with reviewer", func(s *model.TaskSpec) { s.Reviewer = "rev" }).Key
	e.move(t, k1, "ready", "", "setup")
	e.claim(t, "w1")
	arts1 := []model.Artifact{{Kind: "pr", Ref: "41"}}
	v1 := e.task(t, k1).Version
	if _, err := e.core.PatchTask(ctx, e.board, k1, TaskPatch{Artifacts: &arts1}, &v1, "w1"); err != nil {
		t.Fatalf("patch artifacts (k1): %v", err)
	}
	v1 = e.task(t, k1).Version
	if _, err := e.core.Release(ctx, e.board, k1, "", &v1, "w1"); err != nil {
		t.Fatalf("release k1: %v", err)
	}
	since1 := e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, k1, model.PRFactReport{
		PR: "41", State: model.PRStateMerged, MergedAt: &when, MergeCommit: "c41",
	}); err != nil {
		t.Fatalf("report merged (k1): %v", err)
	}
	if st := e.task(t, k1).Status; st != "review" {
		t.Fatalf("k1 after merge: status %q, want review (the advance)", st)
	}
	moved := 0
	for _, ev := range e.events(t, since1) {
		if ev.Kind != model.EventTaskMoved {
			continue
		}
		moved++
		data, _ := ev.Data.(map[string]any)
		if data["note"] != "merged-pr advance" {
			t.Fatalf("k1 move event note = %v, want \"merged-pr advance\": %v", data["note"], data)
		}
		if data["from"] != "ready" || data["to"] != "review" {
			t.Fatalf("k1 move event = %v -> %v, want ready -> review", data["from"], data["to"])
		}
	}
	if moved != 1 {
		t.Fatalf("k1: %d task-moved events after the merge, want exactly 1", moved)
	}

	// row 2: in_progress + reviewer -> untouched (the assignee owns the
	// closeout).
	k2 := e.add(t, "held with reviewer", func(s *model.TaskSpec) { s.Reviewer = "rev" }).Key
	e.move(t, k2, "ready", "", "setup")
	e.claim(t, "w1")
	arts2 := []model.Artifact{{Kind: "pr", Ref: "42"}}
	v2 := e.task(t, k2).Version
	if _, err := e.core.PatchTask(ctx, e.board, k2, TaskPatch{Artifacts: &arts2}, &v2, "w1"); err != nil {
		t.Fatalf("patch artifacts (k2): %v", err)
	}
	since2 := e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, k2, model.PRFactReport{
		PR: "42", State: model.PRStateMerged, MergedAt: &when, MergeCommit: "c42",
	}); err != nil {
		t.Fatalf("report merged (k2): %v", err)
	}
	if st := e.task(t, k2).Status; st != "in_progress" {
		t.Fatalf("k2 after merge: status %q, want in_progress (the assignee owns the closeout)", st)
	}
	for _, ev := range e.events(t, since2) {
		if ev.Kind == model.EventTaskMoved {
			t.Fatalf("k2: an unexpected task-moved event after the merge: %v", ev.Data)
		}
	}

	// row 3: ready, no reviewer -> untouched (no gate to enter).
	k3 := e.add(t, "ready no reviewer", nil).Key
	e.move(t, k3, "ready", "", "setup")
	e.claim(t, "w2")
	arts3 := []model.Artifact{{Kind: "pr", Ref: "43"}}
	v3 := e.task(t, k3).Version
	if _, err := e.core.PatchTask(ctx, e.board, k3, TaskPatch{Artifacts: &arts3}, &v3, "w2"); err != nil {
		t.Fatalf("patch artifacts (k3): %v", err)
	}
	v3 = e.task(t, k3).Version
	if _, err := e.core.Release(ctx, e.board, k3, "", &v3, "w2"); err != nil {
		t.Fatalf("release k3: %v", err)
	}
	since3 := e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, k3, model.PRFactReport{
		PR: "43", State: model.PRStateMerged, MergedAt: &when, MergeCommit: "c43",
	}); err != nil {
		t.Fatalf("report merged (k3): %v", err)
	}
	if st := e.task(t, k3).Status; st != "ready" {
		t.Fatalf("k3 after merge: status %q, want ready (no reviewer, no gate to enter)", st)
	}
	for _, ev := range e.events(t, since3) {
		if ev.Kind == model.EventTaskMoved {
			t.Fatalf("k3: an unexpected task-moved event after the merge: %v", ev.Data)
		}
	}
}
