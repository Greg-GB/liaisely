// SPDX-License-Identifier: AGPL-3.0-only

// poller_test.go — the hybrid poller over a real store + engine and a
// stub GitHub (M10 Phase 2, docs/github-integration.md §2): the
// sweep, the event tail, the observation law (one event per transition,
// same-state re-observation = row only, error = row only, never a
// wake), and the §5 backoff table.
package ghpoll

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

const (
	mergedBody = `{"number":42,"state":"closed","merged":true,"merged_at":"2026-11-06T10:00:00Z","merge_commit_sha":"c0ffee1"}`
	openBody   = `{"number":42,"state":"open","merged":false}`
)

// penv is one poller under test: a real store + engine on a temp DB, one
// board with a single PR-carrying task (claimed by a1, artifact pr "42"),
// and a stub GitHub the poller's client is pointed at.
type penv struct {
	ctx   context.Context
	db    *store.DB
	core  *logic.Core
	gh    string
	hits  *atomic.Int64
	p     *Poller
	board string
	task  string
	// stub is the comment surfacing's stub state (comments_test.go).
	stub *commentStub
}

func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newPenvBase is one poller under test without the GitHub stub: a
// real store + engine on a temp DB, one board with a single task
// (moved to ready and claimed by a1 — the claim registers the roster
// row the assignee-gated artifact patch needs). No artifact yet: the
// link tests want the gap, and newPenv patches the observation-law
// tests' identity.
func newPenvBase(t *testing.T) *penv {
	t.Helper()
	e := &penv{ctx: context.Background(), board: "t"}
	db, err := store.Open(filepath.Join(t.TempDir(), "poll.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	e.db = db
	core := logic.New(db)
	e.core = core
	// The board's prefix is the real board's convention ("LIA"), so the
	// row keys are the citation keys the auto-link matches.
	if _, err := core.CreateBoard(e.ctx, model.BoardSpec{
		Key: e.board, Name: e.board, Prefix: "LIA", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}
	tk, err := core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "poll target", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	e.task = tk.Key
	if _, err := core.MoveTask(e.ctx, e.board, tk.Key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move to ready: %v", err)
	}
	// The artifact law: the assignee (a1, registered by the claim into
	// the roster) is the one who may set the PR identity.
	if _, err := core.ClaimTask(e.ctx, e.board, tk.Key, "a1"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	e.hits = &atomic.Int64{}
	return e
}

// patchArtifact sets the row's kind="pr" artifact through the patch
// surface (the assignee's act — the manual half of the auto-link's
// problem).
func (e *penv) patchArtifact(t *testing.T, ref string) {
	t.Helper()
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: ref}}
	if _, err := e.core.PatchTask(e.ctx, e.board, e.task,
		logic.TaskPatch{Artifacts: &arts}, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
}

// patchArtifactURL sets the row's kind="pr" artifact with a URL — the
// cross-repo identity: the URL names the repo the PR lives in, which
// need not be the poller's configured one.
func (e *penv) patchArtifactURL(t *testing.T, ref, url string) {
	t.Helper()
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: ref, URL: url}}
	if _, err := e.core.PatchTask(e.ctx, e.board, e.task,
		logic.TaskPatch{Artifacts: &arts}, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
}

// attach points the poller's client at a stub GitHub: the wrapper
// counts the hit and sets a healthy rate header, and handle writes the
// answer (code + body).
func (e *penv) attach(t *testing.T, handle func(w http.ResponseWriter, r *http.Request)) {
	e.attachWith(t, "", handle)
}

// attachWith is attach with a configured repo: the cross-repo tests
// watch one repo while the artifact's URL names another.
func (e *penv) attachWith(t *testing.T, repo string, handle func(w http.ResponseWriter, r *http.Request)) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hits.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "5000")
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	e.gh = srv.URL
	e.p = New(Config{Token: "tok", Repo: repo, BaseURL: e.gh, Interval: time.Minute, Fast: time.Second}, e.db, e.core, discardLog())
}

// newPenv is the base penv over a stub GitHub answering EVERY request
// with one canned (code, body) — the shape of the observation-law
// tests — with the row's PR identity patched by the assignee.
func newPenv(t *testing.T, code int, body string) *penv {
	t.Helper()
	e := newPenvBase(t)
	e.patchArtifact(t, "42")
	e.attach(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
		io.WriteString(w, body)
	})
	return e
}

// linkStub points the poller at a routing stub: the list endpoint
// (GET /repos/{repo}/pulls) answers one open PR (number prNumber, body
// citing the row under test), and every single-PR GET answers
// singleBody.
func (e *penv) linkStub(t *testing.T, prNumber int, body, singleBody string) {
	t.Helper()
	list, err := json.Marshal([]map[string]any{{
		"number": prNumber, "state": "open", "merged": false, "body": body,
	}})
	if err != nil {
		t.Fatalf("marshal list: %v", err)
	}
	e.attach(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/"+e.p.repo+"/pulls" {
			w.Write(list)
			return
		}
		io.WriteString(w, singleBody)
	})
}

// patchedEvents returns the row's task-patched events (the auto-link's
// audit record — and, for a row with a manually set artifact, the
// assignee's patch event).
func (e *penv) patchedEvents(t *testing.T) []*store.Event {
	t.Helper()
	evs, err := store.ListEvents(e.ctx, e.db, e.board, 0, 100)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var out []*store.Event
	for _, ev := range evs {
		if ev.Kind == string(model.EventTaskPatched) && ev.TaskKey != nil && *ev.TaskKey == e.task {
			out = append(out, ev)
		}
	}
	return out
}

// facts reloads the task's pr-fact rows straight from the store.
func (e *penv) facts(t *testing.T) []*store.PRFactRow {
	t.Helper()
	rows, err := store.ListPRFacts(e.ctx, e.db, e.board, e.task)
	if err != nil {
		t.Fatalf("list facts: %v", err)
	}
	return rows
}

// prFactEvents returns the board's pr-fact events.
func (e *penv) prFactEvents(t *testing.T) []*store.Event {
	t.Helper()
	evs, err := store.ListEvents(e.ctx, e.db, e.board, 0, 100)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var out []*store.Event
	for _, ev := range evs {
		if ev.Kind == string(model.EventPRFact) {
			out = append(out, ev)
		}
	}
	return out
}

// The sweep's happy path: a merged observation lands as a fact row AND
// one pr-fact event, both carrying the poller's identity.
func TestPollerSweepMergedTransition(t *testing.T) {
	e := newPenv(t, http.StatusOK, mergedBody)
	e.p.sweep(e.ctx)

	rows := e.facts(t)
	if len(rows) != 1 {
		t.Fatalf("facts = %d rows, want 1", len(rows))
	}
	r := rows[0]
	if r.State != model.PRStateMerged || r.MergeCommit != "c0ffee1" ||
		r.MergedAt == nil || r.ReportedBy != model.PollerActor || r.ErrorClass != "" {
		t.Fatalf("fact row: %+v", r)
	}
	evs := e.prFactEvents(t)
	if len(evs) != 1 {
		t.Fatalf("pr-fact events = %d, want 1", len(evs))
	}
	if evs[0].Actor != model.PollerActor {
		t.Fatalf("event actor: %q", evs[0].Actor)
	}
	d, err := evs[0].Data()
	if err != nil {
		t.Fatalf("event data: %v", err)
	}
	if m, ok := d.(map[string]any); !ok || m["to"] != model.PRStateMerged {
		t.Fatalf("event data: %#v", d)
	}
	if e.hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", e.hits.Load())
	}
}

