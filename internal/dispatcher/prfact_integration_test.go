// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// prfact_integration_test.go — the R8/R9 gate over the real wire
// (docs/github-integration.md §3): a live board (httptest,
// fresh DB, token on), a real dispatcher, and agents driven through
// api.Remote. It proves:
//
//   - R8 fires on a pr-fact transition to merged: a layer-1 mention
//     comment to the task's assignee naming the PR, plus a mentioned event
//   - R9 fires on a pr-fact transition to closed-unmerged: the same shape
//   - an unassigned row suppresses (no_assignee): the wake has no channel,
//     the fact + event stay on the board, no comment is posted
//   - a row in an end role suppresses (row_terminal): nothing left to
//     attend to
//
// Wake-budget note: the gate runs under the production rate cap (one
// delivered push per agent per window — the cap itself is pinned in
// dispatcher_test), so each test is a bare env (hermes makes no request
// before its claim, keeping it out of the ready-entry R4 idle pool) and
// hands hermes exactly one delivered push: the wake the test asserts.
// The default workflow holds one task per agent (MaxHeld 1), so the R8
// test releases the first row before reporting its second PR — which is
// also what produces the unassigned-with-facts state (a released row
// keeps its artifacts and facts, loses its assignee).
package dispatcher_test

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/dispatcher"
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
)

// itDispatcher starts a real dispatcher against the itEnv server and
// returns the state (delivery log) and a stop function.
func itDispatcher(t *testing.T, e *itEnv) (*dispatcher.State, func()) {
	t.Helper()
	statePath := filepath.Join(t.TempDir(), "dispatch.db")
	st, err := dispatcher.Open(statePath)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	cfg := dispatcher.Config{
		Board:       e.board.Key,
		Triage:      dispatcher.TriageOff, // this gate pins R8/R9, not T1
		Tick:        100 * time.Millisecond,
		WaitTimeout: 50 * time.Millisecond,
		// The production default (defaults(): AgentCap <= 0 → 1), stated
		// explicitly: each test hands hermes exactly one delivered push
		// (the asserted R8/R9 wake), so the cap never touches it.
		AgentCap: 1,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	d := dispatcher.New(api.NewRemote(e.srv.ts.URL, itToken, dispatcher.Identity), st, cfg)
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := d.Run(runCtx); err != nil && runCtx.Err() == nil {
			t.Errorf("Run: %v", err)
		}
	}()
	waitFor(t, "seeded", wirePatience, func() bool {
		select {
		case <-d.Seeded:
			return true
		default:
			return false
		}
	})
	stop := func() {
		cancel()
		<-done
		st.Close()
	}
	return st, stop
}

// prWakeIndex finds the dispatcher's pr-merged/pr-closed mention comment
// on the task (the index, or -1 when none exists yet).
func prWakeIndex(comments []model.Comment, task string) int {
	for i := range comments {
		c := comments[i]
		if c.Author == "dispatcher" && c.At != nil && *c.At == "hermes" &&
			strings.Contains(c.Body, task) &&
			(strings.Contains(c.Body, "pr-merged") || strings.Contains(c.Body, "pr-closed")) {
			return i
		}
	}
	return -1
}

// prWake returns the dispatcher's pr-merged/pr-closed mention comment on the task
// (nil when none exists yet).
func prWake(comments []model.Comment, task string) *model.Comment {
	i := prWakeIndex(comments, task)
	if i < 0 {
		return nil
	}
	return &comments[i]
}

// suppressions returns the delivery-log suppression rows for one rule+task.
func suppressions(t *testing.T, st *dispatcher.State, rule, task string) []dispatcher.Delivery {
	t.Helper()
	all, err := st.ListDeliveries(context.Background(), 0)
	if err != nil {
		t.Fatalf("list deliveries: %v", err)
	}
	var out []dispatcher.Delivery
	for _, d := range all {
		if d.Rule == rule && d.Task == task && d.Status == dispatcher.Suppressed {
			out = append(out, d)
		}
	}
	return out
}

