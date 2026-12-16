// SPDX-License-Identifier: AGPL-3.0-only

// policy_test.go — the auto-merge policy over a real store + engine and
// a stub GitHub (M11, LIA-130, docs/llm-surfaces.md §5,
// docs/github-integration.md §9): the gate matrix (each missing
// condition → queued, never merged), the cheap-gates-first law (no
// check-run read for an ineligible row), the act's audit (the
// auto-merge event + the merged fact + the wake), the degradation law
// (a gate-read or merge failure changes nothing, steers no interval),
// and the opt-in (no credential = no poller = no policy, no write calls).
package ghpoll

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

const (
	autoOpenBody = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":true}`
	greenRuns    = `{"total_count":2,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"success"},{"name":"scope-drift","status":"completed","conclusion":"success"}]}`
	mergedResp   = `{"sha":"aabbcc","merged":true}`
)

// autoEnv is one policy under test: a real store + engine on a temp DB,
// one board, one task claimed by a1 (active role) with a kind="pr"
// artifact "42" and — by default — NO opt-out label (the row is on the
// [auto] path by default, owner decision 2026-11-14), and a route-aware
// stub GitHub (the pull read, the check-run read, the merge act). The
// log is captured (debug level) — the gate refusal line is the
// policy's observability and a test can assert on it (M11, LIA-137).
type autoEnv struct {
	ctx       context.Context
	db        *store.DB
	core      *logic.Core
	p         *Poller
	board     string
	task      string
	prBody    string
	crCode    int
	crBody    string
	filesCode int
	filesBody string
	mergeCode int
	mergeBody string
	pulls     *atomic.Int64
	runs      *atomic.Int64
	files     *atomic.Int64
	merges    *atomic.Int64
	// mergeRepo records the repo (owner/repo) the merge act targeted —
	// the cross-repo tests pin it (the act follows the artifact URL).
	mergeRepo atomic.Value
	logBuf    *bytes.Buffer
}

// newAutoEnv builds the env; opts (M11, LIA-137) mutate the poller's
// Config before wiring (the operator-knob surface — frozen, the label,
// the bounds, the check names). No opts = the zero knobs = the LIA-130
// defaults.
func newAutoEnv(t *testing.T, opts ...func(*Config)) *autoEnv {
	t.Helper()
	e := &autoEnv{
		ctx:       context.Background(),
		board:     "t",
		prBody:    autoOpenBody,
		crCode:    http.StatusOK,
		crBody:    greenRuns,
		filesCode: http.StatusOK,
		filesBody: `[]`,
		mergeCode: http.StatusOK,
		mergeBody: mergedResp,
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "auto.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	e.db = db
	e.core = logic.New(db)
	if _, err := e.core.CreateBoard(e.ctx, model.BoardSpec{
		Key: e.board, Name: e.board, Prefix: "T", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}
	tk, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "auto target", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	e.task = tk.Key
	// The default-eligible row: claimed (active role), the PR identity
	// (the assignee's artifact), and no opt-out label (default-on).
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
	patch := logic.TaskPatch{
		Artifacts: &[]model.Artifact{{Kind: "pr", Ref: "42"}},
	}
	if _, err := e.core.PatchTask(e.ctx, e.board, e.task, patch, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("patch: %v", err)
	}
	e.pulls = &atomic.Int64{}
	e.runs = &atomic.Int64{}
	e.files = &atomic.Int64{}
	e.merges = &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "5000")
		switch {
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/pulls/42/merge"):
			e.merges.Add(1)
			// The repo the act targeted: /repos/<owner>/<repo>/pulls/42/merge
			if parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/"); len(parts) >= 6 {
				e.mergeRepo.Store(parts[1] + "/" + parts[2])
			}
			w.WriteHeader(e.mergeCode)
			io.WriteString(w, e.mergeBody)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42"):
			e.pulls.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, e.prBody)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42/files"):
			e.files.Add(1)
			w.WriteHeader(e.filesCode)
			io.WriteString(w, e.filesBody)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/commits/h1/check-runs"):
			e.runs.Add(1)
			w.WriteHeader(e.crCode)
			io.WriteString(w, e.crBody)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"not found"}`)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := Config{
		Token: "tok", BaseURL: srv.URL,
		Interval: time.Minute, Fast: time.Second,
		// The harness tests the ON path (the gate chain + the merge
		// act — the 2026-11-14 behavior, now the explicit opt-in).
		// The OFF posture (the default, the perimeter law) has its
		// own tests below.
		AutoMergeOn: true,
	}
	for _, o := range opts {
		o(&cfg)
	}
	e.logBuf = &bytes.Buffer{}
	e.p = New(cfg, db, e.core,
		slog.New(slog.NewTextHandler(e.logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	return e
}

// logText is the captured log (the policy's lines included).
func (e *autoEnv) logText() string { return e.logBuf.String() }

// withNoAutoLabel puts the opt-out label on the row (default-on, owner
// decision 2026-11-14: the label opts the row OUT of the auto path — the
// row stays otherwise eligible).
func (e *autoEnv) withNoAutoLabel(t *testing.T) {
	t.Helper()
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if _, err := e.core.PatchTask(e.ctx, e.board, e.task,
		logic.TaskPatch{Labels: &[]string{NoAutoLabel}}, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("patch labels: %v", err)
	}
}

// withArtifactURL re-points the row's kind="pr" artifact at a URL —
// the cross-repo identity: the URL names the repo the PR lives in,
// which need not be the poller's configured one.
func (e *autoEnv) withArtifactURL(t *testing.T, url string) {
	t.Helper()
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: "42", URL: url}}
	if _, err := e.core.PatchTask(e.ctx, e.board, e.task,
		logic.TaskPatch{Artifacts: &arts}, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
}

// release moves the row back to ready (a lapsed claim — the row keeps
// its artifact but no longer sits in the active role).
func (e *autoEnv) release(t *testing.T) {
	t.Helper()
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if _, err := e.core.Release(e.ctx, e.board, e.task, "test release", &st.Task.Version, "a1"); err != nil {
		t.Fatalf("release: %v", err)
	}
}

// withProofMode sets the board's auto-merge proof mode (M13, LIA-368) —
// the workflow's auto_merge.proof, set by the operator class as in
// production (the agent class is refused on the field; the law has its
// own test in the logic package).
func (e *autoEnv) withProofMode(t *testing.T, proof string) {
	t.Helper()
	wf := model.W1Default
	wf.Statuses = append([]model.Status(nil), wf.Statuses...)
	wf.AutoMerge = model.AutoMergeConf{Proof: proof}
	if _, err := e.core.SetWorkflow(e.ctx, e.board, wf, "setup", model.CallerOperator); err != nil {
		t.Fatalf("set proof mode: %v", err)
	}
}

// withBoardAutoMergeOff sets the board's per-board posture OFF
// (auto_merge.enabled=false, LIA-968): the board refuses every row at
// the board-off gate while the server posture stays on.
func (e *autoEnv) withBoardAutoMergeOff(t *testing.T) {
	t.Helper()
	off := false
	wf := model.W1Default
	wf.Statuses = append([]model.Status(nil), wf.Statuses...)
	wf.AutoMerge = model.AutoMergeConf{Enabled: &off}
	if _, err := e.core.SetWorkflow(e.ctx, e.board, wf, "setup", model.CallerOperator); err != nil {
		t.Fatalf("set board posture: %v", err)
	}
}

// withBoardAutoMergeTrue sets the board's per-board posture to an
// explicit true (LIA-968): equivalent to absent — the server posture
// is the perimeter, the row must still merge on an all-green sweep.
func (e *autoEnv) withBoardAutoMergeTrue(t *testing.T) {
	t.Helper()
	on := true
	wf := model.W1Default
	wf.Statuses = append([]model.Status(nil), wf.Statuses...)
	wf.AutoMerge = model.AutoMergeConf{Enabled: &on}
	if _, err := e.core.SetWorkflow(e.ctx, e.board, wf, "setup", model.CallerOperator); err != nil {
		t.Fatalf("set board posture true: %v", err)
	}
}

func (e *autoEnv) sweep(t *testing.T) {
	t.Helper()
	e.p.sweep(e.ctx)
}

// row is the board's fresh read of the row under test.
func (e *autoEnv) row(t *testing.T) *model.Task {
	t.Helper()
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	return st.Task
}

// eventCount is the board's total event count (the refusal sweeps
// write no events of any kind — the count must be stable across them).
func (e *autoEnv) eventCount(t *testing.T) int {
	t.Helper()
	evs, err := store.ListEvents(e.ctx, e.db, e.board, 0, 1000)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	return len(evs)
}

// verdict seeds the task's PR fact with a review verdict (the
// reviewer's face-path report, M11 LIA-128). It is written direct to
// the store: the gate under test is the merge policy, not the report
// law (whose own tests pin the face path).
func (e *autoEnv) verdict(t *testing.T, v string) {
	t.Helper()
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		return store.UpsertPRFactTx(e.ctx, tx, &store.PRFactRow{
			Board: e.board, TaskKey: e.task, PRRef: "42",
			LastReported: time.Now().UTC(), ReportedBy: "reviewer",
			ReviewVerdict: v, ReviewNote: "findings on the task",
		})
	}); err != nil {
		t.Fatalf("seed verdict: %v", err)
	}
}

// seedVerdictEvent pins a verdict-transition event for the task's PR
// fact at the given time: the same event the face path writes
// ({pr, from, to, note}) — direct to the store, like e.verdict,
// because the env registers no agent (the face path is pinned by its
// own tests).
func (e *autoEnv) seedVerdictEvent(t *testing.T, to string, at time.Time) {
	t.Helper()
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		task, err := store.GetTaskByBoardKey(e.ctx, tx, e.board, e.task)
		if err != nil {
			return err
		}
		if task == nil {
			return fmt.Errorf("task %s gone", e.task)
		}
		_, err = store.AppendEvent(e.ctx, tx, e.board, &task.ID, string(model.EventPRFact), "reviewer",
			`{"pr":"42","from":"","to":"`+to+`","note":"findings on the task"}`, at)
		return err
	}); err != nil {
		t.Fatalf("seed verdict event: %v", err)
	}
}

// degradedFactQuery is the test-only Queryer for the pr-fact lookup
// degradation: the policy reads the board through the Queryer seam,
// so the test degrades exactly one read without touching the store.
// Everything passes through to the real DB except the pr_facts row
// lookup, which becomes a row whose Err() is a driver error (a
// SELECT against a table that does not exist) — a failed store read,
// not a missing row.
type degradedFactQuery struct{ db store.Queryer }

func (d degradedFactQuery) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return d.db.QueryContext(ctx, query, args...)
}

func (d degradedFactQuery) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return d.db.ExecContext(ctx, query, args...)
}

func (d degradedFactQuery) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if strings.Contains(query, "pr_facts") {
		return d.db.QueryRowContext(ctx, "SELECT 1 FROM pr_fact_degradation_probe")
	}
	return d.db.QueryRowContext(ctx, query, args...)
}

func (e *autoEnv) fact(t *testing.T) *store.PRFactRow {
	t.Helper()
	rows, err := store.ListPRFacts(e.ctx, e.db, e.board, e.task)
	if err != nil {
		t.Fatalf("list facts: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("facts = %d rows, want 1", len(rows))
	}
	return rows[0]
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

// TestPolicyRefusalMarksRow — the last-gate-refusal mark (M13,
// LIA-367): a refused sweep writes the refusing gate's EXACT reason
// to the row (the board-visible trace beside awaiting_merge_since —
// the 2026-11-19 case: CI trigger paused, the row waited a day with
// the reason only in the deploy host's debug log); an identical-value
// sweep writes nothing (the no-churn law: no version bump); a changed
// reason is a row change (one bump). Refusals stay non-events.
func TestPolicyRefusalMarksRow(t *testing.T) {
	e := newAutoEnv(t)
	// The bar run is absent on the head (the CI trigger is paused):
	// the paid gate refuses with the named reason.
	e.crBody = `{"total_count":0,"check_runs":[]}`

	// The first sweep: the mark carries the exact gateRefusal reason.
	e.sweep(t)
	row := e.row(t)
	if row.LastGateRefusal == nil || *row.LastGateRefusal != "standing-bar check run absent" {
		t.Fatalf("first sweep: mark = %v, want the exact gateRefusal reason", row.LastGateRefusal)
	}
	v1, ev1 := row.Version, e.eventCount(t)

	// The second, identical sweep: the no-churn law — nothing written,
	// no version bump, no event of any kind.
	e.sweep(t)
	row = e.row(t)
	if row.LastGateRefusal == nil || *row.LastGateRefusal != "standing-bar check run absent" {
		t.Fatalf("second sweep: mark = %v, want unchanged", row.LastGateRefusal)
	}
	if row.Version != v1 {
		t.Fatalf("no-churn broken: version %d -> %d on an identical sweep", v1, row.Version)
	}
	if ev := e.eventCount(t); ev != ev1 {
		t.Fatalf("refusal sweep wrote events: %d -> %d", ev1, ev)
	}

	// A CHANGED reason is a row change: the mark updates, and the
	// version bumps exactly once.
	e.crBody = `{"total_count":1,"check_runs":[{"name":"standing-bar","status":"queued","conclusion":""}]}`
	e.sweep(t)
	row = e.row(t)
	if row.LastGateRefusal == nil || *row.LastGateRefusal != "standing-bar not completed (queued)" {
		t.Fatalf("changed refusal: mark = %v, want the new gateRefusal reason", row.LastGateRefusal)
	}
	if row.Version != v1+1 {
		t.Fatalf("changed refusal: version = %d, want %d (one bump for the change)", row.Version, v1+1)
	}
}

// TestPolicyFreeGateRefusalMarksRow — the mark is not the paid gate's
// alone: a free-gate refusal writes its own reason (the owner's queue
// sees "branch not mergeable", not nothing), and the cheap-gates-first
// law still holds (the policy's paid gate never reads — the only
// check-run traffic on the sweep is the poller's own check observation
// for the open PR, docs/github-integration.md, LIA-468).
func TestPolicyFreeGateRefusalMarksRow(t *testing.T) {
	e := newAutoEnv(t)
	e.prBody = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":false}`
	e.sweep(t)
	row := e.row(t)
	if row.LastGateRefusal == nil || *row.LastGateRefusal != "branch not mergeable" {
		t.Fatalf("mark = %v, want the free gate's reason", row.LastGateRefusal)
	}
	if n := e.runs.Load(); n != 1 {
		t.Fatalf("check-run reads = %d, want 1 (the poller's check observation only — the policy's paid gate never reads on a free-gate refusal)", n)
	}
}