// A same-state re-observation updates the row only: no second event, no
// wake.
func TestPollerSweepSameStateRowOnly(t *testing.T) {
	e := newPenv(t, http.StatusOK, openBody)
	e.p.sweep(e.ctx)
	time.Sleep(5 * time.Millisecond) // distinct last_reported stamps
	e.p.sweep(e.ctx)

	rows := e.facts(t)
	if len(rows) != 1 || rows[0].State != model.PRStateOpen {
		t.Fatalf("facts: %+v", rows)
	}
	if evs := e.prFactEvents(t); len(evs) != 1 {
		t.Fatalf("pr-fact events = %d, want 1 (same-state re-observation is a row update)", len(evs))
	}
	if e.hits.Load() != 2 {
		t.Fatalf("hits = %d, want 2", e.hits.Load())
	}
}

// A failed query lands as an error observation: a row with the class, no
// state change, no event, no wake (design §5 — the loop degrades to the
// convention, facts just go stale).
func TestPollerSweepErrorObservation(t *testing.T) {
	e := newPenv(t, http.StatusInternalServerError, `{"message":"boom"}`)
	e.p.sweep(e.ctx)

	rows := e.facts(t)
	if len(rows) != 1 {
		t.Fatalf("facts = %d rows, want 1 (the error observation row)", len(rows))
	}
	r := rows[0]
	if r.State != "" || r.ErrorClass != model.PRErrorUnreachable {
		t.Fatalf("fact row: %+v", r)
	}
	if evs := e.prFactEvents(t); len(evs) != 0 {
		t.Fatalf("pr-fact events = %d, want 0 (an error observation never wakes)", len(evs))
	}
}

// The cross-repo regression (the LIA-1020 shape): the configured repo
// and the artifact's URL name DIFFERENT repos, and both carry a PR with
// the same number. The configured repo's PR #2 is merged; the URL's
// repo's PR #2 is open. The row must get the URL's repo's fact — the
// configured repo must never answer for an artifact that names another
// repo (the old behavior queried the configured repo and recorded its
// merge as this row's fact, before the real PR even existed).
func TestPollerSweepObservesArtifactURLRepo(t *testing.T) {
	e := newPenvBase(t)
	e.patchArtifactURL(t, "2", "https://github.com/acme/bbb/pull/2")

	var wrongHits, rightHits atomic.Int64
	e.attachWith(t, "acme/aaa", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/aaa/pulls/2":
			wrongHits.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"number":2,"state":"closed","merged":true,"merged_at":"2026-12-13T17:14:11Z","merge_commit_sha":"deadbee"}`)
		case "/repos/acme/bbb/pulls/2":
			rightHits.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"number":2,"state":"open","merged":false}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"not found"}`)
		}
	})

	e.p.sweep(e.ctx)

	rows := e.facts(t)
	if len(rows) != 1 {
		t.Fatalf("facts = %d rows, want 1", len(rows))
	}
	if rows[0].State != model.PRStateOpen || rows[0].MergeCommit != "" {
		t.Fatalf("fact row: %+v — the row was observed against the configured repo instead of the artifact URL's repo", rows[0])
	}
	if wrongHits.Load() != 0 {
		t.Fatalf("the configured repo answered %d reads — a cross-repo ref must never query the configured repo", wrongHits.Load())
	}
	if rightHits.Load() != 1 {
		t.Fatalf("the artifact URL's repo answered %d reads, want 1", rightHits.Load())
	}
}

// The no-URL law: an artifact WITHOUT a url is observed against the
// configured repo (today's behavior, byte-for-byte — the URL is the
// cross-repo identity, its absence is the single-repo default, never an
// error class).
func TestPollerSweepNoURLUsesConfiguredRepo(t *testing.T) {
	e := newPenvBase(t)
	e.patchArtifact(t, "42")

	var hits atomic.Int64
	e.attachWith(t, "acme/aaa", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/aaa/pulls/42" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, openBody)
	})

	e.p.sweep(e.ctx)

	rows := e.facts(t)
	if len(rows) != 1 || rows[0].State != model.PRStateOpen {
		t.Fatalf("facts: %+v", rows)
	}
	if hits.Load() != 1 {
		t.Fatalf("configured repo reads = %d, want 1", hits.Load())
	}
}

// A foreign forge's URL is that forge's ref (the forge law, LIA-1449):
// the configured repo must NOT answer for it — PR numbering is
// per-forge, so a same-numbered GitHub PR would misreport against the
// row (the LIA-1443 shape: a mirror PR observed as GitHub's same-
// numbered PR). The skip is named (the resolveRepo warn log), never
// silent. The gitlab merge_requests shape stands for ANY non-github.com
// host naming a repo. URLs that name NO repo still fall through (the
// no-URL law — the repo_test.go table pins that face).
func TestPollerSweepForeignForgeURLSkipped(t *testing.T) {
	e := newPenvBase(t)
	e.patchArtifactURL(t, "42", "https://gitlab.com/acme/bbb/-/merge_requests/42")

	var hits atomic.Int64
	e.attachWith(t, "acme/aaa", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1) // any query at all is the failure: the foreign ref must never reach GitHub
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, openBody)
	})

	e.p.sweep(e.ctx)

	if hits.Load() != 0 {
		t.Fatalf("hits = %d, want 0 (a foreign forge's ref must never query the configured repo)", hits.Load())
	}
	if rows := e.facts(t); len(rows) != 0 {
		t.Fatalf("facts = %d rows, want 0 (the skip is by design — no observation, error or state)", len(rows))
	}
}

// openHeadBody is one open PR whose head sha the check-runs GET can be
// aimed at (docs/github-integration.md, LIA-468).
const openHeadBody = `{"number":42,"state":"open","merged":false,"head":{"sha":"abc123"}}`

// checkStub points the poller at a routing stub: the PR GET answers
// prBody, the check-runs GET (path /repos/{repo}/commits/{sha}/check-runs)
// answers runsBody with the given status — and checkHits counts the
// check-runs GETs (the observation's egress, distinct from the PR GETs
// the policy may spend on its own gates).
func (e *penv) checkStub(t *testing.T, prBody, runsBody string, runsStatus int, checkHits *atomic.Int64) {
	t.Helper()
	e.patchArtifact(t, "42")
	e.attach(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/check-runs") {
			checkHits.Add(1)
			w.WriteHeader(runsStatus)
			io.WriteString(w, runsBody)
			return
		}
		io.WriteString(w, prBody)
	})
}

