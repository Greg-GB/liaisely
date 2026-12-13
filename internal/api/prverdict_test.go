// SPDX-License-Identifier: AGPL-3.0-only

// prverdict_test.go — the review verdict's read surfaces (M11, LIA-128,
// docs/github-integration.md §8): the verdict reported through the
// PR-fact report surface is carried by the fact on every read — the
// task_get pack, the board-wide fact list, and the board stats'
// fail_pending member — so the owner's merge of a FAIL'd PR is a knowing
// merge. The engine's verdict law (face path only, orthogonality, the
// event shape) is pinned in the logic tests; here the mark is reported
// through the REST surface the way an agent reports it, and the two
// service faces (local Core, remote client) read the same board.
package api_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/service"
	"github.com/Greg-GB/liaisely/internal/store"
)

// pvSetup creates a board, a claimed task with one PR artifact (the
// reviewer's identity: the claimer), and returns the task.
func pvSetup(t *testing.T, e *attEnv, h map[string]string, boardName, title, agent string) (model.Board, model.Task) {
	t.Helper()
	st, data := e.do(t, "POST", "/api/v1/boards", h, []byte(`{"name": "`+boardName+`"}`))
	var board model.Board
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	decode(t, data, &board)

	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", h,
		[]byte(`{"title": "`+title+`"}`))
	var task model.Task
	if st != http.StatusCreated {
		t.Fatalf("create task: %d %s", st, data)
	}
	decode(t, data, &task)

	// Move to ready, claim it (registers the agent, makes it the
	// assignee), then set the PR artifact as the assignee.
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key, h,
		jsonBody(t, map[string]any{"status": "ready", "version": task.Version}))
	if st != http.StatusOK {
		t.Fatalf("move ready: %d %s", st, data)
	}
	decode(t, data, &task)
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/claim",
		itHeaders(agent), nil)
	if st != http.StatusOK {
		t.Fatalf("claim: %d %s", st, data)
	}
	var claim model.ClaimResult
	decode(t, data, &claim)
	arts := `{"artifacts": [{"kind": "pr", "ref": "7"}], "version": ` + strconv.Itoa(claim.Task.Version) + `}`
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key,
		itHeaders(agent), []byte(arts))
	if st != http.StatusOK {
		t.Fatalf("patch artifacts: %d %s", st, data)
	}
	decode(t, data, &task)
	return board, task
}

// pvReport posts one pr-fact report and returns the decoded fact.
func pvReport(t *testing.T, e *attEnv, agent, path string, body []byte) model.PRFact {
	t.Helper()
	st, data := e.do(t, "POST", path, itHeaders(agent), body)
	if st != http.StatusOK {
		t.Fatalf("report %s: %d %s", string(body), st, data)
	}
	var f model.PRFact
	decode(t, data, &f)
	return f
}