// TestPolicyMergeClearsRefusal — the merge act clears the mark: a
// marked row that goes all green merges, and the reason it waited is
// no longer the row's state (it is no longer waiting on the gates).
func TestPolicyMergeClearsRefusal(t *testing.T) {
	e := newAutoEnv(t)
	e.crBody = `{"total_count":0,"check_runs":[]}`
	e.sweep(t)
	if row := e.row(t); row.LastGateRefusal == nil {
		t.Fatal("setup: the refusal sweep must have marked the row")
	}
	// CI recovers: the all-green sweep performs the merge act.
	e.crBody = greenRuns
	e.sweep(t)
	if n := e.merges.Load(); n != 1 {
		t.Fatalf("merges = %d, want 1", n)
	}
	if row := e.row(t); row.LastGateRefusal != nil {
		t.Fatalf("the merge act must clear the mark: %v", *row.LastGateRefusal)
	}
}

// TestPolicyRefusalMarkFollowsTheActiveRole — the mark belongs to the
// waiting row: leaving the active role clears it (the move's job,
// atomic with the move), and a refusal on a row outside the active
// role is a log line only — the row is not in the owner's merge
// queue, so it gets no mark.
func TestPolicyRefusalMarkFollowsTheActiveRole(t *testing.T) {
	e := newAutoEnv(t)
	e.crBody = `{"total_count":0,"check_runs":[]}`
	e.sweep(t)
	if row := e.row(t); row.LastGateRefusal == nil {
		t.Fatal("setup: the refusal sweep must have marked the row")
	}
	// The awaiting-merge mark is persisted by the next COMMITTED board
	// write (the reap's sync sets it inside the write transaction,
	// M12, LIA-218): the live agent's heartbeat is that write. Without
	// it, the release's own transaction sets the mark and its version
	// check fails on the pre-read — the heartbeat stands the row first,
	// exactly as the production wait does.
	if _, err := e.core.ClaimTask(e.ctx, e.board, e.task, "a1"); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	// The release moves the row back to ready — it leaves the active
	// role, and the mark clears atomically with the move.
	e.release(t)
	if row := e.row(t); row.LastGateRefusal != nil {
		t.Fatalf("leaving the active role must clear the mark: %v", *row.LastGateRefusal)
	}
	// The next sweep refuses on the active-status gate; the row is
	// outside the active role, so the refusal writes nothing.
	e.sweep(t)
	if row := e.row(t); row.LastGateRefusal != nil {
		t.Fatalf("a non-active row must not carry the mark: %v", *row.LastGateRefusal)
	}
}

// The happy path: every gate green → the merge act, the audit event,
// the merged fact (the observation + its wake), two check-run reads
// (the poller's check observation + the paid gate, each once —
// docs/github-integration.md, LIA-468), one pull read.
func TestPolicyAllGreenMerges(t *testing.T) {
	e := newAutoEnv(t)
	e.sweep(t)

	if e.merges.Load() != 1 {
		t.Fatalf("merge calls = %d, want 1", e.merges.Load())
	}
	if e.runs.Load() != 2 {
		t.Fatalf("check-run reads = %d, want 2 (the poller's check observation + the paid gate, each once)", e.runs.Load())
	}
	f := e.fact(t)
	if f.State != model.PRStateMerged || f.MergeCommit != "aabbcc" ||
		f.MergedAt == nil || f.ReportedBy != model.PollerActor {
		t.Fatalf("fact row: %+v", f)
	}
	evs := e.autoMergeEvents(t)
	if len(evs) != 1 {
		t.Fatalf("auto-merge events = %d, want 1", len(evs))
	}
	if evs[0].Actor != model.MergeActor {
		t.Fatalf("event actor = %q, want %q", evs[0].Actor, model.MergeActor)
	}
	d, err := evs[0].Data()
	if err != nil {
		t.Fatalf("event data: %v", err)
	}
	m := d.(map[string]any)
	if m["pr"] != "42" || m["merge_commit"] != "aabbcc" ||
		m["changed_files"] != float64(3) || m["diff_lines"] != float64(60) ||
		m["role"] != "in_progress" {
		t.Fatalf("event data: %#v (the role is the audit's: the active role pre-R4, the review role for the R4 admission)", m)
	}
	// The wake: the merged observation's pr-fact event (open→merged)
	// is what reaches the row's assignee — the policy's act is audited,
	// the fact's transition wakes.
	var prFactMerged int
	all, _ := store.ListEvents(e.ctx, e.db, e.board, 0, 100)
	for _, ev := range all {
		if ev.Kind == string(model.EventPRFact) {
			if dd, err := ev.Data(); err == nil {
				if mm, ok := dd.(map[string]any); ok && mm["to"] == model.PRStateMerged {
					prFactMerged++
				}
			}
		}
	}
	if prFactMerged != 1 {
		t.Fatalf("merged pr-fact events = %d, want 1 (the wake)", prFactMerged)
	}
	// The interval is the poller's own backoff state: the policy's
	// success touches it not at all.
	if got := e.p.Interval(); got != time.Minute {
		t.Fatalf("interval = %v after a green policy run, want the base %v", got, time.Minute)
	}
}

// The cross-repo merge act (the acceptance's second half): the row's
// artifact URL names a DIFFERENT repo than the configured one. The
// whole chain — the observation and the paid gate reads included —
// runs against the URL's repo, and the merge act itself targets it:
// the configured repo must never answer for a cross-repo artifact
// (the old behavior would merge the configured repo's PR #42).
func TestPolicyMergeTargetsArtifactURLRepo(t *testing.T) {
	e := newAutoEnv(t, func(c *Config) { c.Repo = "acme/aaa" })
	e.withArtifactURL(t, "https://github.com/acme/bbb/pull/42")
	e.sweep(t)

	if got, _ := e.mergeRepo.Load().(string); got != "acme/bbb" {
		t.Fatalf("merge act repo = %q, want acme/bbb (the artifact URL's repo — the configured repo must never answer for a cross-repo artifact)", got)
	}
	if e.merges.Load() != 1 {
		t.Fatalf("merge calls = %d, want 1", e.merges.Load())
	}
	if f := e.fact(t); f.State != model.PRStateMerged || f.MergeCommit != "aabbcc" {
		t.Fatalf("fact row: %+v", f)
	}
}

// Each free-gate refusal: the policy's paid gate never reads (the
// cheap gates come first), no merge, no auto-merge event, the fact
// stays open. The check-run traffic is the poller's own check
// observation — one read for an open PR, none for a closed one
// (docs/github-integration.md, LIA-468).
func TestPolicyFreeGateRefusals(t *testing.T) {
	cases := []struct {
		name      string
		wantState string // the fact row's state = what the poller OBSERVED (a refusal changes the act, not the observation)
		wantRuns  int    // check-run reads on the sweep (the observation only — see above)
		mut       func(e *autoEnv, t *testing.T)
	}{
		{"no-auto label (opted out)", "open", 1, func(e *autoEnv, t *testing.T) { e.withNoAutoLabel(t) }},
		{"no-auto label on the PR (the PR face)", "open", 1, func(e *autoEnv, t *testing.T) {
			e.prBody = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":true,"labels":[{"name":"no-auto"}]}`
		}},
		{"row not in the active role", "open", 1, func(e *autoEnv, t *testing.T) { e.release(t) }},
		{"pr closed", "closed", 0, func(e *autoEnv, t *testing.T) {
			e.prBody = `{"number":42,"state":"closed","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":false}`
		}},
		{"mergeable false", "open", 1, func(e *autoEnv, t *testing.T) {
			e.prBody = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":false}`
		}},
		{"mergeability pending", "open", 1, func(e *autoEnv, t *testing.T) {
			e.prBody = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10}`
		}},
		{"diff over the file bound", "open", 1, func(e *autoEnv, t *testing.T) {
			e.prBody = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":` +
				`21,"additions":50,"deletions":10,"mergeable":true}`
		}},
		{"review verdict fail", "open", 1, func(e *autoEnv, t *testing.T) { e.verdict(t, model.PRVerdictFail) }},
		{"board posture off (auto_merge.enabled=false)", "open", 1, func(e *autoEnv, t *testing.T) { e.withBoardAutoMergeOff(t) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newAutoEnv(t)
			c.mut(e, t)
			e.sweep(t)
			if e.merges.Load() != 0 {
				t.Fatalf("merge calls = %d, want 0 (%s)", e.merges.Load(), c.name)
			}
			if e.runs.Load() != int64(c.wantRuns) {
				t.Fatalf("check-run reads = %d, want %d (the observation only — the free gates refuse before the policy's paid gate)", e.runs.Load(), c.wantRuns)
			}
			if len(e.autoMergeEvents(t)) != 0 {
				t.Fatalf("auto-merge events = %d, want 0", len(e.autoMergeEvents(t)))
			}
			if f := e.fact(t); f.State != c.wantState {
				t.Fatalf("fact state = %q, want %q (the row keeps the observed state; a refusal changes the act, not the observation)", f.State, c.wantState)
			}
		})
	}
}

