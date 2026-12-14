// SPDX-License-Identifier: AGPL-3.0-only

// gate_test.go — the pre-end command gate fixtures (M12, LIA-142,
// docs/engine-law.md §10).
//
// Fixtures 1–3, 5–10, 12 drive the gate through the injectable seam
// (a fake runner: deterministic pass/fail/timeout, no sleeps, no real
// children for the logic fixtures). Fixtures 4, 11, 13 use the real
// runner (exec error, the environment law, the no-shell law).
package logic

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// gateOnDone returns W1Default with the given gate on the primary end
// ("done").
func gateOnDone(g *model.GateConf) model.Workflow {
	wf := model.W1Default
	wf.Statuses = append([]model.Status(nil), wf.Statuses...)
	for i := range wf.Statuses {
		if wf.Statuses[i].Key == "done" {
			wf.Statuses[i].Gate = g
		}
	}
	return wf
}

// fakeGate is the deterministic runner seam: records every call and
// returns the scripted outcome.
type fakeGate struct {
	calls []fakeGateCall
	next  gateRun
}

type fakeGateCall struct {
	Board, TaskKey, Target, Actor, Note string
	Gate                                *model.GateConf
}

func (f *fakeGate) run(ctx context.Context, board, taskKey, target, actor, note string, g *model.GateConf) gateRun {
	f.calls = append(f.calls, fakeGateCall{board, taskKey, target, actor, note, g})
	r := f.next
	if r.Status == "" {
		z := 0
		r = gateRun{Status: "pass", ExitCode: &z, Duration: time.Millisecond, RunAt: time.Now().UTC()}
	}
	return r
}

// installFake swaps the core's runner for the fake.
func (e *env) installFake(t *testing.T, f *fakeGate) {
	t.Helper()
	e.core.SetGateRunner(f.run)
}

// gateEvent finds a gate-run event for task in evs (nil when absent).
func gateEvent(evs []model.Event, task string) *model.Event {
	for i := range evs {
		if evs[i].Kind == model.EventGateRun && evs[i].Task != nil && *evs[i].Task == task {
			return &evs[i]
		}
	}
	return nil
}

// gateEventData is the parsed data of a gate-run event (fails the test
// on a shape mismatch).
func gateRunData(t *testing.T, ev *model.Event) map[string]any {
	t.Helper()
	d, err := decodeEventData(t, ev)
	if err != nil {
		t.Fatalf("gate-run data: %v", err)
	}
	return d
}

// decodeEventData renders the event's JSON-encoded data into a map (the
// store hands back the encoded string; the face layer decodes it the
// same way).
func decodeEventData(t *testing.T, ev *model.Event) (map[string]any, error) {
	t.Helper()
	switch v := ev.Data.(type) {
	case map[string]any:
		return v, nil
	case string:
		var m map[string]any
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			return nil, err
		}
		return m, nil
	default:
		return nil, fmt.Errorf("event data not an object: %#v", ev.Data)
	}
}

// gateArtifact is the task's kind-gate artifact (nil when absent).
func gateArtifact(arts []model.Artifact) *model.Artifact {
	for i := range arts {
		if arts[i].Kind == model.ArtifactKindGate {
			return &arts[i]
		}
	}
	return nil
}