// A failing bar run on an open PR lands as a check observation: one
// pr-fact event naming the check run and the failed conclusion, the PR
// state untouched (docs/github-integration.md, LIA-468).
func TestPollerSweepCheckFailure(t *testing.T) {
	checkHits := &atomic.Int64{}
	e := newPenvBase(t)
	e.checkStub(t, openHeadBody,
		`{"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"failure"}]}`,
		http.StatusOK, checkHits)
	e.p.sweep(e.ctx)

	rows := e.facts(t)
	if len(rows) != 1 {
		t.Fatalf("facts = %d rows, want 1", len(rows))
	}
	r := rows[0]
	if r.State != model.PRStateOpen || r.CheckName != "standing-bar" ||
		r.CheckConclusion != model.PRCheckFailed || r.ErrorClass != "" {
		t.Fatalf("fact row: %+v", r)
	}
	if checkHits.Load() != 1 {
		t.Fatalf("check-runs GETs = %d, want 1", checkHits.Load())
	}
	evs := e.prFactEvents(t)
	if len(evs) != 2 {
		t.Fatalf("pr-fact events = %d, want 2 (the state observation + the check transition)", len(evs))
	}
	var checkEv *store.Event
	for _, ev := range evs {
		d, err := ev.Data()
		if err != nil {
			t.Fatalf("event data: %v", err)
		}
		if m, ok := d.(map[string]any); ok {
			if _, has := m["check"]; has {
				checkEv = ev
			}
		}
	}
	if checkEv == nil {
		t.Fatalf("no check event among: %+v", evs)
	}
	d, _ := checkEv.Data()
	m, _ := d.(map[string]any)
	if m["check"] != "standing-bar" || m["to"] != model.PRCheckFailed || m["pr"] != "42" {
		t.Fatalf("check event data: %v", m)
	}
	if checkEv.Actor != model.PollerActor {
		t.Fatalf("check event actor: %q", checkEv.Actor)
	}
}

// A re-sweep with the same failing run is a same-value re-observation:
// the row is re-stamped, no second event, no second wake
// (docs/github-integration.md, LIA-468).
func TestPollerSweepCheckReobservation(t *testing.T) {
	checkHits := &atomic.Int64{}
	e := newPenvBase(t)
	e.checkStub(t, openHeadBody,
		`{"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"failure"}]}`,
		http.StatusOK, checkHits)
	e.p.sweep(e.ctx)
	time.Sleep(5 * time.Millisecond) // distinct last_reported stamps
	e.p.sweep(e.ctx)

	if evs := e.prFactEvents(t); len(evs) != 2 {
		t.Fatalf("pr-fact events = %d, want 2 (the failure episode fires once; the re-sweep adds nothing)", len(evs))
	}
	if checkHits.Load() != 2 {
		t.Fatalf("check-runs GETs = %d, want 2 (one per sweep — the re-observation is read, then matched)", checkHits.Load())
	}
}

// A bar run absent from the head is no observation: nothing is
// reported, the check half stays unobserved, and the PR state is the
// only fact on the row (docs/github-integration.md, LIA-468).
func TestPollerSweepCheckRunAbsent(t *testing.T) {
	checkHits := &atomic.Int64{}
	e := newPenvBase(t)
	e.checkStub(t, openHeadBody, `{"check_runs":[{"name":"scope-drift","status":"completed","conclusion":"neutral"}]}`,
		http.StatusOK, checkHits)
	e.p.sweep(e.ctx)

	rows := e.facts(t)
	if len(rows) != 1 {
		t.Fatalf("facts = %d rows, want 1", len(rows))
	}
	if rows[0].CheckName != "" || rows[0].CheckConclusion != "" {
		t.Fatalf("an absent bar run must stay unobserved: %+v", rows[0])
	}
	if evs := e.prFactEvents(t); len(evs) != 1 {
		t.Fatalf("pr-fact events = %d, want 1 (the state observation only)", len(evs))
	}
}

// A check-runs read failure logs a class, reports nothing, and steers
// no interval: the state observation already succeeded, and the check
// half stays as it was (docs/github-integration.md, LIA-468).
func TestPollerSweepCheckRunReadFails(t *testing.T) {
	checkHits := &atomic.Int64{}
	e := newPenvBase(t)
	e.checkStub(t, openHeadBody, `{"message":"boom"}`, http.StatusInternalServerError, checkHits)
	e.p.sweep(e.ctx)

	rows := e.facts(t)
	if len(rows) != 1 {
		t.Fatalf("facts = %d rows, want 1", len(rows))
	}
	r := rows[0]
	if r.State != model.PRStateOpen || r.ErrorClass != "" || r.CheckName != "" || r.CheckConclusion != "" {
		t.Fatalf("a check-runs read failure must not touch the row: %+v", r)
	}
	if evs := e.prFactEvents(t); len(evs) != 1 {
		t.Fatalf("pr-fact events = %d, want 1 (the state observation only)", len(evs))
	}
	// No interval steering: the state check succeeded, so the interval
	// stands at the base (attach sets 1m).
	if got := e.p.Interval(); got != time.Minute {
		t.Fatalf("interval = %s, want the base 1m (a check-runs read failure must not steer the poller)", got)
	}
}

// A merged PR's check runs gate nothing: no check-runs GET is spent
// (docs/github-integration.md, LIA-468).
func TestPollerSweepCheckNoGetWhenMerged(t *testing.T) {
	checkHits := &atomic.Int64{}
	e := newPenvBase(t)
	e.checkStub(t, mergedBody, `{}`, http.StatusOK, checkHits)
	e.p.sweep(e.ctx)

	if checkHits.Load() != 0 {
		t.Fatalf("check-runs GETs = %d, want 0 (a merged PR's check runs gate nothing)", checkHits.Load())
	}
	rows := e.facts(t)
	if len(rows) != 1 || rows[0].State != model.PRStateMerged || rows[0].CheckName != "" {
		t.Fatalf("facts: %+v", rows)
	}
}

// The §5 backoff table, pinned end to end: success resets to the base
// (stretched when the quota header runs low); a rate limit backs off to
// the response's reset instant (clamped to [60s, 15m], the 15m
// backoff when the header is absent); unauthorized and not-found hold a
// steady 5m (no retry storm); unreachable doubles, capped at 5m.
func TestPollerBackoffTable(t *testing.T) {
	p := New(Config{Token: "tok", Interval: time.Minute}, nil, nil, discardLog())
	check := func(want time.Duration, label string) {
		if got := p.Interval(); got != want {
			t.Fatalf("%s: interval = %s, want %s", label, got, want)
		}
	}
	check(time.Minute, "start at the base")
	p.onSuccess(Rate{Remaining: 5000})
	check(time.Minute, "success resets to the base")
	p.onSuccess(Rate{Remaining: -1})
	check(time.Minute, "success resets, rate header absent")
	p.onSuccess(Rate{Remaining: 99})
	check(5*time.Minute, "success stretches below the rate limit")
	p.onSuccess(Rate{Remaining: 5000})
	check(time.Minute, "stretch resets on a clean success")
	p.onFailure(model.PRErrorRateLimited, Rate{})
	check(15*time.Minute, "rate limit without reset headers backs off 15m")
	p.onFailure(model.PRErrorRateLimited, Rate{Reset: time.Now().Add(3 * time.Minute)})
	check(3*time.Minute, "rate limit backs off to the reset instant")
	p.onFailure(model.PRErrorRateLimited, Rate{Reset: time.Now().Add(3 * time.Minute), SecondaryReset: time.Now().Add(2 * time.Minute)})
	check(2*time.Minute, "the secondary reset wins")
	p.onFailure(model.PRErrorRateLimited, Rate{Reset: time.Now().Add(20 * time.Minute)})
	check(15*time.Minute, "the reset clamps at the 15m backoff")
	p.onFailure(model.PRErrorRateLimited, Rate{Reset: time.Now().Add(-time.Minute)})
	check(time.Minute, "the reset clamps at the 60s floor")
	p.onFailure(model.PRErrorUnauthorized, Rate{})
	check(5*time.Minute, "unauthorized holds steady 5m")
	p.onFailure(model.PRErrorNotFound, Rate{})
	check(5*time.Minute, "not-found holds steady 5m")
	p.onFailure(model.PRErrorUnreachable, Rate{})
	check(5*time.Minute, "unreachable from 5m stays at the cap")
	p.onSuccess(Rate{Remaining: 5000})
	check(time.Minute, "success resets to the base")

	// The unreachable exponential from the base: 1m → 2m → 4m → 5m (cap).
	p2 := New(Config{Token: "tok", Interval: time.Minute}, nil, nil, discardLog())
	p2.onFailure(model.PRErrorUnreachable, Rate{})
	if got := p2.Interval(); got != 2*time.Minute {
		t.Fatalf("first unreachable: %s", got)
	}
	p2.onFailure(model.PRErrorUnreachable, Rate{})
	if got := p2.Interval(); got != 4*time.Minute {
		t.Fatalf("second unreachable: %s", got)
	}
	p2.onFailure(model.PRErrorUnreachable, Rate{})
	if got := p2.Interval(); got != 5*time.Minute {
		t.Fatalf("third unreachable (cap): %s", got)
	}
	p2.onFailure(model.PRErrorUnreachable, Rate{})
	if got := p2.Interval(); got != 5*time.Minute {
		t.Fatalf("cap holds: %s", got)
	}
}