// TestPolicyBoardOffGate — the per-board posture (LIA-968): a board
// whose workflow sets auto_merge.enabled=false refuses every row at
// the board-off gate EVEN WHILE the server posture is on and the rest
// of the chain is green (TestPolicyAllGreenMerges proves the same row
// merges without the posture): no merge, no auto-merge event, the
// refusal mark carries the board posture's reason. enabled=true is
// equivalent to absent — the row still merges.
func TestPolicyBoardOffGate(t *testing.T) {
	t.Run("off refuses an otherwise all-green row", func(t *testing.T) {
		e := newAutoEnv(t)
		e.withBoardAutoMergeOff(t)
		e.sweep(t)
		if e.merges.Load() != 0 {
			t.Fatalf("merge calls = %d, want 0 (the board posture stands the act down)", e.merges.Load())
		}
		if evs := e.autoMergeEvents(t); len(evs) != 0 {
			t.Fatalf("auto-merge events = %d, want 0", len(evs))
		}
		row := e.row(t)
		want := "auto-merge off for this board (the board's workflow sets auto_merge.enabled=false)"
		if row.LastGateRefusal == nil || *row.LastGateRefusal != want {
			t.Fatalf("mark = %v, want the board posture's reason", row.LastGateRefusal)
		}
	})
	t.Run("true inherits — the row still merges", func(t *testing.T) {
		e := newAutoEnv(t)
		e.withBoardAutoMergeTrue(t)
		e.sweep(t)
		if e.merges.Load() != 1 {
			t.Fatalf("merge calls = %d, want 1 (enabled=true is absent-equivalent)", e.merges.Load())
		}
	})
}

// TestPolicyLineBoundNonTest — the line-bound decision end-to-end
// (the owner's decision (a) on the line bound): the bound counts the
// NON-TEST lines (the *_test.go files excluded; the count law is
// logic.NonTestLineCount). The file bound (the free gate) is
// unchanged. The degradation is fail-closed: an unreadable or
// truncated file list degrades to the PR's cumulative count — the
// pre-decision behavior — so a degraded read can only over-refuse,
// never under-refuse, and a no-test PR refuses with the pre-decision
// refusal shape byte-for-byte.
func TestPolicyLineBoundNonTest(t *testing.T) {
	// fullPageFilesBody is a FULL filesPerPage page of one-line
	// non-test files — the truncation signal (the list may be
	// partial): the line count degrades to the cumulative.
	fullPage := func() string {
		var b strings.Builder
		b.WriteByte('[')
		for i := 0; i < filesPerPage; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"filename":"f%02d.go","additions":1,"deletions":0}`, i)
		}
		b.WriteByte(']')
		return b.String()
	}
	overBound := `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":991,"deletions":20,"mergeable":true}`
	cases := []struct {
		name      string
		prBody    string
		filesBody string
		merge     int
		mark      string
		wantRuns  int
	}{
		{
			name:      "a test-heavy PR under the bound on non-test lines merges",
			prBody:    overBound,
			filesBody: `[{"filename":"a.go","additions":50,"deletions":10},{"filename":"b_test.go","additions":930,"deletions":9},{"filename":"c_test.go","additions":11,"deletions":1}]`,
			merge:     1,
			mark:      "",
			wantRuns:  2,
		},
		{
			name:      "an all-test PR merges (zero non-test lines)",
			prBody:    overBound,
			filesBody: `[{"filename":"a_test.go","additions":500,"deletions":100},{"filename":"b_test.go","additions":400,"deletions":90},{"filename":"c_test.go","additions":91,"deletions":20}]`,
			merge:     1,
			mark:      "",
			wantRuns:  2,
		},
		{
			name:      "a no-test PR over the bound refuses (the pre-decision behavior, byte-for-byte)",
			prBody:    overBound,
			filesBody: `[{"filename":"a.go","additions":900,"deletions":10},{"filename":"b.go","additions":80,"deletions":9},{"filename":"c.go","additions":11,"deletions":1}]`,
			merge:     0,
			mark:      "diff over the line bound (1011 > 1000)",
			wantRuns:  1,
		},
		{
			name:      "an unreadable file list degrades to the cumulative (fail-closed)",
			prBody:    overBound,
			filesBody: `[]`,
			merge:     0,
			mark:      "diff over the line bound (1011 > 1000)",
			wantRuns:  1,
		},
		{
			name:      "a full page truncates: the cumulative stands (fail-closed)",
			prBody:    overBound,
			filesBody: fullPage(),
			merge:     0,
			mark:      "diff over the line bound (1011 > 1000)",
			wantRuns:  1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newAutoEnv(t)
			e.prBody = c.prBody
			e.filesBody = c.filesBody
			e.sweep(t)
			if got := e.merges.Load(); got != int64(c.merge) {
				t.Fatalf("merge calls = %d, want %d", got, c.merge)
			}
			row := e.row(t)
			if c.mark == "" {
				if row.LastGateRefusal != nil {
					t.Fatalf("mark = %v, want none (the merge clears it; a pass writes nothing)", *row.LastGateRefusal)
				}
			} else if row.LastGateRefusal == nil || *row.LastGateRefusal != c.mark {
				t.Fatalf("mark = %v, want %q", row.LastGateRefusal, c.mark)
			}
			if got := e.runs.Load(); got != int64(c.wantRuns) {
				t.Fatalf("check-run reads = %d, want %d (the sweep's observation + the ci-gates read only when the line-bound gate passed)", got, c.wantRuns)
			}
		})
	}
}

// The review-verdict gate end-to-end (M12, LIA-147): a posted FAIL
// refuses the merge even with green CI and every other gate passing —
// and it refuses BEFORE the paid check-run read (the judgment outranks
// the CI, but a FAIL must not spend the one GitHub read). A pass
// verdict does not block (the gate is a safeguard against a negative
// judgment, not a second approval), and a pending one (no verdict
// reported yet) passes — deliberately: an absent reviewer never stalls
// the auto path. The missing-fact half of that law is the all-green
// test's own premise (no fact row at all = pending = pass).
func TestPolicyReviewVerdictGate(t *testing.T) {
	t.Run("fail refuses before the paid read", func(t *testing.T) {
		e := newAutoEnv(t) // green CI by default
		e.verdict(t, model.PRVerdictFail)
		e.sweep(t)
		if e.merges.Load() != 0 {
			t.Fatalf("merge calls = %d, want 0 (a FAIL verdict refuses even with green CI)", e.merges.Load())
		}
		if e.runs.Load() != 1 {
			t.Fatalf("check-run reads = %d, want 1 (the poller's check observation only — the refusal is a free gate and the policy's paid read is never spent)", e.runs.Load())
		}
		if len(e.autoMergeEvents(t)) != 0 {
			t.Fatalf("auto-merge events = %d, want 0", len(e.autoMergeEvents(t)))
		}
		if f := e.fact(t); f.State != model.PRStateOpen || f.ReviewVerdict != model.PRVerdictFail {
			t.Fatalf("fact = %+v, want state open with the verdict intact (a refusal changes the act, not the observation or the judgment)", f)
		}
		if !strings.Contains(e.logText(), "auto-merge policy: gate refused") ||
			!strings.Contains(e.logText(), "gate=review-verdict") {
			t.Fatalf("log must carry the refusal naming the gate:\n%s", e.logText())
		}
	})
	t.Run("pass verdict merges", func(t *testing.T) {
		e := newAutoEnv(t)
		e.verdict(t, model.PRVerdictPass)
		e.sweep(t)
		if e.merges.Load() != 1 {
			t.Fatalf("merge calls = %d, want 1 (a pass verdict does not block)", e.merges.Load())
		}
		if f := e.fact(t); f.State != model.PRStateMerged || f.ReviewVerdict != model.PRVerdictPass {
			t.Fatalf("fact = %+v, want merged with the verdict intact", f)
		}
	})
	t.Run("fact lookup error changes nothing", func(t *testing.T) {
		e := newAutoEnv(t)
		// Degrade the policy's pr-fact read (the Queryer seam): the
		// store read fails like a degraded backend. The law is the
		// degradation law — warn, change nothing on the board, steer
		// no interval; the row stays in the queue, the next sweep
		// re-evaluates.
		e.p.policy.db = degradedFactQuery{db: e.db}
		e.sweep(t)
		if e.merges.Load() != 0 {
			t.Fatalf("merge calls = %d, want 0 (a failed store read merges nothing)", e.merges.Load())
		}
		if e.runs.Load() != 1 {
			t.Fatalf("check-run reads = %d, want 1 (the poller's check observation only — the failure is at the policy's free read, and its paid read is never spent)", e.runs.Load())
		}
		if len(e.autoMergeEvents(t)) != 0 {
			t.Fatalf("auto-merge events = %d, want 0", len(e.autoMergeEvents(t)))
		}
		if got := e.p.Interval(); got != time.Minute {
			t.Fatalf("interval = %v, want the base %v (policy failures do not steer the poller)", got, time.Minute)
		}
		if !strings.Contains(e.logText(), "auto-merge policy: pr fact lookup") {
			t.Fatalf("log must carry the failed lookup:\n%s", e.logText())
		}
	})
}

// The verdict-staleness law (M13, LIA-492): a PASS verdict is stale
// when the PR's head moved after the verdict was reported. The
// verdict's own time is the verdict-transition event in the durable
// log; the signal is the PR's GitHub updated_at (read every sweep —
// a push moves it). A stale verdict refuses and the mark says a
// re-review is owed; a fresh one merges as today; a FAIL verdict's
// refusal stands first (the staleness check is an ADDITIONAL
// refusal, not a replacement); a pass verdict without a transition
// event (seeded like the existing helper) is fresh — no evidence of
// staleness.
func TestPolicyVerdictStaleness(t *testing.T) {
	// The PR's GitHub updated_at, controlled per case.
	openUpdated := func(ts string) string {
		return `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":true,"updated_at":"` + ts + `"}`
	}
	const verdictAt = "2026-11-13T12:00:00Z" // the verdict-transition event's time
	vt, err := time.Parse(time.RFC3339, verdictAt)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		updated_at string
		verdict    string
		event      bool // seed the verdict-transition event
		merge      int
		mark       string
	}{
		{
			name:       "a fresh pass verdict merges as today",
			updated_at: "2026-11-13T11:00:00Z",
			verdict:    model.PRVerdictPass,
			event:      true,
			merge:      1,
		},
		{
			name:       "a pass verdict goes stale when the head moves after it",
			updated_at: "2026-11-13T13:00:00Z",
			verdict:    model.PRVerdictPass,
			event:      true,
			merge:      0,
			mark:       "review verdict stale (the PR head moved after the pass verdict was reported — a re-review is owed)",
		},
		{
			name:       "a FAIL verdict still refuses first (staleness replaces nothing)",
			updated_at: "2026-11-13T13:00:00Z",
			verdict:    model.PRVerdictFail,
			event:      false,
			merge:      0,
			mark:       "review verdict fail (the reviewer's judgment on the task's PR fact)",
		},
		{
			name:       "a pass verdict without a transition event is fresh (no evidence of staleness)",
			updated_at: "2026-11-13T13:00:00Z",
			verdict:    model.PRVerdictPass,
			event:      false,
			merge:      1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newAutoEnv(t)
			e.prBody = openUpdated(c.updated_at)
			e.verdict(t, c.verdict)
			if c.event {
				e.seedVerdictEvent(t, c.verdict, vt)
			}
			e.sweep(t)
			if got := e.merges.Load(); got != int64(c.merge) {
				t.Fatalf("merge calls = %d, want %d", got, c.merge)
			}
			row := e.row(t)
			if c.mark == "" {
				if row.LastGateRefusal != nil {
					t.Fatalf("mark = %v, want none (the merge clears it; a pass writes nothing)", *row.LastGateRefusal)
				}
			} else if row.LastGateRefusal == nil || *row.LastGateRefusal != c.mark {
				t.Fatalf("mark = %v, want %q", row.LastGateRefusal, c.mark)
			}
		})
	}
}