// §10.1 — a gate whose child exits 0 admits the move into the gated
// status, on every entry path (done, raw move, approve). The gate-run
// (pass) event precedes the task-moved event, and the pass lands on the
// task as its kind-gate artifact (ref = the run's RFC3339 timestamp).
func TestGatePassPermitsMove(t *testing.T) {
	for _, path := range []string{"done", "move", "approve"} {
		t.Run(path, func(t *testing.T) {
			f := &fakeGate{next: gateRun{Status: "pass", ExitCode: ptrInt(0), Duration: 5 * time.Millisecond, RunAt: time.Date(2026, 1, 1, 12, 0, 5, 0, time.UTC)}}
			e := newEnv(t, gateOnDone(&model.GateConf{Cmd: "/opt/checks/gate.sh"}))
			e.installFake(t, f)
			key := e.add(t, "gated", nil).Key
			seq0 := e.lastSeq(t)

			switch path {
			case "done":
				e.move(t, key, "ready", "", "alice")
				e.done(t, key, "shipped", "alice")
			case "move":
				e.move(t, key, "ready", "", "alice")
				e.move(t, key, "done", "shipped", "alice")
			case "approve":
				e.move(t, key, "ready", "", "alice")
				e.move(t, key, "in_progress", "", "alice")
				rv := "carol"
				qualifyReviewer(t, e, rv) // LIA-441: the qualification law
				v := e.task(t, key).Version
				if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Reviewer: &rv}, &v, "alice"); err != nil {
					t.Fatalf("set reviewer: %v", err)
				}
				e.move(t, key, "review", "", "alice")
				if _, err := e.core.Approve(e.ctx(), e.board, key, "looks right", nil, "carol"); err != nil {
					t.Fatalf("approve: %v", err)
				}
			}

			got := e.task(t, key)
			if got.Status != "done" {
				t.Fatalf("move must land in done: %+v", got)
			}
			if len(f.calls) != 1 {
				t.Fatalf("gate must run exactly once, got %d calls", len(f.calls))
			}
			call := f.calls[0]
			if call.Board != e.board || call.TaskKey != key || call.Target != "done" {
				t.Fatalf("runner context wrong: %+v", call)
			}
			// The gate-run (pass) event precedes the move event (the
			// approve path's move event is "approved").
			evs := e.events(t, seq0)
			wantKind := model.EventTaskMoved
			if path == "approve" {
				wantKind = model.EventApproved
			}
			gi, mi := -1, -1
			for i := range evs {
				if evs[i].Kind == model.EventGateRun && evs[i].Task != nil && *evs[i].Task == key {
					gi = i
				}
				if evs[i].Kind == wantKind && evs[i].Task != nil && *evs[i].Task == key {
					mi = i
				}
			}
			if gi < 0 || mi < 0 || gi > mi {
				t.Fatalf("gate-run (pass) must precede task-moved: %+v", evs)
			}
			d := gateRunData(t, &evs[gi])
			if d["status"] != "pass" || d["exit_code"] != float64(0) {
				t.Fatalf("pass event data: %v", d)
			}
			// The pass artifact: kind gate, ref the run's RFC3339 timestamp.
			art := gateArtifact(got.Artifacts)
			if art == nil {
				t.Fatalf("no kind-gate artifact on the task: %+v", got.Artifacts)
			}
			if _, err := time.Parse(time.RFC3339Nano, art.Ref); err != nil {
				t.Fatalf("artifact ref not RFC3339: %q", art.Ref)
			}
		})
	}
}

func ptrInt(i int) *int { return &i }

// §10.2 — a gate whose child exits non-zero refuses the move: GATE_FAILED
// with the check's failure reason (the stderr excerpt) in the error, the
// task untouched (status, version, artifacts), and the run recorded as a
// gate-run event (status fail).
func TestGateRefusalFail(t *testing.T) {
	e := newEnv(t, gateOnDone(&model.GateConf{Cmd: "/opt/checks/gate.sh"}))
	f := &fakeGate{next: gateRun{
		Status: "fail", ExitCode: ptrInt(1), Duration: 12 * time.Millisecond,
		StderrEx: "2 failed: TestGatePassPermitsMove", RunAt: time.Now().UTC(),
	}}
	e.installFake(t, f)
	key := e.add(t, "gated", nil).Key
	e.move(t, key, "ready", "", "alice")
	before := e.task(t, key)
	seq0 := e.lastSeq(t)

	code := e.mustMove(t, key, "done", "shipped", "alice")
	if code != model.CodeGateFailed {
		t.Fatalf("code = %s, want GATE_FAILED", code)
	}
	// The task is untouched.
	got := e.task(t, key)
	if got.Status != before.Status || got.Version != before.Version || len(got.Artifacts) != 0 {
		t.Fatalf("refused move must leave the task untouched: %+v", got)
	}
	// The run is recorded (every gate run leaves an event).
	ev := gateEvent(e.events(t, seq0), key)
	if ev == nil {
		t.Fatal("no gate-run event recorded for the refusal")
	}
	d := gateRunData(t, ev)
	if d["status"] != "fail" || d["exit_code"] != float64(1) {
		t.Fatalf("fail event data: %v", d)
	}
	if !strings.Contains(d["stderr_excerpt"].(string), "TestGatePassPermitsMove") {
		t.Fatalf("stderr excerpt missing the failure reason: %v", d)
	}
	// The refusal detail carries the reason too.
	_, err := e.core.MoveTask(e.ctx(), e.board, key, "done", "shipped", nil, "alice")
	if e.code(t, err) != model.CodeGateFailed {
		t.Fatalf("code = %s, want GATE_FAILED", e.code(t, err))
	}
	if !strings.Contains(err.Error(), "TestGatePassPermitsMove") {
		t.Fatalf("refusal detail must carry the stderr excerpt: %v", err)
	}
}

// §6 fail-closed recording: when recording the refusal itself fails
// (store error), the move returns that store error — the engine never
// swallows a record failure. Poisoned runner: the gate runs, the db is
// closed before it returns, and the refusal-record transaction cannot
// land.
func TestGateRefusalRecordError(t *testing.T) {
	e := newEnv(t, gateOnDone(&model.GateConf{Cmd: "/opt/checks/gate.sh"}))
	e.core.SetGateRunner(func(ctx context.Context, board, taskKey, target, actor, note string, g *model.GateConf) gateRun {
		if err := e.core.db.Close(); err != nil {
			t.Errorf("poison the store: %v", err)
		}
		return gateRun{Status: "fail", ExitCode: ptrInt(1), Duration: time.Millisecond, RunAt: time.Now().UTC()}
	})
	key := e.add(t, "gated", nil).Key
	e.move(t, key, "ready", "", "alice")
	if _, err := e.core.MoveTask(e.ctx(), e.board, key, "done", "shipped", nil, "alice"); err == nil {
		t.Fatal("move into a gated status on a dead store must error")
	}
}

