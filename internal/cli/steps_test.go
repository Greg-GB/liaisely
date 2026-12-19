// SPDX-License-Identifier: AGPL-3.0-only

// steps_test.go — the checklist (the steps feature, PR 1) through the
// CLI face: `task add --file` (the spec JSON mirror) and `task patch
// --steps` (the JSON flag — the --artifacts flag's shape).
//
// The engine law is unchanged and pinned at the logic layer
// (internal/logic/steps_test.go) and the wire at the client layer
// (internal/api/steps_wire_test.go); these tests pin the FACE: the
// checklist is settable and clearable with only the CLI, in local and
// remote mode, and face errors ride the standing exit-code ladder
// (0 ok · 1 error class · 2 not found · 3 version conflict · 4 other
// 409-class).
//
// Regression (the LIA-221 class, recurring, observed live 2026-12-19):
// cliCreateFile carried no Steps field — `task add --file` silently
// dropped the checklist (json.Unmarshal ignores unknown fields) — and
// task patch had no --steps flag at all, so a steps-only patch was
// inexpressible. Both are wired now.
package cli_test

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// TestTaskPatchSteps — local mode: the steps-only patch (the exact
// shape the live board refused as an "empty patch" — steps must count
// as a change on their own), the set/clear round-trip, the assignee
// law, write validation, and the version ladder (the
// TestTaskPatchArtifacts pattern).
func TestTaskPatchSteps(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "steps.db")
	const (
		owner = "steps-owner"
		other = "steps-other"
	)

	runOK(t, nil, nil, "init", "--db", db)
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", owner, "--title", "The checklist task")
	runOK(t, nil, &t1, "task", "move", "--db", db, "--agent", owner, "LIA-1", "--to", "ready")
	var cr model.ClaimResult
	runOK(t, nil, &cr, "task", "claim", "--db", db, "--agent", owner, "LIA-1")
	if cr.Task == nil || cr.Task.Assignee != owner || cr.Task.Status != "in_progress" {
		t.Fatalf("claim: %+v", cr)
	}
	v := cr.Task.Version

	// SET — steps-only: the field counts as a change on its own (the
	// live board's refusal was the whole defect).
	var set model.Task
	runOK(t, nil, &set, "task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--steps", `[{"text":"first","state":"done"},{"text":"second","state":"pending"}]`,
		"--version", itoa(v))
	if len(set.Steps) != 2 || set.Steps[0].Text != "first" || set.Steps[0].State != model.StepStateDone ||
		set.Steps[1].Text != "second" || set.Steps[1].State != model.StepStatePending {
		t.Fatalf("set: steps %+v", set.Steps)
	}
	if set.Version <= v {
		t.Fatalf("set must bump the version: %d -> %d", v, set.Version)
	}

	// CLEAR: an empty list clears (the whole-list-replace law, the
	// artifacts field's shape).
	var cleared model.Task
	runOK(t, nil, &cleared, "task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--steps", `[]`, "--version", itoa(set.Version))
	if len(cleared.Steps) != 0 {
		t.Fatalf("clear: steps %+v", cleared.Steps)
	}

	// The assignee law: a non-assignee gets NOT_ASSIGNEE (exit 4, the
	// 409 class) — the steps declaration is assignee-only, like
	// artifacts, paths, and risk. Row untouched.
	wantCode(t, nil, 4, model.CodeNotAssignee,
		"task", "patch", "--db", db, "--agent", other, "LIA-1",
		"--steps", `[{"text":"x","state":"pending"}]`, "--version", itoa(cleared.Version))

	// Write validation (engine-side, mirrored through the face): an
	// unknown state is BAD_REQUEST (exit 1), row untouched.
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--steps", `[{"text":"x","state":"bogus"}]`, "--version", itoa(cleared.Version))
	// Malformed JSON is the face's own BAD_REQUEST (exit 1).
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--steps", `not-json`, "--version", itoa(cleared.Version))

	// The row survived every refusal: still cleared, version intact.
	var after model.TaskState
	runOK(t, nil, &after, "task", "get", "--db", db, "LIA-1")
	if after.Task == nil || len(after.Task.Steps) != 0 || after.Task.Version != cleared.Version {
		t.Fatalf("row changed by refusals: %+v", after.Task)
	}
}

