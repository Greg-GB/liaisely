// SPDX-License-Identifier: AGPL-3.0-only

// issuetask_test.go — the issue bridge's engine law (M14, LIA-454,
// docs/github-integration.md §10): the seed (create, the join
// idempotency), the observation (the fact transition, the event, the
// no-auto-move law), the error observation (row only), and the named
// refusals.
package logic

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// issueSeed is the standard seed for the tests.
func issueSeed() model.IssueSeed {
	return model.IssueSeed{
		Number: 7,
		Title:  "the seed issue",
		Body:   "the issue body",
		URL:    "https://github.com/Greg-GB/liaisely/issues/7",
		Labels: []string{"bug", "p2"},
	}
}

// issueEvents returns the board's issue-fact events.
func issueEvents(t *testing.T, e *env) []store.Event {
	t.Helper()
	evs, err := store.ListEvents(e.ctx(), e.core.DB(), e.board, 0, 200)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var out []store.Event
	for _, ev := range evs {
		if ev.Kind == string(model.EventIssueFact) {
			out = append(out, *ev)
		}
	}
	return out
}

// TestIssueSeed — the create: title, body + source line, the labels,
// the kind="issue" artifact (the join), the start role.
func TestIssueSeed(t *testing.T) {
	e := newEnv(t, model.W1Default)
	tau, seeded, err := e.core.SyncIssueTask(e.ctx(), e.board, issueSeed(), model.PollerActor)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if !seeded {
		t.Fatalf("first seed: seeded=false, want true")
	}
	if tau.Status != "backlog" {
		t.Fatalf("seed status: %q, want the start role (backlog)", tau.Status)
	}
	if tau.Title != "the seed issue" {
		t.Fatalf("seed title: %q", tau.Title)
	}
	wantDesc := "the issue body\n\nSource: https://github.com/Greg-GB/liaisely/issues/7"
	if tau.Description != wantDesc {
		t.Fatalf("seed description: %q, want %q", tau.Description, wantDesc)
	}
	if len(tau.Labels) != 2 || tau.Labels[0] != "bug" || tau.Labels[1] != "p2" {
		t.Fatalf("seed labels: %v", tau.Labels)
	}
	found := false
	for _, a := range tau.Artifacts {
		if a.Kind == "issue" && a.Ref == "7" && a.URL == "https://github.com/Greg-GB/liaisely/issues/7" {
			found = true
		}
	}
	if !found {
		t.Fatalf("seed artifacts: %v — want kind=issue ref=7", tau.Artifacts)
	}
}

// TestIssueSeedIdempotent — the join: a re-sync of the same number
// creates nothing (no second row, no second artifact, no event churn).
func TestIssueSeedIdempotent(t *testing.T) {
	e := newEnv(t, model.W1Default)
	first, seeded, err := e.core.SyncIssueTask(e.ctx(), e.board, issueSeed(), model.PollerActor)
	if err != nil || !seeded {
		t.Fatalf("first seed: %v seeded=%v", err, seeded)
	}
	second, seeded, err := e.core.SyncIssueTask(e.ctx(), e.board, issueSeed(), model.PollerActor)
	if err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if seeded {
		t.Fatalf("second seed: seeded=true, want the join no-op")
	}
	if second.Key != first.Key {
		t.Fatalf("second seed key: %s, want the existing %s", second.Key, first.Key)
	}
	if len(second.Artifacts) != 1 {
		t.Fatalf("second seed artifacts: %v, want exactly one (no duplicate join)", second.Artifacts)
	}
}