// §10.3 — a gate whose child outlives timeout_s: GATE_FAILED (timeout),
// the child killed at the bound (no orphans — the run ends at the bound,
// not at the child's lifetime), the event carrying status: timeout.
// Real runner (the kill is stdlib CommandContext behavior, pinned here
// against a real child).
func TestGateTimeoutKillsChild(t *testing.T) {
	if testing.Short() {
		t.Skip("real child")
	}
	e := newEnv(t, gateOnDone(&model.GateConf{Cmd: "/bin/sleep", Argv: []string{"30"}, TimeoutS: 1}))
	key := e.add(t, "gated", nil).Key
	e.move(t, key, "ready", "", "alice")
	seq0 := e.lastSeq(t)

	start := time.Now()
	code := e.mustMove(t, key, "done", "shipped", "alice")
	elapsed := time.Since(start)
	if code != model.CodeGateFailed {
		t.Fatalf("code = %s, want GATE_FAILED", code)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("the child was not killed at the bound (elapsed %s)", elapsed)
	}
	ev := gateEvent(e.events(t, seq0), key)
	if ev == nil {
		t.Fatal("no gate-run event recorded for the timeout")
	}
	if d := gateRunData(t, ev); d["status"] != "timeout" {
		t.Fatalf("event status = %v, want timeout", d["status"])
	}
	if got := e.task(t, key); got.Status != "ready" {
		t.Fatalf("task must not move on timeout: %+v", got)
	}
}

// §10.4 — a gate whose file does not exist (or cannot run) refuses with
// "could not run" — fail-closed: a brake that cannot run is not green.
// Real runner (the exec error path is stdlib behavior, pinned here).
func TestGateExecErrorCannotRun(t *testing.T) {
	e := newEnv(t, gateOnDone(&model.GateConf{Cmd: "/nonexistent/gate-binary"}))
	key := e.add(t, "gated", nil).Key
	e.move(t, key, "ready", "", "alice")
	seq0 := e.lastSeq(t)

	code := e.mustMove(t, key, "done", "shipped", "alice")
	if code != model.CodeGateFailed {
		t.Fatalf("code = %s, want GATE_FAILED", code)
	}
	ev := gateEvent(e.events(t, seq0), key)
	if ev == nil {
		t.Fatal("no gate-run event recorded for the exec error")
	}
	d := gateRunData(t, ev)
	if d["status"] != "error" {
		t.Fatalf("event status = %v, want error", d["status"])
	}
	if _, ok := d["exit_code"]; ok {
		t.Fatalf("no exit_code when the process never ran: %v", d)
	}
	if !strings.Contains(errString(t, e, key), "could not run") {
		t.Fatalf("refusal must name the cause class")
	}
}

// errString re-runs the refused move and returns the error string (the
// first attempt's error is consumed by mustMove).
func errString(t *testing.T, e *env, key string) string {
	t.Helper()
	_, err := e.core.MoveTask(e.ctx(), e.board, key, "done", "shipped", nil, "alice")
	if err == nil {
		t.Fatal("expected a refusal")
	}
	return err.Error()
}

