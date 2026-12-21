// SPDX-License-Identifier: AGPL-3.0-only

// batch_test.go — the all-or-nothing batch write face (multi-step agent
// submissions). The pins: a refused batch leaves the board EXACTLY as it
// was — no row, no comment, no event — and the refusal names the failing
// call and keeps the underlying code; references resolve in order;
// move/done demand a literal key (the gate law); the cap bounds the
// surface; the gate runs before the batch transaction and records its run.
package logic

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// listAll is the board's full row set (the empty-filter read).
func listAll(t *testing.T, e *env) []model.Task {
	t.Helper()
	page, err := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{}, 200, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return page.Items
}

// TestBatchRollbackAtEveryPosition — the core law: the first failing call
// rolls the WHOLE batch back. The standard prefix is [create child, patch
// subject, comment subject]; the sabotage lands at call k; every call
// before k must leave nothing behind (no row, no mutation, no comment, no
// event).
func TestBatchRollbackAtEveryPosition(t *testing.T) {
	cases := []struct {
		name     string
		k        int
		sabotage func(subject string, subjV int) BatchCall
		code     string
	}{
		{"create fails first", 0, func(string, int) BatchCall {
			return BatchCall{Op: "create", Spec: &model.TaskSpec{Title: "   "}}
		}, model.CodeBadRequest},
		{"patch misses the row", 1, func(string, int) BatchCall {
			return BatchCall{Op: "patch", Key: "T-424242",
				Patch: &TaskPatch{Labels: &[]string{"x"}}, IfVersion: ptrInt(1)}
		}, model.CodeNotFound},
		{"comment misses the row", 2, func(string, int) BatchCall {
			return BatchCall{Op: "comment", Key: "T-424243", Body: "x"}
		}, model.CodeNotFound},
		// The stale version is the PRE-PATCH one: call 1's patch bumped
		// the row, so call 3's parity check fails — and the rollback
		// must undo call 1's bump too.
		{"stale version last", 3, func(subject string, subjV int) BatchCall {
			return BatchCall{Op: "patch", Key: subject,
				Patch: &TaskPatch{Labels: &[]string{"stale"}}, IfVersion: ptrInt(subjV)}
		}, model.CodeVersionConflict},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, model.W1Default)
			subj := e.add(t, "subject", nil)
			seq0 := e.lastSeq(t)

			prefix := []BatchCall{
				{Op: "create", Spec: &model.TaskSpec{Title: "batch child"}},
				{Op: "patch", Key: subj.Key, Patch: &TaskPatch{Labels: &[]string{"batch"}},
					IfVersion: ptrInt(subj.Version)},
				{Op: "comment", Key: subj.Key, Body: "batched note"},
			}
			calls := append(prefix[:c.k:c.k], c.sabotage(subj.Key, subj.Version))

			_, err := e.core.Batch(e.ctx(), e.board, calls, "z")
			if got := e.code(t, err); got != c.code {
				t.Fatalf("code: %s, want %s (%v)", got, c.code, err)
			}
			if !strings.Contains(err.Error(), "batch call "+strconv.Itoa(c.k)) {
				t.Fatalf("error does not name the failing call %d: %v", c.k, err)
			}

			// Nothing persisted: only the subject, untouched; no comments;
			// no events.
			tasks := listAll(t, e)
			if len(tasks) != 1 || tasks[0].Key != subj.Key {
				t.Fatalf("refused batch left rows: %+v", tasks)
			}
			got := e.task(t, subj.Key)
			if len(got.Labels) != 0 || got.Version != subj.Version {
				t.Fatalf("refused batch mutated the subject: %+v (was v%d, labels %v)",
					got, subj.Version, subj.Labels)
			}
			comments, err := e.core.ListComments(e.ctx(), e.board, subj.Key, 100, 0)
			if err != nil {
				t.Fatalf("comments: %v", err)
			}
			if len(comments.Items) != 0 {
				t.Fatalf("refused batch left comments: %+v", comments.Items)
			}
			if evs := e.events(t, seq0); len(evs) != 0 {
				t.Fatalf("refused batch wrote %d events: %+v", len(evs), evs)
			}
		})
	}
}

