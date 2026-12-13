// SPDX-License-Identifier: AGPL-3.0-only

// artifact_render_test.go — the read-only artifact render route (M13,
// LIA-312): the renderable kinds serve their body (plan/markdown as
// server-rendered HTML, diff as plain text), the reference kinds have no
// render, and a method mismatch lands on the canonical 405 envelope with
// the Allow header preserved. The pinned-document law (M13, LIA-365): an
// artifact carrying a sha serves the verified file its ref names — a
// mismatch or an unreadable file is the named sha-mismatch error, and
// nothing is served.
package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// rendEnv performs raw HTTP calls against one server (the attention_test
// harness shape): the render route is a face concern, so it is pinned
// here, over real HTTP, not through the service.
type rendEnv struct {
	ts *httptest.Server
}

func (e *rendEnv) do(t *testing.T, method, path string, headers map[string]string, body []byte) (int, []byte, http.Header) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, data, res.Header
}

func TestRenderArtifact(t *testing.T) {
	dir := t.TempDir()
	srv, err := api.New(api.Config{
		Database: filepath.Join(dir, "rend.db"),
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
	e := &rendEnv{ts: ts}
	h := itHeaders(itAgent)

	// Board + task, claimed, then the artifacts patched on by the
	// assignee (the only write surface): plan, markdown, diff, pr —
	// the render cases in that order.
	st, data, _ := e.do(t, "POST", "/api/v1/boards", h, []byte(`{"name": "Render"}`))
	var board model.Board
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	if err := json.Unmarshal(data, &board); err != nil {
		t.Fatalf("board: %v", err)
	}

	st, data, _ = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", h,
		[]byte(`{"title": "artifact render"}`))
	var task model.Task
	if st != http.StatusCreated {
		t.Fatalf("create task: %d %s", st, data)
	}
	if err := json.Unmarshal(data, &task); err != nil {
		t.Fatalf("task: %v", err)
	}

	// Fresh rows sit in backlog: move to ready (v1 → v2) before the
	// claim (v2 → v3).
	st, data, _ = e.do(t, "PATCH",
		"/api/v1/boards/"+board.Key+"/tasks/"+task.Key, h,
		[]byte(`{"status": "ready", "version": 1}`))
	if st != http.StatusOK {
		t.Fatalf("move ready: %d %s", st, data)
	}
	if err := json.Unmarshal(data, &task); err != nil {
		t.Fatalf("moved: %v", err)
	}

	st, data, _ = e.do(t, "POST",
		"/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/claim", h, nil)
	if st != http.StatusOK {
		t.Fatalf("claim: %d %s", st, data)
	}

	arts := `{
		"artifacts": [
			{"kind": "plan", "ref": "docs/plan.md", "body": "# Plan\none **step**"},
			{"kind": "markdown", "ref": "note", "body": "a *note*\n"},
			{"kind": "diff", "ref": "a.go", "body": "+added\n-removed", "commit": "abc1234"},
			{"kind": "pr", "ref": "29", "url": "https://github.com/o/r/pull/29"}
		],
		"version": 3
	}`
	st, data, _ = e.do(t, "PATCH",
		"/api/v1/boards/"+board.Key+"/tasks/"+task.Key, h, []byte(arts))
	var patched model.Task
	if st != http.StatusOK {
		t.Fatalf("patch artifacts: %d %s", st, data)
	}
	if err := json.Unmarshal(data, &patched); err != nil {
		t.Fatalf("patched: %v", err)
	}
	if len(patched.Artifacts) != 4 {
		t.Fatalf("patched carries %d artifacts: %+v", len(patched.Artifacts), patched.Artifacts)
	}
	base := "/api/v1/boards/" + board.Key + "/tasks/" + task.Key + "/artifacts"

	// The renderable kinds: the content type and the body law.
	st, data, hdr := e.do(t, "GET", base+"/0/render", h, nil)
	if st != http.StatusOK {
		t.Fatalf("plan render: %d %s", st, data)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("plan content type: %q", ct)
	}
	if !strings.Contains(string(data), "<h1>Plan</h1>") ||
		!strings.Contains(string(data), "<strong>step</strong>") {
		t.Fatalf("plan body not rendered: %s", data)
	}

	st, data, hdr = e.do(t, "GET", base+"/1/render", h, nil)
	if st != http.StatusOK {
		t.Fatalf("markdown render: %d %s", st, data)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("markdown content type: %q", ct)
	}
	if !strings.Contains(string(data), "<em>note</em>") {
		t.Fatalf("markdown body not rendered: %s", data)
	}

	st, data, hdr = e.do(t, "GET", base+"/2/render", h, nil)
	if st != http.StatusOK {
		t.Fatalf("diff render: %d %s", st, data)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("diff content type: %q", ct)
	}
	if string(data) != "+added\n-removed" {
		t.Fatalf("diff body must be verbatim: %q", data)
	}

	// The reference kinds have no render, and neither does an index out
	// of range: both are NOT_FOUND envelopes.
	st, data, _ = e.do(t, "GET", base+"/3/render", h, nil)
	var env model.ErrorEnvelope
	if st != http.StatusNotFound {
		t.Fatalf("pr render: %d %s", st, data)
	}
	if err := json.Unmarshal(data, &env); err != nil || env.Error.Code != model.CodeNotFound {
		t.Fatalf("pr render envelope: %s", data)
	}

	st, data, _ = e.do(t, "GET", base+"/99/render", h, nil)
	if st != http.StatusNotFound {
		t.Fatalf("out of range: %d %s", st, data)
	}
	if err := json.Unmarshal(data, &env); err != nil || env.Error.Code != model.CodeNotFound {
		t.Fatalf("out-of-range envelope: %s", data)
	}

	// A malformed index is a BAD_REQUEST, before any board read.
	for _, bad := range []string{"01", "-1", "abc", "1x"} {
		st, data, _ = e.do(t, "GET", base+"/"+bad+"/render", h, nil)
		if st != http.StatusBadRequest {
			t.Fatalf("index %q: %d %s", bad, st, data)
		}
		if err := json.Unmarshal(data, &env); err != nil || env.Error.Code != model.CodeBadRequest {
			t.Fatalf("index %q envelope: %s", bad, data)
		}
	}

	// The route is read-only: every other method is the mux's 405,
	// rewritten into the canonical envelope with the Allow header kept.
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		st, data, hdr := e.do(t, m, base+"/0/render", h, nil)
		if st != http.StatusMethodNotAllowed {
			t.Fatalf("%s: %d %s", m, st, data)
		}
		if err := json.Unmarshal(data, &env); err != nil || env.Error.Code != model.CodeBadRequest {
			t.Fatalf("%s envelope: %s", m, data)
		}
		if allow := hdr.Get("Allow"); !strings.Contains(allow, "GET") {
			t.Fatalf("%s: Allow header lost: %q", m, allow)
		}
	}

	// An unknown task: NOT_FOUND, not a render.
	st, data, _ = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/tasks/nope/artifacts/0/render", h, nil)
	if st != http.StatusNotFound {
		t.Fatalf("unknown task: %d %s", st, data)
	}
}

