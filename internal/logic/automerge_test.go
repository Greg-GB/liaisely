// SPDX-License-Identifier: AGPL-3.0-only

// automerge_test.go — the auto-merge policy's engine law (M11, LIA-130,
// docs/llm-surfaces.md §5): the audit event's shape (kind, actor,
// data), the artifact join (a record for a PR the row does not carry is
// refused), the no-mutation law (no version bump, no updated_at), and
// the board-side path's absence of a roster gate (the record is the
// board's act, not an agent's — no liveness touch).
package logic

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// autoEnv is one engine on a temp store with one board and one task.
type autoEnv struct {
	ctx   context.Context
	db    *store.DB
	core  *Core
	board string
	task  string
}

func newAutoEnv(t *testing.T) *autoEnv {
	t.Helper()
	e := &autoEnv{ctx: context.Background()}
	db, err := store.Open(filepath.Join(t.TempDir(), "auto.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	e.db = db
	e.core = New(db)
	if _, err := e.core.CreateBoard(e.ctx, model.BoardSpec{
		Key: "t", Name: "t", Prefix: "T", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}
	e.board = "t"
	tk, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "auto target", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	e.task = tk.Key
	return e
}

func (e *autoEnv) addPRArtifact(t *testing.T) {
	t.Helper()
	// The artifact law: the assignee sets the PR identity. A claim
	// registers a1 and moves the row to the active role.
	if _, err := e.core.MoveTask(e.ctx, e.board, e.task, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move to ready: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx, e.board, e.task, "a1"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: "42"}}
	if _, err := e.core.PatchTask(e.ctx, e.board, e.task,
		TaskPatch{Artifacts: &arts}, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
}

func (e *autoEnv) autoMergeEvents(t *testing.T) []*store.Event {
	t.Helper()
	evs, err := store.ListEvents(e.ctx, e.db, e.board, 0, 100)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var out []*store.Event
	for _, ev := range evs {
		if ev.Kind == string(model.EventAutoMerge) {
			out = append(out, ev)
		}
	}
	return out
}

func TestRecordAutoMergeWritesAuditEvent(t *testing.T) {
	e := newAutoEnv(t)
	e.addPRArtifact(t)
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	versionBefore := st.Task.Version

	err = e.core.RecordAutoMerge(e.ctx, e.board, e.task, model.AutoMergeRecord{
		PR: "42", MergeCommit: "deadbeef", ChangedFiles: 3, DiffLines: 90,
	})
	if err != nil {
		t.Fatalf("record: %v", err)
	}

	evs := e.autoMergeEvents(t)
	if len(evs) != 1 {
		t.Fatalf("auto-merge events = %d, want 1", len(evs))
	}
	ev := evs[0]
	if ev.Actor != model.MergeActor {
		t.Fatalf("event actor = %q, want %q", ev.Actor, model.MergeActor)
	}
	d, err := ev.Data()
	if err != nil {
		t.Fatalf("event data: %v", err)
	}
	m, ok := d.(map[string]any)
	if !ok {
		t.Fatalf("event data not an object: %#v", d)
	}
	if m["pr"] != "42" || m["merge_commit"] != "deadbeef" ||
		m["changed_files"] != float64(3) || m["diff_lines"] != float64(90) {
		t.Fatalf("event data: %#v", m)
	}

	// The no-mutation law: the audit event does not bump the version
	// (a board act beside the row, not a task change).
	after, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task after: %v", err)
	}
	if after.Task.Version != versionBefore {
		t.Fatalf("version bumped %d -> %d (the audit event must not mutate the row)", versionBefore, after.Task.Version)
	}
}

// The proof field (M13, LIA-368): the audit event's data carries which
// proof backed the merge, and omits it when the record has none (the
// pre-field records' shape).
func TestRecordAutoMergeCarriesTheProof(t *testing.T) {
	e := newAutoEnv(t)
	e.addPRArtifact(t)
	if err := e.core.RecordAutoMerge(e.ctx, e.board, e.task, model.AutoMergeRecord{
		PR: "42", MergeCommit: "deadbeef", ChangedFiles: 3, DiffLines: 90,
		Proof: model.AutoMergeProofRelaxed,
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	evs := e.autoMergeEvents(t)
	if len(evs) != 1 {
		t.Fatalf("auto-merge events = %d, want 1", len(evs))
	}
	d, err := evs[0].Data()
	if err != nil {
		t.Fatalf("event data: %v", err)
	}
	m, _ := d.(map[string]any)
	if m["proof"] != model.AutoMergeProofRelaxed {
		t.Fatalf("event data proof = %v, want %q", m["proof"], model.AutoMergeProofRelaxed)
	}

	// No proof on the record: the field is absent (pre-field shape).
	e2 := newAutoEnv(t)
	e2.addPRArtifact(t)
	if err := e2.core.RecordAutoMerge(e2.ctx, e2.board, e2.task, model.AutoMergeRecord{
		PR: "42", MergeCommit: "cafebabe",
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	evs = e2.autoMergeEvents(t)
	if len(evs) != 1 {
		t.Fatalf("auto-merge events = %d, want 1", len(evs))
	}
	d, err = evs[0].Data()
	if err != nil {
		t.Fatalf("event data: %v", err)
	}
	m, _ = d.(map[string]any)
	if _, ok := m["proof"]; ok {
		t.Fatalf("event data must omit proof when the record has none: %#v", m)
	}
}

// AutoMergeProof: the board's proof mode, the bar when unset (M13,
// LIA-368) — the default is today's law, byte-for-byte.
func TestAutoMergeProofDefaultAndSet(t *testing.T) {
	e := newAutoEnv(t)
	got, err := e.core.AutoMergeProof(e.ctx, e.board)
	if err != nil {
		t.Fatalf("proof: %v", err)
	}
	if got != model.AutoMergeProofBar {
		t.Fatalf("default proof = %q, want %q (absent = the bar)", got, model.AutoMergeProofBar)
	}
	wf := model.W1Default
	wf.Statuses = append([]model.Status(nil), wf.Statuses...)
	wf.AutoMerge = model.AutoMergeConf{Proof: model.AutoMergeProofRelaxed}
	if _, err := e.core.SetWorkflow(e.ctx, e.board, wf, "setup", model.CallerOperator); err != nil {
		t.Fatalf("set workflow: %v", err)
	}
	got, err = e.core.AutoMergeProof(e.ctx, e.board)
	if err != nil {
		t.Fatalf("proof: %v", err)
	}
	if got != model.AutoMergeProofRelaxed {
		t.Fatalf("set proof = %q, want %q", got, model.AutoMergeProofRelaxed)
	}
}

func TestRecordAutoMergeRequiresTheArtifact(t *testing.T) {
	e := newAutoEnv(t)
	// No artifact: the record names a PR the row does not carry.
	err := e.core.RecordAutoMerge(e.ctx, e.board, e.task, model.AutoMergeRecord{
		PR: "42", MergeCommit: "deadbeef",
	})
	if err == nil {
		t.Fatal("record without the artifact must be refused")
	}
	if len(e.autoMergeEvents(t)) != 0 {
		t.Fatal("a refused record must leave no event")
	}
	// With the artifact, a different ref is still refused.
	e.addPRArtifact(t)
	err = e.core.RecordAutoMerge(e.ctx, e.board, e.task, model.AutoMergeRecord{
		PR: "99", MergeCommit: "deadbeef",
	})
	if err == nil {
		t.Fatal("a record for a PR the row does not carry must be refused")
	}
	if len(e.autoMergeEvents(t)) != 0 {
		t.Fatal("a refused record must leave no event")
	}
}

func TestRecordAutoMergeValidation(t *testing.T) {
	e := newAutoEnv(t)
	e.addPRArtifact(t)
	if err := e.core.RecordAutoMerge(e.ctx, e.board, e.task, model.AutoMergeRecord{MergeCommit: "deadbeef"}); err == nil {
		t.Fatal("a record without the pr ref must be refused")
	}
	if err := e.core.RecordAutoMerge(e.ctx, e.board, e.task, model.AutoMergeRecord{PR: "42"}); err == nil {
		t.Fatal("a record without the merge evidence must be refused")
	}
	if err := e.core.RecordAutoMerge(e.ctx, e.board, "T-NOPE", model.AutoMergeRecord{PR: "42", MergeCommit: "deadbeef"}); err == nil {
		t.Fatal("a record for a missing task must be refused")
	}
	if len(e.autoMergeEvents(t)) != 0 {
		t.Fatal("refused records must leave no events")
	}
}

func TestActiveStatusIsTheWorkflowClaimTarget(t *testing.T) {
	e := newAutoEnv(t)
	got, err := e.core.ActiveStatus(e.ctx, e.board)
	if err != nil {
		t.Fatalf("active status: %v", err)
	}
	if got != "in_progress" {
		t.Fatalf("active status = %q, want the W1 claim target \"in_progress\"", got)
	}
	if _, err := e.core.ActiveStatus(e.ctx, "nope"); err == nil {
		t.Fatal("an unknown board must be an error")
	}
}

// failureEvents lists the board's auto-merge-failed attention events.
func (e *autoEnv) failureEvents(t *testing.T) []*store.Event {
	t.Helper()
	evs, err := store.ListEvents(e.ctx, e.db, e.board, 0, 200)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var out []*store.Event
	for _, ev := range evs {
		if ev.Kind == string(model.EventAutoMergeFailed) {
			out = append(out, ev)
		}
	}
	return out
}

// gateRefusalEvents lists the board's gate-refusal attention events
// (M13, LIA-495).
func (e *autoEnv) gateRefusalEvents(t *testing.T) []*store.Event {
	t.Helper()
	evs, err := store.ListEvents(e.ctx, e.db, e.board, 0, 200)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var out []*store.Event
	for _, ev := range evs {
		if ev.Kind == string(model.EventGateRefusal) {
			out = append(out, ev)
		}
	}
	return out
}

func autoCode(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	ce, ok := model.As(err)
	if !ok {
		t.Fatalf("non-canonical error: %v", err)
	}
	return ce.Code
}

// The failure event is attention-only (M12, LIA-239): one log row
// (actor the poller — the observation, data pr+class), and the task
// row byte-identical: no version bump, no updated_at, no fact.
func TestRecordAutoMergeFailedIsAttentionOnly(t *testing.T) {
	e := newAutoEnv(t)
	e.addPRArtifact(t)
	before, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if err := e.core.RecordAutoMergeFailed(e.ctx, e.board, e.task,
		model.AutoMergeFailedRecord{PR: "42", Class: "conflict"}); err != nil {
		t.Fatalf("record failure: %v", err)
	}
	after, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if !reflect.DeepEqual(*before.Task, *after.Task) {
		t.Fatalf("row changed — the failure is attention-only, no version bump: %+v -> %+v",
			before.Task, after.Task)
	}
	evs := e.failureEvents(t)
	if len(evs) != 1 {
		t.Fatalf("failure events = %d, want 1", len(evs))
	}
	ev := evs[0]
	if ev.Kind != string(model.EventAutoMergeFailed) || ev.Actor != model.PollerActor {
		t.Fatalf("event = %s/%s, want %s/%s", ev.Kind, ev.Actor,
			model.EventAutoMergeFailed, model.PollerActor)
	}
	d, _ := ev.Data()
	m, _ := d.(map[string]any)
	if m["pr"] != "42" || m["class"] != "conflict" {
		t.Fatalf("data = %v, want pr=42 class=conflict", m)
	}
	if got := autoCode(t, e.core.RecordAutoMergeFailed(e.ctx, e.board, "nope",
		model.AutoMergeFailedRecord{PR: "42", Class: "conflict"})); got != model.CodeNotFound {
		t.Fatalf("unknown task code = %s", got)
	}
	if got := autoCode(t, e.core.RecordAutoMergeFailed(e.ctx, e.board, e.task,
		model.AutoMergeFailedRecord{Class: "conflict"})); got != model.CodeBadRequest {
		t.Fatalf("missing pr code = %s, want %s", got, model.CodeBadRequest)
	}
	if got := autoCode(t, e.core.RecordAutoMergeFailed(e.ctx, e.board, e.task,
		model.AutoMergeFailedRecord{PR: "42"})); got != model.CodeBadRequest {
		t.Fatalf("missing class code = %s", got)
	}
}

// AutoMergeFailedRecently is the rate limit read (M12, LIA-239):
// per (board, pr, class) inside the window; different PR or class is
// a fresh failure line; the window is measured against the engine's
// clock (a fake in tests).
func TestAutoMergeFailedRecentlyIsTheRateLimit(t *testing.T) {
	e := newAutoEnv(t)
	e.addPRArtifact(t)
	e.core.SetClock(&fakeClock{now: time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)})
	window := 5 * time.Minute
	if got, err := e.core.AutoMergeFailedRecently(e.ctx, e.board, "42", "conflict", window); err != nil || got {
		t.Fatalf("no events: got=%v err=%v, want false/nil", got, err)
	}
	if err := e.core.RecordAutoMergeFailed(e.ctx, e.board, e.task,
		model.AutoMergeFailedRecord{PR: "42", Class: "conflict"}); err != nil {
		t.Fatalf("record: %v", err)
	}
	if got, _ := e.core.AutoMergeFailedRecently(e.ctx, e.board, "42", "conflict", window); !got {
		t.Fatal("the same (pr, class) inside the window must be recent")
	}
	if got, _ := e.core.AutoMergeFailedRecently(e.ctx, e.board, "42", "forbidden", window); got {
		t.Fatal("a different class is a fresh failure line")
	}
	if got, _ := e.core.AutoMergeFailedRecently(e.ctx, e.board, "43", "conflict", window); got {
		t.Fatal("a different pr is a fresh failure line")
	}
	e.core.SetClock(&fakeClock{now: time.Date(2026, 11, 13, 12, 6, 0, 0, time.UTC)})
	if got, _ := e.core.AutoMergeFailedRecently(e.ctx, e.board, "42", "conflict", window); got {
		t.Fatal("the window elapsed: the next failure may surface again")
	}
}

// The rate-limit read degrades: the durable log unavailable is an
// error to the caller — never a silent "not recent" (that would
// re-emit the attention event every sweep) (M12, LIA-239). The table
// rename is the driver-error injection: a read that FAILS, not a
// missing row.
func TestAutoMergeFailedRecentlyReadError(t *testing.T) {
	e := newAutoEnv(t)
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(e.ctx, "ALTER TABLE events RENAME TO events_bak")
		return err
	}); err != nil {
		t.Fatalf("rename events: %v", err)
	}
	t.Cleanup(func() {
		if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(e.ctx, "ALTER TABLE events_bak RENAME TO events")
			return err
		}); err != nil {
			t.Logf("restore events: %v", err)
		}
	})

	recent, err := e.core.AutoMergeFailedRecently(e.ctx, e.board, "42", "conflict", 5*time.Minute)
	if recent {
		t.Fatal("a read error must not report a recent event")
	}
	if autoCode(t, err) != model.CodeInternal {
		t.Fatal("a read error must surface as an internal error (a silent false would re-emit every sweep)")
	}
}

// A corrupt payload row is skipped, not fatal: one unparseable event
// must not break the rate limit for the rest of the log — the scan
// continues past the Data() error (M12, LIA-239).
func TestAutoMergeFailedRecentlySkipsCorruptRows(t *testing.T) {
	e := newAutoEnv(t)
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	e.core.SetClock(&fakeClock{now: now})

	// Two rows in the durable log, seeded direct: one with a payload
	// that is not JSON (the Data() error), one valid.
	seed := func(data string) {
		t.Helper()
		if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(e.ctx,
				"INSERT INTO events (board, task_id, kind, actor, data_json, at) VALUES (?, ?, ?, ?, ?, ?)",
				e.board, nil, string(model.EventAutoMergeFailed), model.PollerActor, data,
				now.UTC().Format(time.RFC3339Nano))
			return err
		}); err != nil {
			t.Fatalf("seed event row: %v", err)
		}
	}
	seed("not-json")
	seed(`{"pr":"43","class":"conflict"}`)

	// The corrupt row's pr is unknowable: for a pr it cannot state the
	// scan must fall through to "not recent", not error.
	recent, err := e.core.AutoMergeFailedRecently(e.ctx, e.board, "42", "conflict", 5*time.Minute)
	if err != nil {
		t.Fatalf("a corrupt row must not break the scan: %v", err)
	}
	if recent {
		t.Fatal("the corrupt row must not match")
	}
	// ...and the scan continues past it to the valid row.
	if recent, err := e.core.AutoMergeFailedRecently(e.ctx, e.board, "43", "conflict", 5*time.Minute); err != nil || !recent {
		t.Fatalf("the valid row past the corrupt one must be found: got=%v err=%v", recent, err)
	}
}

