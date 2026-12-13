// SPDX-License-Identifier: AGPL-3.0-only

// resume_test.go — the M8 D2 CLI gate (plan M8 §5 D2), run against the
// REAL binary (the process surface): the resume brief on a seeded
// thread is exact (facts verbatim from the log, the unanswered mention
// listed exactly once, no decisions); a bare task gets facts only;
// unset LLM_BASE_URL ⇒ zero LLM calls (a standing-by fake endpoint
// fails the build if contacted); set ⇒ one call over the comment
// thread only (the facts are never LLM input); down ⇒ the brief
// stands, exit 0; the default `task get` surface is unchanged.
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

	"github.com/Greg-GB/liaisely/internal/model"
)

// seedResumeBoard: one taken task (ready → claimed) with a thread — a
// plain comment by the assignee and an unanswered mention of the
// assignee by another agent — plus one bare task.
func seedResumeBoard(t *testing.T) string {
	t.Helper()
	db := filepath.Join(t.TempDir(), "resume.db")
	runOK(t, nil, nil, "init", "--db", db)
	runOK(t, nil, nil, "task", "add", "--db", db, "--agent", "a", "--title", "T1", "--desc", "Thread as a brief.")
	runOK(t, nil, nil, "task", "add", "--db", db, "--agent", "a", "--title", "T2")
	runOK(t, nil, nil, "task", "move", "--db", db, "--agent", "a", "LIA-1", "--to", "ready")
	runOK(t, nil, nil, "task", "claim", "--db", db, "--agent", "a", "LIA-1")
	runOK(t, nil, nil, "task", "comment", "--db", db, "--agent", "a", "LIA-1", "--body", "Kicking off.")
	runOK(t, nil, nil, "task", "comment", "--db", db, "--agent", "b", "LIA-1", "--body", "Can you confirm the gate?", "--at", "a")
	return db
}