// §10.5 — the caller-class law at the engine level: the gate field is
// operator-class-only. An agent-class add, change, or clear is refused
// FORBIDDEN before any write (no event, the workflow unchanged); an
// operator-class edit lands with the gate_changed payload; an agent-class
// edit of a NON-gate field is unaffected.
func TestGateLawAgentClass(t *testing.T) {
	e := newEnv(t, model.W1Default)
	g := &model.GateConf{Cmd: "/opt/checks/gate.sh"}

	// Agent-class ADD: refused, no trace.
	seq0 := e.lastSeq(t)
	_, err := e.core.SetWorkflow(e.ctx(), e.board, gateOnDone(g), "agent-x", model.CallerAgent)
	if e.code(t, err) != model.CodeForbidden {
		t.Fatalf("agent-class gate add: code = %s, want FORBIDDEN", e.code(t, err))
	}
	if evs := e.events(t, seq0); len(evs) != 0 {
		t.Fatalf("a refused gate edit must write no event: %+v", evs)
	}
	if b, _ := e.core.GetBoard(e.ctx(), e.board); statusGate(b.Workflow, "done") != nil {
		t.Fatalf("refused add must not change the workflow")
	}

	// Operator-class ADD: lands, gate_changed {status, from:null, to:gate}.
	seq0 = e.lastSeq(t)
	if _, err := e.core.SetWorkflow(e.ctx(), e.board, gateOnDone(g), "op", model.CallerOperator); err != nil {
		t.Fatalf("operator-class gate add: %v", err)
	}
	evs := e.events(t, seq0)
	ev := findEvent(evs, model.EventWorkflowSet)
	if ev == nil {
		t.Fatal("no workflow-set event for the operator add")
	}
	d, err := decodeEventData(t, ev)
	if err != nil {
		t.Fatalf("workflow-set data: %v", err)
	}
	gc, _ := d["gate_changed"].([]any)
	if len(gc) != 1 {
		t.Fatalf("gate_changed must carry one entry: %v", d)
	}
	entry, _ := gc[0].(map[string]any)
	if entry["status"] != "done" || entry["from"] != nil || entry["to"] == nil {
		t.Fatalf("gate_changed add entry wrong: %v", entry)
	}

	// Agent-class CHANGE: refused.
	_, err = e.core.SetWorkflow(e.ctx(), e.board, gateOnDone(&model.GateConf{Cmd: "/opt/checks/other.sh"}), "agent-x", model.CallerAgent)
	if e.code(t, err) != model.CodeForbidden {
		t.Fatalf("agent-class gate change: code = %s, want FORBIDDEN", e.code(t, err))
	}

	// Agent-class CLEAR: refused.
	_, err = e.core.SetWorkflow(e.ctx(), e.board, model.W1Default, "agent-x", model.CallerAgent)
	if e.code(t, err) != model.CodeForbidden {
		t.Fatalf("agent-class gate clear: code = %s, want FORBIDDEN", e.code(t, err))
	}

	// Agent-class NON-gate edit: unaffected — the gate is PRESERVED,
	// only a label changes, so there is no gate difference.
	seq0 = e.lastSeq(t)
	cur, err := e.core.GetBoard(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	relaxed := *cur.Workflow
	relaxed.Statuses = append([]model.Status(nil), relaxed.Statuses...)
	relaxed.Statuses[1].Label = "Ready (relaxed)"
	if _, err := e.core.SetWorkflow(e.ctx(), e.board, relaxed, "agent-x", model.CallerAgent); err != nil {
		t.Fatalf("agent-class non-gate edit must be allowed: %v", err)
	}
	evs = e.events(t, seq0)
	ev = findEvent(evs, model.EventWorkflowSet)
	if ev != nil {
		if d, derr := decodeEventData(t, ev); derr == nil && d["gate_changed"] != nil {
			t.Fatalf("non-gate edit must carry no gate_changed: %v", d)
		}
	}
}

// The auto-merge proof mode is operator-only too (M13, LIA-368): the
// proof the merge gate requires is a gate decision — an agent-class
// edit that changes it is refused with no trace, the operator-class
// lands, and a non-proof edit preserves the proof.
func TestAutoMergeProofLawAgentClass(t *testing.T) {
	e := newEnv(t, model.W1Default)

	proofWf := model.W1Default
	proofWf.Statuses = append([]model.Status(nil), proofWf.Statuses...)
	proofWf.AutoMerge = model.AutoMergeConf{Proof: model.AutoMergeProofRelaxed}

	// Agent-class SET: refused, no trace.
	seq0 := e.lastSeq(t)
	_, err := e.core.SetWorkflow(e.ctx(), e.board, proofWf, "agent-x", model.CallerAgent)
	if e.code(t, err) != model.CodeForbidden {
		t.Fatalf("agent-class proof set: code = %s, want FORBIDDEN", e.code(t, err))
	}
	if evs := e.events(t, seq0); len(evs) != 0 {
		t.Fatalf("a refused proof edit must write no event: %+v", evs)
	}
	if b, _ := e.core.GetBoard(e.ctx(), e.board); b.Workflow.AutoMerge.Proof != "" {
		t.Fatalf("refused set must not change the workflow: %+v", b.Workflow.AutoMerge)
	}

	// Operator-class SET: lands.
	seq0 = e.lastSeq(t)
	if _, err := e.core.SetWorkflow(e.ctx(), e.board, proofWf, "op", model.CallerOperator); err != nil {
		t.Fatalf("operator-class proof set: %v", err)
	}
	ev := findEvent(e.events(t, seq0), model.EventWorkflowSet)
	if ev == nil {
		t.Fatal("no workflow-set event for the operator set")
	}
	if b, _ := e.core.GetBoard(e.ctx(), e.board); b.Workflow.AutoMerge.Proof != model.AutoMergeProofRelaxed {
		t.Fatalf("operator set must land: %+v", b.Workflow.AutoMerge)
	}

	// Agent-class CHANGE: refused (relaxed back to absent).
	plain := model.W1Default
	plain.Statuses = append([]model.Status(nil), plain.Statuses...)
	_, err = e.core.SetWorkflow(e.ctx(), e.board, plain, "agent-x", model.CallerAgent)
	if e.code(t, err) != model.CodeForbidden {
		t.Fatalf("agent-class proof change: code = %s, want FORBIDDEN", e.code(t, err))
	}

	// Agent-class non-proof edit: allowed — the proof is PRESERVED.
	cur, err := e.core.GetBoard(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	keep := *cur.Workflow
	keep.Statuses = append([]model.Status(nil), keep.Statuses...)
	keep.Statuses[1].Label = "Ready (renamed)"
	if _, err := e.core.SetWorkflow(e.ctx(), e.board, keep, "agent-x", model.CallerAgent); err != nil {
		t.Fatalf("agent-class non-proof edit must be allowed: %v", err)
	}
	if b, _ := e.core.GetBoard(e.ctx(), e.board); b.Workflow.AutoMerge.Proof != model.AutoMergeProofRelaxed {
		t.Fatalf("non-proof edit must preserve the proof: %+v", b.Workflow.AutoMerge)
	}
}

// The per-board posture is operator-only too (LIA-968): the board's
// auto_merge.enabled is a gate decision — an agent-class edit that
// changes it is refused with no trace, the operator-class lands, and
// a non-posture edit preserves it. The core read (AutoMergeBoardOff)
// is true only on an explicit false — absent and true inherit.
func TestAutoMergeBoardOffLawAgentClass(t *testing.T) {
	e := newEnv(t, model.W1Default)

	// Core read: absent = inherit.
	if got, err := e.core.AutoMergeBoardOff(e.ctx(), e.board); err != nil || got {
		t.Fatalf("absent posture: (%v, %v), want (false, nil)", got, err)
	}

	off := false
	offWf := model.W1Default
	offWf.Statuses = append([]model.Status(nil), offWf.Statuses...)
	offWf.AutoMerge = model.AutoMergeConf{Enabled: &off}

	// Agent-class SET: refused, no trace.
	seq0 := e.lastSeq(t)
	_, err := e.core.SetWorkflow(e.ctx(), e.board, offWf, "agent-x", model.CallerAgent)
	if e.code(t, err) != model.CodeForbidden {
		t.Fatalf("agent-class posture set: code = %s, want FORBIDDEN", e.code(t, err))
	}
	if evs := e.events(t, seq0); len(evs) != 0 {
		t.Fatalf("a refused posture edit must write no event: %+v", evs)
	}
	if got, _ := e.core.AutoMergeBoardOff(e.ctx(), e.board); got {
		t.Fatal("a refused set must not change the posture")
	}

	// Operator-class SET: lands.
	if _, err := e.core.SetWorkflow(e.ctx(), e.board, offWf, "op", model.CallerOperator); err != nil {
		t.Fatalf("operator-class posture set: %v", err)
	}
	if got, err := e.core.AutoMergeBoardOff(e.ctx(), e.board); err != nil || !got {
		t.Fatalf("operator set: (%v, %v), want (true, nil)", got, err)
	}

	// Agent-class CHANGE (clearing the posture): refused.
	plain := model.W1Default
	plain.Statuses = append([]model.Status(nil), plain.Statuses...)
	if _, err := e.core.SetWorkflow(e.ctx(), e.board, plain, "agent-x", model.CallerAgent); e.code(t, err) != model.CodeForbidden {
		t.Fatalf("agent-class posture change: code = %s, want FORBIDDEN", e.code(t, err))
	}

	// Agent-class non-posture edit: allowed — the posture is PRESERVED.
	cur, err := e.core.GetBoard(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	keep := *cur.Workflow
	keep.Statuses = append([]model.Status(nil), keep.Statuses...)
	keep.Statuses[1].Label = "Ready (renamed)"
	if _, err := e.core.SetWorkflow(e.ctx(), e.board, keep, "agent-x", model.CallerAgent); err != nil {
		t.Fatalf("agent-class non-posture edit must be allowed: %v", err)
	}
	if got, _ := e.core.AutoMergeBoardOff(e.ctx(), e.board); !got {
		t.Fatal("non-posture edit must preserve the posture")
	}
}

// statusGate is the gate declaration of the named status (nil when the
// status has none or the board has no such status).
func statusGate(wf *model.Workflow, key string) *model.GateConf {
	st, ok := wf.Status(key)
	if !ok {
		return nil
	}
	return st.Gate
}

// findEvent returns the first event of kind in evs (nil when absent).
func findEvent(evs []model.Event, kind model.EventKind) *model.Event {
	for i := range evs {
		if evs[i].Kind == kind {
			return &evs[i]
		}
	}
	return nil
}

// §10.6 — the reviewer's approval into a gated end respects the gate:
// a failing gate leaves the task in review (GATE_FAILED); a passing gate
// lands it in done.
func TestGateApprovePath(t *testing.T) {
	e := newEnv(t, gateOnDone(&model.GateConf{Cmd: "/opt/checks/gate.sh"}))
	f := &fakeGate{next: gateRun{Status: "fail", ExitCode: ptrInt(2), Duration: time.Millisecond,
		StderrEx: "lint red", RunAt: time.Now().UTC()}}
	e.installFake(t, f)
	key := e.add(t, "gated", nil).Key
	e.move(t, key, "ready", "", "alice")
	e.move(t, key, "in_progress", "", "alice")
	rv := "carol"
	qualifyReviewer(t, e, rv) // LIA-441: the qualification law
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Reviewer: &rv}, &v, "alice"); err != nil {
		t.Fatalf("set reviewer: %v", err)
	}
	e.move(t, key, "review", "", "alice")
	seq0 := e.lastSeq(t)

	// Failing gate: approval refused, the task stays in review.
	_, err := e.core.Approve(e.ctx(), e.board, key, "looks right", nil, "carol")
	if e.code(t, err) != model.CodeGateFailed {
		t.Fatalf("approve under a failing gate: code = %s, want GATE_FAILED", e.code(t, err))
	}
	if got := e.task(t, key); got.Status != "review" {
		t.Fatalf("a gate refusal must leave the task in review: %+v", got)
	}
	if ev := gateEvent(e.events(t, seq0), key); ev == nil {
		t.Fatal("no gate-run event for the refused approval")
	}

	// Passing gate: approval lands.
	f.next = gateRun{Status: "pass", ExitCode: ptrInt(0), Duration: time.Millisecond, RunAt: time.Now().UTC()}
	if _, err := e.core.Approve(e.ctx(), e.board, key, "looks right", nil, "carol"); err != nil {
		t.Fatalf("approve under a passing gate: %v", err)
	}
	if got := e.task(t, key); got.Status != "done" {
		t.Fatalf("passing approval must land in done: %+v", got)
	}
}

// §10.7 — the workflow-set event's gate_changed payload: an add carries
// {from:null, to:gate}; a clear carries {from:gate, to:null} — full
// GateConf on both sides, the null side on add/remove.
func TestGateWorkflowEditEvents(t *testing.T) {
	e := newEnv(t, model.W1Default)
	g := &model.GateConf{Cmd: "/opt/checks/gate.sh", Argv: []string{"--strict"}}

	if _, err := e.core.SetWorkflow(e.ctx(), e.board, gateOnDone(g), "op", model.CallerOperator); err != nil {
		t.Fatalf("add gate: %v", err)
	}
	addEv := lastWorkflowSet(t, e)
	d := gateChanged(t, addEv)
	entry := d[0].(map[string]any)
	to, _ := jsonValue(entry["to"])
	if entry["from"] != nil || to["cmd"] != "/opt/checks/gate.sh" {
		t.Fatalf("add entry wrong: %v", entry)
	}

	if _, err := e.core.SetWorkflow(e.ctx(), e.board, model.W1Default, "op", model.CallerOperator); err != nil {
		t.Fatalf("clear gate: %v", err)
	}
	clearEv := lastWorkflowSet(t, e)
	d = gateChanged(t, clearEv)
	entry = d[0].(map[string]any)
	from, _ := jsonValue(entry["from"])
	if entry["to"] != nil || from["cmd"] != "/opt/checks/gate.sh" {
		t.Fatalf("clear entry wrong: %v", entry)
	}
}

// lastWorkflowSet is the board's most recent workflow-set event.
func lastWorkflowSet(t *testing.T, e *env) *model.Event {
	t.Helper()
	evs := e.events(t, 0)
	var last *model.Event
	for i := range evs {
		if evs[i].Kind == model.EventWorkflowSet {
			last = &evs[i]
		}
	}
	if last == nil {
		t.Fatal("no workflow-set event found")
	}
	return last
}

// gateChanged is the event's gate_changed array (fails on a shape
// mismatch or an empty payload).
func gateChanged(t *testing.T, ev *model.Event) []any {
	t.Helper()
	d, err := decodeEventData(t, ev)
	if err != nil {
		t.Fatalf("workflow-set data: %v", err)
	}
	gc, ok := d["gate_changed"].([]any)
	if !ok || len(gc) == 0 {
		t.Fatalf("gate_changed missing or empty: %v", d)
	}
	return gc
}

// jsonValue renders the (re-decoded) JSON value into a map view for the
// assertion: GateConf round-trips through the event data as an object.
func jsonValue(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}

// §10.8 — TOCTOU: the gate ran under the workflow's gate declaration; a
// workflow edit in between (before the move's transaction) is a CONFLICT
// ("workflow changed during gate evaluation; retry the move") — the pass
// does not transfer to a different law.
func TestGateTOCTOU(t *testing.T) {
	g1 := &model.GateConf{Cmd: "/opt/checks/gate.sh"}
	g2 := &model.GateConf{Cmd: "/opt/checks/changed.sh"}
	e := newEnv(t, gateOnDone(g1))
	f := &fakeGate{next: gateRun{Status: "pass", ExitCode: ptrInt(0), Duration: time.Millisecond, RunAt: time.Now().UTC()}}
	e.core.SetGateRunner(func(ctx context.Context, board, taskKey, target, actor, note string, g *model.GateConf) gateRun {
		// The workflow changes while the gate runs (operator class —
		// legal for the operator; the race is the point).
		if _, err := e.core.SetWorkflow(ctx, board, gateOnDone(g2), "op", model.CallerOperator); err != nil {
			t.Errorf("workflow edit inside the gate run: %v", err)
		}
		return f.run(ctx, board, taskKey, target, actor, note, g)
	})
	key := e.add(t, "gated", nil).Key
	e.move(t, key, "ready", "", "alice")

	_, err := e.core.MoveTask(e.ctx(), e.board, key, "done", "shipped", nil, "alice")
	ce, ok := model.As(err)
	if !ok {
		t.Fatalf("non-canonical error: %v", err)
	}
	if ce.Code != model.CodeConflict {
		t.Fatalf("code = %s, want CONFLICT", ce.Code)
	}
	if !strings.Contains(ce.Message, "workflow changed during gate evaluation") {
		t.Fatalf("detail = %q", ce.Message)
	}
	if got := e.task(t, key); got.Status != "ready" {
		t.Fatalf("TOCTOU must not move the task: %+v", got)
	}
	// A retry under the new law passes (the repetition rule, §10.10, in
	// its TOCTOU form).
	f2 := &fakeGate{next: gateRun{Status: "pass", ExitCode: ptrInt(0), Duration: time.Millisecond, RunAt: time.Now().UTC()}}
	e.installFake(t, f2)
	e.done(t, key, "shipped", "alice")
	if got := e.task(t, key); got.Status != "done" {
		t.Fatalf("retry under the new law must land: %+v", got)
	}
}

// §10.9 — the rollup guard: every child terminal, the parent unowned,
// and the end status gated: the reflex must NOT end the parent — a
// rollup-ready with reason "gated" lands on the parent instead, and the
// owner ends it through the gated move path.
func TestGateRollupGuard(t *testing.T) {
	e := newEnv(t, gateOnDone(&model.GateConf{Cmd: "/opt/checks/gate.sh"}))
	f := &fakeGate{next: gateRun{Status: "pass", ExitCode: ptrInt(0), Duration: time.Millisecond, RunAt: time.Now().UTC()}}
	e.installFake(t, f)
	parent := e.add(t, "parent", nil).Key
	child := e.add(t, "child", func(s *model.TaskSpec) { s.Parent = parent }).Key
	e.move(t, parent, "ready", "", "alice")
	seq0 := e.lastSeq(t)

	e.finish(t, child, "bob")

	if got := e.task(t, parent); got.Status != "ready" {
		t.Fatalf("a gated end must not roll the parent up: %+v", got)
	}
	evs := e.events(t, seq0)
	var found bool
	for _, ev := range evs {
		if ev.Kind == model.EventRollupReady && ev.Actor == "board" {
			if d, ok := ev.Data.(map[string]any); ok && d["reason"] == "gated" && d["child"] == child {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no rollup-ready (gated) event: %+v", evs)
	}
	// The owner ends it through the gated move path (the gate passes).
	e.done(t, parent, "owner sign-off", "alice")
	if got := e.task(t, parent); got.Status != "done" {
		t.Fatalf("the owner must be able to end it through the gate: %+v", got)
	}
}

// §10.10 — the repetition rule: a refusal does not latch. The first
// close fails the gate (GATE_FAILED); the second passes and lands. Both
// runs are in the log (fail, then pass).
func TestGateRepetitionRule(t *testing.T) {
	e := newEnv(t, gateOnDone(&model.GateConf{Cmd: "/opt/checks/gate.sh"}))
	f := &fakeGate{next: gateRun{Status: "fail", ExitCode: ptrInt(1), Duration: time.Millisecond,
		StderrEx: "first run red", RunAt: time.Now().UTC()}}
	e.installFake(t, f)
	key := e.add(t, "gated", nil).Key
	e.move(t, key, "ready", "", "alice")
	seq0 := e.lastSeq(t)

	if code := e.mustMove(t, key, "done", "shipped", "alice"); code != model.CodeGateFailed {
		t.Fatalf("first close: code = %s, want GATE_FAILED", code)
	}
	f.next = gateRun{Status: "pass", ExitCode: ptrInt(0), Duration: time.Millisecond, RunAt: time.Now().UTC()}
	e.done(t, key, "shipped", "alice")

	evs := e.events(t, seq0)
	var fails, passes int
	for _, ev := range evs {
		if ev.Kind != model.EventGateRun || ev.Task == nil || *ev.Task != key {
			continue
		}
		d := gateRunData(t, &ev)
		switch d["status"] {
		case "fail":
			fails++
		case "pass":
			passes++
		}
	}
	if fails != 1 || passes != 1 {
		t.Fatalf("want one fail and one pass gate-run, got fails=%d passes=%d: %+v", fails, passes, evs)
	}
	if got := e.task(t, key); got.Status != "done" {
		t.Fatalf("second close must land: %+v", got)
	}
}

// writeGateScript writes an executable shell script whose body is given,
// and returns its absolute path (the real-runner fixtures 4/11/13).
func writeGateScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "gate.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write gate script: %v", err)
	}
	return p
}

