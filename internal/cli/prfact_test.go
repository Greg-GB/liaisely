// SPDX-License-Identifier: AGPL-3.0-only

// prfact_test.go — LIA-60: `task pr` — the PR-fact surface through the CLI
// face (docs/github-integration.md §2).
//
// The engine law is pinned at the logic layer (internal/logic/prfacts.go +
// TestU21PRFacts): registered agents only, the ref joins a kind="pr"
// artifact on that task, exactly one observation per report, one event per
// state transition, no task mutation. These tests pin the FACE: a loop
// agent can report and read PR facts using only the CLI, in local and
// remote mode, and face errors ride the standing exit-code ladder
// (0 ok · 1 error class · 2 not found). Remote mode additionally pins
// BYTE PARITY with the REST face for the read (I8: both faces share one
// encoder convention).
package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// prFactEvents returns the pr-fact events logged after `since`.
func prFactEvents(t *testing.T, db string, since int64) []model.Event {
	t.Helper()
	var out []model.Event
	for _, ev := range logEvents(t, db, since) {
		if ev.Kind == model.EventPRFact {
			out = append(out, ev)
		}
	}
	return out
}

// TestTaskPR — local mode: the report law and the read surface through the
// real binary, plus the refusals and the no-task-mutation pin.
func TestTaskPR(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "pr.db")
	const (
		owner = "pr-owner"
		other = "pr-other"
	)

	runOK(t, nil, nil, "init", "--db", db)
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", owner, "--title", "The PR task")
	runOK(t, nil, &t1, "task", "move", "--db", db, "--agent", owner, t1.Key, "--to", "ready")
	var cr model.ClaimResult
	runOK(t, nil, &cr, "task", "claim", "--db", db, "--agent", owner, t1.Key)
	if cr.Task == nil || cr.Held || cr.Task.Assignee != owner {
		t.Fatalf("claim: %+v", cr)
	}
	// A second reporter registers on the roster through its own row (a
	// report by an unregistered name is refused — pinned below).
	var t2 model.Task
	runOK(t, nil, &t2, "task", "add", "--db", db, "--agent", other, "--title", "No artifacts")
	// The PR identity (the patch surface, assignee-gated): two PRs.
	arts := `[{"kind":"pr","ref":"7"},{"kind":"pr","ref":"8"}]`
	var set model.Task
	runOK(t, nil, &set, "task", "patch", "--db", db, "--agent", owner, t1.Key,
		"--artifacts", arts, "--version", itoa(cr.Task.Version))
	if len(set.Artifacts) != 2 {
		t.Fatalf("patch: artifacts %+v", set.Artifacts)
	}

	// --- a report never mutates the task (facts are a separate field) ----
	verBefore := set.Version

	// --- first observation: open — one event, from null --------------------
	since := lastSeq(t, db)
	var f model.PRFact
	runOK(t, nil, &f, "task", "pr", "--db", db, "--agent", owner, t1.Key,
		"--ref", "7", "--state", "open")
	if f.PR != "7" || f.State != model.PRStateOpen || f.ReportedBy != owner {
		t.Fatalf("open report: %+v", f)
	}
	evs := prFactEvents(t, db, since)
	if len(evs) != 1 {
		t.Fatalf("first observation must append exactly one pr-fact event, got %d", len(evs))
	}
	if d, _ := evs[0].Data.(map[string]any); d["pr"] != "7" || d["from"] != nil || d["to"] != model.PRStateOpen {
		t.Fatalf("first event data: %v", d)
	}

	// --- same-state re-observation: row updates, no event ------------------
	since = lastSeq(t, db)
	f = model.PRFact{}
	runOK(t, nil, &f, "task", "pr", "--db", db, "--agent", owner, t1.Key,
		"--ref", "7", "--state", "open")
	if f.State != model.PRStateOpen {
		t.Fatalf("re-observation: %+v", f)
	}
	if got := len(prFactEvents(t, db, since)); got != 0 {
		t.Fatalf("same-state re-observation must not append an event (now %d)", got)
	}

	// --- merged: the evidence rides the report and the event ---------------
	since = lastSeq(t, db)
	f = model.PRFact{}
	runOK(t, nil, &f, "task", "pr", "--db", db, "--agent", owner, t1.Key,
		"--ref", "7", "--state", "merged", "--commit", "c0ffee1",
		"--merged-at", "2026-11-06T09:30:00Z")
	if f.State != model.PRStateMerged || f.MergeCommit != "c0ffee1" || f.MergedAt == nil ||
		f.MergedAt.UTC().Format("15:04:05") != "09:30:00" {
		t.Fatalf("merged report: %+v", f)
	}
	evs = prFactEvents(t, db, since)
	// the transition event carries the merged evidence too.
	if len(evs) != 1 {
		t.Fatalf("merged transition must append exactly one event, got %d", len(evs))
	}
	d, _ := evs[0].Data.(map[string]any)
	if d["from"] != model.PRStateOpen || d["to"] != model.PRStateMerged ||
		d["merge_commit"] != "c0ffee1" || d["merged_at"] == nil {
		t.Fatalf("merged event data: %v", d)
	}

	// --- a second PR is an independent fact (from null) ---------------------
	since = lastSeq(t, db)
	f = model.PRFact{}
	runOK(t, nil, &f, "task", "pr", "--db", db, "--agent", other, t1.Key,
		"--ref", "8", "--state", "closed")
	if f.State != model.PRStateClosed || f.ReportedBy != other {
		t.Fatalf("closed report: %+v", f)
	}
	evs = prFactEvents(t, db, since)
	if len(evs) != 1 {
		t.Fatalf("closed transition must append exactly one event, got %d", len(evs))
	}
	d, _ = evs[0].Data.(map[string]any)
	if d["pr"] != "8" || d["from"] != nil || d["to"] != model.PRStateClosed {
		t.Fatalf("closed event data: %v", d)
	}

	// --- an error observation: class recorded, no state change, no event ----
	since = lastSeq(t, db)
	f = model.PRFact{}
	runOK(t, nil, &f, "task", "pr", "--db", db, "--agent", other, t1.Key,
		"--ref", "8", "--error-class", "rate-limited")
	if f.State != model.PRStateClosed || f.ErrorClass != model.PRErrorRateLimited {
		t.Fatalf("error observation: %+v", f)
	}
	if got := len(prFactEvents(t, db, since)); got != 0 {
		t.Fatalf("an error observation must not append an event (now %d)", got)
	}

	// --- the read surface: the list and the per-ref filter -----------------
	var page model.Page[model.PRFact]
	runOK(t, nil, &page, "task", "pr", "--db", db, t1.Key)
	if len(page.Items) != 2 || page.Items[0].PR != "7" || page.Items[1].PR != "8" {
		t.Fatalf("read: %+v", page.Items)
	}
	if page.Items[0].State != model.PRStateMerged || page.Items[0].MergeCommit != "c0ffee1" {
		t.Fatalf("read fact 7: %+v", page.Items[0])
	}
	if page.Items[1].State != model.PRStateClosed || page.Items[1].ErrorClass != model.PRErrorRateLimited {
		t.Fatalf("read fact 8: %+v", page.Items[1])
	}
	var one model.Page[model.PRFact]
	runOK(t, nil, &one, "task", "pr", "--db", db, t1.Key, "--ref", "7")
	if len(one.Items) != 1 || one.Items[0].PR != "7" {
		t.Fatalf("read --ref: %+v", one.Items)
	}

	// --- review verdict: the third observation class (M11, LIA-128) ----
	// The verdict sits BESIDE the state (orthogonal): ref 8 is closed,
	// and the verdict report leaves that state untouched. The fact
	// already exists (closed + rate-limited) but carries no verdict yet,
	// so the event's "from" is the empty (unreported) verdict.
	since = lastSeq(t, db)
	f = model.PRFact{}
	runOK(t, nil, &f, "task", "pr", "--db", db, "--agent", other, t1.Key,
		"--ref", "8", "--review-verdict", "fail", "--review-note", "comment 306")
	if f.State != model.PRStateClosed || f.ReviewVerdict != "fail" ||
		f.ReviewNote != "comment 306" || f.ReportedBy != other {
		t.Fatalf("verdict report: %+v", f)
	}
	evs = prFactEvents(t, db, since)
	if len(evs) != 1 {
		t.Fatalf("the first verdict must append exactly one pr-fact event, got %d", len(evs))
	}
	d, _ = evs[0].Data.(map[string]any)
	if d["pr"] != "8" || d["from"] != "" || d["to"] != "fail" || d["note"] != "comment 306" {
		t.Fatalf("verdict event data: %v", d)
	}

	// Same-verdict re-report: the row updates, no event (the state law,
	// mirrored).
	since = lastSeq(t, db)
	f = model.PRFact{}
	runOK(t, nil, &f, "task", "pr", "--db", db, "--agent", other, t1.Key,
		"--ref", "8", "--review-verdict", "fail", "--review-note", "comment 306")
	if got := len(prFactEvents(t, db, since)); got != 0 {
		t.Fatalf("a same-verdict re-report must not append an event (now %d)", got)
	}

	// A verdict change is a transition: one event, from the old verdict.
	since = lastSeq(t, db)
	f = model.PRFact{}
	runOK(t, nil, &f, "task", "pr", "--db", db, "--agent", owner, t1.Key,
		"--ref", "8", "--review-verdict", "pass", "--review-note", "re-review clean")
	if f.State != model.PRStateClosed || f.ReviewVerdict != "pass" ||
		f.ReviewNote != "re-review clean" || f.ReportedBy != owner {
		t.Fatalf("verdict change: %+v", f)
	}
	evs = prFactEvents(t, db, since)
	if len(evs) != 1 {
		t.Fatalf("a verdict change must append exactly one event, got %d", len(evs))
	}
	d, _ = evs[0].Data.(map[string]any)
	if d["pr"] != "8" || d["from"] != "fail" || d["to"] != "pass" || d["note"] != "re-review clean" {
		t.Fatalf("verdict transition data: %v", d)
	}

	// An error observation preserves the verdict (and the state).
	since = lastSeq(t, db)
	f = model.PRFact{}
	runOK(t, nil, &f, "task", "pr", "--db", db, "--agent", other, t1.Key,
		"--ref", "8", "--error-class", "unreachable")
	if f.State != model.PRStateClosed || f.ReviewVerdict != "pass" ||
		f.ErrorClass != model.PRErrorUnreachable {
		t.Fatalf("an error observation must preserve the verdict: %+v", f)
	}
	if got := len(prFactEvents(t, db, since)); got != 0 {
		t.Fatalf("an error observation must not append an event (now %d)", got)
	}

	// --- the task stayed untouched through every report ---------------------
	var got model.TaskState
	runOK(t, nil, &got, "task", "get", "--db", db, t1.Key)
	if got.Task == nil || got.Task.Version != verBefore {
		t.Fatalf("a report must not bump the task version: %d -> %v", verBefore, got.Task)
	}
	// The context pack carries the facts ([] when none — never null).
	if len(got.PRFacts) != 2 {
		t.Fatalf("context pack pr_facts: %+v", got.PRFacts)
	}

	// --- refusals -----------------------------------------------------------
	// The ref must join an artifact on THAT task (per-task join): LIA-2 has
	// no artifacts at all, and LIA-1 has no ref 9.
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "pr", "--db", db, "--agent", other, t1.Key, "--ref", "9", "--state", "open")
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "pr", "--db", db, "--agent", other, t2.Key, "--ref", "7", "--state", "open")
	// A merged report without the merged evidence.
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "pr", "--db", db, "--agent", owner, t1.Key, "--ref", "8", "--state", "merged")
	// Unknown state / error class.
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "pr", "--db", db, "--agent", owner, t1.Key, "--ref", "7", "--state", "shipped")
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "pr", "--db", db, "--agent", owner, t1.Key, "--ref", "7", "--error-class", "flaky")
	// Face-side: a report without --ref is a usage error (it never
	// reaches the engine).
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "pr", "--db", db, "--agent", owner, t1.Key, "--state", "open")
	// Two observations at once: not a face-local usage error but the
	// engine's canonical error — the same message the MCP and REST faces
	// return for the same report (the cross-face pin is in
	// TestTaskPRRemote).
	obsErr := "report exactly one observation: a state (open|merged|closed), an error class (unreachable|rate-limited|unauthorized|not-found), a review verdict (pass|fail), a check observation (pending|success|failed), or a diff observation (files, diff size, authors)"
	env := wantEnvelope(t, nil, 1, model.CodeBadRequest,
		"task", "pr", "--db", db, "--agent", owner, t1.Key, "--ref", "7",
		"--state", "open", "--error-class", "unreachable")
	if env.Error.Message != obsErr {
		t.Fatalf("state+error-class message: %q", env.Error.Message)
	}
	env = wantEnvelope(t, nil, 1, model.CodeBadRequest,
		"task", "pr", "--db", db, "--agent", owner, t1.Key, "--ref", "7",
		"--state", "open", "--review-verdict", "fail", "--review-note", "x")
	if env.Error.Message != obsErr {
		t.Fatalf("state+verdict message: %q", env.Error.Message)
	}
	env = wantEnvelope(t, nil, 1, model.CodeBadRequest,
		"task", "pr", "--db", db, "--agent", owner, t1.Key, "--ref", "7",
		"--error-class", "unreachable", "--review-verdict", "fail", "--review-note", "x")
	if env.Error.Message != obsErr {
		t.Fatalf("error-class+verdict message: %q", env.Error.Message)
	}
	// A verdict without its note reference (the engine's law, canonical
	// message).
	env = wantEnvelope(t, nil, 1, model.CodeBadRequest,
		"task", "pr", "--db", db, "--agent", owner, t1.Key, "--ref", "8",
		"--review-verdict", "fail")
	if env.Error.Message != "a review verdict needs the note reference — where the findings live" {
		t.Fatalf("verdict-without-note message: %q", env.Error.Message)
	}
	// An unknown verdict.
	env = wantEnvelope(t, nil, 1, model.CodeBadRequest,
		"task", "pr", "--db", db, "--agent", owner, t1.Key, "--ref", "8",
		"--review-verdict", "meh", "--review-note", "x")
	if env.Error.Message != "unknown review verdict \"meh\" (known: pass, fail)" {
		t.Fatalf("unknown-verdict message: %q", env.Error.Message)
	}
	// Face-side: --merged-at is parsed at the boundary.
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "pr", "--db", db, "--agent", owner, t1.Key, "--ref", "7",
		"--state", "merged", "--commit", "c0ffee9", "--merged-at", "not-a-time")
	// Face-side: the key is required.
	wantCode(t, nil, 1, model.CodeBadRequest, "task", "pr", "--db", db)
	// Engine-side: an unregistered reporter is refused and registers
	// nothing; a read of an unknown task is NOT_FOUND.
	wantCode(t, nil, 2, model.CodeNotFound,
		"task", "pr", "--db", db, "--agent", "pr-ghost", t1.Key, "--ref", "7", "--state", "open")
	wantCode(t, nil, 2, model.CodeNotFound, "task", "pr", "--db", db, "NOPE-1")
}