// The event tail: a board event on a PR-carrying task re-checks exactly
// its PRs; a task without pr artifacts re-checks nothing. (Note: the
// re-check's own pr-fact event is itself a task event — the superset
// trigger re-checks on it too, idempotently: same state, row only.)
func TestPollerEventTail(t *testing.T) {
	e := newPenv(t, http.StatusOK, openBody)
	cursor, err := store.LastSeq(e.ctx, e.db)
	if err != nil {
		t.Fatalf("last seq: %v", err)
	}

	// A task event on a task with NO pr artifact → no re-check.
	tk2, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "no pr", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create task2: %v", err)
	}
	if _, err := e.core.AddComment(e.ctx, e.board, tk2.Key, "nothing to poll", "", "a1"); err != nil {
		t.Fatalf("comment2: %v", err)
	}
	e.p.eventsSince(e.ctx, &cursor)
	if e.hits.Load() != 0 {
		t.Fatalf("hits = %d, want 0 (a task without pr artifacts re-checks nothing)", e.hits.Load())
	}

	// A task event on the PR-carrying task → exactly one re-check.
	if _, err := e.core.AddComment(e.ctx, e.board, e.task, "pushed", "", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	e.p.eventsSince(e.ctx, &cursor)
	if e.hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1 (the event re-check)", e.hits.Load())
	}
	rows := e.facts(t)
	if len(rows) != 1 || rows[0].State != model.PRStateOpen {
		t.Fatalf("facts: %+v", rows)
	}

	// The re-check's own events are themselves task events: the next
	// tail re-checks on them (the deliberate superset trigger) —
	// idempotently. The re-check's policy pass refuses on the stub's
	// shape (no mergeability) and changes the row's refusal mark, so
	// the tail sees the pr-fact event AND the gate-refusal event
	// (M13, LIA-495) — one re-check for both (the per-pass dedup,
	// M13, LIA-554), same state, row only.
	e.p.eventsSince(e.ctx, &cursor)
	if e.hits.Load() != 2 {
		t.Fatalf("hits = %d, want 2 (the superset re-triggers on the poller's own events; the dedup reads once per pass)", e.hits.Load())
	}
}

// The event tail honors the artifact URL too: a task event on a
// cross-repo row re-checks the URL's repo, never the configured one —
// the same resolution law as the sweep, on the second wiring (the
// event tail builds its refs from the task row's artifacts).
func TestPollerEventTailUsesArtifactURLRepo(t *testing.T) {
	e := newPenvBase(t)
	e.patchArtifactURL(t, "2", "https://github.com/acme/bbb/pull/2")

	var wrongHits, rightHits atomic.Int64
	e.attachWith(t, "acme/aaa", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/aaa/pulls/2":
			wrongHits.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"number":2,"state":"closed","merged":true,"merged_at":"2026-12-13T17:14:11Z","merge_commit_sha":"deadbee"}`)
		case "/repos/acme/bbb/pulls/2":
			rightHits.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"number":2,"state":"open","merged":false}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"not found"}`)
		}
	})

	cursor, err := store.LastSeq(e.ctx, e.db)
	if err != nil {
		t.Fatalf("last seq: %v", err)
	}
	if _, err := e.core.AddComment(e.ctx, e.board, e.task, "pushed", "", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	e.p.eventsSince(e.ctx, &cursor)

	rows := e.facts(t)
	if len(rows) != 1 || rows[0].State != model.PRStateOpen {
		t.Fatalf("facts: %+v — the event tail observed against the configured repo", rows)
	}
	if wrongHits.Load() != 0 || rightHits.Load() != 1 {
		t.Fatalf("hits: configured repo %d, url repo %d — want 0, 1", wrongHits.Load(), rightHits.Load())
	}
}

// The event tail honors the board binding too (the second wiring of
// the precedence law): a bound board's URL-less ref, re-checked by a
// task event, observes the BOARD's repo, never the configured one.
// The wrong-repo fact is sticky (merged is terminal), so a
// configured-repo answer here is the wrong-repo signature — the
// configured repo must not answer for a bound board's ref on ANY
// wiring. Mirrors the sweep's board-binding regression on the
// event-tail path.
func TestPollerEventTailBoardRepoBinding(t *testing.T) {
	e := newPenvBase(t) // board "t" + task LIA-1, claimed by a1

	// The board's binding (the operator's act — the direct store write
	// here; the setter surface has its own tests): board t binds
	// acme/bbb, while the configured repo is acme/aaa.
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		return store.SetBoardGitHubRepo(e.ctx, tx, e.board, "acme/bbb")
	}); err != nil {
		t.Fatalf("set board repo: %v", err)
	}
	// The URL-less ref (the URL-less construction).
	e.patchArtifact(t, "2")

	var wrongHits, rightHits atomic.Int64
	e.attachWith(t, "acme/aaa", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/aaa/pulls/2":
			wrongHits.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"number":2,"state":"closed","merged":true,"merged_at":"2026-12-13T17:14:11Z","merge_commit_sha":"deadbee"}`)
		case "/repos/acme/bbb/pulls/2":
			rightHits.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"number":2,"state":"open","merged":false}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"not found"}`)
		}
	})

	cursor, err := store.LastSeq(e.ctx, e.db)
	if err != nil {
		t.Fatalf("last seq: %v", err)
	}
	if _, err := e.core.AddComment(e.ctx, e.board, e.task, "pushed", "", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	e.p.eventsSince(e.ctx, &cursor)

	rows := e.facts(t)
	if len(rows) != 1 || rows[0].State != model.PRStateOpen || rows[0].MergeCommit != "" {
		state, commit := "none", ""
		if len(rows) == 1 {
			state, commit = rows[0].State, rows[0].MergeCommit
		}
		t.Fatalf("facts: state=%s merge_commit=%s — want open/\"\" from acme/bbb (board t binds it); the configured repo must not answer for it (merged/deadbee is the wrong-repo signature, and it is sticky)", state, commit)
	}
	if wrongHits.Load() != 0 || rightHits.Load() != 1 {
		t.Fatalf("hits: configured repo %d, board repo %d — want 0, 1", wrongHits.Load(), rightHits.Load())
	}
}