// failingLLM is the zero-call tripwire: any request fails the test.
func failingResumeLLM(t *testing.T, hits *int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(hits, 1)
		t.Error("LLM endpoint contacted in a zero-call test")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// downResumeLLM always fails (500) and counts requests — the
// degradation path's fake (a 500 IS the point here, so no t.Error).
func downResumeLLM(t *testing.T, hits *int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// stubResumeLLM serves one canned assistant reply and captures the
// request body (the writer-not-participant gate asserts on it).
func stubResumeLLM(t *testing.T, status int, content string, hits *int64, reqBody *[]byte) *httptest.Server {
	t.Helper()
	raw, err := json.Marshal(content)
	if err != nil {
		t.Fatalf("marshal canned content: %v", err)
	}
	body := `{"choices":[{"message":{"content":` + string(raw) + `}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(hits, 1)
		if b, err := io.ReadAll(r.Body); err == nil {
			*reqBody = b
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Unset LLM_BASE_URL ⇒ the command runs with zero LLM calls and prints
// the exact deterministic brief. The tripwire fake stands by: contacted
// = build fail.
func TestTaskGetResume_UnsetLLMZeroCalls(t *testing.T) {
	db := seedResumeBoard(t)
	var hits int64
	failingResumeLLM(t, &hits) // env() strips LLM_* ⇒ the client is never constructed
	code, stdout, _ := run(t, nil, "task", "get", "--db", db, "LIA-1", "--resume")
	if code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s", code, stdout)
	}
	if hits != 0 {
		t.Fatalf("LLM contacted %d times with LLM_BASE_URL unset", hits)
	}
	// Facts: the spine, verbatim from the log, newest first.
	wantFacts := []string{
		"claimed by a (",
		"moved backlog→ready by a (",
		"created by a (",
	}
	pos := -1
	for _, f := range wantFacts {
		next := strings.Index(string(stdout), "  "+f)
		if next < 0 {
			t.Fatalf("stdout missing fact %q:\n%s", f, stdout)
		}
		if next <= pos {
			t.Fatalf("facts out of order at %q:\n%s", f, stdout)
		}
		pos = next
	}
	// Open questions: the unanswered mention, listed exactly once.
	if n := strings.Count(string(stdout), "@a from b ("); n != 1 {
		t.Fatalf("mention listed %d times, want exactly once:\n%s", n, stdout)
	}
	if !strings.Contains(string(stdout), "Can you confirm the gate?") {
		t.Fatalf("stdout missing the question body:\n%s", stdout)
	}
	// No decisions on this thread (no done/approve events).
	if strings.Contains(string(stdout), "decisions:") {
		t.Fatalf("no decisions expected:\n%s", stdout)
	}
	// No prose with the LLM unset.
	if strings.Contains(string(stdout), "resume: ") {
		t.Fatalf("no prose expected with the LLM unset:\n%s", stdout)
	}
}

// Set LLM_BASE_URL ⇒ exactly one call, the comment thread is the LLM's
// only board input (the facts section is never LLM-touched), and the
// prose is appended after the deterministic brief.
func TestTaskGetResume_StubProse(t *testing.T) {
	db := seedResumeBoard(t)
	var hits int64
	var reqBody []byte
	canned := "The gate was confirmed after the bar evidence landed."
	srv := stubResumeLLM(t, http.StatusOK, canned, &hits, &reqBody)
	code, stdout, stderr := run(t, map[string]string{"LLM_BASE_URL": srv.URL},
		"task", "get", "--db", db, "LIA-1", "--resume")
	if code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if hits != 1 {
		t.Fatalf("LLM called %d times, want exactly 1", hits)
	}
	if !strings.Contains(string(stdout), "resume: "+canned) {
		t.Fatalf("stdout missing the prose line:\n%s", stdout)
	}
	// The prose is appended after the deterministic brief (which still
	// stands complete).
	briefIdx := strings.Index(string(stdout), "open questions:")
	proseIdx := strings.Index(string(stdout), "resume: "+canned)
	if briefIdx < 0 || proseIdx < briefIdx {
		t.Fatalf("prose must follow the brief:\n%s", stdout)
	}
	body := string(reqBody)
	// The comment thread is the LLM's only input: the mention's body is
	// in, and the facts section (the log spine) is never LLM-touched.
	if !strings.Contains(body, "Can you confirm the gate?") {
		t.Fatalf("the comment thread was not sent to the LLM:\n%s", body)
	}
	if strings.Contains(body, "claimed by a") || strings.Contains(body, "moved backlog→ready") {
		t.Fatalf("the facts section leaked into the LLM input:\n%s", body)
	}
}

// The LLM down ⇒ the deterministic brief stands, a warning on stderr,
// exit 0 (the handoff never blocks on the LLM).
func TestTaskGetResume_LLMDownDegrades(t *testing.T) {
	db := seedResumeBoard(t)
	var hits int64
	srv := downResumeLLM(t, &hits)
	code, stdout, stderr := run(t, map[string]string{"LLM_BASE_URL": srv.URL},
		"task", "get", "--db", db, "LIA-1", "--resume")
	if code != 0 {
		t.Fatalf("exit %d, want 0 (the brief stands):\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if hits != 1 {
		t.Fatalf("LLM called %d times, want 1 (no retry)", hits)
	}
	for _, want := range []string{"claimed by a (", "moved backlog→ready by a (", "@a from b ("} {
		if !strings.Contains(string(stdout), want) {
			t.Fatalf("degraded stdout missing %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(string(stderr), "LLM render failed") {
		t.Fatalf("stderr missing the degradation warning:\n%s", stderr)
	}
}

// A bare task (no thread beyond its own events) gets the facts section
// only: exactly the created line, no other section.
func TestTaskGetResume_BareTaskFactsOnly(t *testing.T) {
	db := seedResumeBoard(t)
	var hits int64
	failingResumeLLM(t, &hits)
	code, stdout, _ := run(t, nil, "task", "get", "--db", db, "LIA-2", "--resume")
	if code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s", code, stdout)
	}
	if hits != 0 {
		t.Fatalf("LLM contacted %d times on a bare task (empty thread is never sent)", hits)
	}
	lines := strings.Split(strings.TrimRight(string(stdout), "\n"), "\n")
	if len(lines) != 2 || lines[0] != "facts:" || !strings.HasPrefix(lines[1], "  created by a (") {
		t.Fatalf("bare brief = %q, want exactly the created fact:\n%s", lines, stdout)
	}
}

// The default surface is unchanged: without --resume, `task get` emits
// the TaskState JSON (never an LLM call, even when configured).
func TestTaskGet_DefaultUnchanged(t *testing.T) {
	db := seedResumeBoard(t)
	var hits int64
	srv := failingResumeLLM(t, &hits)
	var st model.TaskState
	runOK(t, map[string]string{"LLM_BASE_URL": srv.URL}, &st, "task", "get", "--db", db, "LIA-1")
	if hits != 0 {
		t.Fatalf("default task get must never call the LLM, got %d", hits)
	}
	if st.Task == nil || st.Task.Key != "LIA-1" {
		t.Fatalf("task = %+v", st.Task)
	}
	if len(st.Comments) != 2 {
		t.Fatalf("comments = %d, want 2", len(st.Comments))
	}
	if len(st.Activity) == 0 {
		t.Fatalf("activity empty, want the task's events")
	}
}
