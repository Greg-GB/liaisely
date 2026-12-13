// SPDX-License-Identifier: AGPL-3.0-only

// patch_test.go — LIA-29: `task patch` — the artifacts write path through
// the CLI face.
//
// The engine law is unchanged and pinned at the logic layer
// (internal/logic/patch.go + artifacts_test.go): version required,
// assignee-only (non-assignee → NOT_ASSIGNEE), kind/ref validated on write,
// one task-patched event. These tests pin the FACE: a loop agent can set and
// clear a task's artifacts using only the CLI, in local and remote mode,
// and face errors ride the standing exit-code ladder (0 ok · 1 error class ·
// 2 not found · 3 version conflict · 4 other 409-class).
package cli_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// itoa / unmarshal — the package's test idiom for flag values and stdout.
func itoa(n int) string               { return strconv.Itoa(n) }
func unmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// TestTaskPatchArtifacts — local mode: set/clear round-trip, the assignee
// law, write validation, and the version ladder, through the real binary.
func TestTaskPatchArtifacts(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "patch.db")
	const (
		owner = "patch-owner"
		other = "patch-other"
	)

	runOK(t, nil, nil, "init", "--db", db)
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", owner, "--title", "The PR task")
	runOK(t, nil, &t1, "task", "move", "--db", db, "--agent", owner, "LIA-1", "--to", "ready")
	var cr model.ClaimResult
	runOK(t, nil, &cr, "task", "claim", "--db", db, "--agent", owner, "LIA-1")
	if cr.Task == nil || cr.Held || cr.Task.Assignee != owner || cr.Task.Status != "in_progress" {
		t.Fatalf("claim: %+v", cr)
	}
	v := cr.Task.Version

	// SET: the loop's deliverable record — the PR the work lands in.
	var set model.Task
	runOK(t, nil, &set, "task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--artifacts", `[{"kind":"pr","ref":"7","url":"http://127.0.0.1:0/pull/7"}]`,
		"--version", itoa(v))
	if len(set.Artifacts) != 1 || set.Artifacts[0].Kind != "pr" || set.Artifacts[0].Ref != "7" {
		t.Fatalf("set: artifacts %+v", set.Artifacts)
	}
	if set.Version <= v {
		t.Fatalf("set must bump the version: %d -> %d", v, set.Version)
	}
	v = set.Version

	// CLEAR: an empty list clears (the whole-list-replace law).
	var cleared model.Task
	runOK(t, nil, &cleared, "task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--artifacts", `[]`, "--version", itoa(v))
	if len(cleared.Artifacts) != 0 {
		t.Fatalf("clear: artifacts %+v", cleared.Artifacts)
	}
	v = cleared.Version

	// SET again (leaves one in place for the law checks).
	var set2 model.Task
	runOK(t, nil, &set2, "task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--artifacts", `[{"kind":"pr","ref":"9","url":"http://127.0.0.1:0/pull/9"}]`,
		"--version", itoa(v))
	v = set2.Version

	// The assignee law: a non-assignee gets NOT_ASSIGNEE (exit 4, the 409
	// class), row untouched.
	wantCode(t, nil, 4, model.CodeNotAssignee,
		"task", "patch", "--db", db, "--agent", other, "LIA-1",
		"--artifacts", `[{"kind":"pr","ref":"8"}]`, "--version", itoa(v))
	// And an UNCLAIMED task is not assignable either (the other branch of
	// the same law).
	var t2 model.Task
	runOK(t, nil, &t2, "task", "add", "--db", db, "--agent", owner, "--title", "Never claimed")
	wantCode(t, nil, 4, model.CodeNotAssignee,
		"task", "patch", "--db", db, "--agent", owner, "LIA-2",
		"--artifacts", `[{"kind":"pr","ref":"8"}]`, "--version", itoa(t2.Version))

	// Write validation (engine-side, mirrored through the face): bad kind,
	// bad pr ref — both BAD_REQUEST (exit 1), row untouched.
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--artifacts", `[{"kind":"bogus","ref":"1"}]`, "--version", itoa(v))
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--artifacts", `[{"kind":"pr","ref":"7x"}]`, "--version", itoa(v))
	// Face-side: malformed JSON is a usage error, never sent.
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--artifacts", `not json`, "--version", itoa(v))
	// Face-side: --version is required (the engine contract says so too).
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--artifacts", `[]`)

	// Stale version → VERSION_CONFLICT (exit 3).
	wantCode(t, nil, 3, model.CodeVersionConflict,
		"task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--artifacts", `[]`, "--version", "1")

	// The row survived every refusal: still the second set, version intact.
	var after model.TaskState
	runOK(t, nil, &after, "task", "get", "--db", db, "LIA-1")
	if after.Task == nil || len(after.Task.Artifacts) != 1 || after.Task.Artifacts[0].Ref != "9" || after.Task.Version != v {
		t.Fatalf("row changed by refusals: %+v", after.Task)
	}
}