// The board repo binding (the URL-less half of the cross-repo law):
// two boards, two repos, colliding refs, NO artifact URLs — each
// board's fact must come from its OWN board's repo. The configured
// repo answers only for boards that bind nothing (the single-repo
// default, byte-for-byte).
func TestPollerSweepBoardRepoBinding(t *testing.T) {
	e := newPenvBase(t) // board "t" + task LIA-1, claimed by a1

	// The second board + its PR-carrying task.
	if _, err := e.core.CreateBoard(e.ctx, model.BoardSpec{
		Key: "u", Name: "u", Prefix: "LIA", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board u: %v", err)
	}
	tk2, err := e.core.CreateTask(e.ctx, "u", model.TaskSpec{Title: "second board target", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create task u: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, "u", tk2.Key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move u: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx, "u", tk2.Key, "a1"); err != nil {
		t.Fatalf("claim u: %v", err)
	}
	// The boards' repo bindings (the operator's act — the direct store
	// write here; the setter surface has its own tests).
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		if err := store.SetBoardGitHubRepo(e.ctx, tx, e.board, "acme/aaa"); err != nil {
			return err
		}
		return store.SetBoardGitHubRepo(e.ctx, tx, "u", "acme/bbb")
	}); err != nil {
		t.Fatalf("set board repos: %v", err)
	}
	// The colliding refs — NO URLs (the URL-less construction).
	e.patchArtifact(t, "2")
	st2, err := e.core.GetTask(e.ctx, "u", tk2.Key, "")
	if err != nil {
		t.Fatalf("get task u: %v", err)
	}
	arts2 := []model.Artifact{{Kind: "pr", Ref: "2"}}
	if _, err := e.core.PatchTask(e.ctx, "u", tk2.Key,
		logic.TaskPatch{Artifacts: &arts2}, &st2.Task.Version, "a1"); err != nil {
		t.Fatalf("patch u artifacts: %v", err)
	}

	var hitsA, hitsB atomic.Int64
	e.attachWith(t, "acme/aaa", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/aaa/pulls/2":
			hitsA.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"number":2,"state":"closed","merged":true,"merged_at":"2026-12-13T17:14:11Z","merge_commit_sha":"deadbee"}`)
		case "/repos/acme/bbb/pulls/2":
			hitsB.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"number":2,"state":"open","merged":false}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"not found"}`)
		}
	})

	e.p.sweep(e.ctx)

	fT, err := store.GetPRFact(e.ctx, e.db, e.board, e.task, "2")
	if err != nil {
		t.Fatalf("fact t: %v", err)
	}
	fU, err := store.GetPRFact(e.ctx, e.db, "u", tk2.Key, "2")
	if err != nil {
		t.Fatalf("fact u: %v", err)
	}
	if fT == nil || fT.State != model.PRStateMerged {
		t.Fatalf("board t fact: %+v — want merged (board t binds acme/aaa, whose PR #2 is merged)", fT)
	}
	if fU == nil || fU.State != model.PRStateOpen || fU.MergeCommit != "" {
		t.Fatalf("board u fact: %+v — want open (board u binds acme/bbb, whose PR #2 is open; the configured repo must not answer for it)", fU)
	}
	if hitsB.Load() != 1 {
		t.Fatalf("acme/bbb reads = %d, want 1 (board u's own repo)", hitsB.Load())
	}
}