// newPrFactEnv builds the itEnv shape WITHOUT any hermes request: the
// R8/R9 gate runs under the production rate cap (one delivered push per
// agent per window), so hermes must not sit in the ready-entry (R4) idle
// pool before its claimed row exists — an R4 wake landing on hermes
// first would spend the very budget the asserted wake needs. hermes
// joins the board's roster by its first board request (the claim), which
// is also what makes it alive for the wake's target logic.
func newPrFactEnv(t *testing.T) *itEnv {
	t.Helper()
	srv := newItServer(t)
	ctx := context.Background()
	setup := api.NewRemote(srv.ts.URL, itToken, "setup")
	hermes := api.NewRemote(srv.ts.URL, itToken, "hermes")
	board, err := setup.CreateBoard(ctx, model.BoardSpec{Name: "d1"}, "setup")
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	return &itEnv{srv: srv, setup: setup, hermes: hermes, board: board}
}

// TestD_PRFactMergedWake is the R8 gate: a pr-fact transition to merged
// wakes the task's assignee; once the row is released, the same
// transition suppresses (no_assignee) — the wake has no channel left.
func TestD_PRFactMergedWake(t *testing.T) {
	e := newPrFactEnv(t)
	ctx := context.Background()
	st, stop := itDispatcher(t, e)
	defer stop()

	ts := time.Now().UTC().Add(-time.Hour) // the reported merged_at (RFC3339 on the wire)

	// --- task A: claim, set two PR artifacts, report merged (R8 fires) ----
	a, err := e.setup.CreateTask(ctx, e.board.Key, model.TaskSpec{Title: "pr merge case"}, "setup")
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	if _, err := e.setup.MoveTask(ctx, e.board.Key, a.Key, "ready", "", &a.Version, "setup"); err != nil {
		t.Fatalf("move A ready: %v", err)
	}
	if _, err := e.hermes.ClaimTask(ctx, e.board.Key, a.Key, "hermes"); err != nil {
		t.Fatalf("claim A: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}, {Kind: "pr", Ref: "8"}}
	fresh, err := e.hermes.GetTask(ctx, e.board.Key, a.Key, "")
	if err != nil {
		t.Fatalf("get A: %v", err)
	}
	if _, err := e.hermes.PatchTask(ctx, e.board.Key, a.Key,
		logic.TaskPatch{Artifacts: &arts}, &fresh.Task.Version, "hermes"); err != nil {
		t.Fatalf("patch A artifacts: %v", err)
	}
	if _, err := e.hermes.ReportPRFact(ctx, e.board.Key, a.Key,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "c0ffee1"}, "hermes"); err != nil {
		t.Fatalf("report A merged: %v", err)
	}
	waitFor(t, "R8 wake comment on A", wirePatience, func() bool {
		return prWake(e.commentsOn(t, a.Key), a.Key) != nil
	})
	wake := prWake(e.commentsOn(t, a.Key), a.Key)
	if !strings.Contains(wake.Body, "PR 7") {
		t.Fatalf("R8 wake must name the PR: %q", wake.Body)
	}
	// Layer 1 is auditable: the mention comment carries a mentioned event.
	page, err := e.setup.WaitEventsAll(ctx, 0, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	mentioned := 0
	for _, ev := range page.Items {
		if ev.Kind == model.EventMentioned && ev.Task != nil && *ev.Task == a.Key && ev.Actor == "dispatcher" {
			mentioned++
		}
	}
	if mentioned < 1 {
		t.Fatalf("R8 wake must carry a mentioned event, got %d", mentioned)
	}

	// --- release A (the assignee clears) → report pr 8 MERGED -------------
	// The row keeps its artifacts and facts; the wake has no channel left:
	// the delivery log records the no_assignee suppression, and no comment
	// is posted (the fact + the event stay on the board).
	a2, err := e.hermes.GetTask(ctx, e.board.Key, a.Key, "")
	if err != nil {
		t.Fatalf("get A (release): %v", err)
	}
	if _, err := e.hermes.Release(ctx, e.board.Key, a.Key, "back to the pool", &a2.Task.Version, "hermes"); err != nil {
		t.Fatalf("release A: %v", err)
	}
	if _, err := e.hermes.ReportPRFact(ctx, e.board.Key, a.Key,
		model.PRFactReport{PR: "8", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "c0ffee3"}, "hermes"); err != nil {
		t.Fatalf("report A pr8 merged: %v", err)
	}
	waitFor(t, "no-assignee suppression row", wirePatience, func() bool {
		for _, s := range suppressions(t, st, dispatcher.RulePRMerged, a.Key) {
			if s.Detail == "no_assignee" {
				return true
			}
		}
		return false
	})
	// ...and NO wake comment for the unassigned row (PR 8): the PR-7 wake
	// from above stays, nothing new lands.
	time.Sleep(300 * time.Millisecond) // let a (wrong) fire land before the assertion
	if i := prWakeIndex(e.commentsOn(t, a.Key), a.Key); i >= 0 {
		if strings.Contains(e.commentsOn(t, a.Key)[i].Body, "PR 8") {
			t.Fatalf("an unassigned row must not be woken: %q", e.commentsOn(t, a.Key)[i].Body)
		}
	}
}

// TestD_PRFactClosedWake is the R9 gate: a pr-fact transition to
// closed-unmerged wakes the assignee; a further transition on a row in
// an end role suppresses (row_terminal) — nothing left to attend to.
func TestD_PRFactClosedWake(t *testing.T) {
	e := newPrFactEnv(t)
	ctx := context.Background()
	st, stop := itDispatcher(t, e)
	defer stop()

	ts := time.Now().UTC().Add(-time.Hour)

	// --- task B: claim, one PR, report closed-unmerged (R9 fires) ---------
	b, err := e.setup.CreateTask(ctx, e.board.Key, model.TaskSpec{Title: "pr close case"}, "setup")
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	if _, err := e.setup.MoveTask(ctx, e.board.Key, b.Key, "ready", "", &b.Version, "setup"); err != nil {
		t.Fatalf("move B ready: %v", err)
	}
	if _, err := e.hermes.ClaimTask(ctx, e.board.Key, b.Key, "hermes"); err != nil {
		t.Fatalf("claim B: %v", err)
	}
	artsB := []model.Artifact{{Kind: "pr", Ref: "9"}}
	bf, err := e.hermes.GetTask(ctx, e.board.Key, b.Key, "")
	if err != nil {
		t.Fatalf("get B: %v", err)
	}
	if _, err := e.hermes.PatchTask(ctx, e.board.Key, b.Key,
		logic.TaskPatch{Artifacts: &artsB}, &bf.Task.Version, "hermes"); err != nil {
		t.Fatalf("patch B artifacts: %v", err)
	}
	if _, err := e.hermes.ReportPRFact(ctx, e.board.Key, b.Key,
		model.PRFactReport{PR: "9", State: model.PRStateClosed}, "hermes"); err != nil {
		t.Fatalf("report B closed: %v", err)
	}
	waitFor(t, "R9 wake comment on B", wirePatience, func() bool {
		return prWake(e.commentsOn(t, b.Key), b.Key) != nil
	})
	wake := prWake(e.commentsOn(t, b.Key), b.Key)
	if !strings.Contains(wake.Body, "PR 9") || !strings.Contains(wake.Body, "closed unmerged") {
		t.Fatalf("R9 wake must name the PR and say closed unmerged: %q", wake.Body)
	}

	// --- B to a terminal state → a further transition suppresses --------
	// The PR is closed unmerged: the assignee's done is refused by the
	// premature-done gate (M13) — the R9 wake's "close unshipped" is the
	// assignee's terminal path.
	bf2, err := e.hermes.GetTask(ctx, e.board.Key, b.Key, "")
	if err != nil {
		t.Fatalf("get B (terminal): %v", err)
	}
	if _, err := e.hermes.MoveTask(ctx, e.board.Key, b.Key, "cancelled", "unmerged-close variant", &bf2.Task.Version, "hermes"); err != nil {
		t.Fatalf("move B cancelled: %v", err)
	}
	if _, err := e.hermes.ReportPRFact(ctx, e.board.Key, b.Key,
		model.PRFactReport{PR: "9", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "c0ffee2"}, "hermes"); err != nil {
		t.Fatalf("report B merged: %v", err)
	}
	waitFor(t, "row-terminal suppression row", wirePatience, func() bool {
		for _, s := range suppressions(t, st, dispatcher.RulePRMerged, b.Key) {
			if s.Detail == "row_terminal" {
				return true
			}
		}
		return false
	})
}