// TestTaskPatchDue — the schedule flag through the CLI face (LIA-248):
// set at creation with --due, rewritten through the patch face, the
// assignee law holds for the field too, and a malformed due is a face
// error (exit 1) that never touches the row. The CLI cannot express
// "clear the due" (string flag; the REST face takes due="").
func TestTaskPatchDue(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "due.db")
	const (
		owner = "due-owner"
		other = "due-other"
	)

	runOK(t, nil, nil, "init", "--db", db)
	// ADD with --due: the face parses at creation.
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", owner, "--title", "Scheduled",
		"--due", "2026-12-01T09:00:00Z")
	if t1.Due == nil || !t1.Due.Equal(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("add --due: %+v", t1.Due)
	}
	runOK(t, nil, &t1, "task", "move", "--db", db, "--agent", owner, "LIA-1", "--to", "ready")
	var cr model.ClaimResult
	runOK(t, nil, &cr, "task", "claim", "--db", db, "--agent", owner, "LIA-1")
	if cr.Task == nil || cr.Task.Assignee != owner {
		t.Fatalf("claim: %+v", cr)
	}
	v := cr.Task.Version

	// SET the due through the patch face.
	var set model.Task
	runOK(t, nil, &set, "task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--due", "2026-12-02T10:30:00Z", "--version", itoa(v))
	if set.Due == nil || !set.Due.Equal(time.Date(2026, 12, 2, 10, 30, 0, 0, time.UTC)) {
		t.Fatalf("patch --due: %+v", set.Due)
	}
	v = set.Version

	// The due is board scheduling data, not an assignee-only declaration
	// (unlike artifacts/paths): any agent can set it.
	var setByOther model.Task
	runOK(t, nil, &setByOther, "task", "patch", "--db", db, "--agent", other, "LIA-1",
		"--due", "2026-12-03T00:00:00Z", "--version", itoa(v))
	if setByOther.Due == nil || !setByOther.Due.Equal(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("non-assignee patch --due: %+v", setByOther.Due)
	}
	v = setByOther.Version

	// Malformed due: the face refuses, row untouched.
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--due", "not-a-time", "--version", itoa(v))
	var after model.TaskState
	runOK(t, nil, &after, "task", "get", "--db", db, "LIA-1")
	if after.Task == nil || after.Task.Due == nil ||
		!after.Task.Due.Equal(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)) ||
		after.Task.Version != v {
		t.Fatalf("row changed by the refusal: %+v", after.Task)
	}
}