// The precedence pin: the artifact URL outranks the board binding — a
// URL naming a third repo is observed against it (the board binding
// and the configured repo both stand down).
func TestPollerSweepArtifactURLBeatsBoardRepo(t *testing.T) {
	e := newPenvBase(t)
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		return store.SetBoardGitHubRepo(e.ctx, tx, e.board, "acme/bbb")
	}); err != nil {
		t.Fatalf("set board repo: %v", err)
	}
	e.patchArtifactURL(t, "2", "https://github.com/acme/ccc/pull/2")

	var hitsB, hitsC atomic.Int64
	e.attachWith(t, "acme/aaa", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/bbb/pulls/2":
			hitsB.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, openBody)
		case "/repos/acme/ccc/pulls/2":
			hitsC.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, openBody)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"not found"}`)
		}
	})

	e.p.sweep(e.ctx)

	rows := e.facts(t)
	if len(rows) != 1 || rows[0].State != model.PRStateOpen {
		t.Fatalf("facts: %+v", rows)
	}
	if hitsC.Load() != 1 || hitsB.Load() != 0 {
		t.Fatalf("reads: url repo %d, board repo %d — want 1, 0 (the URL outranks the board binding)", hitsC.Load(), hitsB.Load())
	}
}

// Run drives the loop: the board-restart re-query is the first sweep
// (design §5), the loop then tails until ctx is canceled.
func TestPollerRunStartupSweep(t *testing.T) {
	e := newPenv(t, http.StatusOK, mergedBody)
	p := New(Config{Token: "tok", BaseURL: e.gh, Interval: 50 * time.Millisecond, Fast: 20 * time.Millisecond},
		e.db, e.core, discardLog())
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()

	// The startup sweep is the first thing Run does. Wait for its fact,
	// not its hit: the GET is counted before the engine report lands, and
	// canceling in between would lose it (a canceled ctx fails the report).
	// 90s patience (load-calibrated 2026-12-01 flake fix)
	deadline := time.Now().Add(90 * time.Second)
	for {
		if rows := e.facts(t); len(rows) == 1 && rows[0].State == model.PRStateMerged {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the startup sweep never reported")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	// 90s shutdown-join ceiling (load-calibrated 2026-12-01 flake fix)
	case <-time.After(90 * time.Second):
		t.Fatal("Run did not stop on ctx cancel")
	}
	rows := e.facts(t)
	if len(rows) != 1 || rows[0].State != model.PRStateMerged {
		t.Fatalf("facts: %+v", rows)
	}
}

// TestNewAppMode wires the app credential at the poller level (M12,
// LIA-168): the poller's client consults the provider on every
// request (the static token is ignored), and the auto-merge policy
// constructs on its own — the app credential serves both roles
// (no separate merge credential of any kind).
func TestNewAppMode(t *testing.T) {
	key, _, _ := testKey(t)
	e := newPenv(t, http.StatusOK, openBody)
	app := NewAppToken(testAppID, testInstID, key)
	p := New(Config{Token: "static-tok", App: app, BaseURL: e.gh, Interval: time.Minute, Fast: time.Second}, e.db, e.core, discardLog())
	if p.client.TokenFunc == nil {
		t.Fatal("the app credential must wire TokenFunc on the poller's client")
	}
	if p.policy == nil {
		t.Fatal("the app credential must wire the auto-merge policy (it serves both roles)")
	}
}

// TestPollerLiveness — the liveness reading (G3, LIA-263): fresh
// poller reads as never (all zero); a started-but-blind poller reads
// as old from startup (the age grows from Started); a successful
// check stamps LastSuccess and resets the age to ~0.
func TestPollerLiveness(t *testing.T) {
	e := newPenv(t, http.StatusOK, openBody)
	p := New(Config{Token: "tok", BaseURL: e.gh, Interval: time.Minute}, e.db, e.core, discardLog())

	now := time.Now().UTC()
	if !p.LastSuccess().IsZero() || !p.Started().IsZero() || p.PollAge(now) != 0 {
		t.Fatalf("fresh poller must read as never: last=%v started=%v age=%v", p.LastSuccess(), p.Started(), p.PollAge(now))
	}

	// Started, never succeeded: the age grows from the start instant.
	p.startedNano.Store(now.Add(-time.Hour).UnixNano())
	if !p.LastSuccess().IsZero() {
		t.Fatalf("never-succeeded poller must not report a LastSuccess: %v", p.LastSuccess())
	}
	if age := p.PollAge(now); age < 59*time.Minute || age > 61*time.Minute {
		t.Fatalf("a never-succeeded poller started 1h ago must read ~1h old: %v", age)
	}

	// A successful check stamps the instant and resets the age.
	p.onSuccess(Rate{Remaining: -1})
	if p.LastSuccess().IsZero() {
		t.Fatal("a successful check must stamp LastSuccess")
	}
	if age := p.PollAge(now.Add(time.Second)); age > time.Second {
		t.Fatalf("the age after a successful check must be ~0, got %v", age)
	}
}

// TestRunStampsLiveness — the Run wiring: a live poller that sweeps
// successfully reports a non-zero LastSuccess (the age is bounded by
// the sweep cadence, not unbounded since process start).
func TestRunStampsLiveness(t *testing.T) {
	e := newPenv(t, http.StatusOK, openBody)
	p := New(Config{Token: "tok", BaseURL: e.gh, Interval: time.Minute}, e.db, e.core, discardLog())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	// 90s patience (load-calibrated 2026-12-01 flake fix)
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) && p.LastSuccess().IsZero() {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if p.LastSuccess().IsZero() {
		t.Fatal("a run that swept successfully must stamp LastSuccess")
	}
	if p.Started().IsZero() {
		t.Fatal("Run must stamp the start instant")
	}
}

// --- LIA-235: the auto-link of open PRs to board rows ---

// The gap the auto-link closes: a1: a row without its kind="pr" artifact, an
// open PR whose body cites the row. The link pass sets the artifact
// (one audited task-patched event, the poller's identity, the patch
// surface's fields.artifacts payload), and the same tick's sweep then
// checks the freshly linked PR for the first time.
func TestPollerLinkCreatesArtifact(t *testing.T) {
	e := newPenvBase(t)
	e.linkStub(t, 77, "Task: "+e.task+"\n\nengine: the auto-link", openBody)
	e.p.slowTick(e.ctx)

	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if len(st.Task.Artifacts) != 1 || st.Task.Artifacts[0].Kind != "pr" || st.Task.Artifacts[0].Ref != "77" {
		t.Fatalf("artifacts: %+v (want the linked pr 77)", st.Task.Artifacts)
	}
	// The link is an audited task mutation: exactly one task-patched
	// event (no manual patch was made on this row), the poller's
	// identity, the fields.artifacts payload.
	evs := e.patchedEvents(t)
	if len(evs) != 1 {
		t.Fatalf("task-patched events = %d, want 1", len(evs))
	}
	if evs[0].Actor != model.PollerActor {
		t.Fatalf("event actor: %q (want %q)", evs[0].Actor, model.PollerActor)
	}
	d, err := evs[0].Data()
	if err != nil {
		t.Fatalf("event data: %v", err)
	}
	fields, _ := d.(map[string]any)["fields"].(map[string]any)
	arts, _ := fields["artifacts"].([]any)
	if len(arts) != 1 {
		t.Fatalf("fields.artifacts: %v", fields["artifacts"])
	}
	// Same tick: the sweep's list now carries the new ref — the PR gets
	// its first state check immediately (the stub answers open).
	facts := e.facts(t)
	if len(facts) != 1 || facts[0].PRRef != "77" || facts[0].State != model.PRStateOpen {
		t.Fatalf("facts after the same-tick check: %+v", facts)
	}
}

// The create-only law from the poller's side: a row that already
// carries its artifact (a different ref, set by hand) is left exactly
// as it is — no link event, no version change — and the sweep checks
// the SET ref, never the observed one.
func TestPollerLinkNeverReplaces(t *testing.T) {
	e := newPenvBase(t)
	e.patchArtifact(t, "42")
	e.linkStub(t, 77, "Task: "+e.task, openBody)
	before := len(e.patchedEvents(t))
	e.p.slowTick(e.ctx)

	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if len(st.Task.Artifacts) != 1 || st.Task.Artifacts[0].Ref != "42" {
		t.Fatalf("artifact replaced: %+v (want the manual ref 42)", st.Task.Artifacts)
	}
	// A no-op writes nothing: the only task-patched event is the
	// assignee's own manual patch.
	if after := len(e.patchedEvents(t)); after != before {
		t.Fatalf("task-patched events: %d before, %d after (want unchanged)", before, after)
	}
	// The sweep's list reads the set ref: PR 42, not the observed 77.
	facts := e.facts(t)
	if len(facts) != 1 || facts[0].PRRef != "42" {
		t.Fatalf("facts: %+v (want the set ref 42)", facts)
	}
}

// Idempotency: two sweeps, one artifact, one link event.
func TestPollerLinkIdempotent(t *testing.T) {
	e := newPenvBase(t)
	e.linkStub(t, 77, "Task: "+e.task, openBody)
	before := len(e.patchedEvents(t))
	e.p.slowTick(e.ctx)
	e.p.slowTick(e.ctx)

	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if len(st.Task.Artifacts) != 1 || st.Task.Artifacts[0].Ref != "77" {
		t.Fatalf("artifacts after two sweeps: %+v", st.Task.Artifacts)
	}
	if after := len(e.patchedEvents(t)); after != before+1 {
		t.Fatalf("task-patched events: %d before, %d after (want +1 for the one create)", before, after)
	}
}

// A citation no row carries links nothing: no artifact, no event, and
// the sweep's list stays empty (the PR is never observed).
func TestPollerLinkUnknownKey(t *testing.T) {
	e := newPenvBase(t)
	e.linkStub(t, 77, "Task: LIA-999 (a key no row carries)", openBody)
	before := len(e.patchedEvents(t))
	e.p.slowTick(e.ctx)

	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if len(st.Task.Artifacts) != 0 {
		t.Fatalf("unknown citation linked an artifact: %+v", st.Task.Artifacts)
	}
	if after := len(e.patchedEvents(t)); after != before {
		t.Fatalf("task-patched events: %d before, %d after (want unchanged)", before, after)
	}
	if facts := e.facts(t); len(facts) != 0 {
		t.Fatalf("facts for an unlinked PR: %+v", facts)
	}
}

// captureLog records the poller log's message texts (M13, LIA-551):
// it pins the auto-link's refusal line — the terminal-row law's
// visible trace.
type captureLog struct {
	mu   sync.Mutex
	msgs []string
}

func (c *captureLog) Enabled(context.Context, slog.Level) bool { return true }
func (c *captureLog) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, r.Message)
	return nil
}
func (c *captureLog) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *captureLog) WithGroup(string) slog.Handler      { return c }
func (c *captureLog) has(prefix string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.msgs {
		if strings.HasPrefix(m, prefix) {
			return true
		}
	}
	return false
}

// The citation law (M13, LIA-551): a PR is filed for one task — the
// body's Task: line is the citation, and only it binds. A passing
// mention of another row elsewhere in the body is context, not a
// citation: the incident's shape (PR #352's body mentioned a closed
// row in passing and the every-mention sweep bound it).
func TestPollerLinkCitedKeyOnly(t *testing.T) {
	e := newPenvBase(t)
	// The mentioned row: unlinked, unclaimed, ready — a candidate the
	// body mentions in passing (later in the body than the citation).
	tk2, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "passing mention", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create task2: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, e.board, tk2.Key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move task2: %v", err)
	}
	// The body cites e.task on its Task: line and mentions tk2 in
	// passing.
	e.linkStub(t, 77, "Task: "+e.task+"\n\ncontext: the earlier half of this work is "+tk2.Key, openBody)
	e.p.slowTick(e.ctx)

	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if len(st.Task.Artifacts) != 1 || st.Task.Artifacts[0].Kind != "pr" || st.Task.Artifacts[0].Ref != "77" {
		t.Fatalf("cited row: %+v (want the linked pr 77)", st.Task.Artifacts)
	}
	st2, err := e.core.GetTask(e.ctx, e.board, tk2.Key, "")
	if err != nil {
		t.Fatalf("get task2: %v", err)
	}
	if len(st2.Task.Artifacts) != 0 {
		t.Fatalf("mentioned row: %+v (a passing mention is not a citation)", st2.Task.Artifacts)
	}
}

// The terminal-row law (M13, LIA-551): a citation of a row in an end
// role is refused — no artifact, no wrong record — and the refusal is
// the sweep's visible trace (the warning log line naming the row and
// its status). A body that cites ONLY a terminal row binds nothing —
// no fallback to rows the body does not cite.
func TestPollerLinkTerminalRefused(t *testing.T) {
	e := newPenvBase(t)
	// The terminal row: claimed and done (the incident's shape — a
	// closed row that never recorded its own artifact).
	tk2, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "terminal row", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create task2: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, e.board, tk2.Key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move task2: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx, e.board, tk2.Key, "a2"); err != nil {
		t.Fatalf("claim task2: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, e.board, tk2.Key, "done", "the incident's closed row", nil, "a2"); err != nil {
		t.Fatalf("done task2: %v", err)
	}
	// The body's Task: line cites the terminal row — its only
	// candidate.
	capLog := &captureLog{}
	e.linkStub(t, 77, "Task: "+tk2.Key, openBody)
	e.p.log = slog.New(capLog)
	e.p.slowTick(e.ctx)

	st2, err := e.core.GetTask(e.ctx, e.board, tk2.Key, "")
	if err != nil {
		t.Fatalf("get task2: %v", err)
	}
	if len(st2.Task.Artifacts) != 0 {
		t.Fatalf("terminal row bound: %+v (a terminal row never binds)", st2.Task.Artifacts)
	}
	if !capLog.has("github poller: auto-link refused") {
		t.Fatalf("the refusal is not logged: %v", capLog.msgs)
	}
	// No fallback binding: the body cited only the terminal row, so
	// nothing else on the board gains an artifact.
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if len(st.Task.Artifacts) != 0 {
		t.Fatalf("uncited row bound: %+v (no fallback to rows the body does not cite)", st.Task.Artifacts)
	}
}

// The auto-link discovery law (LIA-1034): each board's rows are
// discovered from the board's EFFECTIVE repo (its binding, else the
// configured one), and a PR found in repo R binds only rows on boards
// whose effective repo is R. The cross-repo citation attack (the
// relocated collision class): acme/aaa's PR 13 cites board u's row —
// u is bound to acme/bbb, so PR 13 must plant NOTHING anywhere (an
// unscoped sweep plants 13 on u, and u's URL-less artifact would then
// observe acme/bbb's PR 13). Both boards' happy paths hold: t takes
// its repo's PR 11, u takes its repo's PR 22.
func TestPollerLinkBoardRepoScoped(t *testing.T) {
	e := newPenvBase(t) // board "t" + task LIA-1, claimed by a1

	// The second board + its task (the global key sequence makes it
	// LIA-2 on this board — a citation from ANOTHER repo's PR is the
	// attack), and the boards' repo bindings.
	if _, err := e.core.CreateBoard(e.ctx, model.BoardSpec{
		Key: "u", Name: "u", Prefix: "LIA", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board u: %v", err)
	}
	tk2, err := e.core.CreateTask(e.ctx, "u", model.TaskSpec{Title: "second board target", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create task u: %v", err)
	}
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		if err := store.SetBoardGitHubRepo(e.ctx, tx, e.board, "acme/aaa"); err != nil {
			return err
		}
		return store.SetBoardGitHubRepo(e.ctx, tx, "u", "acme/bbb")
	}); err != nil {
		t.Fatalf("set board repos: %v", err)
	}

	// The routing stub: acme/aaa answers PR 11 (citing board t's row —
	// the happy path) AND PR 13 (citing board u's row — the
	// cross-repo attack); acme/bbb answers PR 22 (citing board u's
	// row — the happy path).
	e.attachWith(t, "acme/aaa", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/aaa/pulls":
			io.WriteString(w, `[
				{"number":11,"state":"open","merged":false,"body":"Task: `+e.task+`\n\nengine: t's own PR"},
				{"number":13,"state":"open","merged":false,"body":"Task: `+tk2.Key+`\n\nengine: the cross-repo citation"}
			]`)
		case "/repos/acme/bbb/pulls":
			io.WriteString(w, `[{"number":22,"state":"open","merged":false,"body":"Task: `+tk2.Key+`\n\nengine: u's own PR"}]`)
		case "/repos/acme/aaa/pulls/11", "/repos/acme/bbb/pulls/22":
			io.WriteString(w, openBody)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"not found"}`)
		}
	})
	e.p.slowTick(e.ctx)

	stT, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task t: %v", err)
	}
	stU, err := e.core.GetTask(e.ctx, "u", tk2.Key, "")
	if err != nil {
		t.Fatalf("get task u: %v", err)
	}
	if len(stT.Task.Artifacts) != 1 || stT.Task.Artifacts[0].Ref != "11" {
		t.Fatalf("board t artifacts: %+v — want the single ref 11 (acme/aaa's own PR)", stT.Task.Artifacts)
	}
	if len(stU.Task.Artifacts) != 1 || stU.Task.Artifacts[0].Ref != "22" {
		t.Fatalf("board u artifacts: %+v — want the single ref 22 (acme/bbb's own PR); PR 13 cites this row from a repo this board does not observe and must plant nothing", stU.Task.Artifacts)
	}
}