// TestBatchRefsResolveInOrder — "$N.key"/"$N.version" resolve against the
// answers so far; a create's key is assigned inside the transaction, so
// the chain [create, patch-by-ref, comment-by-ref] commits as one. A
// second batch (the key now literal) chains a move and a done, the
// version riding "$0.version".
func TestBatchRefsResolveInOrder(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.add(t, "subject", nil)
	seq0 := e.lastSeq(t)

	res, err := e.core.Batch(e.ctx(), e.board, []BatchCall{
		{Op: "create", Spec: &model.TaskSpec{Title: "child"}},
		{Op: "patch", Key: "$0.key", Patch: &TaskPatch{Labels: &[]string{"batch"}},
			IfVersionRef: "$0.version"},
		{Op: "comment", Key: "$0.key", Body: "batched note"},
	}, "z")
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if len(res) != 3 {
		t.Fatalf("results: %d, want 3", len(res))
	}
	childKey := res[0].TaskKey
	if childKey == "" {
		t.Fatal("create produced no key")
	}
	for i, r := range res[1:] {
		if r.TaskKey != childKey {
			t.Fatalf("result %d: task key %q, want %q", i+1, r.TaskKey, childKey)
		}
	}
	child := e.task(t, childKey)
	if len(child.Labels) != 1 || child.Labels[0] != "batch" {
		t.Fatalf("child labels: %+v", child.Labels)
	}
	if child.Version != res[1].Version {
		t.Fatalf("child version %d, want %d", child.Version, res[1].Version)
	}
	comments, err := e.core.ListComments(e.ctx(), e.board, childKey, 100, 0)
	if err != nil {
		t.Fatalf("comments: %v", err)
	}
	if len(comments.Items) != 1 || comments.Items[0].Body != "batched note" {
		t.Fatalf("child comments: %+v", comments.Items)
	}
	if evs := e.events(t, seq0); len(evs) == 0 {
		t.Fatal("committed batch wrote no events")
	}

	// The literal-key batch: move + done, the version chained by
	// reference (the done's parity rides the move's answer).
	res2, err := e.core.Batch(e.ctx(), e.board, []BatchCall{
		{Op: "move", Key: childKey, To: "ready"},
		{Op: "done", Key: childKey, Note: "batched evidence", IfVersionRef: "$0.version"},
	}, "z")
	if err != nil {
		t.Fatalf("batch 2: %v", err)
	}
	child = e.task(t, childKey)
	if child.Status != "done" {
		t.Fatalf("child status: %q, want done", child.Status)
	}
	if child.Version != res2[1].Version {
		t.Fatalf("child version %d, want %d", child.Version, res2[1].Version)
	}
}

// TestBatchRefusalLaws — the batch's pure pre-transaction validation:
// every malformed shape is BAD_REQUEST, and none of them runs.
func TestBatchRefusalLaws(t *testing.T) {
	e := newEnv(t, model.W1Default)
	subj := e.add(t, "subject", nil)
	seq0 := e.lastSeq(t)
	v := subj.Version
	labels := []string{"x"}

	cases := []struct {
		name  string
		calls []BatchCall
	}{
		{"forward key reference", []BatchCall{
			{Op: "patch", Key: "$5.key", Patch: &TaskPatch{Labels: &labels}, IfVersion: &v},
		}},
		{"self key reference", []BatchCall{
			{Op: "patch", Key: "$0.key", Patch: &TaskPatch{Labels: &labels}, IfVersion: &v},
		}},
		{"forward version reference", []BatchCall{
			{Op: "patch", Key: subj.Key, Patch: &TaskPatch{Labels: &labels}, IfVersionRef: "$3.version"},
		}},
		{"malformed reference", []BatchCall{
			{Op: "comment", Key: "$x.key", Body: "b"},
		}},
		{"move with reference key", []BatchCall{
			{Op: "move", Key: "$0.key", To: "ready"},
		}},
		{"done with reference key", []BatchCall{
			{Op: "done", Key: "$0.key", Note: "n"},
		}},
		{"unknown op", []BatchCall{{Op: "explode"}}},
		{"empty batch", []BatchCall{}},
		{"patch without version", []BatchCall{
			{Op: "patch", Key: subj.Key, Patch: &TaskPatch{Labels: &labels}},
		}},
		{"create with key", []BatchCall{
			{Op: "create", Key: "T-1", Spec: &model.TaskSpec{Title: "x"}},
		}},
		{"comment empty body", []BatchCall{
			{Op: "comment", Key: subj.Key, Body: "   "},
		}},
		{"move without target", []BatchCall{
			{Op: "move", Key: subj.Key},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := e.core.Batch(e.ctx(), e.board, c.calls, "z")
			if got := e.code(t, err); got != model.CodeBadRequest {
				t.Fatalf("code: %s, want BAD_REQUEST (%v)", got, err)
			}
		})
	}
	// The board is untouched by every refusal.
	if tasks := listAll(t, e); len(tasks) != 1 || tasks[0].Key != subj.Key {
		t.Fatalf("refusal laws left rows: %+v", tasks)
	}
	if evs := e.events(t, seq0); len(evs) != 0 {
		t.Fatalf("refusal laws wrote events: %+v", evs)
	}
}

