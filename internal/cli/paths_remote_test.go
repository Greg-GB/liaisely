// SPDX-License-Identifier: AGPL-3.0-only

// paths_remote_test.go — the declared-scope field (M11, LIA-127,
// docs/llm-surfaces.md §2 fear 3) through the REMOTE client
// (internal/api/client.go — the face the CLI rides when LIAISELY_URL is
// set): `task add --path` (creation) and `task patch --path` (the patch
// surface) must round-trip the globs over REST.
//
// Regression (LIA-221): both remote bodies dropped the field — remote
// `task add --path` silently created unscoped rows, and remote
// `task patch --path` reached the server as an empty patch ("empty
// patch: nothing to change"). The local face never showed it
// (paths_test.go pins the local law); the REST and MCP faces carry the
// field (internal/api/paths_parity_test.go). This test pins the client
// face, same harness as contract_test.go's remote section: the same
// database file served over an in-process REST server, driven through
// the real binary with LIAISELY_URL/LIAISELY_TOKEN set.
package cli_test

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// TestTaskAddAndPatchPathsRemote — remote mode: the declaration at
// creation, the assignee-only patch, write-time validation, the
// untouched-by-other-fields contract, and the error ladder — all over
// the wire, mirroring the local test in paths_test.go.
func TestTaskAddAndPatchPathsRemote(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "paths-remote.db")
	const (
		owner = "scope-r-owner"
		other = "scope-r-other"
	)

	runOK(t, nil, nil, "init", "--db", db)

	srv, err := api.New(api.Config{
		Database: db,
		Listen:   "127.0.0.1:0", // served by httptest; never dialed
		Token:    "it-token",
		Version:  "it",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	remoteEnv := map[string]string{"LIAISELY_URL": ts.URL, "LIAISELY_TOKEN": "it-token"}

	// Creation carries the declaration over the wire: the returned task
	// round-trips the globs. (The bug: the field was absent from the
	// remote CreateTask body — the row landed unscoped, no error.)
	var t1 model.Task
	runOK(t, remoteEnv, &t1, "task", "add", "--agent", owner,
		"--title", "Scoped task (remote)",
		"--path", "internal/logic/*.go", "--path", "docs/llm-surfaces.md",
		"--due", "2026-12-01T09:00:00Z")
	if len(t1.Paths) != 2 || t1.Paths[0] != "internal/logic/*.go" || t1.Paths[1] != "docs/llm-surfaces.md" {
		t.Fatalf("add: paths %+v", t1.Paths)
	}
	if t1.Due == nil || !t1.Due.Equal(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("add: due %+v", t1.Due)
	}
	v := t1.Version

	// The declaration survives a fresh remote read (the pack's task).
	var got model.TaskState
	runOK(t, remoteEnv, &got, "task", "get", "LIA-1")
	if got.Task == nil || len(got.Task.Paths) != 2 {
		t.Fatalf("get: %+v", got.Task)
	}

	// The write-time law mirrors through the remote face: the trio is in
	// no task's scope.
	wantCode(t, remoteEnv, 1, model.CodeBadRequest,
		"task", "add", "--agent", owner,
		"--title", "Bad scope (remote)", "--path", "go.mod")

	// The patch law over REST: assignee-only.
	runOK(t, remoteEnv, nil, "task", "move", "--agent", owner, "LIA-1", "--to", "ready")
	var cr model.ClaimResult
	runOK(t, remoteEnv, &cr, "task", "claim", "--agent", owner, "LIA-1")
	v = cr.Task.Version

	// Non-assignee: NOT_ASSIGNEE (exit 4), row untouched.
	wantCode(t, remoteEnv, 4, model.CodeNotAssignee,
		"task", "patch", "--agent", other, "LIA-1",
		"--path", "internal/store/*.go", "--version", itoa(v))

	// Assignee: set replaces the list whole; version bumps. (The bug:
	// the field was absent from the remote patch body — the server saw
	// an empty patch and refused the whole call.)
	var set model.Task
	runOK(t, remoteEnv, &set, "task", "patch", "--agent", owner, "LIA-1",
		"--path", "internal/logic/*.go", "--path", "internal/scope/*.go",
		"--version", itoa(v))
	if len(set.Paths) != 2 || set.Paths[1] != "internal/scope/*.go" {
		t.Fatalf("set: %+v", set.Paths)
	}
	if set.Version <= v {
		t.Fatalf("set must bump the version: %d -> %d", v, set.Version)
	}
	// The schedule over the wire: settable through the remote patch face.
	var dueSet model.Task
	runOK(t, remoteEnv, &dueSet, "task", "patch", "--agent", owner, "LIA-1",
		"--due", "2026-12-02T10:30:00Z", "--version", itoa(set.Version))
	if dueSet.Due == nil || dueSet.Due.IsZero() {
		t.Fatalf("patch --due: %+v", dueSet.Due)
	}
	v = dueSet.Version

	// A patch that does not name paths leaves them untouched (the
	// pointer's nil = untouched contract, carried on the wire).
	var labeled model.Task
	runOK(t, remoteEnv, &labeled, "task", "patch", "--agent", owner, "LIA-1",
		"--label", "remote", "--version", itoa(v))
	if len(labeled.Paths) != 2 || labeled.Paths[1] != "internal/scope/*.go" {
		t.Fatalf("label patch cleared paths: %+v", labeled.Paths)
	}
	v = labeled.Version

	// Stale version → VERSION_CONFLICT (exit 3).
	wantCode(t, remoteEnv, 3, model.CodeVersionConflict,
		"task", "patch", "--agent", owner, "LIA-1",
		"--path", "internal/logic/*.go", "--version", "1")

	// The row survived every refusal.
	var after model.TaskState
	runOK(t, remoteEnv, &after, "task", "get", "LIA-1")
	if after.Task == nil || len(after.Task.Paths) != 2 || after.Task.Version != v {
		t.Fatalf("row changed by refusals: %+v", after.Task)
	}
}