// liaKeys: the citation law — distinct keys in order of appearance,
// the uppercase LIA convention (a lowercased match is a miss, not a
// wrong link), bounded at maxLinkKeysPerBody.
func TestLiaKeys(t *testing.T) {
	got := liaKeys("Task: LIA-235\n\nAlso cites LIA-1 and LIA-235 again; lia-3 is lowercased and matches nothing.")
	want := []string{"LIA-235", "LIA-1"}
	if len(got) != len(want) {
		t.Fatalf("keys: %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("keys[%d] = %q, want %q (got %v)", i, got[i], want[i], got)
		}
	}
	// No citation: nothing.
	if got := liaKeys("a body with no keys"); len(got) != 0 {
		t.Fatalf("no-citation body: %v", got)
	}
	// Bound: 12 distinct citations link the first 10.
	var big []string
	for i := 1; i <= 12; i++ {
		big = append(big, "LIA-"+strconv.Itoa(i))
	}
	got = liaKeys(strings.Join(big, " "))
	if len(got) != maxLinkKeysPerBody || got[0] != "LIA-1" || got[9] != "LIA-10" {
		t.Fatalf("bounded keys: %v", got)
	}
}

// --- M13, LIA-540: terminal stickiness, the tick's read budget, the reset backoff ---

// seedRefs creates n more tasks, each claimed by its own agent (a1
// already holds the penv's task; the held cap is one, M13, LIA-540)
// and each carrying a kind="pr" artifact (ref 1..n) — the sweep's ref
// list at scale.
func (e *penv) seedRefs(t *testing.T, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		agent := "s" + strconv.Itoa(i)
		tk, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "seed " + strconv.Itoa(i), Priority: 2}, "setup")
		if err != nil {
			t.Fatalf("create seed: %v", err)
		}
		if _, err := e.core.MoveTask(e.ctx, e.board, tk.Key, "ready", "", nil, "setup"); err != nil {
			t.Fatalf("move seed: %v", err)
		}
		if _, err := e.core.ClaimTask(e.ctx, e.board, tk.Key, agent); err != nil {
			t.Fatalf("claim seed: %v", err)
		}
		st, err := e.core.GetTask(e.ctx, e.board, tk.Key, "")
		if err != nil {
			t.Fatalf("get seed: %v", err)
		}
		arts := []model.Artifact{{Kind: "pr", Ref: strconv.Itoa(i)}}
		if _, err := e.core.PatchTask(e.ctx, e.board, tk.Key,
			logic.TaskPatch{Artifacts: &arts}, &st.Task.Version, agent); err != nil {
			t.Fatalf("patch seed: %v", err)
		}
	}
}