// §10.11 — the environment law: the child's env is minimal — no PATH, no
// HOME, nothing inherited — with the engine context variables always
// present and only the declared allowlist on top.
func TestGateEnvLaw(t *testing.T) {
	script := writeGateScript(t, "env")
	os.Setenv("GATE_TEST_PLANTED", "planted-value")
	defer os.Unsetenv("GATE_TEST_PLANTED")
	os.Setenv("GATE_TEST_HIDDEN", "must-not-pass")
	defer os.Unsetenv("GATE_TEST_HIDDEN")

	res := realGateRunner(context.Background(), "board-1", "T-1", "done", "alice", "the note",
		&model.GateConf{Cmd: script, Env: []string{"GATE_TEST_PLANTED"}})
	if res.Status != "pass" {
		t.Fatalf("env dump script: %s (%s)", res.Status, res.StderrEx)
	}
	for _, want := range []string{
		"LIAISELY_BOARD=board-1",
		"LIAISELY_TASK_KEY=T-1",
		"LIAISELY_TARGET_STATUS=done",
		"LIAISELY_ACTOR=alice",
		"LIAISELY_TASK_NOTE=the note",
		"GATE_TEST_PLANTED=planted-value",
	} {
		if !strings.Contains(res.StdoutEx, want) {
			t.Fatalf("child env missing %q:\n%s", want, res.StdoutEx)
		}
	}
	for _, absent := range []string{"GATE_TEST_HIDDEN=", "PATH=", "HOME="} {
		if strings.Contains(res.StdoutEx, absent) {
			t.Fatalf("child env must not carry %q:\n%s", absent, res.StdoutEx)
		}
	}
}