// TestTaskPRRemote — remote mode: the same verbs over the REST face
// (Remote.ReportPRFact / ListPRFacts), including byte parity for the read.
func TestTaskPRRemote(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "prremote.db")
	const (
		owner = "pr-remote-owner"
		token = "it-token"
	)

	runOK(t, nil, nil, "init", "--db", db)
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", owner, "--title", "Remote PR task")
	runOK(t, nil, &t1, "task", "move", "--db", db, "--agent", owner, t1.Key, "--to", "ready")
	var cr model.ClaimResult
	runOK(t, nil, &cr, "task", "claim", "--db", db, "--agent", owner, t1.Key)
	if cr.Task == nil {
		t.Fatalf("claim: %+v", cr)
	}
	var set model.Task
	runOK(t, nil, &set, "task", "patch", "--db", db, "--agent", owner, t1.Key,
		"--artifacts", `[{"kind":"pr","ref":"41"}]`, "--version", itoa(cr.Task.Version))

	srv, err := api.New(api.Config{
		Database: db,
		Listen:   "127.0.0.1:0", // served by httptest; never dialed
		Token:    token,
		Version:  "it",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	remote := map[string]string{
		"LIAISELY_URL":   ts.URL,
		"LIAISELY_TOKEN": token,
		"LIAISELY_BOARD": "default",
		"LIAISELY_AGENT": owner,
	}

	// Report open, then merged, through the REST face.
	var f model.PRFact
	runOK(t, remote, &f, "task", "pr", t1.Key, "--ref", "41", "--state", "open")
	if f.State != model.PRStateOpen {
		t.Fatalf("remote open: %+v", f)
	}
	runOK(t, remote, &f, "task", "pr", t1.Key, "--ref", "41",
		"--state", "merged", "--commit", "c0ffee2", "--merged-at", "2026-11-06T09:30:00Z")
	if f.State != model.PRStateMerged || f.MergeCommit != "c0ffee2" {
		t.Fatalf("remote merged: %+v", f)
	}

	// Byte parity with the REST face: the CLI read emits Page[PRFact] and
	// the server writes the same value with the same encoder convention.
	code, cliOut, cliErr := run(t, remote, "task", "pr", t1.Key)
	if code != 0 {
		t.Fatalf("cli task pr: exit %d: %s", code, cliErr)
	}
	req, err := http.NewRequest("GET", ts.URL+"/api/v1/boards/default/tasks/"+t1.Key+"/pr-facts", nil)
	if err != nil {
		t.Fatalf("build REST get: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Agent", owner)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("REST pr-facts: %v", err)
	}
	restOut, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("REST pr-facts: %v %d", err, res.StatusCode)
	}
	if !bytes.Equal(cliOut, restOut) {
		t.Fatalf("face byte parity broken:\ncli:  %s\nrest: %s", cliOut, restOut)
	}

	// --- review verdict over the wire (M12, LIA-182) -------------------
	// The CLI verdict report round-trips against the live server: the
	// fact row it returns is the same row an identical REST POST returns
	// — every field equal except the volatile last_reported stamp.
	code, cliOut, cliErr = run(t, remote, "task", "pr", t1.Key, "--ref", "41",
		"--review-verdict", "fail", "--review-note", "comment 900")
	if code != 0 {
		t.Fatalf("cli verdict report: exit %d: %s", code, cliErr)
	}
	var cliFact model.PRFact
	if err := json.Unmarshal(cliOut, &cliFact); err != nil {
		t.Fatalf("cli verdict report is not a fact: %v\n%s", err, cliOut)
	}
	if cliFact.State != model.PRStateMerged || cliFact.ReviewVerdict != "fail" ||
		cliFact.ReviewNote != "comment 900" {
		t.Fatalf("cli verdict fact: %+v", cliFact)
	}
	req, err = http.NewRequest("POST", ts.URL+"/api/v1/boards/default/tasks/"+t1.Key+"/pr-facts",
		bytes.NewReader([]byte(`{"pr":"41","review_verdict":"fail","review_note":"comment 900"}`)))
	if err != nil {
		t.Fatalf("build REST post: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Agent", owner)
	req.Header.Set("Content-Type", "application/json")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("REST verdict post: %v", err)
	}
	restOut, err = io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("REST verdict post: %v %d", err, res.StatusCode)
	}
	var restFact model.PRFact
	if err := json.Unmarshal(restOut, &restFact); err != nil {
		t.Fatalf("REST verdict post is not a fact: %v\n%s", err, restOut)
	}
	sameTime := func(a, b *time.Time) bool {
		if a == nil || b == nil {
			return a == b
		}
		return a.Equal(*b)
	}
	if cliFact.Task != restFact.Task || cliFact.PR != restFact.PR ||
		cliFact.State != restFact.State || cliFact.MergeCommit != restFact.MergeCommit ||
		!sameTime(cliFact.MergedAt, restFact.MergedAt) ||
		cliFact.ReportedBy != restFact.ReportedBy ||
		cliFact.ErrorClass != restFact.ErrorClass ||
		cliFact.ReviewVerdict != restFact.ReviewVerdict || cliFact.ReviewNote != restFact.ReviewNote {
		t.Fatalf("faces disagree on the verdict fact row:\ncli:  %+v\nrest: %+v", cliFact, restFact)
	}

	// Two observations at once: the CLI surfaces the engine's canonical
	// error — the SAME message the REST face returns for the same report
	// (the cross-face same-error law).
	env := wantEnvelope(t, remote, 1, model.CodeBadRequest,
		"task", "pr", t1.Key, "--ref", "41", "--state", "open",
		"--review-verdict", "fail", "--review-note", "x")
	req, err = http.NewRequest("POST", ts.URL+"/api/v1/boards/default/tasks/"+t1.Key+"/pr-facts",
		bytes.NewReader([]byte(`{"pr":"41","state":"open","review_verdict":"fail","review_note":"x"}`)))
	if err != nil {
		t.Fatalf("build REST post: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Agent", owner)
	req.Header.Set("Content-Type", "application/json")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("REST double-observation post: %v", err)
	}
	restErrBody, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatalf("read REST error: %v", err)
	}
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("REST double-observation: want 400, got %d: %s", res.StatusCode, restErrBody)
	}
	var restEnv model.ErrorEnvelope
	if err := json.Unmarshal(restErrBody, &restEnv); err != nil {
		t.Fatalf("REST error body is not the envelope: %v\n%s", err, restErrBody)
	}
	if env.Error.Message != restEnv.Error.Message {
		t.Fatalf("faces disagree on the mutual-exclusion error:\ncli:  %s\nrest: %s", env.Error.Message, restEnv.Error.Message)
	}

	// The reporter law across the wire: in server mode the transport
	// registers the calling identity on EVERY authenticated request (P4
	// liveness — who shows agents that are merely reading or
	// long-polling the board), so a valid-token caller is a registered
	// agent by the time the engine's check runs. The NOT_FOUND refusal
	// for an unregistered reporter is a local-mode law (pinned in
	// TestTaskPR). The ghost's report succeeds and the name lands on
	// the roster.
	var g model.PRFact
	runOK(t, remote, &g, "task", "pr", "--agent", "pr-remote-ghost", t1.Key,
		"--ref", "41", "--state", "open")
	var who model.WhoPage
	runOK(t, remote, &who, "who")
	rostered := false
	for _, a := range who.Items {
		if a.Name == "pr-remote-ghost" {
			rostered = true
		}
	}
	if !rostered {
		t.Fatalf("the transport must register the calling identity: %+v", who)
	}
	// The other refusals hold across the wire: an unknown task is
	// NOT_FOUND (exit 2), a non-artifact ref is BAD_REQUEST (exit 1).
	wantCode(t, remote, 2, model.CodeNotFound, "task", "pr", "NOPE-1")
	wantCode(t, remote, 1, model.CodeBadRequest,
		"task", "pr", t1.Key, "--ref", "42", "--state", "open")
}