// stateStub points the poller at a routing stub: the list endpoint
// (GET /repos/{repo}/pulls) answers an empty list (the link pass finds
// nothing), and every single-PR GET answers merged for the terminal
// numbers, open for the rest.
func (e *penv) stateStub(t *testing.T, terminal func(pr int) bool) {
	t.Helper()
	e.attach(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/"+e.p.repo+"/pulls" {
			io.WriteString(w, `[]`)
			return
		}
		n, _ := strconv.Atoi(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		if terminal(n) {
			io.WriteString(w, mergedBody)
			return
		}
		io.WriteString(w, openBody)
	})
}

// A terminal PR is never re-read (M13, LIA-540): a ref whose latest
// observed state is merged or closed costs the tick zero reads — the
// tick's GitHub load is the open work, not the lifetime ref count.
func TestPollerTerminalStickiness(t *testing.T) {
	e := newPenvBase(t)
	e.seedRefs(t, 8) // PRs 1-5 terminal, 6-8 open
	e.stateStub(t, func(pr int) bool { return pr <= 5 })

	// The seed sweep reads every ref once.
	e.p.sweep(e.ctx)
	if e.hits.Load() != 8 {
		t.Fatalf("seed sweep: hits = %d, want 8", e.hits.Load())
	}

	e.hits.Store(0)
	e.p.slowTick(e.ctx)
	// One link list GET + the three open checks. The five terminal
	// refs are never re-read.
	if e.hits.Load() != 4 {
		t.Fatalf("tick hits = %d, want 4 (the link list + 3 open checks; 0 for the 5 terminal refs)", e.hits.Load())
	}
}

// The event tail honors the same stickiness: a board event on a
// merged-PR task re-checks nothing — a merged PR does not un-merge
// (M13, LIA-540).
func TestPollerEventTailTerminal(t *testing.T) {
	e := newPenv(t, http.StatusOK, mergedBody)
	e.p.sweep(e.ctx) // the seed read: the fact is merged
	rows := e.facts(t)
	if len(rows) != 1 || rows[0].State != model.PRStateMerged {
		t.Fatalf("facts: %+v", rows)
	}
	cursor, err := store.LastSeq(e.ctx, e.db)
	if err != nil {
		t.Fatalf("last seq: %v", err)
	}
	if _, err := e.core.AddComment(e.ctx, e.board, e.task, "post-merge", "", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	e.p.eventsSince(e.ctx, &cursor)
	if e.hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1 (the seed read only; the terminal ref is never re-read)", e.hits.Load())
	}
}

// The event tail's per-pass dedup (M13, LIA-554): a burst of events on
// one open-PR task is one read, not one per event — the check is
// idempotent (the latest observation wins, the next tick's sweep
// re-reads), so a repeat within one pass loses nothing observable. The
// terminal skip (LIA-540) stands alongside: the seen-set is the
// intra-pass addition, not a replacement.
func TestPollerEventTailDedup(t *testing.T) {
	e := newPenv(t, http.StatusOK, openBody)
	cursor, err := store.LastSeq(e.ctx, e.db)
	if err != nil {
		t.Fatalf("last seq: %v", err)
	}

	// Three events on the one open-PR task in one pass -> exactly one
	// read (three would be the pre-dedup shape).
	for i := 0; i < 3; i++ {
		if _, err := e.core.AddComment(e.ctx, e.board, e.task, "burst", "", "a1"); err != nil {
			t.Fatalf("comment: %v", err)
		}
	}
	e.p.eventsSince(e.ctx, &cursor)
	if e.hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1 (three events, one task, one pass)", e.hits.Load())
	}

	// A burst spanning two tasks checks each once: the second task
	// (the seed pattern — its own agent, its own pr ref 7), then two
	// comments on EACH task in the same pass.
	tk2, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "second pr task", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create task2: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, e.board, tk2.Key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move task2: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx, e.board, tk2.Key, "s2"); err != nil {
		t.Fatalf("claim task2: %v", err)
	}
	st, err := e.core.GetTask(e.ctx, e.board, tk2.Key, "")
	if err != nil {
		t.Fatalf("get task2: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}}
	if _, err := e.core.PatchTask(e.ctx, e.board, tk2.Key,
		logic.TaskPatch{Artifacts: &arts}, &st.Task.Version, "s2"); err != nil {
		t.Fatalf("patch task2: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := e.core.AddComment(e.ctx, e.board, e.task, "burst2", "", "a1"); err != nil {
			t.Fatalf("comment a: %v", err)
		}
		if _, err := e.core.AddComment(e.ctx, e.board, tk2.Key, "burst2", "", "a1"); err != nil {
			t.Fatalf("comment b: %v", err)
		}
	}
	e.p.eventsSince(e.ctx, &cursor)
	// One read per task in the burst: the first pass's one + two more.
	if e.hits.Load() != 3 {
		t.Fatalf("hits = %d, want 3 (one per task in the two-task burst)", e.hits.Load())
	}
}

// One slow tick's PR-path reads are capped at the budget (M13,
// LIA-540): the load scales with the open work, the remainder rolls to
// the next tick.
func TestPollerSlowTickBudget(t *testing.T) {
	e := newPenvBase(t)
	e.seedRefs(t, 30) // all open
	e.stateStub(t, func(pr int) bool { return false })

	e.p.slowTick(e.ctx)
	// The link list GET + 19 checks = the budget; 11 refs roll over.
	if e.hits.Load() != sweepBudget {
		t.Fatalf("tick hits = %d, want %d (the budget)", e.hits.Load(), sweepBudget)
	}
}
