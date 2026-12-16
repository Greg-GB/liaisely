// SPDX-License-Identifier: AGPL-3.0-only

// issues_test.go — the issue bridge's sweep (M14, LIA-454,
// docs/github-integration.md §10): the seed (a new open issue
// becomes a task with its join), the idempotency (a re-sweep creates
// nothing), the PR exclusion (the list's pull entries are not
// seeded), the close observation (the fact, the event, the
// no-auto-move law), the gate-off silence (zero issue calls), and the
// board refusal (no target, no calls).
package ghpoll

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// issuesPenv is a penv with a routing stub: the issue list endpoint
// (GET /repos/o/r/issues) answers the open list, the single-issue
// endpoint (GET /repos/o/r/issues/{n}) answers the per-number body,
// and every OTHER path (the poller's PR endpoints) answers one empty
// open-PR list (the other passes stay quiet). The counter tracks the
// issue-endpoint hits (the gate-off silence's witness).
type issuesPenv struct {
	*penv
	openList    string
	issueBodies map[int]string
	issueHits   *atomic.Int64
}

func newIssuesPenv(t *testing.T, issuesEnabled bool, openList string, issueBodies map[int]string) *issuesPenv {
	t.Helper()
	base := newPenvBase(t)
	e := &issuesPenv{penv: base, openList: openList, issueBodies: issueBodies, issueHits: &atomic.Int64{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base.hits.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "5000")
		switch {
		case r.URL.Path == "/repos/o/r/issues":
			io.WriteString(w, e.openList)
			e.issueHits.Add(1)
			return
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/"):
			n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues/"))
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if body, ok := e.issueBodies[n]; ok {
				io.WriteString(w, body)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
			e.issueHits.Add(1)
			return
		default:
			// The poller's PR endpoints (the link list, the
			// single-PR GET): an empty open-PR list / a not-found
			// keeps those passes quiet.
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `[]`)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := Config{Token: "tok", Repo: "o/r", BaseURL: srv.URL, Interval: time.Minute, Fast: time.Second}
	cfg.Issues = issuesEnabled
	base.p = New(cfg, base.db, base.core, discardLog())
	return e
}

// taskCount is the board's task total (the seed's witness).
func (e *issuesPenv) taskCount(t *testing.T) int {
	t.Helper()
	tasks, err := e.core.ListTasks(e.ctx, e.board, model.TaskFilter{}, 100, 0)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	return len(tasks.Items)
}

// TestIssueBridgeSeed — the seed: one open issue becomes one task
// (title, body + source line, labels, the kind="issue" artifact), and
// the list's PR entry is NOT seeded (a PR is not an issue).
func TestIssueBridgeSeed(t *testing.T) {
	openList := `[
		{"number":7,"title":"the seed issue","body":"the issue body","html_url":"https://github.com/o/r/issues/7","state":"open","labels":[{"name":"bug"},{"name":"p2"}]},
		{"number":8,"title":"a pull request","body":"pr body","html_url":"https://github.com/o/r/pull/8","state":"open","pull_request":{"url":"https://api.github.com/repos/o/r/pulls/8"}}
	]`
	e := newIssuesPenv(t, true, openList, nil)
	before := e.taskCount(t)
	e.p.slowTick(e.ctx)
	if got := e.taskCount(t); got-before != 1 {
		t.Fatalf("slowTick seeded %d rows, want exactly 1 (the issue; the PR entry is excluded)", got-before)
	}
	tasks, err := e.core.ListTasks(e.ctx, e.board, model.TaskFilter{}, 100, 0)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	seeded := false
	for _, tk := range tasks.Items {
		if tk.Title != "the seed issue" {
			continue
		}
		seeded = true
		if tk.Description != "the issue body\n\nSource: https://github.com/o/r/issues/7" {
			t.Fatalf("seed description: %q", tk.Description)
		}
		found := false
		for _, a := range tk.Artifacts {
			if a.Kind == "issue" && a.Ref == "7" && a.URL == "https://github.com/o/r/issues/7" {
				found = true
			}
		}
		if !found {
			t.Fatalf("seed artifacts: %v — want kind=issue ref=7", tk.Artifacts)
		}
		if len(tk.Labels) != 2 || tk.Labels[0] != "bug" || tk.Labels[1] != "p2" {
			t.Fatalf("seed labels: %v", tk.Labels)
		}
	}
	if !seeded {
		t.Fatalf("no task titled %q after the sweep", "the seed issue")
	}
}

// TestIssueBridgeBoardRepoBinding — the bridge's repo law (LIA-1034):
// the target board's EFFECTIVE repo answers — a board bound to acme/bbb
// seeds and observes through /repos/acme/bbb/issues, and the configured
// repo's issue endpoints are never read (the witness counter). The
// single-board construction is unchanged: a board that binds nothing
// reads the configured repo exactly as before.
func TestIssueBridgeBoardRepoBinding(t *testing.T) {
	openList := `[{"number":7,"title":"the bound-repo seed","body":"b","html_url":"https://github.com/acme/bbb/issues/7","state":"open"}]`
	e := newPenvBase(t)
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		return store.SetBoardGitHubRepo(e.ctx, tx, e.board, "acme/bbb")
	}); err != nil {
		t.Fatalf("set board repo: %v", err)
	}
	var bbbHits, aaaHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hits.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "5000")
		switch {
		case r.URL.Path == "/repos/acme/bbb/issues":
			bbbHits.Add(1)
			io.WriteString(w, openList)
		case r.URL.Path == "/repos/acme/aaa/issues":
			aaaHits.Add(1) // the configured repo must NOT answer for a bound board
			io.WriteString(w, `[]`)
		default:
			// The link list and any PR endpoint: an empty open-PR
			// list keeps those passes quiet.
			io.WriteString(w, `[]`)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := Config{Token: "tok", Repo: "acme/aaa", BaseURL: srv.URL, Interval: time.Minute, Fast: time.Second}
	cfg.Issues = true
	e.p = New(cfg, e.db, e.core, discardLog())

	count := func() int {
		tasks, err := e.core.ListTasks(e.ctx, e.board, model.TaskFilter{}, 100, 0)
		if err != nil {
			t.Fatalf("list tasks: %v", err)
		}
		return len(tasks.Items)
	}
	before := count()
	e.p.slowTick(e.ctx)

	if got := count(); got-before != 1 {
		t.Fatalf("slowTick seeded %d rows, want 1 (the bound repo's open issue)", got-before)
	}
	if bbbHits.Load() != 1 {
		t.Fatalf("acme/bbb issue reads = %d, want 1 (the board's own repo)", bbbHits.Load())
	}
	if aaaHits.Load() != 0 {
		t.Fatalf("acme/aaa issue reads = %d, want 0 (a bound board never reads the configured repo's issues)", aaaHits.Load())
	}
	tasks, err := e.core.ListTasks(e.ctx, e.board, model.TaskFilter{}, 100, 0)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	found := false
	for _, tk := range tasks.Items {
		if tk.Title != "the bound-repo seed" {
			continue
		}
		found = true
		if tk.Description != "b\n\nSource: https://github.com/acme/bbb/issues/7" {
			t.Fatalf("seed description: %q", tk.Description)
		}
	}
	if !found {
		t.Fatalf("no task titled %q after the sweep", "the bound-repo seed")
	}
}