// TestIssueFactClose — the close observation: the fact row, the
// issue-fact event (from null, to closed, the closed evidence in the
// data), and the NO-AUTO-MOVE law: the row's status is untouched.
func TestIssueFactClose(t *testing.T) {
	e := newEnv(t, model.W1Default)
	tau, _, err := e.core.SyncIssueTask(e.ctx(), e.board, issueSeed(), model.PollerActor)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	closed := time.Date(2026, 1, 3, 9, 30, 0, 0, time.UTC)
	fact, err := e.core.ReportPollerIssueFact(e.ctx(), e.board, tau.Key,
		model.IssueFactReport{Issue: "7", State: model.IssueStateClosed, ClosedAt: &closed})
	if err != nil {
		t.Fatalf("close report: %v", err)
	}
	if fact.State != model.IssueStateClosed || fact.ClosedAt == nil || *fact.ClosedAt != closed {
		t.Fatalf("close fact: %v", fact)
	}
	evs := issueEvents(t, e)
	if len(evs) != 1 {
		t.Fatalf("close events: %d, want exactly one", len(evs))
	}
	data, err := evs[0].Data()
	if err != nil {
		t.Fatalf("event data: %v", err)
	}
	m, ok := data.(map[string]any)
	if !ok {
		t.Fatalf("event data shape: %T", data)
	}
	if m["issue"] != "7" || m["to"] != "closed" || m["from"] != nil {
		t.Fatalf("event data: %v", m)
	}
	if evs[0].Actor != model.PollerActor {
		t.Fatalf("event actor: %q, want %q", evs[0].Actor, model.PollerActor)
	}
	// The no-auto-move law: the observation never touches the status.
	got, err := e.core.GetTask(e.ctx(), e.board, tau.Key, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Task.Status != "backlog" {
		t.Fatalf("status after close observation: %q, want unchanged (backlog) — no auto-move", got.Task.Status)
	}
}

// TestIssueFactSameState — a same-state re-observation updates the row
// only: no second event.
func TestIssueFactSameState(t *testing.T) {
	e := newEnv(t, model.W1Default)
	tau, _, err := e.core.SyncIssueTask(e.ctx(), e.board, issueSeed(), model.PollerActor)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	closed := time.Date(2026, 1, 3, 9, 30, 0, 0, time.UTC)
	for i := 0; i < 2; i++ {
		if _, err := e.core.ReportPollerIssueFact(e.ctx(), e.board, tau.Key,
			model.IssueFactReport{Issue: "7", State: model.IssueStateClosed, ClosedAt: &closed}); err != nil {
			t.Fatalf("close report %d: %v", i, err)
		}
	}
	if evs := issueEvents(t, e); len(evs) != 1 {
		t.Fatalf("same-state re-observation events: %d, want exactly one", len(evs))
	}
}

// TestIssueFactReopen — the closed→open transition is an event (the
// reopened issue, §10.7), and the open observation clears the closed
// evidence from the row.
func TestIssueFactReopen(t *testing.T) {
	e := newEnv(t, model.W1Default)
	tau, _, err := e.core.SyncIssueTask(e.ctx(), e.board, issueSeed(), model.PollerActor)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	closed := time.Date(2026, 1, 3, 9, 30, 0, 0, time.UTC)
	if _, err := e.core.ReportPollerIssueFact(e.ctx(), e.board, tau.Key,
		model.IssueFactReport{Issue: "7", State: model.IssueStateClosed, ClosedAt: &closed}); err != nil {
		t.Fatalf("close: %v", err)
	}
	fact, err := e.core.ReportPollerIssueFact(e.ctx(), e.board, tau.Key,
		model.IssueFactReport{Issue: "7", State: model.IssueStateOpen})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if fact.State != model.IssueStateOpen || fact.ClosedAt != nil {
		t.Fatalf("reopen fact: %v — the open state carries no closed evidence", fact)
	}
	if evs := issueEvents(t, e); len(evs) != 2 {
		t.Fatalf("reopen events: %d, want two (the close, the reopen)", len(evs))
	}
}

// TestIssueFactErrorObs — an error observation: the row records the
// class and the stamp; no state, no event.
func TestIssueFactErrorObs(t *testing.T) {
	e := newEnv(t, model.W1Default)
	tau, _, err := e.core.SyncIssueTask(e.ctx(), e.board, issueSeed(), model.PollerActor)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	fact, err := e.core.ReportPollerIssueFact(e.ctx(), e.board, tau.Key,
		model.IssueFactReport{Issue: "7", ErrorClass: model.PRErrorRateLimited})
	if err != nil {
		t.Fatalf("error report: %v", err)
	}
	if fact.State != "" || fact.ErrorClass != model.PRErrorRateLimited {
		t.Fatalf("error fact: %v", fact)
	}
	if evs := issueEvents(t, e); len(evs) != 0 {
		t.Fatalf("error-observation events: %d, want none", len(evs))
	}
}

// TestIssueFactRefusals — the named refusals: closed without the
// evidence, an unknown state, a ref with no artifact, two observations.
func TestIssueFactRefusals(t *testing.T) {
	e := newEnv(t, model.W1Default)
	tau, _, err := e.core.SyncIssueTask(e.ctx(), e.board, issueSeed(), model.PollerActor)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cases := []struct {
		name string
		rep  model.IssueFactReport
	}{
		{"closed without closed_at", model.IssueFactReport{Issue: "7", State: model.IssueStateClosed}},
		{"unknown state", model.IssueFactReport{Issue: "7", State: "bogus"}},
		{"no artifact on the task", model.IssueFactReport{Issue: "99", State: model.IssueStateOpen}},
		{"two observations", model.IssueFactReport{Issue: "7", State: model.IssueStateOpen, ErrorClass: model.PRErrorUnreachable}},
	}
	for _, c := range cases {
		if _, err := e.core.ReportPollerIssueFact(e.ctx(), e.board, tau.Key, c.rep); err == nil {
			t.Fatalf("%s: accepted, want a named refusal", c.name)
		}
	}
}

// TestIssueFactFaceGate — the face path's roster gate: an unregistered
// reporter is a NOT_FOUND, before any row is touched.
func TestIssueFactFaceGate(t *testing.T) {
	e := newEnv(t, model.W1Default)
	tau, _, err := e.core.SyncIssueTask(e.ctx(), e.board, issueSeed(), model.PollerActor)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	_, err = e.core.ReportIssueFact(e.ctx(), e.board, tau.Key,
		model.IssueFactReport{Issue: "7", State: model.IssueStateOpen}, "ghost")
	if err == nil {
		t.Fatalf("unregistered reporter accepted, want NOT_FOUND")
	}
}

// TestIssueSeedOtherBoard — the join is per board: the same issue
// number on a second board seeds a second row (the bridge targets one
// board per deployment, but the engine law does not couple boards).
func TestIssueSeedOtherBoard(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "b2", Name: "b2", Prefix: "B", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("second board: %v", err)
	}
	if _, _, err := e.core.SyncIssueTask(e.ctx(), e.board, issueSeed(), model.PollerActor); err != nil {
		t.Fatalf("seed board 1: %v", err)
	}
	_, seeded, err := e.core.SyncIssueTask(e.ctx(), "b2", issueSeed(), model.PollerActor)
	if err != nil {
		t.Fatalf("seed board 2: %v", err)
	}
	if !seeded {
		t.Fatalf("second board seed: the join is per board — this one must seed")
	}
}

// TestIssueFactDataShape — the event data round-trips (the reader's
// contract: issue, from, to, closed_at when closed).
func TestIssueFactDataShape(t *testing.T) {
	e := newEnv(t, model.W1Default)
	tau, _, err := e.core.SyncIssueTask(e.ctx(), e.board, issueSeed(), model.PollerActor)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	closed := time.Date(2026, 1, 3, 9, 30, 0, 0, time.UTC)
	if _, err := e.core.ReportPollerIssueFact(e.ctx(), e.board, tau.Key,
		model.IssueFactReport{Issue: "7", State: model.IssueStateClosed, ClosedAt: &closed}); err != nil {
		t.Fatalf("close: %v", err)
	}
	evs := issueEvents(t, e)
	if len(evs) != 1 {
		t.Fatalf("events: %d", len(evs))
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(evs[0].DataJSON), &m); err != nil {
		t.Fatalf("data json: %v", err)
	}
	if _, ok := m["closed_at"]; !ok {
		t.Fatalf("close event data lacks closed_at: %v", m)
	}
}