// TestBatchCap — the bounded surface: a batch beyond the cap is refused
// before anything runs.
func TestBatchCap(t *testing.T) {
	e := newEnv(t, model.W1Default)
	calls := make([]BatchCall, MaxBatchCalls+1)
	for i := range calls {
		calls[i] = BatchCall{Op: "create", Spec: &model.TaskSpec{Title: "x"}}
	}
	_, err := e.core.Batch(e.ctx(), e.board, calls, "z")
	if got := e.code(t, err); got != model.CodeBadRequest {
		t.Fatalf("code: %s, want BAD_REQUEST (%v)", got, err)
	}
	if !strings.Contains(err.Error(), "cap") {
		t.Fatalf("error does not name the cap: %v", err)
	}
	if tasks := listAll(t, e); len(tasks) != 0 {
		t.Fatalf("over-cap batch left rows: %+v", tasks)
	}
}

// TestBatchCallWireShape — the if_version union on the wire: an int or a
// "$N.version" reference string; anything else is a decode error. The
// direct if_version_ref field decodes by its tag.
func TestBatchCallWireShape(t *testing.T) {
	var a BatchCall
	if err := json.Unmarshal([]byte(`{"op":"patch","key":"T-1","patch":{},"if_version":3}`), &a); err != nil {
		t.Fatalf("int form: %v", err)
	}
	if a.IfVersion == nil || *a.IfVersion != 3 || a.IfVersionRef != "" {
		t.Fatalf("int form: %+v", a)
	}

	var b BatchCall
	if err := json.Unmarshal([]byte(`{"op":"patch","key":"T-1","patch":{},"if_version":"$0.version"}`), &b); err != nil {
		t.Fatalf("string form: %v", err)
	}
	if b.IfVersion != nil || b.IfVersionRef != "$0.version" {
		t.Fatalf("string form: %+v", b)
	}

	var c BatchCall
	if err := json.Unmarshal([]byte(`{"op":"patch","key":"T-1","patch":{},"if_version_ref":"$1.version"}`), &c); err != nil {
		t.Fatalf("direct ref: %v", err)
	}
	if c.IfVersionRef != "$1.version" {
		t.Fatalf("direct ref: %+v", c)
	}

	for _, bad := range []string{
		`{"op":"patch","if_version":{"a":1}}`,
		`{"op":"patch","if_version":1.5}`,
		`{"op":"patch","if_version":true}`,
	} {
		var d BatchCall
		if err := json.Unmarshal([]byte(bad), &d); err == nil {
			t.Fatalf("bad if_version %s accepted", bad)
		}
	}
}

// TestBatchCreatePriorityDefaults — the create face's default at the
// batch wire (opencode's blocking review finding): an omitted priority
// decodes to DefaultPriority — the row lands where every single face
// lands it (2), never at the pool bottom (0 — silent claim-pool
// starvation); an explicit value (0 included) passes through as-is.
// The default lives at the FACES (plan §9.3 parity), so the pin goes
// through the wire decoder and the transaction, not a hand-built spec.
func TestBatchCreatePriorityDefaults(t *testing.T) {
	// Wire level: omitted → DefaultPriority; explicit 0 → 0; explicit N → N.
	for _, c := range []struct {
		spec string
		want int
	}{
		{`{"title":"x"}`, DefaultPriority},
		{`{"title":"x","priority":0}`, 0},
		{`{"title":"x","priority":4}`, 4},
	} {
		var a BatchCall
		if err := json.Unmarshal([]byte(`{"op":"create","spec":`+c.spec+`}`), &a); err != nil {
			t.Fatalf("decode %s: %v", c.spec, err)
		}
		if a.Spec == nil {
			t.Fatalf("spec %s: nil spec", c.spec)
		}
		if a.Spec.Priority != c.want {
			t.Fatalf("spec %s: priority %d, want %d", c.spec, a.Spec.Priority, c.want)
		}
	}

	// A null spec stays absent (the validation names it — the old decode's
	// behavior, preserved).
	var n BatchCall
	if err := json.Unmarshal([]byte(`{"op":"create","spec":null}`), &n); err != nil {
		t.Fatalf("null spec: %v", err)
	}
	if n.Spec != nil {
		t.Fatalf("null spec decoded to %+v, want nil", n.Spec)
	}

	// Transaction level, through the wire: the row lands at the default —
	// equal to the single-face add (the env helper's Priority-2 row) —
	// and explicit 0 stays 0.
	e := newEnv(t, model.W1Default)
	single := e.add(t, "single add", nil)
	var calls []BatchCall
	if err := json.Unmarshal([]byte(`[
		{"op":"create","spec":{"title":"batch omitted"}},
		{"op":"create","spec":{"title":"batch explicit zero","priority":0}}
	]`), &calls); err != nil {
		t.Fatalf("decode calls: %v", err)
	}
	if _, err := e.core.Batch(e.ctx(), e.board, calls, "z"); err != nil {
		t.Fatalf("batch: %v", err)
	}
	byTitle := map[string]model.Task{}
	for _, row := range listAll(t, e) {
		byTitle[row.Title] = row
	}
	omitted, ok := byTitle["batch omitted"]
	if !ok {
		t.Fatalf("batch create did not commit: %+v", byTitle)
	}
	if omitted.Priority != single.Priority {
		t.Fatalf("batch create omitted priority: %d, want the single-add default %d",
			omitted.Priority, single.Priority)
	}
	if zero, ok := byTitle["batch explicit zero"]; !ok || zero.Priority != 0 {
		t.Fatalf("batch create explicit 0: %+v, want priority 0", zero)
	}
}