// Each CI-gate refusal: the check-run read happens (the row passed the
// free gates), the gates are not green, no merge, no event, no
// interval steering.
func TestPolicyCIGateRefusals(t *testing.T) {
	cases := []struct {
		name string
		code int
		body string
	}{
		{"standing-bar absent", http.StatusOK, `{"total_count":1,"check_runs":[{"name":"scope-drift","status":"completed","conclusion":"success"}]}`},
		{"standing-bar failed", http.StatusOK, `{"total_count":2,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"failure"},{"name":"scope-drift","status":"completed","conclusion":"success"}]}`},
		{"standing-bar in flight", http.StatusOK, `{"total_count":2,"check_runs":[{"name":"standing-bar","status":"in_progress","conclusion":""},{"name":"scope-drift","status":"completed","conclusion":"success"}]}`},
		{"check-run read 403 (the pre-revisit PAT)", http.StatusForbidden, `{"message":"Forbidden"}`},
		{"check-run read 500", http.StatusInternalServerError, `{"message":"boom"}`},
		{"empty check-run list", http.StatusOK, `{"total_count":0,"check_runs":[]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newAutoEnv(t)
			e.crCode = c.code
			e.crBody = c.body
			e.sweep(t)
			if e.merges.Load() != 0 {
				t.Fatalf("merge calls = %d, want 0 (%s)", e.merges.Load(), c.name)
			}
			if len(e.autoMergeEvents(t)) != 0 {
				t.Fatalf("auto-merge events = %d, want 0", len(e.autoMergeEvents(t)))
			}
			if f := e.fact(t); f.State != model.PRStateOpen {
				t.Fatalf("fact state = %q, want open", f.State)
			}
			// Degradation: the policy's gate-read failure (the 403 /
			// 500 cases) steers no interval — the poller's backoff is
			// the fact-observation's, and the pull read succeeded.
			if got := e.p.Interval(); got != time.Minute {
				t.Fatalf("interval = %v, want the base %v (policy failures do not steer the poller)", got, time.Minute)
			}
		})
	}
}

// The non-blocking signal law (owner decision 2026-11-12, the PR #123
// instance): the scope-drift run — red, neutral, in flight or absent
// on the head commit — never refuses the paid gate. The bar run is
// the ONLY run the ci-gates gate reads: a green bar merges, whatever
// the signal says (the red stays in the PR's check list feeding the
// owner's queue).
func TestPolicyScopeDriftSignalNeverBlocks(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"scope-drift red", `{"total_count":2,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"success"},{"name":"scope-drift","status":"completed","conclusion":"failure"}]}`},
		{"scope-drift neutral", `{"total_count":2,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"success"},{"name":"scope-drift","status":"completed","conclusion":"neutral"}]}`},
		{"scope-drift in flight", `{"total_count":2,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"success"},{"name":"scope-drift","status":"in_progress","conclusion":""}]}`},
		{"scope-drift absent", `{"total_count":1,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"success"}]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newAutoEnv(t)
			e.crBody = c.body
			e.sweep(t)
			if e.merges.Load() != 1 {
				t.Fatalf("merge calls = %d, want 1 (the scope-drift signal never blocks; the bar is green)", e.merges.Load())
			}
			if len(e.autoMergeEvents(t)) != 1 {
				t.Fatalf("auto-merge events = %d, want 1", len(e.autoMergeEvents(t)))
			}
			if f := e.fact(t); f.State != model.PRStateMerged {
				t.Fatalf("fact state = %q, want merged", f.State)
			}
		})
	}
}

// The multi-run bar check (M13, LIA-494): the knob's comma-separated
// list makes EVERY listed run a merge requirement — one red, in-flight
// or absent (in bar mode) listed run refuses, and the refusal mark
// names the specific run to fix. The proof relaxation is per run: an
// absent listed run is tolerated only in relaxed mode, and the merge's
// recorded proof is relaxed when at least one listed run was
// absent-and-tolerated. The scope-drift run stays the non-blocking
// signal whatever the list says, and the single-name law is untouched
// (the existing CI-gate tests pin it).
func TestPolicyMultiBarChecks(t *testing.T) {
	const twoBars = "standing-bar,sec"
	cases := []struct {
		name  string
		body  string
		proof string // "" = bar mode (the default)
		merge int    // the expected merge calls
		mark  string
	}{
		{"both green merges", `{"total_count":2,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"success"},{"name":"sec","status":"completed","conclusion":"success"}]}`, "", 1, ""},
		{"second red refuses and names it", `{"total_count":2,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"success"},{"name":"sec","status":"completed","conclusion":"failure"}]}`, "", 0, "sec conclusion failure"},
		{"first red refuses and names it", `{"total_count":2,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"failure"},{"name":"sec","status":"completed","conclusion":"success"}]}`, "", 0, "standing-bar conclusion failure"},
		{"second in flight refuses", `{"total_count":2,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"success"},{"name":"sec","status":"in_progress","conclusion":""}]}`, "", 0, "sec not completed (in_progress)"},
		{"one absent in bar mode refuses", `{"total_count":1,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"success"}]}`, "", 0, "sec check run absent"},
		{"absent second run merges on the relaxed proof", `{"total_count":1,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"success"}]}`, model.AutoMergeProofRelaxed, 1, ""},
		{"red run still refuses in relaxed mode", `{"total_count":2,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"success"},{"name":"sec","status":"completed","conclusion":"failure"}]}`, model.AutoMergeProofRelaxed, 0, "sec conclusion failure"},
		{"scope-drift red never blocks a green list", `{"total_count":3,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"success"},{"name":"sec","status":"completed","conclusion":"success"},{"name":"scope-drift","status":"completed","conclusion":"failure"}]}`, "", 1, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newAutoEnv(t, func(cfg *Config) { cfg.BarCheckName = twoBars })
			if c.proof != "" {
				e.withProofMode(t, c.proof)
			}
			e.crBody = c.body
			e.sweep(t)
			if got := e.merges.Load(); got != int64(c.merge) {
				t.Fatalf("merge calls = %d, want %d", got, c.merge)
			}
			row := e.row(t)
			switch {
			case c.mark == "":
				if row.LastGateRefusal != nil && *row.LastGateRefusal != "" {
					t.Fatalf("mark = %q, want none (the merge clears it; a pass writes nothing)", *row.LastGateRefusal)
				}
			default:
				if row.LastGateRefusal == nil || *row.LastGateRefusal != c.mark {
					t.Fatalf("mark = %v, want %q (the mark names the specific failing run)", row.LastGateRefusal, c.mark)
				}
			}
			// The audit: a merged row's event records which proof
			// backed the merge — relaxed when a listed run was
			// absent-and-tolerated, bar otherwise.
			if c.merge == 1 {
				evs := e.autoMergeEvents(t)
				if len(evs) != 1 {
					t.Fatalf("auto-merge events = %d, want 1", len(evs))
				}
				d, err := evs[0].Data()
				if err != nil {
					t.Fatalf("event data: %v", err)
				}
				wantProof := model.AutoMergeProofBar
				if c.proof == model.AutoMergeProofRelaxed {
					wantProof = model.AutoMergeProofRelaxed
				}
				if m := d.(map[string]any); m["proof"] != wantProof {
					t.Fatalf("event data proof = %v, want %q", m["proof"], wantProof)
				}
			}
		})
	}
}

// The relaxed proof mode (M13, LIA-368): the board's explicit setting
// tolerates the bar run's ABSENCE — the proof is the PR's own good
// shape (the free gates), and the audit event records which proof
// backed the merge. Counter-evidence still refuses: a run that exists
// and is red or in flight refuses even in relaxed mode. A green run
// records the bar proof, whatever the mode.
func TestPolicyRelaxedProofMode(t *testing.T) {
	t.Run("absent run merges on the relaxed proof", func(t *testing.T) {
		e := newAutoEnv(t)
		e.withProofMode(t, model.AutoMergeProofRelaxed)
		e.crBody = `{"total_count":0,"check_runs":[]}`
		e.sweep(t)
		if e.merges.Load() != 1 {
			t.Fatalf("merge calls = %d, want 1 (the absent bar run is tolerated in relaxed mode)", e.merges.Load())
		}
		evs := e.autoMergeEvents(t)
		if len(evs) != 1 {
			t.Fatalf("auto-merge events = %d, want 1", len(evs))
		}
		d, err := evs[0].Data()
		if err != nil {
			t.Fatalf("event data: %v", err)
		}
		if m := d.(map[string]any); m["proof"] != model.AutoMergeProofRelaxed {
			t.Fatalf("event data proof = %v, want %q (the audit shows the weaker proof was a conscious choice)", m["proof"], model.AutoMergeProofRelaxed)
		}
		if f := e.fact(t); f.State != model.PRStateMerged {
			t.Fatalf("fact state = %q, want merged", f.State)
		}
	})
	t.Run("red run still refuses in relaxed mode", func(t *testing.T) {
		e := newAutoEnv(t)
		e.withProofMode(t, model.AutoMergeProofRelaxed)
		e.crBody = `{"total_count":1,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"failure"}]}`
		e.sweep(t)
		if e.merges.Load() != 0 {
			t.Fatalf("merge calls = %d, want 0 (relaxed tolerates absent proof, never counter-evidence)", e.merges.Load())
		}
		if len(e.autoMergeEvents(t)) != 0 {
			t.Fatalf("auto-merge events = %d, want 0", len(e.autoMergeEvents(t)))
		}
		if f := e.fact(t); f.State != model.PRStateOpen {
			t.Fatalf("fact state = %q, want open", f.State)
		}
	})
	t.Run("in-flight run still refuses in relaxed mode", func(t *testing.T) {
		e := newAutoEnv(t)
		e.withProofMode(t, model.AutoMergeProofRelaxed)
		e.crBody = `{"total_count":1,"check_runs":[{"name":"standing-bar","status":"in_progress","conclusion":""}]}`
		e.sweep(t)
		if e.merges.Load() != 0 {
			t.Fatalf("merge calls = %d, want 0 (an in-flight run is not an absence)", e.merges.Load())
		}
	})
	t.Run("green run records the bar proof", func(t *testing.T) {
		e := newAutoEnv(t)
		e.withProofMode(t, model.AutoMergeProofRelaxed)
		// greenRuns is the default crBody (the bar green).
		e.sweep(t)
		if e.merges.Load() != 1 {
			t.Fatalf("merge calls = %d, want 1", e.merges.Load())
		}
		evs := e.autoMergeEvents(t)
		if len(evs) != 1 {
			t.Fatalf("auto-merge events = %d, want 1", len(evs))
		}
		d, err := evs[0].Data()
		if err != nil {
			t.Fatalf("event data: %v", err)
		}
		if m := d.(map[string]any); m["proof"] != model.AutoMergeProofBar {
			t.Fatalf("event data proof = %v, want %q (a green run is the bar proof)", m["proof"], model.AutoMergeProofBar)
		}
	})
	t.Run("bar mode set explicitly still refuses the absent run", func(t *testing.T) {
		e := newAutoEnv(t)
		e.withProofMode(t, model.AutoMergeProofBar)
		e.crBody = `{"total_count":0,"check_runs":[]}`
		e.sweep(t)
		if e.merges.Load() != 0 {
			t.Fatalf("merge calls = %d, want 0 (the bar mode is today's law, byte-for-byte)", e.merges.Load())
		}
	})
}

// The merge act itself fails: a conflict (the expected race) and a
// forbidden (the token's scope is wrong). Either way: nothing on the
// board changes — no fact merge, no event, no interval steering. The
// row stays in the owner's queue; the next sweep re-evaluates.
func TestPolicyMergeFailuresChangeNothing(t *testing.T) {
	for _, c := range []struct {
		name    string
		code    int
		body    string
		message string // the WARN line's message field (the JSON "message")
	}{
		{"conflict (405)", http.StatusMethodNotAllowed, `{"message":"Pull Request is not mergeable"}`, "Pull Request is not mergeable"},
		{"forbidden (403)", http.StatusForbidden, `{"message":"Forbidden"}`, "Forbidden"},
		{"rate limited (429)", http.StatusTooManyRequests, `{"message":"secondary rate limit"}`, "secondary rate limit"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newAutoEnv(t)
			e.mergeCode = c.code
			e.mergeBody = c.body
			e.sweep(t)
			if e.merges.Load() != 1 {
				t.Fatalf("merge attempts = %d, want 1 (the act was attempted)", e.merges.Load())
			}
			if len(e.autoMergeEvents(t)) != 0 {
				t.Fatalf("a failed merge leaves no audit event (the act did not happen)")
			}
			if f := e.fact(t); f.State != model.PRStateOpen {
				t.Fatalf("fact state = %q, want open (a failed merge never changes the fact)", f.State)
			}
			if got := e.p.Interval(); got != time.Minute {
				t.Fatalf("interval = %v, want the base (a merge failure steers no backoff)", got)
			}
			// The WARN line carries the HTTP-level detail (M12, LIA-238):
			// the status code + the redacted message snippet — the class
			// alone cannot tell a GitHub 404 from an intermediary's.
			// (The message's rendering is slog's: values with spaces are
			// quoted — so the assertion checks the text, not the format.)
			var warn string
			for _, line := range strings.Split(e.logText(), "\n") {
				if strings.Contains(line, "auto-merge policy: merge failed") {
					warn = line
				}
			}
			if warn == "" {
				t.Fatalf("log must carry the merge-failure WARN:\n%s", e.logText())
			}
			if !strings.Contains(warn, fmt.Sprintf("status=%d", c.code)) {
				t.Errorf("WARN line must carry status=%d:\n%s", c.code, warn)
			}
			if !strings.Contains(warn, "message=") || !strings.Contains(warn, c.message) {
				t.Errorf("WARN line must carry the message %q:\n%s", c.message, warn)
			}
		})
	}
}

