// SPDX-License-Identifier: AGPL-3.0-only

// pack_test.go — LIA-64: the remote read surfaces return the FULL context
// pack. The service contract is the pack (task + last 20 comments + last 20
// activity events + pr_facts); the remote implementation assembles it from
// the REST read surfaces, so the remote-CLI `task get`, the MCP task_get
// tool, and the liaisely://tasks/{key} resource all keep the pack promise
// when the host runs remote (the actual deployment shape). The M9 incident
// behind the row: a remote pack with comments null was misread as "no
// comments" and a posted comment was double-posted (LIA-63, comments
// 140/141) — the pins below make that shape unrepresentable.
package cli_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

func TestTaskGetRemotePack(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "pack.db")
	const (
		owner = "pack-owner"
		token = "it-token"
	)

	runOK(t, nil, nil, "init", "--db", db)
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", owner, "--title", "Pack task")
	runOK(t, nil, &t1, "task", "move", "--db", db, "--agent", owner, t1.Key, "--to", "ready")
	var cr model.ClaimResult
	runOK(t, nil, &cr, "task", "claim", "--db", db, "--agent", owner, t1.Key)
	if cr.Task == nil {
		t.Fatalf("claim: %+v", cr)
	}
	runOK(t, nil, nil, "task", "comment", "--db", db, "--agent", owner, t1.Key, "--body", "first")
	runOK(t, nil, nil, "task", "comment", "--db", db, "--agent", owner, t1.Key, "--body", "second")
	// A PR fact (the pack's pr_facts field, M10).
	runOK(t, nil, nil, "task", "patch", "--db", db, "--agent", owner, t1.Key,
		"--artifacts", `[{"kind":"pr","ref":"7"}]`, "--version", itoa(cr.Task.Version))
	runOK(t, nil, nil, "task", "pr", "--db", db, "--agent", owner, t1.Key,
		"--ref", "7", "--state", "open")
	// A second task with no comments and no facts (the empty-field pin).
	var t2 model.Task
	runOK(t, nil, &t2, "task", "add", "--db", db, "--agent", owner, "--title", "Quiet task")
	runOK(t, nil, &t2, "task", "move", "--db", db, "--agent", owner, t2.Key, "--to", "ready")

	// The local pack (the reference shape the remote pack must match).
	var local model.TaskState
	runOK(t, nil, &local, "task", "get", "--db", db, t1.Key)
	if len(local.Comments) != 2 || local.Comments[0].Body != "second" {
		t.Fatalf("local comments (want newest first): %+v", local.Comments)
	}
	if len(local.Activity) == 0 {
		t.Fatalf("local activity empty")
	}
	if len(local.PRFacts) != 1 || local.PRFacts[0].PR != "7" {
		t.Fatalf("local pr_facts: %+v", local.PRFacts)
	}

	// Serve the same DB; remote mode must read the same full pack.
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

	// The row's regression: comments must not come back null on a task
	// that has comments.
	var rem model.TaskState
	runOK(t, remote, &rem, "task", "get", t1.Key)
	if len(rem.Comments) != 2 || rem.Comments[0].Body != "second" {
		t.Fatalf("remote comments (the M9 null misread): %+v", rem.Comments)
	}
	if len(rem.Activity) == 0 {
		t.Fatalf("remote activity empty")
	}
	if len(rem.PRFacts) != 1 || rem.PRFacts[0].PR != "7" {
		t.Fatalf("remote pr_facts: %+v", rem.PRFacts)
	}

	// Byte parity: the same board state, both faces, one pack — comments
	// newest first, activity newest first, all fields present.
	code, cliOut, cliErr := run(t, remote, "task", "get", t1.Key)
	if code != 0 {
		t.Fatalf("remote task get: exit %d: %s", code, cliErr)
	}
	code, locOut, locErr := run(t, nil, "task", "get", "--db", db, t1.Key)
	if code != 0 {
		t.Fatalf("local task get: exit %d: %s", code, locErr)
	}
	if !bytes.Equal(cliOut, locOut) {
		t.Fatalf("pack byte parity broken:\nremote: %s\nlocal:  %s", cliOut, locOut)
	}

	// Empty fields are [] on the wire, never null: the quiet task has no
	// comments and no facts, and the fields still stand (empty).
	var quiet model.TaskState
	runOK(t, remote, &quiet, "task", "get", t2.Key)
	if quiet.Comments == nil || len(quiet.Comments) != 0 {
		t.Fatalf("quiet comments must be non-nil empty: %+v", quiet.Comments)
	}
	if quiet.PRFacts == nil || len(quiet.PRFacts) != 0 {
		t.Fatalf("quiet pr_facts must be non-nil empty: %+v", quiet.PRFacts)
	}
	if len(quiet.Activity) == 0 {
		t.Fatalf("quiet activity: a created+moved task has events")
	}
}