// §10.13 — the no-shell law: argv elements are one argument each —
// whitespace and metacharacters included; the engine never parses them
// through a shell.
func TestGateNoShellLaw(t *testing.T) {
	script := writeGateScript(t, "for a in \"$@\"; do echo \"ARG:$a\"; done")
	arg1 := "a b; echo pwned"
	arg2 := "x|y && z"
	res := realGateRunner(context.Background(), "b", "T-1", "done", "a", "",
		&model.GateConf{Cmd: script, Argv: []string{arg1, arg2}})
	if res.Status != "pass" {
		t.Fatalf("argv script: %s (%s)", res.Status, res.StderrEx)
	}
	if want := "ARG:" + arg1 + "\nARG:" + arg2 + "\n"; res.StdoutEx != want {
		t.Fatalf("argv not passed literally:\n%s", res.StdoutEx)
	}
}

// gateConfsEqual is the TOCTOU comparison: identity on the full
// declaration (cmd, argv, env, timeout_s), order-sensitive on the lists.
// (10.8's fixture relies on the cmd difference).
func TestGateConfsEqual(t *testing.T) {
	base := &model.GateConf{Cmd: "/opt/checks/gate.sh", Argv: []string{"a", "b"}, Env: []string{"X"}, TimeoutS: 30}
	if !gateConfsEqual(base, &model.GateConf{Cmd: "/opt/checks/gate.sh", Argv: []string{"a", "b"}, Env: []string{"X"}, TimeoutS: 30}) {
		t.Fatal("identical declarations must be equal")
	}
	for name, other := range map[string]*model.GateConf{
		"cmd":       {Cmd: "/other", Argv: []string{"a", "b"}, Env: []string{"X"}, TimeoutS: 30},
		"argv":      {Cmd: "/opt/checks/gate.sh", Argv: []string{"a"}, Env: []string{"X"}, TimeoutS: 30},
		"env":       {Cmd: "/opt/checks/gate.sh", Argv: []string{"a", "b"}, Env: []string{"Y"}, TimeoutS: 30},
		"timeout":   {Cmd: "/opt/checks/gate.sh", Argv: []string{"a", "b"}, Env: []string{"X"}, TimeoutS: 31},
		"nil-other": nil,
	} {
		if gateConfsEqual(base, other) {
			t.Fatalf("%s change must be unequal", name)
		}
	}
	if !gateConfsEqual(nil, nil) {
		t.Fatal("nil == nil must be equal")
	}
	// A pass under a nil gate vs a newly-added gate is a change too.
	if gateConfsEqual(nil, base) || gateConfsEqual(base, nil) {
		t.Fatal("nil vs set must be unequal")
	}
}