// Re-observation after a merge: the fact is already merged (a row
// whose PR merged out-of-band, e.g. by the owner). The policy sees a
// non-open PR and refuses — the idempotence law (a merged PR is never
// re-merged, the act is one-shot).
func TestPolicyDoesNotReMerge(t *testing.T) {
	e := newAutoEnv(t)
	e.prBody = `{"number":42,"state":"closed","merged":true,"merged_at":"2026-11-08T10:00:00Z","merge_commit_sha":"c0ffee1"}`
	e.sweep(t)
	if e.merges.Load() != 0 {
		t.Fatalf("merge calls = %d, want 0 (a merged PR is never re-merged)", e.merges.Load())
	}
	if e.runs.Load() != 0 {
		t.Fatalf("check-run reads = %d, want 0 (a non-open PR refuses at the free gates)", e.runs.Load())
	}
}

// The opt-in: without a credential the policy never constructs
// (PolicyEnabled false — no poller, zero outbound calls); with the
// poller's own credential, it is on (one credential serves both the
// gate reads and the merge act, single-credential mode, LIA-208).
func TestPolicyEnabledOnlyWithCredential(t *testing.T) {
	db, _ := store.Open(filepath.Join(t.TempDir(), "gate.db"))
	defer db.Close()
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	core := logic.New(db)
	if _, err := core.CreateBoard(context.Background(), model.BoardSpec{
		Key: "t", Name: "t", Prefix: "T", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}
	off := New(Config{}, db, core, discardLog())
	if off.PolicyEnabled() {
		t.Fatal("no credential = policy off")
	}
	on := New(Config{Token: "tok"}, db, core, discardLog())
	if !on.PolicyEnabled() {
		t.Fatal("the policy must be on with the poller's credential")
	}
}

// The gate chain's pure law: gateRefusal names the refusal when the
// bar run is not green — and says nothing about the scope-drift run:
// a red (or absent) signal never refuses (the non-blocking signal law,
// owner decision 2026-11-12).
func TestGateRefusal(t *testing.T) {
	sco := func(conclusion string) CheckRun {
		return CheckRun{Name: "scope-drift", Status: "completed", Conclusion: conclusion}
	}
	cases := []struct {
		runs []CheckRun
		want string
	}{
		{[]CheckRun{
			{Name: barCheckName, Status: "completed", Conclusion: "success"},
			sco("success"),
		}, ""},
		{nil, barCheckName + " check run absent"},
		{[]CheckRun{sco("success")}, barCheckName + " check run absent"},
		{[]CheckRun{
			{Name: barCheckName, Status: "in_progress"},
			sco("success"),
		}, barCheckName + " not completed (in_progress)"},
		{[]CheckRun{
			{Name: barCheckName, Status: "completed", Conclusion: "neutral"},
			sco("success"),
		}, barCheckName + " conclusion neutral"},
		{[]CheckRun{
			{Name: barCheckName, Status: "completed", Conclusion: "success"},
			sco("failure"),
		}, ""},
		{[]CheckRun{
			{Name: barCheckName, Status: "completed", Conclusion: "failure"},
			sco("success"),
		}, barCheckName + " conclusion failure"},
	}
	for _, c := range cases {
		ok, got := gateRefusal(c.runs, barCheckName)
		if got != c.want || ok != (c.want == "") {
			t.Fatalf("gateRefusal(%#v) = (%v, %q), want (%v, %q)", c.runs, ok, got, c.want == "", c.want)
		}
	}
}

// The knob's parse law (M13, LIA-494): a single name stays one entry
// (today's default law, byte-for-byte), a comma-separated list trims
// whitespace, drops empty parts and duplicates (order kept), and an
// empty result is the default standing-bar (zero config = the LIA-130
// defaults).
func TestParseBarChecks(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{"", []string{barCheckName}},
		{"   ", []string{barCheckName}},
		{"my-bar", []string{"my-bar"}},
		{"a,b", []string{"a", "b"}},
		{" a , b , ", []string{"a", "b"}},
		{"a,a,b,a", []string{"a", "b"}},
	}
	for _, c := range cases {
		got := parseBarChecks(c.raw)
		if len(got) != len(c.want) {
			t.Fatalf("parseBarChecks(%q) = %v, want %v", c.raw, got, c.want)
		}
		for i := range c.want {
			if got[i] != c.want[i] {
				t.Fatalf("parseBarChecks(%q) = %v, want %v", c.raw, got, c.want)
			}
		}
	}
}

// The client's extended read: the pull body's policy fields (head SHA,
// diff size, mergeability) parse into the Pull struct.
func TestGetPullPolicyFields(t *testing.T) {
	body := `{"number":7,"state":"open","merged":false,"head":{"sha":"abc123"},"changed_files":4,"additions":100,"deletions":25,"mergeable":true}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "5000")
		io.WriteString(w, body)
	}))
	defer srv.Close()
	c := NewClient("tok")
	c.BaseURL = srv.URL
	pr, _, err := c.GetPull(context.Background(), "o/r", 7)
	if err != nil {
		t.Fatalf("get pull: %v", err)
	}
	if pr.HeadSHA != "abc123" || pr.ChangedFiles != 4 || pr.Additions != 100 || pr.Deletions != 25 {
		t.Fatalf("pull fields: %+v", pr)
	}
	if pr.Mergeable == nil || !*pr.Mergeable {
		t.Fatalf("mergeable = %v, want true", pr.Mergeable)
	}
}

// The client's check-run read: the parse, the rate header, and the
// failure classes (a 403 without a rate-limit tell is unauthorized —
// the pre-revisit PAT's missing checks permission).
// errTransport is a RoundTripper that always fails (the transport-level
// failure the client must classify as unreachable).
type errTransport struct{}

func (errTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("transport down")
}

// errBody is a body that fails on read.
type errBody struct{}

func (errBody) Read([]byte) (int, error) { return 0, errors.New("read down") }
func (errBody) Close() error             { return nil }

// readErrTransport answers 200 with a body that fails on read (the
// body-read failure the client must classify as unreachable).
type readErrTransport struct{}

func (readErrTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       errBody{},
	}, nil
}
func TestGetCheckRuns(t *testing.T) {
	cases := []struct {
		name    string
		code    int
		body    string
		remain  string
		rt      http.RoundTripper // non-nil: the transport, instead of the stub server
		badURL  bool              // a BaseURL that fails request construction
		wantErr *PollError
		want    []CheckRun
	}{
		{
			name: "green",
			code: http.StatusOK,
			body: `{"total_count":2,"check_runs":[{"name":"a","status":"completed","conclusion":"success"},{"name":"b","status":"queued","conclusion":""}]}`,
			want: []CheckRun{
				{Name: "a", Status: "completed", Conclusion: "success"},
				{Name: "b", Status: "queued", Conclusion: ""},
			},
		},
		{"404", http.StatusNotFound, `{"message":"Not Found"}`, "", nil, false, &PollError{Class: model.PRErrorNotFound}, nil},
		{"403 rate limit", http.StatusForbidden, `{"message":"API rate limit exceeded"}`, "0", nil, false, &PollError{Class: model.PRErrorRateLimited}, nil},
		{"403 no permission", http.StatusForbidden, `{"message":"Forbidden"}`, "5000", nil, false, &PollError{Class: model.PRErrorUnauthorized}, nil},
		{"401", http.StatusUnauthorized, `{"message":"Bad credentials"}`, "", nil, false, &PollError{Class: model.PRErrorUnauthorized}, nil},
		{"500", http.StatusInternalServerError, `{"message":"boom"}`, "", nil, false, &PollError{Class: model.PRErrorUnreachable}, nil},
		{"429", http.StatusTooManyRequests, `{"message":"secondary rate limit"}`, "", nil, false, &PollError{Class: model.PRErrorRateLimited}, nil},
		{"bad 200 body", http.StatusOK, `not-json`, "", nil, false, &PollError{Class: model.PRErrorUnreachable}, nil},
		{"transport down", 0, "", "", errTransport{}, false, &PollError{Class: model.PRErrorUnreachable}, nil},
		{"body read down", 0, "", "", readErrTransport{}, false, &PollError{Class: model.PRErrorUnreachable}, nil},
		{"bad URL", 0, "", "", nil, true, &PollError{Class: model.PRErrorUnreachable}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl := NewClient("tok")
			if c.rt != nil {
				cl.HTTP = &http.Client{Transport: c.rt}
			} else if c.badURL {
				cl.BaseURL = "://bad"
			} else {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if c.remain != "" {
						w.Header().Set("X-RateLimit-Remaining", c.remain)
					}
					w.WriteHeader(c.code)
					io.WriteString(w, c.body)
				}))
				defer srv.Close()
				cl.BaseURL = srv.URL
			}
			got, rate, err := cl.GetCheckRuns(context.Background(), "o/r", "sha1")
			if c.wantErr != nil {
				pe := IsPollError(err)
				if pe == nil || pe.Class != c.wantErr.Class {
					t.Fatalf("err = %v, want class %q", err, c.wantErr.Class)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if len(got) != len(c.want) {
				t.Fatalf("runs = %d, want %d", len(got), len(c.want))
			}
			for i := range c.want {
				if got[i] != c.want[i] {
					t.Fatalf("run %d = %+v, want %+v", i, got[i], c.want[i])
				}
			}
			if c.name == "green" && rate.Remaining != -1 {
				t.Fatalf("rate = %+v (no header = unknown)", rate)
			}
		})
	}
}

// The merger's act: the 200 (the squash method is requested, the sha
// returned) and the failure classes (conflict / forbidden /
// rate-limited / not-found / unreachable), a class never the message.
func TestMergerMergePull(t *testing.T) {
	var method, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.Header().Set("X-RateLimit-Remaining", "5000")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"sha":"aabbcc","merged":true}`)
	}))
	defer srv.Close()
	m := NewMerger("mtok")
	m.BaseURL = srv.URL
	sha, err := m.MergePull(context.Background(), "o/r", 7)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if sha != "aabbcc" {
		t.Fatalf("sha = %q, want aabbcc", sha)
	}
	if method != http.MethodPut {
		t.Fatalf("method = %q, want PUT", method)
	}
	if !strings.Contains(body, `"merge_method":"squash"`) {
		t.Fatalf("the merge act must request the squash method (the repo's history convention), got %q", body)
	}
}

// The merger's failure classes.
func TestMergerFailureClasses(t *testing.T) {
	cases := []struct {
		name string
		code int
		body string
		want string
	}{
		{"conflict", http.StatusMethodNotAllowed, `{"message":"Pull Request is not mergeable"}`, MergeConflict},
		{"forbidden", http.StatusForbidden, `{"message":"Forbidden"}`, MergeForbidden},
		{"rate limited", http.StatusTooManyRequests, `{"message":"secondary rate limit"}`, MergeRateLimited},
		{"not found", http.StatusNotFound, `{"message":"Not Found"}`, MergeNotFound},
		{"unreachable 500", http.StatusInternalServerError, `{"message":"boom"}`, MergeUnreachable},
		{"200 but not merged", http.StatusOK, `{"sha":"","merged":false}`, MergeUnreachable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.code)
				io.WriteString(w, c.body)
			}))
			defer srv.Close()
			m := NewMerger("mtok")
			m.BaseURL = srv.URL
			if _, err := m.MergePull(context.Background(), "o/r", 7); err == nil {
				t.Fatalf("merge must fail (%s)", c.name)
			} else if me := IsMergeError(err); me == nil || me.Class != c.want {
				t.Fatalf("err class = %v, want %q", err, c.want)
			}
		})
	}
}