// TestPRVerdictSurfaces — the FAIL-pending mark on the wire: a verdict
// reported beside a merged PR is visible in all three read surfaces, and
// a FAIL beside a closed-unmerged PR is stale (no mark).
func TestPRVerdictSurfaces(t *testing.T) {
	dir := t.TempDir()
	srv, err := api.New(api.Config{
		Database: filepath.Join(dir, "pv.db"),
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Agent:    itAgent,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	e := &attEnv{ts: ts}
	h := itHeaders(itAgent)

	board, task := pvSetup(t, e, h, "Verdict", "the reviewed PR", itAgent)
	rep := "/api/v1/boards/" + board.Key + "/tasks/" + task.Key + "/pr-facts"
	mergedAt := "2026-11-08T10:00:00Z"

	// The report sequence, as an agent reports it: open, merged (the
	// evidence rides), then the reviewer's FAIL verdict.
	f := pvReport(t, e, itAgent, rep, []byte(`{"pr": "7", "state": "open"}`))
	if f.Task != task.Key || f.State != "open" {
		t.Fatalf("open report: %+v", f)
	}
	f = pvReport(t, e, itAgent, rep,
		[]byte(`{"pr": "7", "state": "merged", "merged_at": "`+mergedAt+`", "merge_commit": "abc1234"}`))
	if f.State != "merged" || f.MergeCommit != "abc1234" || f.ReviewVerdict != "" {
		t.Fatalf("merged report: %+v", f)
	}
	f = pvReport(t, e, itAgent, rep,
		[]byte(`{"pr": "7", "review_verdict": "fail", "review_note": "comment 222 on LIA-63"}`))
	if f.ReviewVerdict != "fail" || f.ReviewNote != "comment 222 on LIA-63" {
		t.Fatalf("verdict report: %+v", f)
	}
	if f.State != "merged" || f.MergeCommit != "abc1234" {
		t.Fatalf("the verdict must not touch nothing but the verdict: %+v", f)
	}

	// 1. The task's fact list carries the verdict (the task_get pack's
	//    pr_facts member, over the wire).
	st, data := e.do(t, "GET", rep, h, nil)
	var page model.Page[model.PRFact]
	if st != http.StatusOK {
		t.Fatalf("task pr-facts: %d %s", st, data)
	}
	decode(t, data, &page)
	if len(page.Items) != 1 {
		t.Fatalf("task pr-facts: %+v", page.Items)
	}
	if got := page.Items[0]; got.Task != task.Key || got.ReviewVerdict != "fail" ||
		got.ReviewNote != "comment 222 on LIA-63" || got.State != "merged" {
		t.Fatalf("task pr-facts fact: %+v", got)
	}

	// 2. The board-wide fact list carries it, with the task key (the
	//    board page joins on it).
	st, data = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/pr-facts", h, nil)
	if st != http.StatusOK {
		t.Fatalf("board pr-facts: %d %s", st, data)
	}
	decode(t, data, &page)
	if len(page.Items) != 1 {
		t.Fatalf("board pr-facts: %+v", page.Items)
	}
	if got := page.Items[0]; got.Task != task.Key || got.ReviewVerdict != "fail" {
		t.Fatalf("board pr-facts fact: %+v", got)
	}
	// An unknown board on the board-wide route: the canonical 404
	// envelope (the handler's error branch).
	st, data = e.do(t, "GET", "/api/v1/boards/nope/pr-facts", h, nil)
	var env model.ErrorEnvelope
	if st != http.StatusNotFound {
		t.Fatalf("unknown board pr-facts: %d %s", st, data)
	}
	decode(t, data, &env)
	if env.Error.Code != model.CodeNotFound {
		t.Fatalf("unknown board code: %s", env.Error.Code)
	}

	// 3. The board stats' fail_pending lists the row.
	st, data = e.do(t, "GET", "/api/v1/stats", h, nil)
	var stats model.Stats
	if st != http.StatusOK {
		t.Fatalf("stats: %d %s", st, data)
	}
	decode(t, data, &stats)
	if len(stats.FailPending) != 1 || stats.FailPending[0] != task.Key {
		t.Fatalf("stats.fail_pending = %v, want [%s]", stats.FailPending, task.Key)
	}

	// A FAIL beside a CLOSED-UNMERGED PR is stale (the PR is gone): the
	// second row never enters fail_pending.
	_, stale := pvSetup(t, e, h, "Stale", "the abandoned PR", "stale-agent")
	staleRep := "/api/v1/boards/" + stale.Board + "/tasks/" + stale.Key + "/pr-facts"
	pvReport(t, e, "stale-agent", staleRep, []byte(`{"pr": "7", "state": "open"}`))
	pvReport(t, e, "stale-agent", staleRep,
		[]byte(`{"pr": "7", "review_verdict": "fail", "review_note": "findings"}`))
	pvReport(t, e, "stale-agent", staleRep, []byte(`{"pr": "7", "state": "closed"}`))
	st, data = e.do(t, "GET", "/api/v1/stats", h, nil)
	decode(t, data, &stats)
	if len(stats.FailPending) != 1 || stats.FailPending[0] != task.Key {
		t.Fatalf("a closed-unmerged FAIL must not mark: fail_pending = %v", stats.FailPending)
	}
}

// TestPRVerdictLocalRemoteParity — the report → fact → visible path on
// both service faces: the local Core (in-process, the CLI's face) and the
// remote client (over the wire). The faces take turns writing the same
// fact and then read it back through all three read surfaces; the reads
// agree.
func TestPRVerdictLocalRemoteParity(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "parity.db")
	srv, err := api.New(api.Config{
		Database: dbPath,
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Agent:    itAgent,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	ctx := context.Background()

	// The local face: a second handle on the same file, in-process.
	localDB, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open local handle: %v", err)
	}
	t.Cleanup(func() { localDB.Close() })
	local := service.NewCore(logic.New(localDB))

	remote := api.NewRemote(ts.URL, itToken, itAgent)

	// Setup through the remote face: a board, a claimed task, the
	// artifact (the claimer is the assignee).
	remoteBoard, err := remote.CreateBoard(ctx, model.BoardSpec{
		Key: "pv", Name: "Parity Verdict", Prefix: "PV", Workflow: model.W1Default,
	}, itAgent)
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	remoteTask, err := remote.CreateTask(ctx, remoteBoard.Key, model.TaskSpec{Title: "the reviewed PR"}, itAgent)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	v := remoteTask.Version
	if _, err := remote.PatchTask(ctx, remoteBoard.Key, remoteTask.Key,
		logic.TaskPatch{Status: "ready"}, &v, itAgent); err != nil {
		t.Fatalf("move ready: %v", err)
	}
	if _, err := remote.ClaimTask(ctx, remoteBoard.Key, remoteTask.Key, itAgent); err != nil {
		t.Fatalf("claim: %v", err)
	}
	remoteState, err := remote.GetTask(ctx, remoteBoard.Key, remoteTask.Key, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	v = remoteState.Task.Version
	if _, err := remote.PatchTask(ctx, remoteBoard.Key, remoteTask.Key,
		logic.TaskPatch{Artifacts: &[]model.Artifact{{Kind: "pr", Ref: "7"}}}, &v, itAgent); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	key := remoteTask.Key

	// The report sequence, alternating faces: the remote face observes
	// the state (as any reporting agent would), the local face observes
	// the merge and reports the reviewer's verdict.
	mergedAt := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	if _, err := remote.ReportPRFact(ctx, remoteBoard.Key, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen}, itAgent); err != nil {
		t.Fatalf("remote open: %v", err)
	}
	f, err := local.ReportPRFact(ctx, remoteBoard.Key, key,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &mergedAt, MergeCommit: "abc1234"}, itAgent)
	if err != nil {
		t.Fatalf("local merged: %v", err)
	}
	if f.ReviewVerdict != "" {
		t.Fatalf("a state report carries no verdict: %+v", f)
	}
	f, err = local.ReportPRFact(ctx, remoteBoard.Key, key,
		model.PRFactReport{PR: "7", ReviewVerdict: model.PRVerdictFail, ReviewNote: "comment 222"}, itAgent)
	if err != nil {
		t.Fatalf("local verdict: %v", err)
	}
	if f.Task != key || f.ReviewVerdict != model.PRVerdictFail || f.State != model.PRStateMerged {
		t.Fatalf("local verdict fact: %+v", f)
	}

	// 1. The task_get pack: both faces read the verdict from the fact.
	localState, err := local.GetTask(ctx, remoteBoard.Key, key, "")
	if err != nil {
		t.Fatalf("local get task: %v", err)
	}
	remotePack, err := remote.GetTask(ctx, remoteBoard.Key, key, "")
	if err != nil {
		t.Fatalf("remote get task: %v", err)
	}
	if len(localState.PRFacts) != 1 || len(remotePack.PRFacts) != 1 {
		t.Fatalf("packs: local=%+v remote=%+v", localState.PRFacts, remotePack.PRFacts)
	}
	if localState.PRFacts[0].ReviewVerdict != model.PRVerdictFail ||
		remotePack.PRFacts[0].ReviewVerdict != model.PRVerdictFail {
		t.Fatalf("pack verdicts: local=%+v remote=%+v",
			localState.PRFacts[0], remotePack.PRFacts[0])
	}

	// 2. The board-wide fact list: the two faces read the same fact.
	localPage, err := local.ListBoardPRFacts(ctx, remoteBoard.Key)
	if err != nil {
		t.Fatalf("local board pr-facts: %v", err)
	}
	remotePage, err := remote.ListBoardPRFacts(ctx, remoteBoard.Key)
	if err != nil {
		t.Fatalf("remote board pr-facts: %v", err)
	}
	if len(localPage.Items) != 1 || len(remotePage.Items) != 1 {
		t.Fatalf("board pr-facts: local=%+v remote=%+v", localPage.Items, remotePage.Items)
	}
	if !reflect.DeepEqual(localPage.Items[0], remotePage.Items[0]) {
		t.Fatalf("board pr-facts disagree:\nlocal:  %+v\nremote: %+v",
			localPage.Items[0], remotePage.Items[0])
	}
	if got := remotePage.Items[0]; got.Task != key || got.ReviewVerdict != model.PRVerdictFail {
		t.Fatalf("board pr-facts fact: %+v", got)
	}

	// 3. The board stats' fail_pending: both faces list the row.
	localStats, err := local.Stats(ctx)
	if err != nil {
		t.Fatalf("local stats: %v", err)
	}
	remoteStats, err := remote.Stats(ctx)
	if err != nil {
		t.Fatalf("remote stats: %v", err)
	}
	if len(localStats.FailPending) != 1 || localStats.FailPending[0] != key {
		t.Fatalf("local stats.fail_pending = %v, want [%s]", localStats.FailPending, key)
	}
	if len(remoteStats.FailPending) != 1 || remoteStats.FailPending[0] != key {
		t.Fatalf("remote stats.fail_pending = %v, want [%s]", remoteStats.FailPending, key)
	}
}