// TestRenderArtifactPinnedSha — the pinned-document law (M13, LIA-365):
// an artifact carrying a sha serves the FILE its ref names — not the
// inline body — and only after verifying the file's sha256. A match
// serves the file's content; a mismatch (or an unreadable file) is the
// named sha-mismatch error (CONFLICT, the task key) and nothing is
// served.
func TestRenderArtifactPinnedSha(t *testing.T) {
	dir := t.TempDir()
	srv, err := api.New(api.Config{
		Database: filepath.Join(dir, "pinned.db"),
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
	e := &rendEnv{ts: ts}
	h := itHeaders(itAgent)

	// The pinned file: the deliverable is here, not in the inline body
	// (the body is still required by the write law — the render proves
	// the FILE was served, not the body).
	pinned := filepath.Join(dir, "intent.md")
	fileContent := "# Pinned intent\n\nthe file is the deliverable\n"
	if err := os.WriteFile(pinned, []byte(fileContent), 0o644); err != nil {
		t.Fatalf("write pinned file: %v", err)
	}
	sum := sha256.Sum256([]byte(fileContent))
	goodSha := hex.EncodeToString(sum[:])
	// The drifted file: the pin holds the sha of the ORIGINAL document;
	// the file was edited after the pin, so it no longer matches.
	drifted := filepath.Join(dir, "drifted.md")
	if err := os.WriteFile(drifted, []byte("the document was edited after the pin\n"), 0o644); err != nil {
		t.Fatalf("write drifted file: %v", err)
	}
	origSum := sha256.Sum256([]byte("the document before the edit\n"))
	driftSha := hex.EncodeToString(origSum[:])

	// Board + task, ready, claimed (the same write path as above).
	st, data, _ := e.do(t, "POST", "/api/v1/boards", h, []byte(`{"name": "Pinned"}`))
	var board model.Board
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	if err := json.Unmarshal(data, &board); err != nil {
		t.Fatalf("board: %v", err)
	}
	st, data, _ = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", h,
		[]byte(`{"title": "artifact pinned sha"}`))
	var task model.Task
	if st != http.StatusCreated {
		t.Fatalf("create task: %d %s", st, data)
	}
	if err := json.Unmarshal(data, &task); err != nil {
		t.Fatalf("task: %v", err)
	}
	st, data, _ = e.do(t, "PATCH",
		"/api/v1/boards/"+board.Key+"/tasks/"+task.Key, h,
		[]byte(`{"status": "ready", "version": 1}`))
	if st != http.StatusOK {
		t.Fatalf("move ready: %d %s", st, data)
	}
	st, data, _ = e.do(t, "POST",
		"/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/claim", h, nil)
	if st != http.StatusOK {
		t.Fatalf("claim: %d %s", st, data)
	}

	// Artifact 0: a matching pin (plan — the file renders as HTML).
	// Artifact 1: a drifted pin (markdown).
	// Artifact 2: a pin to an unreadable file (diff).
	arts := fmt.Sprintf(`{
		"artifacts": [
			{"kind": "plan", "ref": %q, "body": "the inline body is not the deliverable here", "sha": %q},
			{"kind": "markdown", "ref": %q, "body": "drift body", "sha": %q},
			{"kind": "diff", "ref": %q, "body": "missing-file body", "sha": %q}
		],
		"version": 3
	}`, pinned, goodSha, drifted, driftSha, filepath.Join(dir, "nope.md"), goodSha)
	st, data, _ = e.do(t, "PATCH",
		"/api/v1/boards/"+board.Key+"/tasks/"+task.Key, h, []byte(arts))
	if st != http.StatusOK {
		t.Fatalf("patch artifacts: %d %s", st, data)
	}
	base := "/api/v1/boards/" + board.Key + "/tasks/" + task.Key + "/artifacts"

	// The matching pin: the FILE's content is served (rendered as HTML
	// for a plan), not the inline body.
	st, data, hdr := e.do(t, "GET", base+"/0/render", h, nil)
	if st != http.StatusOK {
		t.Fatalf("pinned render: %d %s", st, data)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("pinned content type: %q", ct)
	}
	if !strings.Contains(string(data), "<h1>Pinned intent</h1>") ||
		!strings.Contains(string(data), "the file is the deliverable") {
		t.Fatalf("the file content must be served: %s", data)
	}
	if strings.Contains(string(data), "the inline body is not the deliverable") {
		t.Fatalf("the inline body must not be served for a pinned artifact: %s", data)
	}

	// The drifted pin: the named sha-mismatch refusal (CONFLICT, the
	// task key), and nothing is served.
	st, data, _ = e.do(t, "GET", base+"/1/render", h, nil)
	var env model.ErrorEnvelope
	if st != http.StatusConflict {
		t.Fatalf("drifted render: %d %s", st, data)
	}
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("drifted envelope: %s", data)
	}
	if env.Error.Code != model.CodeConflict {
		t.Fatalf("drifted code: %s", env.Error.Code)
	}
	if env.Error.Key != task.Key {
		t.Fatalf("drifted key: %q, want %q", env.Error.Key, task.Key)
	}
	if !strings.Contains(env.Error.Message, "sha-mismatch") {
		t.Fatalf("drifted message must name the class: %s", env.Error.Message)
	}
	if strings.Contains(string(data), "the document was edited") ||
		strings.Contains(string(data), "drift body") {
		t.Fatalf("the drifted content must not be served: %s", data)
	}

	// An unreadable pin: the same class — the document cannot be
	// verified, so nothing is served.
	st, data, _ = e.do(t, "GET", base+"/2/render", h, nil)
	if st != http.StatusConflict {
		t.Fatalf("unreadable render: %d %s", st, data)
	}
	if err := json.Unmarshal(data, &env); err != nil || env.Error.Code != model.CodeConflict {
		t.Fatalf("unreadable envelope: %s", data)
	}
	if !strings.Contains(env.Error.Message, "sha-mismatch") {
		t.Fatalf("unreadable message must name the class: %s", env.Error.Message)
	}
}