// denyGate is a TEST-ONLY Gate: it refuses everything, unconditionally.
// It is the extensibility pin (M11, LIA-137, design §9 — the gate law):
// a new safeguard is a new Gate implementation in the closed
// vocabulary, and the policy must honor a registered gate exactly like
// a production one — a refusal names the gate, it stops the chain
// before the paid gate, and it changes nothing on the board.
type denyGate struct{}

func (denyGate) Name() string { return "deny" }

func (denyGate) Eval(context.Context, *GateInput) (bool, string) {
	return false, "test-only deny gate"
}

// The gate law, pinned: a test-only Gate appended to the chain refuses
// the row — the policy's paid gate never reads (the refusal is in the
// free phase; the only check-run traffic is the poller's check
// observation, docs/github-integration.md, LIA-468), no merge, no event —
// and the refusal is observable: the policy's log line names the gate.
// The production gate set is otherwise untouched (the default config
// still assembles the LIA-130 chain).
func TestPolicyTestOnlyGateRefuses(t *testing.T) {
	e := newAutoEnv(t)
	if len(e.p.policy.free) != 8 {
		t.Fatalf("free gates = %d, want 8 (the production set, frozen off)", len(e.p.policy.free))
	}
	e.p.policy.free = append(e.p.policy.free, denyGate{})
	e.sweep(t)
	if e.merges.Load() != 0 {
		t.Fatalf("merge calls = %d, want 0 (a registered gate refused)", e.merges.Load())
	}
	if e.runs.Load() != 1 {
		t.Fatalf("check-run reads = %d, want 1 (the observation only — a free-gate refusal stops the policy's chain before its paid read)", e.runs.Load())
	}
	if len(e.autoMergeEvents(t)) != 0 {
		t.Fatalf("auto-merge events = %d, want 0", len(e.autoMergeEvents(t)))
	}
	if f := e.fact(t); f.State != model.PRStateOpen {
		t.Fatalf("fact state = %q, want open (a refusal changes the act, not the observation)", f.State)
	}
	// The refusal is the policy's debug line, carrying the gate's name.
	if !strings.Contains(e.logText(), "auto-merge policy: gate refused") ||
		!strings.Contains(e.logText(), "gate=deny") {
		t.Fatalf("log must carry the gate refusal naming the gate:\n%s", e.logText())
	}
}

// The freeze (the operator's kill switch, M11, LIA-137): set, the
// policy refuses EVERY row — its paid gate never reads (the refusal is
// the first free gate; the only check-run traffic is the poller's
// check observation, docs/github-integration.md, LIA-468), no merge, no
// event; the refusal names "frozen".
func TestPolicyFrozenRefusesEveryRow(t *testing.T) {
	e := newAutoEnv(t, func(c *Config) { c.Frozen = true })
	if fg, ok := e.p.policy.free[0].(frozenGate); !ok || fg.Name() != "frozen" {
		t.Fatalf("frozen gate must be FIRST in the chain (it refuses before any other gate runs)")
	}
	e.sweep(t)
	if e.merges.Load() != 0 {
		t.Fatalf("merge calls = %d, want 0 (frozen)", e.merges.Load())
	}
	if e.runs.Load() != 1 {
		t.Fatalf("check-run reads = %d, want 1 (the observation only — the freeze refuses before the policy's paid gate)", e.runs.Load())
	}
	if len(e.autoMergeEvents(t)) != 0 {
		t.Fatalf("auto-merge events = %d, want 0", len(e.autoMergeEvents(t)))
	}
	if f := e.fact(t); f.State != model.PRStateOpen {
		t.Fatalf("fact state = %q, want open", f.State)
	}
	if !strings.Contains(e.logText(), "gate=frozen") {
		t.Fatalf("log must carry the frozen refusal:\n%s", e.logText())
	}
}

// TestPolicyAutoMergeOffRefusesEveryRow — the posture gate (the
// perimeter law: the merge act is opt-in, default off): with the
// posture off, the chain refuses every row at the off gate — no paid
// read is spent, no merge call is made, and the refusal is marked on
// the row with the named reason (the no-auto face: the owner's queue
// reads why the row waits, not a silent stall).
func TestPolicyAutoMergeOffRefusesEveryRow(t *testing.T) {
	e := newAutoEnv(t, func(c *Config) { c.AutoMergeOn = false })
	if og, ok := e.p.policy.free[0].(autoMergeOffGate); !ok || og.Name() != "auto-merge-off" {
		t.Fatalf("off gate must be FIRST in the chain (posture off, frozen off)")
	}
	e.sweep(t)
	if n := e.merges.Load(); n != 0 {
		t.Fatalf("off posture merged: %d merge calls, want 0 (the act is opt-in)", n)
	}
	if n := e.files.Load(); n != 0 {
		t.Fatalf("off posture spent the file-list read: %d, want 0 (the paid chain never runs)", n)
	}
	if n := e.runs.Load(); n != 1 {
		t.Fatalf("check-run reads = %d, want 1 (the poller's own check observation only — the policy's paid chain never runs on an off posture)", n)
	}
	if len(e.autoMergeEvents(t)) != 0 {
		t.Fatalf("auto-merge events = %d, want 0", len(e.autoMergeEvents(t)))
	}
	if f := e.fact(t); f.State != model.PRStateOpen {
		t.Fatalf("fact state = %q, want open (the act never ran)", f.State)
	}
	row := e.row(t)
	if row.LastGateRefusal == nil || *row.LastGateRefusal != "auto-merge off (the merge act is opt-in — set LIAISELY_AUTO_MERGE=on to enable it)" {
		t.Fatalf("refusal not marked with the named reason: %v", row.LastGateRefusal)
	}
}

// TestPolicyFrozenPrecedesOff — with both set (the posture off AND
// the kill switch), the emergency keeps its gate-0 seat: the refusal
// names frozen, not the off posture.
func TestPolicyFrozenPrecedesOff(t *testing.T) {
	e := newAutoEnv(t, func(c *Config) { c.Frozen = true; c.AutoMergeOn = false })
	if fg, ok := e.p.policy.free[0].(frozenGate); !ok || fg.Name() != "frozen" {
		t.Fatalf("frozen gate must stay FIRST (the emergency keeps its seat ahead of the off gate)")
	}
	e.sweep(t)
	if n := e.merges.Load(); n != 0 {
		t.Fatalf("frozen+off merged: %d, want 0", n)
	}
	row := e.row(t)
	if row.LastGateRefusal == nil || !strings.HasPrefix(*row.LastGateRefusal, "frozen") {
		t.Fatalf("frozen should name the refusal first: %v", row.LastGateRefusal)
	}
}

// The operator config (M11, LIA-137, design §9): zero config = the
// documented defaults (byte-for-byte the LIA-130 chain); explicit
// values assemble the operator's chain (the knobs land on the right
// gates, and the freeze gate sits first when set).
func TestPolicyGateChainConfig(t *testing.T) {
	discard := discardLog()
	// Posture ON (the explicit opt-in), no frozen: the eight-gate
	// chain — board-off first (LIA-968), then no-auto-label.
	p := NewPolicy(Config{Token: "tok", AutoMergeOn: true}, nil, nil, discard)
	if len(p.free) != 8 {
		t.Fatalf("free gates = %d, want 8 (posture on, frozen off)", len(p.free))
	}
	if _, ok := p.free[0].(boardOffGate); !ok {
		t.Fatalf("gate 0 = %+v, want boardOffGate first (the per-board posture, LIA-968)", p.free[0])
	}
	if lg, ok := p.free[1].(noAutoLabelGate); !ok || lg.optOut != NoAutoLabel {
		t.Fatalf("gate 1 = %+v, want noAutoLabelGate{optOut: %q}", p.free[1], NoAutoLabel)
	}
	if _, ok := p.free[2].(riskGate); !ok {
		t.Fatalf("gate 2 = %T, want the risk-level gate (M13, LIA-575) third in the free phase", p.free[2])
	}
	if dg, ok := p.free[6].(diffBoundFilesGate); !ok || dg.baseFiles != MaxAutoChangedFiles {
		t.Fatalf("gate 6 = %+v, want the file bound at the documented default", p.free[6])
	}
	if _, ok := p.free[7].(reviewVerdictGate); !ok {
		t.Fatalf("gate 7 = %+v, want the review-verdict gate LAST in the free phase", p.free[7])
	}
	if len(p.paid) != 3 {
		t.Fatalf("paid gates = %d, want 3 (the paid chain: line-bound, sensitive-paths, then ci-gates)", len(p.paid))
	}
	if dgl, ok := p.paid[0].(diffBoundLinesGate); !ok || dgl.baseLines != MaxAutoDiffLines {
		t.Fatalf("paid gate 0 = %+v, want the line bound at the documented default", p.paid[0])
	}
	if spg, ok := p.paid[1].(sensitivePathsGate); !ok || len(spg.paths) != len(SensitivePaths) {
		t.Fatalf("paid gate 1 = %+v, want the sensitive-paths gate with the default list", p.paid[1])
	}
	if cg, ok := p.paid[2].(ciGatesGate); !ok || len(cg.bars) != 1 || cg.bars[0] != barCheckName {
		t.Fatalf("paid gate 2 = %+v, want the default check name", p.paid[2])
	}
	// Posture OFF (the default — the perimeter law): the off gate
	// sits ahead of the eight, frozen off.
	pOff := NewPolicy(Config{Token: "tok"}, nil, nil, discard)
	if len(pOff.free) != 9 {
		t.Fatalf("free gates = %d, want 9 (off + the eight, frozen off)", len(pOff.free))
	}
	if og, ok := pOff.free[0].(autoMergeOffGate); !ok || og.Name() != "auto-merge-off" {
		t.Fatalf("gate 0 = %+v, want autoMergeOffGate first", pOff.free[0])
	}
	if _, ok := pOff.free[1].(boardOffGate); !ok {
		t.Fatalf("gate 1 = %+v, want boardOffGate behind the off gate (LIA-968)", pOff.free[1])
	}
	if lg, ok := pOff.free[2].(noAutoLabelGate); !ok || lg.optOut != NoAutoLabel {
		t.Fatalf("gate 2 = %+v, want noAutoLabelGate behind the posture gates", pOff.free[2])
	}
	if _, ok := pOff.free[8].(reviewVerdictGate); !ok {
		t.Fatalf("gate 8 = %+v, want the review-verdict gate LAST in the free phase", pOff.free[8])
	}
	// Explicit knobs, posture ON: the operator's values, the frozen
	// gate first, the off gate absent.
	p2 := NewPolicy(Config{
		Token:       "tok",
		NoAutoLabel: "mylabel", MaxChangedFiles: 5, MaxDiffLines: 50,
		BarCheckName: "my-bar", Frozen: true, AutoMergeOn: true,
	}, nil, nil, discard)
	if len(p2.free) != 9 {
		t.Fatalf("free gates = %d, want 9 (frozen + the eight, posture on)", len(p2.free))
	}
	if fg, ok := p2.free[0].(frozenGate); !ok || fg.Name() != "frozen" {
		t.Fatalf("gate 0 = %+v, want frozenGate first", p2.free[0])
	}
	if _, ok := p2.free[1].(boardOffGate); !ok {
		t.Fatalf("gate 1 = %+v, want boardOffGate behind the frozen gate (LIA-968)", p2.free[1])
	}
	if lg, ok := p2.free[2].(noAutoLabelGate); !ok || lg.optOut != "mylabel" {
		t.Fatalf("gate 2 = %+v, want noAutoLabelGate{optOut: %q}", p2.free[2], "mylabel")
	}
	if _, ok := p2.free[3].(riskGate); !ok {
		t.Fatalf("gate 3 = %T, want the risk-level gate behind the opt-out (frozen shift)", p2.free[3])
	}
	if dg, ok := p2.free[7].(diffBoundFilesGate); !ok || dg.baseFiles != 5 {
		t.Fatalf("gate 7 = %+v, want the operator file bound", p2.free[7])
	}
	if _, ok := p2.free[8].(reviewVerdictGate); !ok {
		t.Fatalf("gate 8 = %+v, want the review-verdict gate LAST in the free phase (after the frozen shift)", p2.free[8])
	}
	if len(p2.paid) != 3 {
		t.Fatalf("paid gates = %d, want 3 (the paid chain, frozen off the free count)", len(p2.paid))
	}
	if dgl, ok := p2.paid[0].(diffBoundLinesGate); !ok || dgl.baseLines != 50 {
		t.Fatalf("paid gate 0 = %+v, want the operator line bound", p2.paid[0])
	}
	if _, ok := p2.paid[1].(sensitivePathsGate); !ok {
		t.Fatalf("paid gate 1 = %+v, want the sensitive-paths gate", p2.paid[1])
	}
	if cg, ok := p2.paid[2].(ciGatesGate); !ok || len(cg.bars) != 1 || cg.bars[0] != "my-bar" {
		t.Fatalf("paid gate 2 = %+v, want the operator check name", p2.paid[2])
	}
	// Both set (the posture off AND the kill switch): the emergency
	// keeps its gate-0 seat ahead of the off gate.
	p3 := NewPolicy(Config{Token: "tok", Frozen: true}, nil, nil, discard)
	if len(p3.free) != 10 {
		t.Fatalf("free gates = %d, want 10 (frozen + off + the eight)", len(p3.free))
	}
	if _, ok := p3.free[0].(frozenGate); !ok {
		t.Fatalf("gate 0 = %+v, want frozenGate first (the emergency keeps its seat)", p3.free[0])
	}
	if _, ok := p3.free[1].(autoMergeOffGate); !ok {
		t.Fatalf("gate 1 = %+v, want the off gate behind frozen", p3.free[1])
	}
	if _, ok := p3.free[2].(boardOffGate); !ok {
		t.Fatalf("gate 2 = %+v, want boardOffGate behind the posture gates (LIA-968)", p3.free[2])
	}
}