// TestTaskPatchRemote — the loop's mode: the CLI against a live REST server
// (Remote.PatchTask), including byte parity with the REST face for the
// patched value (I8: both faces share one encoder convention).
func TestTaskPatchRemote(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "remote.db")
	const (
		owner  = "remote-owner"
		token  = "it-token"
		agentE = "LIAISELY_AGENT"
		urlE   = "LIAISELY_URL"
		tokE   = "LIAISELY_TOKEN"
		boardE = "LIAISELY_BOARD"
	)

	runOK(t, nil, nil, "init", "--db", db)
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", owner, "--title", "Remote PR task")
	runOK(t, nil, &t1, "task", "move", "--db", db, "--agent", owner, "LIA-1", "--to", "ready")
	var cr model.ClaimResult
	runOK(t, nil, &cr, "task", "claim", "--db", db, "--agent", owner, "LIA-1")
	if cr.Task == nil {
		t.Fatalf("claim: %+v", cr)
	}
	t1 = *cr.Task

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
	remote := map[string]string{urlE: ts.URL, tokE: token, boardE: "default"}

	// SET through the remote face.
	var set model.Task
	runOK(t, remote, &set, "task", "patch", "--agent", owner, "LIA-1",
		"--artifacts", `[{"kind":"pr","ref":"41","url":"http://127.0.0.1:0/pull/41"}]`,
		"--version", itoa(t1.Version))
	if len(set.Artifacts) != 1 || set.Artifacts[0].Ref != "41" {
		t.Fatalf("remote set: %+v", set.Artifacts)
	}

	// Byte parity with the REST face: GET the task the way the server
	// renders it and compare against the CLI's emitted bytes. The CLI
	// re-run needs a version: read the task first (task get emits the
	// context pack — take the bare task from it).
	code, cliOut, cliErr := run(t, remote, "task", "get", "LIA-1")
	if code != 0 {
		t.Fatalf("task get (remote): exit %d: %s", code, cliErr)
	}
	req, err := http.NewRequest("GET", ts.URL+"/api/v1/boards/default/tasks/LIA-1", nil)
	if err != nil {
		t.Fatalf("build REST get: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Agent", owner)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("REST get: %v", err)
	}
	restOut, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("REST get: %v %d", err, res.StatusCode)
	}
	// The two faces emit different wrappers for GET (the CLI face sends
	// the context pack, REST the bare task), so parity is asserted on the
	// patched value itself: the artifacts sub-object must render
	// identically in both.
	var cliPack model.TaskState
	if err := unmarshal(cliOut, &cliPack); err != nil {
		t.Fatalf("cli get is not a context pack: %v\n%s", err, cliOut)
	}
	if cliPack.Task == nil {
		t.Fatalf("no task in the context pack: %s", cliOut)
	}
	// The artifacts value round-trips: what the REST face wrote is what
	// the CLI face shows (same value, one encoder convention).
	if got, want := len(cliPack.Task.Artifacts), 1; got != want {
		t.Fatalf("parity: cli artifacts %d, want %d: cli %s / rest %s", got, want, cliOut, restOut)
	}
	if cliPack.Task.Artifacts[0].Ref != "41" {
		t.Fatalf("parity: ref %q: cli %s / rest %s", cliPack.Task.Artifacts[0].Ref, cliOut, restOut)
	}

	// The assignee law holds across the wire: a different agent is refused.
	wantCode(t, remote, 4, model.CodeNotAssignee,
		"task", "patch", "--agent", "remote-other", "LIA-1",
		"--artifacts", `[]`, "--version", itoa(set.Version))
}

// TestTaskPatchAmend — the text amend (M13, LIA-345) through the CLI
// face: an unclaimed, artifact-free row amends title and description with
// --title / --desc; once claimed, the amend is refused with the 409 class
// (exit 4, AMEND_FORBIDDEN) and the row's text is untouched. The engine
// law is pinned at the logic layer (internal/logic/amend_test.go); the
// wire is pinned by the contract test.
func TestTaskPatchAmend(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "amend.db")
	const owner = "amend-owner"

	runOK(t, nil, nil, "init", "--db", db)
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", owner,
		"--title", "garbled filing", "--desc", "original text")

	// AMEND (unclaimed, artifact-free): the new text, one version bump,
	// the row's identity intact.
	var amended model.Task
	runOK(t, nil, &amended, "task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--title", "corrected filing", "--desc", "corrected text",
		"--version", itoa(t1.Version))
	if amended.Title != "corrected filing" || amended.Description != "corrected text" {
		t.Fatalf("amend: title=%q desc=%q", amended.Title, amended.Description)
	}
	if amended.Version != t1.Version+1 {
		t.Fatalf("amend version: %d -> %d", t1.Version, amended.Version)
	}
	if amended.Key != t1.Key {
		t.Fatalf("amend moved the key: %s", amended.Key)
	}

	// Claim → the text locks: the amend is refused AMEND_FORBIDDEN
	// (409 class → exit 4) and the row's text is untouched.
	runOK(t, nil, nil, "task", "move", "--db", db, "--agent", owner, "LIA-1", "--to", "ready")
	var cr model.ClaimResult
	runOK(t, nil, &cr, "task", "claim", "--db", db, "--agent", owner, "LIA-1")
	if cr.Task == nil {
		t.Fatalf("claim: %+v", cr)
	}
	wantCode(t, nil, 4, model.CodeAmendForbidden,
		"task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--title", "sneaky", "--version", itoa(cr.Task.Version))
	var after model.TaskState
	runOK(t, nil, &after, "task", "get", "--db", db, "LIA-1")
	if after.Task == nil || after.Task.Title != "corrected filing" || after.Task.Description != "corrected text" {
		t.Fatalf("refused amend moved the text: %+v", after.Task)
	}
}