// TestBatchVersionFormAmbiguity — if_version AND if_version_ref on one
// call is refused, not silently resolved (the reference used to win:
// fail-closed, but an ambiguous wire names itself — one form or the
// other). The reference is resolvable here (a valid prior answer), so
// the pre-fix path would have committed the patch.
func TestBatchVersionFormAmbiguity(t *testing.T) {
	e := newEnv(t, model.W1Default)
	subj := e.add(t, "subject", nil)
	v := subj.Version
	labels := []string{"x"}
	_, err := e.core.Batch(e.ctx(), e.board, []BatchCall{
		{Op: "comment", Key: subj.Key, Body: "probe"},
		{Op: "patch", Key: subj.Key, Patch: &TaskPatch{Labels: &labels},
			IfVersion: &v, IfVersionRef: "$0.version"},
	}, "z")
	if err == nil {
		t.Fatal("ambiguous if_version forms accepted (the reference silently won)")
	}
	if got := e.code(t, err); got != model.CodeBadRequest {
		t.Fatalf("code: %s, want BAD_REQUEST (%v)", got, err)
	}
	if !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("error does not name the ambiguity: %v", err)
	}
	// Refused pre-transaction: the subject untouched, no comment.
	got := e.task(t, subj.Key)
	if len(got.Labels) != 0 || got.Version != subj.Version {
		t.Fatalf("ambiguous batch mutated the subject: %+v", got)
	}
	comments, err := e.core.ListComments(e.ctx(), e.board, subj.Key, 100, 0)
	if err != nil {
		t.Fatalf("comments: %v", err)
	}
	if len(comments.Items) != 0 {
		t.Fatalf("ambiguous batch left comments: %+v", comments.Items)
	}
}

// TestBatchGateRefusesBeforeAnyWrite — the gate runs BEFORE the batch
// transaction (the engine's law: transactions stay pure database work). A
// failing gate refuses the batch, records the gate-run event (every gate
// run leaves an event — the refusal is audited), and leaves the batch's
// other calls unexecuted (the create never ran).
func TestBatchGateRefusesBeforeAnyWrite(t *testing.T) {
	e := newEnv(t, gateOnDone(&model.GateConf{Cmd: "/opt/checks/gate.sh"}))
	f := &fakeGate{next: gateRun{Status: "fail", ExitCode: ptrInt(1), Duration: time.Millisecond,
		StderrEx: "lint red", RunAt: time.Now().UTC()}}
	e.installFake(t, f)
	subj := e.add(t, "subject", nil)
	seq0 := e.lastSeq(t)

	_, err := e.core.Batch(e.ctx(), e.board, []BatchCall{
		{Op: "create", Spec: &model.TaskSpec{Title: "child"}},
		{Op: "done", Key: subj.Key, Note: "evidence"},
	}, "z")
	if got := e.code(t, err); got != model.CodeGateFailed {
		t.Fatalf("code: %s, want GATE_FAILED (%v)", got, err)
	}
	if len(f.calls) != 1 {
		t.Fatalf("gate calls: %d, want 1", len(f.calls))
	}
	if gateEvent(e.events(t, seq0), subj.Key) == nil {
		t.Fatal("gate refusal left no gate-run event")
	}
	if tasks := listAll(t, e); len(tasks) != 1 || tasks[0].Key != subj.Key {
		t.Fatalf("gate-refused batch left rows: %+v", tasks)
	}
}
