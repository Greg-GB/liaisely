// SPDX-License-Identifier: AGPL-3.0-only

// digest_test.go — the M8 D1 CLI gate (plan M8 §5 D1), run against the
// REAL binary (the process surface): the rollup's exact counts for a known
// seeded state; --json is LLM-free; unset LLM_BASE_URL ⇒ zero LLM calls
// (a standing-by fake endpoint fails the build if contacted); set ⇒ one
// call, the prose appended; down ⇒ the deterministic rollup stands, exit 0.
package cli_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Greg-GB/liaisely/internal/digest"
	"github.com/Greg-GB/liaisely/internal/model"
)

// seedDigestBoard: two created tasks, one of them taken ready → claimed →
// done (with an evidence note). Exact expected state for a 24h window:
// created 2, done 1, reviewed 0; backlog 1 / done 1; completed a=1;
// oldest open LIA-2.
func seedDigestBoard(t *testing.T) string {
	t.Helper()
	db := filepath.Join(t.TempDir(), "digest.db")
	runOK(t, nil, nil, "init", "--db", db)
	runOK(t, nil, nil, "task", "add", "--db", db, "--agent", "a", "--title", "T1")
	runOK(t, nil, nil, "task", "add", "--db", db, "--agent", "a", "--title", "T2")
	runOK(t, nil, nil, "task", "move", "--db", db, "--agent", "a", "LIA-1", "--to", "ready")
	runOK(t, nil, nil, "task", "claim", "--db", db, "--agent", "a", "LIA-1")
	runOK(t, nil, nil, "done", "--db", db, "--agent", "a", "LIA-1", "--note", "evidence")
	return db
}