// TestTaskAddFileSteps — local mode: --file carries the checklist
// (cliCreateFile had no Steps field — the mirror silently dropped it)
// and the recursion law holds: children carry their own checklists.
func TestTaskAddFileSteps(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "file.db")
	specPath := filepath.Join(tmp, "spec.json")
	spec := `{"title":"Tree with checklists",` +
		`"steps":[{"text":"root step","state":"pending"}],` +
		`"children":[{"title":"The child","steps":[{"text":"child step","state":"done"}]}]}`
	if err := os.WriteFile(specPath, []byte(spec), 0o600); err != nil {
		t.Fatalf("write spec: %v", err)
	}

	runOK(t, nil, nil, "init", "--db", db)
	var root model.Task
	runOK(t, nil, &root, "task", "add", "--db", db, "--agent", "file-owner", "--file", specPath)
	if len(root.Steps) != 1 || root.Steps[0].Text != "root step" || root.Steps[0].State != model.StepStatePending {
		t.Fatalf("root steps %+v — --file dropped the checklist", root.Steps)
	}

	// The child exists (LIA-450, depth-first keys) with its own
	// checklist (the recursive mapping through cliCreateFile.Children).
	var child model.TaskState
	runOK(t, nil, &child, "task", "get", "--db", db, "LIA-2")
	if child.Task == nil || child.Task.Parent == nil || *child.Task.Parent != "LIA-1" ||
		len(child.Task.Steps) != 1 || child.Task.Steps[0].Text != "child step" ||
		child.Task.Steps[0].State != model.StepStateDone {
		t.Fatalf("child %+v — the children recursion dropped the checklist", child.Task)
	}
}

// TestTaskStepsRemote — the remote face end-to-end: the steps-only
// patch and the --file create over LIAISELY_URL (the
// TestTaskPatchRemote harness). This pins the full chain the live
// board exposed: flag -> logic.TaskPatch / TaskSpec -> the Remote
// client's wire body -> the server. Pre-fix the client bodies dropped
// the field: the patch reached the server as an "empty patch: nothing
// to change" and the create persisted without the checklist.
func TestTaskStepsRemote(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "rsteps.db")
	const (
		owner  = "rsteps-owner"
		token  = "it-token"
		urlE   = "LIAISELY_URL"
		tokE   = "LIAISELY_TOKEN"
		boardE = "LIAISELY_BOARD"
	)

	runOK(t, nil, nil, "init", "--db", db)
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", owner, "--title", "Remote checklist task")
	runOK(t, nil, &t1, "task", "move", "--db", db, "--agent", owner, "LIA-1", "--to", "ready")
	var cr model.ClaimResult
	runOK(t, nil, &cr, "task", "claim", "--db", db, "--agent", owner, "LIA-1")
	if cr.Task == nil {
		t.Fatalf("claim: %+v", cr)
	}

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

	// The steps-only patch over the wire — the exact shape the live
	// board refused.
	var set model.Task
	runOK(t, remote, &set, "task", "patch", "--agent", owner, "LIA-1",
		"--steps", `[{"text":"wire step","state":"pending"}]`,
		"--version", itoa(cr.Task.Version))
	if len(set.Steps) != 1 || set.Steps[0].Text != "wire step" || set.Steps[0].State != model.StepStatePending {
		t.Fatalf("remote steps-only patch: %+v — the wire dropped the checklist", set.Steps)
	}

	// The --file create over the wire: the client's create body
	// carries the checklist too.
	specPath := filepath.Join(tmp, "rspec.json")
	spec := `{"title":"Remote tree","steps":[{"text":"remote root","state":"pending"}]}`
	if err := os.WriteFile(specPath, []byte(spec), 0o600); err != nil {
		t.Fatalf("write spec: %v", err)
	}
	var created model.Task
	runOK(t, remote, &created, "task", "add", "--agent", owner, "--file", specPath)
	if len(created.Steps) != 1 || created.Steps[0].Text != "remote root" {
		t.Fatalf("remote --file create: %+v — the create wire dropped the checklist", created.Steps)
	}
}