// TestRecordGateRefusalLaw — the last-gate-refusal mark's engine-side
// law (M13, LIA-367): a changed reason writes the mark (board-merge
// attribution, one version bump — a real row change); an identical
// reason writes NOTHING (the no-churn law: no bump, no stamp); a row
// outside the active role is never marked (and its mark, set while it
// was active, clears with the move that leaves it); an empty reason
// and an unknown row are refused.
func TestRecordGateRefusalLaw(t *testing.T) {
	e := newAutoEnv(t)
	e.addPRArtifact(t) // the claim moves the row to the active role

	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	v0 := st.Task.Version

	// A changed reason is a row change: one bump, board-merge
	// attribution.
	if err := e.core.RecordGateRefusal(e.ctx, e.board, e.task, "42", "standing-bar check run absent"); err != nil {
		t.Fatalf("record: %v", err)
	}
	if st, err = e.core.GetTask(e.ctx, e.board, e.task, ""); err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.LastGateRefusal == nil || *st.Task.LastGateRefusal != "standing-bar check run absent" {
		t.Fatalf("mark = %v, want the reason", st.Task.LastGateRefusal)
	}
	if st.Task.Version != v0+1 {
		t.Fatalf("version = %d, want %d (one bump for the change)", st.Task.Version, v0+1)
	}
	if st.Task.UpdatedBy != "board-merge" {
		t.Fatalf("updated_by = %q, want board-merge", st.Task.UpdatedBy)
	}

	// The mark on the main surface (M13, LIA-495): the task LIST carries
	// the field too, not only the single-row get — the list is the
	// owner's and agents' main surface.
	page, err := e.core.ListTasks(e.ctx, e.board, model.TaskFilter{}, 50, 0)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	for _, it := range page.Items {
		if it.Key == e.task && (it.LastGateRefusal == nil || *it.LastGateRefusal != "standing-bar check run absent") {
			t.Fatalf("list item mark = %v, want the recorded reason", it.LastGateRefusal)
		}
	}

	// The mark CHANGE is one gate-refusal event (M13, LIA-495): the
	// durable trail — board-merge actor, pr + reason data.
	evs := e.gateRefusalEvents(t)
	if len(evs) != 1 {
		t.Fatalf("gate-refusal events = %d, want 1 (the mark change)", len(evs))
	}
	if evs[0].Actor != model.MergeActor {
		t.Fatalf("event actor = %q, want board-merge", evs[0].Actor)
	}
	if d, err := evs[0].Data(); err != nil {
		t.Fatalf("event data: %v", err)
	} else if m, _ := d.(map[string]any); m["pr"] != "42" || m["reason"] != "standing-bar check run absent" {
		t.Fatalf("event data = %#v, want pr + the reason", m)
	}

	// The identical reason: the no-churn law — no write at all.
	if err := e.core.RecordGateRefusal(e.ctx, e.board, e.task, "42", "standing-bar check run absent"); err != nil {
		t.Fatalf("record (identical): %v", err)
	}
	if st, err = e.core.GetTask(e.ctx, e.board, e.task, ""); err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.Version != v0+1 {
		t.Fatalf("no-churn broken: version = %d, want %d (an identical reason must not write)", st.Task.Version, v0+1)
	}
	if n := len(e.gateRefusalEvents(t)); n != 1 {
		t.Fatalf("no-churn broken: gate-refusal events = %d, want 1 (an identical reason writes no event)", n)
	}

	// A changed reason: one more bump, the new value.
	if err := e.core.RecordGateRefusal(e.ctx, e.board, e.task, "42", "branch not mergeable"); err != nil {
		t.Fatalf("record (changed): %v", err)
	}
	if st, err = e.core.GetTask(e.ctx, e.board, e.task, ""); err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.LastGateRefusal == nil || *st.Task.LastGateRefusal != "branch not mergeable" {
		t.Fatalf("mark = %v, want the new reason", st.Task.LastGateRefusal)
	}
	if st.Task.Version != v0+2 {
		t.Fatalf("version = %d, want %d", st.Task.Version, v0+2)
	}
	evs = e.gateRefusalEvents(t)
	if len(evs) != 2 {
		t.Fatalf("gate-refusal events = %d, want 2 (one per mark change)", len(evs))
	}
	if d, err := evs[1].Data(); err != nil {
		t.Fatalf("event data: %v", err)
	} else if m, _ := d.(map[string]any); m["reason"] != "branch not mergeable" {
		t.Fatalf("second event data = %#v, want the new reason", m)
	}

	// Leaving the active role clears the mark with the move — and a
	// refusal on a row outside the active role writes nothing.
	if _, err := e.core.Release(e.ctx, e.board, e.task, "test release", &st.Task.Version, "a1"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if st, err = e.core.GetTask(e.ctx, e.board, e.task, ""); err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.LastGateRefusal != nil {
		t.Fatalf("leaving the active role must clear the mark: %v", *st.Task.LastGateRefusal)
	}
	vReleased := st.Task.Version
	if err := e.core.RecordGateRefusal(e.ctx, e.board, e.task, "42", "standing-bar check run absent"); err != nil {
		t.Fatalf("record (non-active): %v", err)
	}
	if st, err = e.core.GetTask(e.ctx, e.board, e.task, ""); err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.LastGateRefusal != nil {
		t.Fatalf("a row outside the active role must not be marked: %v", *st.Task.LastGateRefusal)
	}
	if st.Task.Version != vReleased {
		t.Fatalf("a non-active refusal must not write: version %d -> %d", vReleased, st.Task.Version)
	}
	if n := len(e.gateRefusalEvents(t)); n != 2 {
		t.Fatalf("gate-refusal events = %d, want 2 (the clear and the non-active refusal write none)", n)
	}

	// Validation: an empty reason is a 400, an unknown row a 404.
	if err := e.core.RecordGateRefusal(e.ctx, e.board, e.task, "42", ""); err == nil {
		t.Fatal("an empty reason must be refused")
	} else if me, ok := model.As(err); !ok || me.Code != model.CodeBadRequest {
		t.Fatalf("empty reason: err = %v, want BAD_REQUEST", err)
	}
	if err := e.core.RecordGateRefusal(e.ctx, e.board, "nope-1", "42", "x"); err == nil {
		t.Fatal("an unknown row must be refused")
	} else if me, ok := model.As(err); !ok || me.Code != model.CodeNotFound {
		t.Fatalf("unknown row: err = %v, want NOT_FOUND", err)
	}
}

// TestRecordAutoMergeClearsRefusal — the merge act clears the mark
// (M13, LIA-367): a marked row's RecordAutoMerge records the event
// and clears the reason the row waited (one bump for the clear). An
// UNMARKED merge writes nothing to the task row: the record stays an
// observation of the act (no version bump, no stamp).
func TestRecordAutoMergeClearsRefusal(t *testing.T) {
	// The unmarked merge: no task-row write at all.
	e := newAutoEnv(t)
	e.addPRArtifact(t)
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	vBefore := st.Task.Version
	if err := e.core.RecordAutoMerge(e.ctx, e.board, e.task, model.AutoMergeRecord{
		PR: "42", MergeCommit: "deadbeef",
	}); err != nil {
		t.Fatalf("record (unmarked): %v", err)
	}
	if st, err = e.core.GetTask(e.ctx, e.board, e.task, ""); err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.Version != vBefore {
		t.Fatalf("an unmarked merge must not bump the version: %d -> %d", vBefore, st.Task.Version)
	}

	// The marked merge: the mark clears (one bump for the clear).
	f := newAutoEnv(t)
	f.addPRArtifact(t)
	if err := f.core.RecordGateRefusal(f.ctx, f.board, f.task, "42", "standing-bar check run absent"); err != nil {
		t.Fatalf("seed mark: %v", err)
	}
	st, err = f.core.GetTask(f.ctx, f.board, f.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	vMarked := st.Task.Version
	if err := f.core.RecordAutoMerge(f.ctx, f.board, f.task, model.AutoMergeRecord{
		PR: "42", MergeCommit: "deadbeef",
	}); err != nil {
		t.Fatalf("record (marked): %v", err)
	}
	if st, err = f.core.GetTask(f.ctx, f.board, f.task, ""); err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.LastGateRefusal != nil {
		t.Fatalf("the merge act must clear the mark: %v", *st.Task.LastGateRefusal)
	}
	if st.Task.Version != vMarked+1 {
		t.Fatalf("version = %d, want %d (one bump for the clear)", st.Task.Version, vMarked+1)
	}
}