// failingLLM is the zero-call tripwire: any request fails the test.
func failingLLM(t *testing.T, hits *int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(hits, 1)
		t.Error("LLM endpoint contacted in a zero-call test")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// stubLLM serves one canned assistant reply and counts requests.
func stubLLM(t *testing.T, status int, content string, hits *int64) *httptest.Server {
	t.Helper()
	raw, err := json.Marshal(content)
	if err != nil {
		t.Fatalf("marshal canned content: %v", err)
	}
	body := `{"choices":[{"message":{"content":` + string(raw) + `}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(hits, 1)
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The machine surface: exact counts for the seeded state.
func TestDigestCLI_JSONExact(t *testing.T) {
	db := seedDigestBoard(t)
	var r digest.Rollup
	runOK(t, nil, &r, "digest", "--db", db, "--since", "24h", "--json")
	if r.Created != 2 || r.Done != 1 || r.Reviewed != 0 {
		t.Fatalf("window = created %d, done %d, reviewed %d; want 2, 1, 0", r.Created, r.Done, r.Reviewed)
	}
	if r.ByStatus["backlog"] != 1 || r.ByStatus["done"] != 1 || len(r.ByStatus) != 7 {
		t.Fatalf("by_status = %v, want backlog 1, done 1, all 7 statuses", r.ByStatus)
	}
	if r.CompletedByAgent["a"] != 1 {
		t.Fatalf("completed_by_agent = %v, want a:1", r.CompletedByAgent)
	}
	if r.OldestOpen == nil || r.OldestOpen.Key != "LIA-2" {
		t.Fatalf("oldest open = %+v, want LIA-2", r.OldestOpen)
	}
}

// The engine-faithful end-to-end case (cross-review F1, LIA-33): on a
// review-gated board (w2) a completion is ONE event, kind approved —
// the rollup must count it as done as well as reviewed. This pins the
// real emission, not a model of it: init --workflow w2, a task with a
// reviewer, claim → move to review → approve, then digest.
func TestDigestCLI_ReviewGatedApproveCountsDone(t *testing.T) {
	db := filepath.Join(t.TempDir(), "gated.db")
	runOK(t, nil, nil, "init", "--db", db, "--workflow", "w2")
	runOK(t, nil, nil, "task", "add", "--db", db, "--agent", "a", "--title", "T1", "--reviewer", "r")
	runOK(t, nil, nil, "task", "move", "--db", db, "--agent", "a", "LIA-1", "--to", "ready")
	runOK(t, nil, nil, "task", "claim", "--db", db, "--agent", "a", "LIA-1")
	runOK(t, nil, nil, "task", "move", "--db", db, "--agent", "a", "LIA-1", "--to", "review")
	runOK(t, nil, nil, "task", "approve", "--db", db, "--agent", "r", "LIA-1", "--note", "ok")
	var r digest.Rollup
	runOK(t, nil, &r, "digest", "--db", db, "--since", "24h", "--json")
	if r.Created != 1 || r.Done != 1 || r.Reviewed != 1 {
		t.Fatalf("window = created %d, done %d, reviewed %d; want 1, 1, 1 (an approval counts as both)", r.Created, r.Done, r.Reviewed)
	}
	if r.ByStatus["done"] != 1 || r.ByStatus["review"] != 0 {
		t.Fatalf("by_status = %v, want done 1, review 0", r.ByStatus)
	}
	if r.CompletedByAgent["r"] != 1 {
		t.Fatalf("completed_by_agent = %v, want r:1 (the approver completed the task)", r.CompletedByAgent)
	}
}

// Unset LLM_BASE_URL ⇒ the command runs with zero LLM calls and prints the
// deterministic rollup. The tripwire fake stands by: contacted = build fail.
func TestDigestCLI_UnsetLLMZeroCalls(t *testing.T) {
	db := seedDigestBoard(t)
	var hits int64
	failingLLM(t, &hits) // env() strips LLM_* ⇒ the client is never constructed
	code, stdout, stderr := run(t, nil, "digest", "--db", db, "--since", "24h")
	if code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if hits != 0 {
		t.Fatalf("LLM contacted %d times with LLM_BASE_URL unset", hits)
	}
	for _, want := range []string{
		"flow: created 2 · done 1 · reviewed 0",
		"status: backlog 1 · blocked 0 · cancelled 0 · done 1 · in_progress 0 · ready 0 · review 0",
		"completed: a 1",
		"oldest open: LIA-2 (0.00h)",
	} {
		if !strings.Contains(string(stdout), want) {
			t.Fatalf("stdout missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(string(stdout), "\ndigest: ") {
		t.Fatalf("no prose with the LLM unset:\n%s", stdout)
	}
}

// --json is the machine surface: never an LLM call, even when configured.
func TestDigestCLI_JSONNeverCallsLLM(t *testing.T) {
	db := seedDigestBoard(t)
	var hits int64
	srv := failingLLM(t, &hits)
	var r digest.Rollup
	runOK(t, map[string]string{"LLM_BASE_URL": srv.URL, "LLM_MODEL": "m"}, &r,
		"digest", "--db", db, "--since", "24h", "--json")
	if hits != 0 {
		t.Fatalf("LLM contacted %d times in --json mode", hits)
	}
	if r.Created != 2 {
		t.Fatalf("created = %d, want 2", r.Created)
	}
}

// Set LLM_BASE_URL ⇒ exactly one call, the prose appended after the
// deterministic rollup. The captured body is the PR's sample digest.
func TestDigestCLI_LLMSetAppendsProse(t *testing.T) {
	db := seedDigestBoard(t)
	const canned = "Two tasks were created and one was finished in the window; no review traffic."
	var hits int64
	var reqBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		raw, _ := io.ReadAll(r.Body)
		reqBody = raw
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, canned)
	}))
	t.Cleanup(srv.Close)

	code, stdout, stderr := run(t, map[string]string{"LLM_BASE_URL": srv.URL, "LLM_MODEL": "m"},
		"digest", "--db", db, "--since", "24h")
	if code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if hits != 1 {
		t.Fatalf("LLM contacted %d times, want exactly 1", hits)
	}
	if !strings.Contains(string(stdout), "digest: "+canned) {
		t.Fatalf("prose not appended:\n%s", stdout)
	}
	// The LLM is a writer, not a participant: its only board input is the
	// deterministic rollup text.
	if !strings.Contains(string(reqBody), "flow: created 2 · done 1 · reviewed 0") {
		t.Fatalf("the rollup text was not sent to the LLM:\n%s", reqBody)
	}
	t.Logf("sample digest (stub LLM):\n%s\n---\nLLM input (the rollup):\n%s", stdout, reqBody)
}

// LLM down ⇒ the deterministic rollup stands, a warning on stderr, exit 0.
func TestDigestCLI_LLMDownDegrades(t *testing.T) {
	db := seedDigestBoard(t)
	var hits int64
	srv := stubLLM(t, http.StatusInternalServerError, "", &hits)
	code, stdout, stderr := run(t, map[string]string{"LLM_BASE_URL": srv.URL, "LLM_MODEL": "m"},
		"digest", "--db", db, "--since", "24h")
	if code != 0 {
		t.Fatalf("exit %d, want 0 (the LLM never blocks the report)\nstderr: %s", code, stderr)
	}
	if hits != 1 {
		t.Fatalf("LLM contacted %d times, want 1", hits)
	}
	if !strings.Contains(string(stdout), "flow: created 2 · done 1 · reviewed 0") {
		t.Fatalf("deterministic rollup must stand:\n%s", stdout)
	}
	if strings.Contains(string(stdout), "\ndigest: ") {
		t.Fatalf("no prose when the LLM fails:\n%s", stdout)
	}
	if !strings.Contains(string(stderr), "LLM render failed") {
		t.Fatalf("stderr must carry the degradation warning: %s", stderr)
	}
}

// Flag-boundary failures: a bad --since and a bad LLM_BASE_URL are bad
// requests, not LLM failures.
func TestDigestCLI_FlagBoundaries(t *testing.T) {
	db := seedDigestBoard(t)
	wantCode(t, nil, 1, model.CodeBadRequest, "digest", "--db", db, "--since", "1x")
	wantCode(t, map[string]string{"LLM_BASE_URL": "notaurl"}, 1, model.CodeBadRequest,
		"digest", "--db", db)
}

// The verb is on the usage surface (the dispatch contract).
func TestDigestCLI_OnUsage(t *testing.T) {
	code, _, stderr := run(t, nil, "digest", "--help")
	if code != 0 {
		t.Fatalf("digest --help: exit %d, want 0 (the help contract)", code)
	}
	if !strings.Contains(string(stderr), "digest") {
		t.Fatalf("usage must list the digest verb:\n%s", stderr)
	}
}