// TestIssueBridgeIdempotent — the join: a second sweep of the same
// open list creates nothing.
func TestIssueBridgeIdempotent(t *testing.T) {
	openList := `[{"number":7,"title":"the seed issue","body":"b","html_url":"https://github.com/o/r/issues/7","state":"open"}]`
	e := newIssuesPenv(t, true, openList, nil)
	e.p.slowTick(e.ctx)
	first := e.taskCount(t)
	e.p.slowTick(e.ctx)
	if got := e.taskCount(t); got != first {
		t.Fatalf("second sweep: %d tasks, want %d (the join no-op)", got, first)
	}
	tasks, _ := e.core.ListTasks(e.ctx, e.board, model.TaskFilter{}, 100, 0)
	for _, tk := range tasks.Items {
		if tk.Title != "the seed issue" {
			continue
		}
		if len(tk.Artifacts) != 1 {
			t.Fatalf("artifacts after the re-sweep: %v, want exactly one", tk.Artifacts)
		}
	}
}

// TestIssueBridgeCloseObservation — the observation: the seeded issue
// closes (the open list drops it; the single GET answers closed with
// the instant) → the fact row, the issue-fact event, and the
// no-auto-move law: the row's status is untouched.
func TestIssueBridgeCloseObservation(t *testing.T) {
	open := `[{"number":9,"title":"closing issue","body":"b","html_url":"https://github.com/o/r/issues/9","state":"open"}]`
	closedBody := `{"number":9,"title":"closing issue","body":"b","html_url":"https://github.com/o/r/issues/9","state":"closed","closed_at":"2026-11-23T10:00:00Z"}`
	e := newIssuesPenv(t, true, open, map[int]string{9: closedBody})
	e.p.slowTick(e.ctx) // the seed
	var key string
	tasks, _ := e.core.ListTasks(e.ctx, e.board, model.TaskFilter{}, 100, 0)
	for _, tk := range tasks.Items {
		if tk.Title == "closing issue" {
			key = tk.Key
			if tk.Status != "backlog" {
				t.Fatalf("seed status: %q", tk.Status)
			}
		}
	}
	if key == "" {
		t.Fatalf("no seeded row")
	}
	// The issue closes: it leaves the open list.
	e.openList = `[{"number":10,"title":"other","body":"b","html_url":"https://github.com/o/r/issues/10","state":"open"}]`
	e.p.slowTick(e.ctx)
	facts, err := store.ListIssueFacts(e.ctx, e.db, e.board, key)
	if err != nil {
		t.Fatalf("list issue facts: %v", err)
	}
	if len(facts) != 1 {
		t.Fatalf("issue facts: %d, want exactly one", len(facts))
	}
	want := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	if facts[0].State != model.IssueStateClosed || facts[0].ClosedAt == nil || !facts[0].ClosedAt.Equal(want) {
		t.Fatalf("close fact: %v", facts[0])
	}
	evs, err := store.ListEvents(e.ctx, e.db, e.board, 0, 200)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var found bool
	for _, ev := range evs {
		if ev.Kind == string(model.EventIssueFact) {
			found = true
			if ev.Actor != model.PollerActor {
				t.Fatalf("issue-fact event actor: %q", ev.Actor)
			}
		}
	}
	if !found {
		t.Fatalf("no issue-fact event after the close")
	}
	// The no-auto-move law: the observation never touches the status.
	got, err := e.core.GetTask(e.ctx, e.board, key, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.Task.Status != "backlog" {
		t.Fatalf("status after the close observation: %q, want unchanged (backlog) — no auto-move", got.Task.Status)
	}
}

// TestIssueBridgeGateOffSilence — the gate: Issues=false makes the
// sweep touch ZERO issue endpoints (the silence law).
func TestIssueBridgeGateOffSilence(t *testing.T) {
	openList := `[{"number":7,"title":"the seed issue","body":"b","html_url":"https://github.com/o/r/issues/7","state":"open"}]`
	e := newIssuesPenv(t, false, openList, nil)
	e.p.slowTick(e.ctx)
	if n := e.issueHits.Load(); n != 0 {
		t.Fatalf("gate-off sweep hit %d issue endpoints, want zero (the silence law)", n)
	}
	if after := e.taskCount(t); after != 1 {
		t.Fatalf("gate-off sweep created rows: %d total, want the base row only", after)
	}
}

// TestIssueBridgeBoardRefusal — the refusal: the explicit board does
// not exist → no issue calls, no panic, the bridge stays off.
func TestIssueBridgeBoardRefusal(t *testing.T) {
	openList := `[{"number":7,"title":"the seed issue","body":"b","html_url":"https://github.com/o/r/issues/7","state":"open"}]`
	e := newIssuesPenv(t, true, openList, nil)
	e.p.issuesBoard = "no-such-board"
	e.p.slowTick(e.ctx)
	if n := e.issueHits.Load(); n != 0 {
		t.Fatalf("refusal sweep hit %d issue endpoints, want zero", n)
	}
	if after := e.taskCount(t); after != 1 {
		t.Fatalf("refusal sweep created rows: %d total, want the base row only", after)
	}
}