// The sensitive-path law (M13, LIA-491): the list is an engine
// constant (not operator config) pinned here, and the match is exact
// for file entries, prefix for directory entries.
func TestSensitivePathsLaw(t *testing.T) {
	want := []string{"go.mod", "go.sum", "openapi.json", ".github/workflows/", "internal/store/"}
	if len(SensitivePaths) != len(want) {
		t.Fatalf("SensitivePaths = %v, want %v (the list is pinned, not free to drift)", SensitivePaths, want)
	}
	for i := range want {
		if SensitivePaths[i] != want[i] {
			t.Fatalf("SensitivePaths[%d] = %q, want %q", i, SensitivePaths[i], want[i])
		}
	}
	cases := []struct {
		file string
		want string // the matched entry, "" when not sensitive
	}{
		{"go.mod", "go.mod"},
		{"go.sum", "go.sum"},
		{"openapi.json", "openapi.json"},
		{".github/workflows/ci.yml", ".github/workflows/"},
		{".github/workflows/nested/x.yml", ".github/workflows/"},
		{"internal/store/tasks.go", "internal/store/"},
		{"internal/store/deep/x.go", "internal/store/"},
		{"internal/ghpoll/policy.go", ""},
		{"docs/operations.md", ""},
		{"internal/go.mod", ""},          // a file entry is an EXACT name
		{"internal/storex/tasks.go", ""}, // a prefix entry is a directory
	}
	for _, c := range cases {
		if got := sensitiveHit(SensitivePaths, c.file); got != c.want {
			t.Fatalf("sensitiveHit(%q) = %q, want %q", c.file, got, c.want)
		}
	}
}

// The sensitive-paths gate's behavior (M13, LIA-491): a sensitive
// diff is refused and the mark names the first sensitive file in the
// file list's order; the refusal never spends the check-run read that
// follows; a non-sensitive diff flows to the ci-gates gate unchanged;
// a file-list read failure is a refusal like the check-run read's.
func TestPolicySensitivePaths(t *testing.T) {
	cases := []struct {
		name      string
		filesBody string
		filesCode int
		merge     int
		mark      string
		// wantRuns = the check-run reads spent: the sweep's check
		// observation (always one) + the policy's ci-gates read (only
		// when the sensitive-paths gate passed).
		wantRuns  int
		wantFiles int // file-list reads spent
	}{
		{
			name:      "go.mod refuses and names it",
			filesBody: `[{"filename":"internal/ghpoll/policy.go"},{"filename":"go.mod"}]`,
			filesCode: http.StatusOK,
			merge:     0,
			mark:      "sensitive path changed: go.mod",
			wantRuns:  1,
			wantFiles: 1,
		},
		{
			name:      "a workflows file refuses and names it",
			filesBody: `[{"filename":".github/workflows/ci.yml"}]`,
			filesCode: http.StatusOK,
			merge:     0,
			mark:      "sensitive path changed: .github/workflows/ci.yml",
			wantRuns:  1,
			wantFiles: 1,
		},
		{
			name:      "an internal/store file refuses and names it",
			filesBody: `[{"filename":"internal/store/tasks.go"}]`,
			filesCode: http.StatusOK,
			merge:     0,
			mark:      "sensitive path changed: internal/store/tasks.go",
			wantRuns:  1,
			wantFiles: 1,
		},
		{
			name:      "a non-sensitive diff flows to ci-gates",
			filesBody: `[{"filename":"docs/operations.md"}]`,
			filesCode: http.StatusOK,
			merge:     1,
			mark:      "",
			wantRuns:  2,
			wantFiles: 1,
		},
		{
			name:      "an empty file list flows to ci-gates",
			filesBody: `[]`,
			filesCode: http.StatusOK,
			merge:     1,
			mark:      "",
			wantRuns:  2,
			wantFiles: 1,
		},
		{
			name:      "a file-list read failure refuses",
			filesBody: `{}`,
			filesCode: http.StatusInternalServerError,
			merge:     0,
			mark:      "file-list read failed (unreachable)",
			wantRuns:  1,
			wantFiles: 1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newAutoEnv(t)
			e.filesBody = c.filesBody
			e.filesCode = c.filesCode
			e.sweep(t)
			if got := e.merges.Load(); got != int64(c.merge) {
				t.Fatalf("merge calls = %d, want %d", got, c.merge)
			}
			row := e.row(t)
			if c.mark == "" {
				if row.LastGateRefusal != nil {
					t.Fatalf("mark = %v, want none (the merge clears it; a pass writes nothing)", *row.LastGateRefusal)
				}
			} else if row.LastGateRefusal == nil || *row.LastGateRefusal != c.mark {
				t.Fatalf("mark = %v, want %q (the mark names the sensitive path)", row.LastGateRefusal, c.mark)
			}
			if got := e.runs.Load(); got != int64(c.wantRuns) {
				t.Fatalf("check-run reads = %d, want %d (the sweep's observation + the policy's ci-gates read only when the sensitive-paths gate passed)", got, c.wantRuns)
			}
			if got := e.files.Load(); got != int64(c.wantFiles) {
				t.Fatalf("file-list reads = %d, want %d", got, c.wantFiles)
			}
		})
	}
}

// ghFakeClock is the engine clock's test double at the policy level
// (the 5-minute failure window is measured against it).
type ghFakeClock struct{ now time.Time }

func (f *ghFakeClock) Now() time.Time { return f.now }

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

// A failed merge puts exactly ONE attention event per (PR, class) per
// 5-minute window in the queue (M12, LIA-239) — and nothing else: no
// version bump, no fact, no success event; the row stays in the
// owner's queue (the degradation law stands).
func TestAutoMergeFailureAttentionIsRateLimited(t *testing.T) {
	e := newAutoEnv(t)
	e.mergeCode = http.StatusMethodNotAllowed // 405 "not mergeable" = conflict
	e.mergeBody = `{"message":"Pull Request is not mergeable"}`
	e.core.SetClock(&ghFakeClock{now: time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)})

	before, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}

	e.sweep(t)
	if e.merges.Load() != 1 {
		t.Fatalf("merge attempts = %d, want 1", e.merges.Load())
	}
	evs := e.failureEvents(t)
	if len(evs) != 1 {
		t.Fatalf("failure events = %d, want 1 (the first failure surfaces)", len(evs))
	}
	d, _ := evs[0].Data()
	m, _ := d.(map[string]any)
	if m["pr"] != "42" || m["class"] != string(MergeConflict) {
		t.Fatalf("data = %v, want pr=42 class=conflict", m)
	}
	if evs[0].Actor != model.PollerActor {
		t.Fatalf("actor = %s, want board-poller (the observation, not the act)", evs[0].Actor)
	}

	after, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if !reflect.DeepEqual(*before.Task, *after.Task) {
		t.Fatalf("row changed — a failed merge must be the pattern: no fact, no bump: %+v -> %+v",
			before.Task, after.Task)
	}

	// Second sweep inside the window: the merge is retried, nothing new
	// is written.
	e.sweep(t)
	if e.merges.Load() != 2 {
		t.Fatalf("merge attempts = %d, want 2 (the retry happens)", e.merges.Load())
	}
	if got := len(e.failureEvents(t)); got != 1 {
		t.Fatalf("failure events = %d, want 1 (rate-limited inside the window)", got)
	}

	// The window elapsed: the next failure surfaces again.
	e.core.SetClock(&ghFakeClock{now: time.Date(2026, 11, 13, 12, 6, 0, 0, time.UTC)})
	e.sweep(t)
	if got := len(e.failureEvents(t)); got != 2 {
		t.Fatalf("failure events = %d, want 2 (the window elapsed)", got)
	}

	// The failed merge left no success trace: no auto-merge event, no
	// merged pr-fact (the poller's open-state observation is normal).
	all, err := store.ListEvents(e.ctx, e.db, e.board, 0, 200)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	for _, ev := range all {
		switch ev.Kind {
		case string(model.EventAutoMerge):
			t.Fatal("a failed merge must not leave an auto-merge event")
		case string(model.EventPRFact):
			d, _ := ev.Data()
			if m, _ := d.(map[string]any); m["to"] == "merged" {
				t.Fatal("a failed merge must not leave a merged pr-fact")
			}
		}
	}
}

// A failure-window read that degrades (the durable log unavailable)
// stops the attention path before it writes anything: a warn, no
// event — and the merge failure itself is unchanged, the row still
// sits in the owner's queue (M12, LIA-239). The table rename is the
// driver-error injection: a read that FAILS, not a missing row (the
// degradedFactQuery precedent is the pr-fact seam; the events read has
// none, the Core reads through its concrete DB).
func TestMergeFailureWindowReadErrorIsAWarning(t *testing.T) {
	e := newAutoEnv(t)
	e.mergeCode = http.StatusMethodNotAllowed
	e.mergeBody = `{"message":"Pull Request is not mergeable"}`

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

	r := store.PRArtifactRef{Board: e.board, Task: e.task, PR: "42"}
	e.p.policy.mergeAndAudit(e.ctx, r, e.p.repo, &Pull{}, model.AutoMergeProofBar, "in_progress")

	if e.merges.Load() != 1 {
		t.Fatalf("merge attempts = %d, want 1 (the act is attempted)", e.merges.Load())
	}
	logs := e.logText()
	if !strings.Contains(logs, "failure window read") {
		t.Fatalf("log must warn 'failure window read', got:\n%s", logs)
	}
	if strings.Contains(logs, "failure event refused") {
		t.Fatalf("a window-read error must stop before the record, got:\n%s", logs)
	}
}

// A failure-event write the board refuses (a row the poller cannot
// resolve) degrades to a warn: the merge failure is unchanged, the
// queue holds (M12, LIA-239) — the event is attention, never the law.
func TestMergeFailureEventRefusedIsAWarning(t *testing.T) {
	e := newAutoEnv(t)
	e.mergeCode = http.StatusMethodNotAllowed
	e.mergeBody = `{"message":"Pull Request is not mergeable"}`

	// A key no task row owns: the record cannot find its row.
	r := store.PRArtifactRef{Board: e.board, Task: "T-NOPE", PR: "42"}
	e.p.policy.mergeAndAudit(e.ctx, r, e.p.repo, &Pull{}, model.AutoMergeProofBar, "in_progress")

	if e.merges.Load() != 1 {
		t.Fatalf("merge attempts = %d, want 1 (the act is attempted)", e.merges.Load())
	}
	logs := e.logText()
	if !strings.Contains(logs, "failure event refused") {
		t.Fatalf("log must warn 'failure event refused', got:\n%s", logs)
	}
	if strings.Contains(logs, "failure window read") {
		t.Fatalf("no window-read error expected here, got:\n%s", logs)
	}
	if evs := e.failureEvents(t); len(evs) != 0 {
		t.Fatalf("a refused event must not land in the log: %d rows", len(evs))
	}
}

