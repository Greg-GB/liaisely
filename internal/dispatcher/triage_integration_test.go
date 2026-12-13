// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// triage_integration_test.go — the D1 gate (plan M7 §5) over the real
// wire: T1 triage through a live board server, a real dispatcher
// process, and agents driven through api.Remote. It proves:
//
//   - task-created → one advisory triage comment: no mention (the
//     comment carries no At, and the task's activity has no mentioned
//     event), the task row's version is unchanged
//   - a relabel → a second triage comment (ranked against the NEW
//     labels); a priority-only patch → nothing
//   - T1 composes with R4: the ready move still wakes exactly one
//     agent (triage posted no delivery row, so the rate caps are clean)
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

// triageComments filters a task's comments down to the dispatcher's T1
// advisories.
func triageComments(comments []model.Comment) []model.Comment {
	var out []model.Comment
	for _, c := range comments {
		if c.Author == "dispatcher" && strings.Contains(c.Body, "[liaisely:triage]") {
			out = append(out, c)
		}
	}
	return out
}

func TestD1_Triage_Integration(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()

	// Roster with disjoint capabilities (the D0 registry surface).
	if _, err := e.setup.PatchAgentCapabilities(ctx, "opencode", []string{"go"}, nil); err != nil {
		t.Fatalf("patch opencode caps: %v", err)
	}
	if _, err := e.setup.PatchAgentCapabilities(ctx, "hermes", []string{"verify"}, nil); err != nil {
		t.Fatalf("patch hermes caps: %v", err)
	}
	opencode := api.NewRemote(e.srv.ts.URL, itToken, "opencode")
	if _, err := opencode.Who(ctx); err != nil { // liveness
		t.Fatalf("opencode who: %v", err)
	}
	// R4 reads the board's roster (M11, LIA-129): opencode must have
	// touched the board to enter the target set.
	if _, err := opencode.WhoBoard(ctx, e.board.Key); err != nil {
		t.Fatalf("opencode who board: %v", err)
	}

	// The dispatcher, Triage explicit on (also the default).
	statePath := filepath.Join(t.TempDir(), "dispatch.db")
	st, err := dispatcher.Open(statePath)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	cfg := dispatcher.Config{
		Board:       e.board.Key,
		Triage:      dispatcher.TriageOn,
		Tick:        100 * time.Millisecond,
		WaitTimeout: 50 * time.Millisecond,
		AgentCap:    10, // out of the way
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	d := dispatcher.New(api.NewRemote(e.srv.ts.URL, itToken, dispatcher.Identity), st, cfg)
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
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

	// --- T1 on create ----------------------------------------------------
	tsk, err := e.setup.CreateTask(ctx, e.board.Key,
		model.TaskSpec{Title: "Triage me", Labels: []string{"verify"}}, "setup")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	version := tsk.Version
	waitFor(t, "triage comment on create", wirePatience, func() bool {
		return len(triageComments(e.commentsOn(t, tsk.Key))) == 1
	})
	tc := triageComments(e.commentsOn(t, tsk.Key))[0]
	if tc.At != nil {
		t.Fatalf("triage comment carries a mention (@%s) — it must be advisory only", *tc.At)
	}
	// Ranked against the roster: hermes (verify) first; opencode and
	// setup carry no matching cap.
	want := "[liaisely:triage] " + tsk.Key + ": suggested assignees (advisory, not an assignment): " +
		"1) hermes (caps: verify) · no capability match: opencode, setup"
	if tc.Body != want {
		t.Fatalf("triage body = %q, want %q", tc.Body, want)
	}
	// No mention event on the task's activity; the task row version is
	// unchanged (AddComment touches no task column).
	state, err := e.setup.GetTask(ctx, e.board.Key, tsk.Key, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if state.Task.Version != version {
		t.Fatalf("task version changed by triage: %d → %d", version, state.Task.Version)
	}
	for _, ev := range state.Activity {
		if ev.Kind == model.EventMentioned {
			t.Fatalf("triage produced a mentioned event: %+v", ev)
		}
	}

	// --- T1 on relabel ---------------------------------------------------
	newLabels := []string{"go", "verify"}
	v := tsk.Version
	patched, err := e.setup.PatchTask(ctx, e.board.Key, tsk.Key,
		logic.TaskPatch{Labels: &newLabels}, &v, "setup")
	if err != nil {
		t.Fatalf("relabel: %v", err)
	}
	v = patched.Version // the relabel bumps the version
	waitFor(t, "triage comment on relabel", wirePatience, func() bool {
		return len(triageComments(e.commentsOn(t, tsk.Key))) == 2
	})
	// Now hermes and opencode tie (1 each); the read-only RR pointer is
	// 0, so name order decides: hermes first. (Comment listing is
	// newest-first, so assert on the set of bodies, not an index.)
	want2 := "[liaisely:triage] " + tsk.Key + ": suggested assignees (advisory, not an assignment): " +
		"1) hermes (caps: verify) 2) opencode (caps: go) · no capability match: setup"
	tcs := triageComments(e.commentsOn(t, tsk.Key))
	seen := map[string]bool{}
	for _, c := range tcs {
		seen[c.Body] = true
	}
	if !seen[want] || !seen[want2] {
		t.Fatalf("triage bodies = %v, want both %q and %q", seen, want, want2)
	}

	// A priority-only patch must not re-triage.
	prio := 1
	patched, err = e.setup.PatchTask(ctx, e.board.Key, tsk.Key,
		logic.TaskPatch{Priority: &prio}, &v, "setup")
	if err != nil {
		t.Fatalf("priority patch: %v", err)
	}
	v = patched.Version
	time.Sleep(300 * time.Millisecond) // let a (wrong) fire settle
	if got := len(triageComments(e.commentsOn(t, tsk.Key))); got != 2 {
		t.Fatalf("triage comments = %d, want 2 (a priority patch is not a relabel)", got)
	}

	// --- composition with R4 ---------------------------------------------
	// The ready move still wakes exactly one agent; capability routing
	// picks hermes (verify ∈ labels) — triage advised, routing ensured.
	if _, err := e.setup.MoveTask(ctx, e.board.Key, tsk.Key, "ready", "", &v, "setup"); err != nil {
		t.Fatalf("move to ready: %v", err)
	}
	waitFor(t, "R4 wake after triage", wirePatience, func() bool {
		for _, c := range e.commentsOn(t, tsk.Key) {
			if c.Author == "dispatcher" && c.At != nil && strings.Contains(c.Body, "work-ready") {
				return *c.At == "hermes"
			}
		}
		return false
	})
	// Exactly two dispatcher comments total: the two triage advisories
	// (no At) and one wake (At set). The delivery log carries the wake
	// and nothing from triage.
	all := e.commentsOn(t, tsk.Key)
	var mentions, triages int
	for _, c := range all {
		if c.Author != "dispatcher" {
			continue
		}
		if c.At != nil {
			mentions++
		} else if strings.Contains(c.Body, "[liaisely:triage]") {
			triages++
		}
	}
	if mentions != 1 || triages != 2 {
		t.Fatalf("dispatcher comments: %d mention(s) + %d triage(s), want 1 + 2", mentions, triages)
	}
	// The delivery log carries the wake and nothing from triage. The row
	// follows the comment by one state-DB write, so converge on it the
	// same way the wake itself was converged on — a single read can race
	// the write.
	var workReady, triageRows int
	waitFor(t, "work-ready delivery row", 5*time.Second, func() bool {
		deliveries, err := st.ListDeliveries(ctx, 0)
		if err != nil {
			t.Fatalf("list deliveries: %v", err)
		}
		workReady, triageRows = 0, 0
		for _, row := range deliveries {
			switch {
			case row.Rule == dispatcher.RuleTriage:
				triageRows++
			case row.Rule == dispatcher.RuleWorkReady && row.Status == dispatcher.Delivered:
				workReady++
			}
		}
		return workReady == 1 && triageRows == 0
	})
	if triageRows != 0 {
		t.Fatalf("triage posted %d delivery row(s) — advisory must not touch the caps", triageRows)
	}
	if workReady != 1 {
		t.Fatalf("work-ready delivered rows = %d, want 1 (the R4 wake must survive triage)", workReady)
	}
}
