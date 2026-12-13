// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// routing_integration_test.go — the D0 gate (plan M7 §5) over the real
// wire: capability registry (PATCH /agents/{a}) + capability routing in
// R4 through a live board server, a real dispatcher process, and agents
// driven through api.Remote.
//
// Proof:
//   - two agents with disjoint capabilities get woken only for the task
//     whose labels their caps intersect (route=capability in the
//     delivery log)
//   - a label set nobody intersects falls back to plain RR over all idle
//     (route=rr) — availability over specialization
package dispatcher_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/dispatcher"
	"github.com/Greg-GB/liaisely/internal/model"
)

func TestD0_CapabilityRouting_Integration(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()

	// A third agent: pre-registered via the capability route, then made
	// alive by its own traffic (configuration is not liveness).
	opencode := api.NewRemote(e.srv.ts.URL, itToken, "opencode")
	if _, err := e.setup.PatchAgentCapabilities(ctx, "opencode", []string{"go"}, nil); err != nil {
		t.Fatalf("patch opencode caps: %v", err)
	}
	if _, err := e.setup.PatchAgentCapabilities(ctx, "hermes", []string{"verify"}, nil); err != nil {
		t.Fatalf("patch hermes caps: %v", err)
	}
	if _, err := opencode.Who(ctx); err != nil { // liveness
		t.Fatalf("opencode who: %v", err)
	}
	// R4 reads the board's roster (M11, LIA-129): opencode must have
	// touched the board to enter the target set.
	if _, err := opencode.WhoBoard(ctx, e.board.Key); err != nil {
		t.Fatalf("opencode who board: %v", err)
	}

	// Three labelled tasks: go / verify / nobody's.
	ta, err := e.setup.CreateTask(ctx, e.board.Key, model.TaskSpec{Title: "A", Labels: []string{"go"}}, "setup")
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	tb, err := e.setup.CreateTask(ctx, e.board.Key, model.TaskSpec{Title: "B", Labels: []string{"verify"}}, "setup")
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	tc, err := e.setup.CreateTask(ctx, e.board.Key, model.TaskSpec{Title: "C", Labels: []string{"rust"}}, "setup")
	if err != nil {
		t.Fatalf("create C: %v", err)
	}

	// The dispatcher (opencode, hermes, setup are all alive and idle; the sorted idle
	// list is [hermes, opencode, setup] and the RR pointer starts at 0:
	//
	//   A: candidates [opencode]        → opencode (capability, ptr 0→1)
	//   B: candidates [hermes]          → hermes   (capability, ptr 1→2)
	//   C: no intersection → all idle   → setup    (rr, ptr 2%3=2)
	//
	// The wake target is asserted per task — "only the capable agent is
	// woken" is the gate.
	statePath := filepath.Join(t.TempDir(), "dispatch.db")
	st, err := dispatcher.Open(statePath)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	cfg := dispatcher.Config{
		Board:       e.board.Key,
		Routing:     dispatcher.RouteCapability, // explicit (also the default)
		Triage:      dispatcher.TriageOff,       // this gate pins R4, not T1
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

	wake := func(tsk *model.Task, wantAgent string) {
		t.Helper()
		v := tsk.Version
		if _, err := e.setup.MoveTask(ctx, e.board.Key, tsk.Key, "ready", "", &v, "setup"); err != nil {
			t.Fatalf("move %s to ready: %v", tsk.Key, err)
		}
		waitFor(t, fmt.Sprintf("%s → %s", tsk.Key, wantAgent), 5*time.Second, func() bool {
			dcs := dispatcherComments(e.commentsOn(t, tsk.Key))
			if len(dcs) != 1 {
				return false
			}
			c := dcs[0]
			return c.At != nil && *c.At == wantAgent && strings.Contains(c.Body, "work-ready")
		})
		// Exactly one dispatcher comment, on the capable agent: nobody
		// else on this task was woken.
		dcs := dispatcherComments(e.commentsOn(t, tsk.Key))
		if len(dcs) != 1 || dcs[0].At == nil || *dcs[0].At != wantAgent {
			t.Fatalf("%s: dispatcher comments = %+v, want exactly one at %s", tsk.Key, dcs, wantAgent)
		}
	}

	wake(ta, "opencode")
	wake(tb, "hermes")
	wake(tc, "setup") // the rr fallback (route=rr)

	// Delivery log: the policy is auditable per wake. The row follows the
	// comment by one state-DB write, so converge on it the same way the
	// wake itself was converged on — a single read can race the write.
	var capRows, rrRows int
	waitFor(t, "route details in the delivery log", 5*time.Second, func() bool {
		deliveries, err := st.ListDeliveries(ctx, 0)
		if err != nil {
			t.Fatalf("list deliveries: %v", err)
		}
		capRows, rrRows = 0, 0
		for _, row := range deliveries {
			if row.Rule != dispatcher.RuleWorkReady || row.Layer != dispatcher.LayerComment || row.Status != dispatcher.Delivered {
				continue
			}
			switch {
			case strings.Contains(row.Detail, "route=capability"):
				capRows++
			case strings.Contains(row.Detail, "route=rr"):
				rrRows++
			default:
				t.Fatalf("work-ready delivery missing route detail: %+v", row)
			}
		}
		return capRows == 2 && rrRows == 1
	})
	if capRows != 2 || rrRows != 1 {
		t.Fatalf("route details: capability=%d rr=%d, want 2 and 1", capRows, rrRows)
	}
}