// --- R4: merge-then-approve (the review-rules rollout, the design
// doc §4; LIA-728). The serial chain (author -> human merge ->
// reviewer approve) becomes parallel: the auto-merge policy admits a
// row in the REVIEW role whose recorded review decision (R1) is the
// AGENT class — the agent's verdict IS the review, so the merge runs
// in parallel with it. Every other gate applies unchanged; the human
// class keeps the human merge; a row with no recorded decision is not
// agent-class (today's refusal stands, byte-for-byte).

// toReview moves the row into the review role: a qualified, touched,
// idle reviewer (dave) is named (the entry law) and the assignee
// submits.
func (e *autoEnv) toReview(t *testing.T) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := store.SetAgentToken(e.ctx, e.db, "dave", string(model.AgentKindAgent), "tok-dave", now); err != nil {
		t.Fatalf("register dave: %v", err)
	}
	if err := store.SetAgentRoles(e.ctx, e.db, "dave", []string{model.RoleReviewer}, now); err != nil {
		t.Fatalf("roles dave: %v", err)
	}
	if err := store.TouchAgentBoard(e.ctx, e.db, e.board, "dave", now); err != nil {
		t.Fatalf("touch dave: %v", err)
	}
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	dave := "dave"
	if _, err := e.core.PatchTask(e.ctx, e.board, e.task, logic.TaskPatch{Reviewer: &dave}, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("name reviewer: %v", err)
	}
	st, err = e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, e.board, e.task, "review", "ready for review", &st.Task.Version, "a1"); err != nil {
		t.Fatalf("move to review: %v", err)
	}
}

// recordDecision records the row's review decision through R1's
// board-written path (the actor is the owner; the class + reviewer are
// the R1 law's, the reason is the test's).
func (e *autoEnv) recordDecision(t *testing.T, d model.ReviewDecision) {
	t.Helper()
	if d.Reason == "" {
		d.Reason = "the test's routing"
	}
	if d.Rule == "" {
		d.Rule = "r4-test"
	}
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task, d, "owner"); err != nil {
		t.Fatalf("record decision: %v", err)
	}
}

// TestPolicyReviewAdmissionMatrix — R4's admission law, one shape at a
// time: the agent-class review row merges (no human act), the human
// and none classes refuse (a human is needed; no review is required),
// the unrecorded row keeps today's refusal byte-for-byte, and every
// other gate applies to the admitted row unchanged (the no-auto faces
// outrank the admission; the verdict law outranks the merge — fail and
// stale refuse, pending passes; mergeability and the diff bound
// stand).
func TestPolicyReviewAdmissionMatrix(t *testing.T) {
	const (
		staleAt    = "2026-11-13T12:00:00Z"
		updatedAt2 = "2026-11-13T13:00:00Z"
	)
	vt, err := time.Parse(time.RFC3339, staleAt)
	if err != nil {
		t.Fatal(err)
	}
	agentDec := model.ReviewDecision{Class: model.ReviewClassAgent, Reviewer: "dave"}
	humanDec := model.ReviewDecision{Class: model.ReviewClassHuman, Reviewer: "owner"}
	noneDec := model.ReviewDecision{Class: model.ReviewClassNone}
	cases := []struct {
		name  string
		dec   *model.ReviewDecision // nil = no decision recorded
		mut   func(e *autoEnv, t *testing.T)
		merge int
		mark  string
	}{
		{
			name:  "agent-class review row, all green: merges (no human act)",
			dec:   &agentDec,
			merge: 1,
		},
		{
			// The queue law (R4): a review row the role gate refuses is
			// NOT in the merge queue — no standing refusal mark (its stall
			// is a review stall; the attention sweep's review marks are
			// its visibility). No merge, no mark.
			name:  "human-class review row: the human merge stands (no queue mark)",
			dec:   &humanDec,
			merge: 0,
		},
		{
			name:  "none-class review row: no review is required, no merge (no queue mark)",
			dec:   &noneDec,
			merge: 0,
		},
		{
			name:  "no recorded decision: today's refusal stands byte-for-byte (no queue mark)",
			dec:   nil,
			merge: 0,
		},
		{
			name:  "agent-class + no-auto label: the opt-out outranks the admission",
			dec:   &agentDec,
			mut:   func(e *autoEnv, t *testing.T) { e.withNoAutoLabel(t) },
			merge: 0,
			mark:  "no-auto label (row is opted out of the auto path)",
		},
		{
			name: "agent-class + no-auto PR label: the PR face outranks the admission",
			dec:  &agentDec,
			mut: func(e *autoEnv, t *testing.T) {
				e.prBody = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":true,"labels":[{"name":"no-auto"}]}`
			},
			merge: 0,
			mark:  "no-auto label (row is opted out of the auto path)",
		},
		{
			name:  "agent-class + fail verdict: the judgment outranks the merge",
			dec:   &agentDec,
			mut:   func(e *autoEnv, t *testing.T) { e.verdict(t, model.PRVerdictFail) },
			merge: 0,
			mark:  "review verdict fail (the reviewer's judgment on the task's PR fact)",
		},
		{
			name: "agent-class + stale pass verdict: a re-review is owed",
			dec:  &agentDec,
			mut: func(e *autoEnv, t *testing.T) {
				e.prBody = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":true,"updated_at":"` + updatedAt2 + `"}`
				e.verdict(t, model.PRVerdictPass)
				e.seedVerdictEvent(t, model.PRVerdictPass, vt)
			},
			merge: 0,
			mark:  "review verdict stale (the PR head moved after the pass verdict was reported — a re-review is owed)",
		},
		{
			name:  "agent-class + pending verdict (no fact): never stalls",
			dec:   &agentDec,
			merge: 1,
		},
		{
			name: "agent-class + mergeability pending",
			dec:  &agentDec,
			mut: func(e *autoEnv, t *testing.T) {
				e.prBody = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10}`
			},
			merge: 0,
			mark:  "mergeability pending",
		},
		{
			name: "agent-class + branch not mergeable",
			dec:  &agentDec,
			mut: func(e *autoEnv, t *testing.T) {
				e.prBody = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":false}`
			},
			merge: 0,
			mark:  "branch not mergeable",
		},
		{
			name: "agent-class + diff over the file bound",
			dec:  &agentDec,
			mut: func(e *autoEnv, t *testing.T) {
				e.prBody = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":21,"additions":50,"deletions":10,"mergeable":true}`
			},
			merge: 0,
			mark:  "diff over the file bound (21 > 20)",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newAutoEnv(t)
			e.toReview(t)
			if c.dec != nil {
				e.recordDecision(t, *c.dec)
			}
			if c.mut != nil {
				c.mut(e, t)
			}
			e.sweep(t)
			if got := e.merges.Load(); got != int64(c.merge) {
				t.Fatalf("merge calls = %d, want %d", got, c.merge)
			}
			row := e.row(t)
			if c.mark == "" {
				if row.LastGateRefusal != nil {
					t.Fatalf("mark = %v, want none (the merge clears it)", *row.LastGateRefusal)
				}
			} else if row.LastGateRefusal == nil || *row.LastGateRefusal != c.mark {
				t.Fatalf("mark = %v, want %q", row.LastGateRefusal, c.mark)
			}
		})
	}
}

// TestPolicyReviewAdmissionAudit — the admitted review row's audit
// records the role it merged from (the event's data gains the role;
// the active-role merge records its own role — the pre-R4 shape with
// the field). The merged fact's wake stands, and the row then
// completes through the record-exit law (all PRs merged = a record the
// assignee closes with the evidence note — no human in the loop).
func TestPolicyReviewAdmissionAudit(t *testing.T) {
	e := newAutoEnv(t)
	e.toReview(t)
	e.recordDecision(t, model.ReviewDecision{Class: model.ReviewClassAgent, Reviewer: "dave"})
	e.sweep(t)

	if e.merges.Load() != 1 {
		t.Fatalf("merge calls = %d, want 1", e.merges.Load())
	}
	evs := e.autoMergeEvents(t)
	if len(evs) != 1 {
		t.Fatalf("auto-merge events = %d, want 1", len(evs))
	}
	d, err := evs[0].Data()
	if err != nil {
		t.Fatalf("event data: %v", err)
	}
	m := d.(map[string]any)
	if m["pr"] != "42" || m["merge_commit"] != "aabbcc" {
		t.Fatalf("event data: %#v", m)
	}
	if m["role"] != "review" {
		t.Fatalf("event data role = %v, want \"review\" (the admitted role is the audit's)", m["role"])
	}
	if f := e.fact(t); f.State != model.PRStateMerged {
		t.Fatalf("fact state = %q, want merged", f.State)
	}
	// The record-exit completion: the merged row in review is a record,
	// not a gate — the assignee closes it with the evidence note.
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, e.board, e.task, "done",
		"PR 42 merged (commit aabbcc) — the review's record; the agent class closed without a human act",
		&st.Task.Version, "a1"); err != nil {
		t.Fatalf("record-exit done: %v", err)
	}
	if row := e.row(t); row.Status != "done" {
		t.Fatalf("row status = %q, want done (the record exit)", row.Status)
	}
}

// TestPolicySensitivePathRefusesAgentClass — the one-list-two-readers
// consequence: the sensitive-path gate reads the board's list (the
// routing's sensitive condition reads the SAME list), so a row that
// touches a sensitive path can never be an agent-class auto-merge —
// the gate refuses it whatever the recorded class (the two surfaces
// agree by construction).
func TestPolicySensitivePathRefusesAgentClass(t *testing.T) {
	e := newAutoEnv(t)
	e.toReview(t)
	e.recordDecision(t, model.ReviewDecision{Class: model.ReviewClassAgent, Reviewer: "dave"})
	e.filesBody = `[{"filename":"go.mod"}]`
	e.sweep(t)

	if e.merges.Load() != 0 {
		t.Fatalf("merge calls = %d, want 0 (a sensitive path is never an agent-class merge)", e.merges.Load())
	}
	row := e.row(t)
	if row.LastGateRefusal == nil || *row.LastGateRefusal != "sensitive path changed: go.mod" {
		t.Fatalf("mark = %v, want the sensitive-path refusal", row.LastGateRefusal)
	}
}

// TestPolicyAdmissionPropertyWalk — the admission as a pure function,
// walked exhaustively over the small space: {active, review} x
// {unrecorded, agent, human, none} x {no-auto off, on}, all other
// gates green. The merge fires exactly when the role is active (any
// recorded class — the admission does not read it) OR the role is
// review with the AGENT class — and the owner's opt-out refuses
// everything.
func TestPolicyAdmissionPropertyWalk(t *testing.T) {
	statuses := []string{"in_progress", "review"}
	classes := []string{"unrecorded", "agent", "human", "none"}
	noAutos := []bool{false, true}
	for _, status := range statuses {
		for _, class := range classes {
			for _, noAuto := range noAutos {
				name := status + "/" + class + "/" + map[bool]string{false: "auto-on", true: "no-auto"}[noAuto]
				t.Run(name, func(t *testing.T) {
					e := newAutoEnv(t)
					if status == "review" {
						e.toReview(t)
					}
					switch class {
					case "agent":
						e.recordDecision(t, model.ReviewDecision{Class: model.ReviewClassAgent, Reviewer: "dave"})
					case "human":
						e.recordDecision(t, model.ReviewDecision{Class: model.ReviewClassHuman, Reviewer: "owner"})
					case "none":
						e.recordDecision(t, model.ReviewDecision{Class: model.ReviewClassNone})
					}
					if noAuto {
						e.withNoAutoLabel(t)
					}
					e.sweep(t)
					want := 0
					if !noAuto && (status == "in_progress" ||
						(status == "review" && class == "agent")) {
						want = 1
					}
					if got := int(e.merges.Load()); got != want {
						t.Fatalf("merges = %d, want %d (the admission law: active-any-class or review-agent, minus the opt-out)", got, want)
					}
				})
			}
		}
	}
}
