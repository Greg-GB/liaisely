// SPDX-License-Identifier: AGPL-3.0-only

// verbmatrix_test.go — the in-package verb matrix (M12, LIA-185): the
// command layer exercised in-process. The subprocess tests (contract_test.go,
// usagesurface_test.go, help_test.go) pin the process surface; this file
// pins what the agents parse from it — the stdout decodes to the exact
// model type per verb, the error paths carry the canonical envelope and
// the mapped exit code, and the board-arg resolution follows flag > env >
// sole board. In-package tests are also the package's coverage vehicle
// (the subprocess tests only cover the thin TestMain harness, which is why
// the package sat at 1.9%).
package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/report"
	"github.com/Greg-GB/liaisely/internal/service"
)

// ---- capture helpers ------------------------------------------------------

// captured is one in-process verb run: exit code + both streams.
type captured struct {
	code   int
	stdout string
	stderr string
}

// runCaptured swaps os.Stdout/os.Stderr to pipes for the duration of f.
// The emit/fail helpers write to the real descriptors, so the in-package
// tests capture them this way. Both streams are drained by reader
// goroutines started before f runs (LIA-205): the old read-after-return
// design deadlocked whenever one call's output exceeded the pipe buffer
// (shrinkable under host load), because the write inside f blocked
// before any read started.
func runCaptured(t *testing.T, f func() int) captured {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	var (
		outBuf, errBuf    bytes.Buffer
		outErr, errRdrErr error
		wg                sync.WaitGroup
	)
	wg.Add(2)
	go func() { defer wg.Done(); _, outErr = io.Copy(&outBuf, outR) }()
	go func() { defer wg.Done(); _, errRdrErr = io.Copy(&errBuf, errR) }()
	os.Stdout, os.Stderr = outW, errW
	code := f()
	os.Stdout, os.Stderr = oldOut, oldErr
	outW.Close()
	errW.Close()
	wg.Wait()
	if outErr != nil {
		t.Fatalf("read captured stdout: %v", outErr)
	}
	if errRdrErr != nil {
		t.Fatalf("read captured stderr: %v", errRdrErr)
	}
	return captured{code: code, stdout: outBuf.String(), stderr: errBuf.String()}
}

// TestRunCapturedOversizedOutput (LIA-205): a single call whose output
// exceeds the pipe buffer (64 KiB on this kernel) must not deadlock the
// capture. Before the concurrent drain, the write blocked in f and the
// read-after-return never started; under host load even the ~17KB list
// output hung TestTaskListHintInProcess.
func TestRunCapturedOversizedOutput(t *testing.T) {
	const want = 256 << 10
	c := runCaptured(t, func() int {
		io.WriteString(os.Stdout, strings.Repeat("x", want))
		io.WriteString(os.Stderr, strings.Repeat("e", want/2))
		return 0
	})
	if c.code != 0 {
		t.Fatalf("exit %d, want 0", c.code)
	}
	if len(c.stdout) != want || len(c.stderr) != want/2 {
		t.Fatalf("captured stdout=%d stderr=%d, want %d / %d", len(c.stdout), len(c.stderr), want, want/2)
	}
}

// verbApp is an in-process CLI on a fresh local DB with one board.
type verbApp struct {
	a  *App
	db string
}

func newVerbApp(t *testing.T, board string) *verbApp {
	t.Helper()
	// The in-process harness is local-mode by construction: strip the
	// host's board env the same way the black-box contract tests strip
	// their subprocess env (contract_test env()) — a stray LIAISELY_URL
	// would silently switch the app to remote mode (the scratch board
	// is `default`), and a stray LLM_* would enable the LLM layer the
	// verbs under test expect absent. Restored on test cleanup.
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || (!strings.HasPrefix(k, "LIAISELY_") && !strings.HasPrefix(k, "LLM_")) {
			continue
		}
		t.Cleanup(func() { os.Setenv(k, v) })
		os.Unsetenv(k)
	}
	a := &App{Version: "t", Agent: "tester"}
	db := filepath.Join(t.TempDir(), "t.db")
	c := runCaptured(t, func() int {
		return a.cmdInit([]string{"--db", db, "--board", board})
	})
	if c.code != 0 {
		t.Fatalf("init: exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	return &verbApp{a: a, db: db}
}

// call runs one verb through the top-level router with --db set. The
// --db flag trails the subcommand args: the routers dispatch on the first
// argument, so it is the subcommand that leads (the leaf FlagSets parse
// flags at any position after it — the real agent usage shape).
func (v *verbApp) call(t *testing.T, verb string, args ...string) captured {
	t.Helper()
	full := append(append([]string{}, args...), "--db", v.db)
	return runCaptured(t, func() int { return v.a.dispatch(verb, full) })
}

// ---- the per-verb success matrix ------------------------------------------

// TestVerbMatrixSuccess — the stdout shape per verb on success: the JSON
// decodes to the exact model type the REST face returns (both faces share
// the encoder convention; the CLI face owns no shape of its own).
func TestVerbMatrixSuccess(t *testing.T) {
	v := newVerbApp(t, "default")

	// board list: the array of boards.
	c := v.call(t, "board", "list")
	if c.code != 0 {
		t.Fatalf("board list: exit %d: %s", c.code, c.stderr)
	}
	var boards []model.Board
	if err := json.Unmarshal([]byte(c.stdout), &boards); err != nil {
		t.Fatalf("board list: bad JSON: %v\n%s", err, c.stdout)
	}
	if len(boards) != 1 || boards[0].Key != "default" {
		t.Fatalf("board list: %+v", boards)
	}

	// board get: one board (the --board flag form; there is no positional
	// board argument on this verb).
	c = v.call(t, "board", "get", "--board", "default")
	if c.code != 0 {
		t.Fatalf("board get: exit %d: %s", c.code, c.stderr)
	}
	var b model.Board
	if err := json.Unmarshal([]byte(c.stdout), &b); err != nil || b.Key != "default" {
		t.Fatalf("board get: %+v (%v)\n%s", b, err, c.stdout)
	}

	// board workflow get: the workflow of the resolved board.
	c = v.call(t, "board", "workflow", "get")
	if c.code != 0 {
		t.Fatalf("board workflow get: exit %d: %s", c.code, c.stderr)
	}
	var wf model.Workflow
	if err := json.Unmarshal([]byte(c.stdout), &wf); err != nil || len(wf.Statuses) == 0 {
		t.Fatalf("board workflow get: %+v (%v)", wf, err)
	}

	// board stats: the rollup.
	c = v.call(t, "board", "stats")
	if c.code != 0 {
		t.Fatalf("board stats: exit %d: %s", c.code, c.stderr)
	}
	var st model.Stats
	if err := json.Unmarshal([]byte(c.stdout), &st); err != nil {
		t.Fatalf("board stats: bad JSON: %v\n%s", err, c.stdout)
	}

	// task add: the row in the start role, key from the board prefix.
	c = v.call(t, "task", "add", "--title", "the first row")
	if c.code != 0 {
		t.Fatalf("task add: exit %d: %s", c.code, c.stderr)
	}
	var task model.Task
	if err := json.Unmarshal([]byte(c.stdout), &task); err != nil {
		t.Fatalf("task add: bad JSON: %v\n%s", err, c.stdout)
	}
	if task.Key != "LIA-1" || task.Title != "the first row" || task.Status != "backlog" {
		t.Fatalf("task add: %+v", task)
	}

	// task list: the Page envelope (items + next_cursor when truncated).
	c = v.call(t, "task", "list")
	if c.code != 0 {
		t.Fatalf("task list: exit %d: %s", c.code, c.stderr)
	}
	var page model.Page[model.Task]
	if err := json.Unmarshal([]byte(c.stdout), &page); err != nil {
		t.Fatalf("task list: bad JSON: %v\n%s", err, c.stdout)
	}
	if len(page.Items) != 1 || page.NextCursor != nil {
		t.Fatalf("task list: items=%d next=%v", len(page.Items), page.NextCursor)
	}

	// task search (LIA-249): the Page envelope on a match.
	c = v.call(t, "task", "search", "first")
	if c.code != 0 {
		t.Fatalf("task search: exit %d: %s", c.code, c.stderr)
	}
	var spage model.Page[model.Task]
	if err := json.Unmarshal([]byte(c.stdout), &spage); err != nil {
		t.Fatalf("task search: bad JSON: %v\n%s", err, c.stdout)
	}
	if len(spage.Items) != 1 || spage.Items[0].Key != "LIA-1" {
		t.Fatalf("task search: %+v", spage.Items)
	}
	// No text: the usage failure (the verb requires its search text).
	c = v.call(t, "task", "search")
	if c.code == 0 {
		t.Fatalf("task search without text must fail: %s", c.stdout)
	}

	// task get: the context pack (the task under "task").
	c = v.call(t, "task", "get", "LIA-1")
	if c.code != 0 {
		t.Fatalf("task get: exit %d: %s", c.code, c.stderr)
	}
	var state model.TaskState
	if err := json.Unmarshal([]byte(c.stdout), &state); err != nil {
		t.Fatalf("task get: bad JSON: %v\n%s", err, c.stdout)
	}
	if state.Task == nil || state.Task.Key != "LIA-1" {
		t.Fatalf("task get: %+v", state)
	}

	// who: the WhoPage — LIA-181 put the server build identity on
	// every face, so the CLI face emits {server, items} (not the bare
	// roster array the pre-#123 pin expected).
	c = v.call(t, "who")
	if c.code != 0 {
		t.Fatalf("who: exit %d: %s", c.code, c.stderr)
	}
	var whoPage model.WhoPage
	if err := json.Unmarshal([]byte(c.stdout), &whoPage); err != nil {
		t.Fatalf("who: bad JSON: %v\n%s", err, c.stdout)
	}
	if len(whoPage.Items) == 0 {
		t.Fatalf("who: empty roster after a task add")
	}
	if whoPage.Server == "" {
		t.Fatalf("who: empty server stamp: %s", c.stdout)
	}

	// health: the liveness payload.
	c = v.call(t, "health")
	if c.code != 0 {
		t.Fatalf("health: exit %d: %s", c.code, c.stderr)
	}
	var h model.Health
	if err := json.Unmarshal([]byte(c.stdout), &h); err != nil {
		t.Fatalf("health: bad JSON: %v\n%s", err, c.stdout)
	}

	// export: the full board snapshot.
	c = v.call(t, "export")
	if c.code != 0 {
		t.Fatalf("export: exit %d: %s", c.code, c.stderr)
	}
	var exp model.Export
	if err := json.Unmarshal([]byte(c.stdout), &exp); err != nil {
		t.Fatalf("export: bad JSON: %v\n%s", err, c.stdout)
	}

	// report (LIA-247): the deterministic time-series rollup; --json is
	// the machine surface, the empty board's exact shape.
	c = v.call(t, "report", "--json")
	if c.code != 0 {
		t.Fatalf("report: exit %d: %s", c.code, c.stderr)
	}
	var rep report.Report
	if err := json.Unmarshal([]byte(c.stdout), &rep); err != nil {
		t.Fatalf("report: bad JSON: %v\n%s", err, c.stdout)
	}
	if rep.Board != "default" || rep.Done != 0 || rep.Cancelled != 0 || len(rep.Tasks) != 0 {
		t.Fatalf("report: %+v, want no completions", rep)
	}
	if rep.ByAgent != nil || len(rep.DonePerDay) != 0 {
		t.Fatalf("report shape: %+v, want no agents / no days", rep)
	}
	// The one open row (the task add above, still in the start role) is
	// the oldest waiting row.
	if rep.OldestWaiting == nil || rep.OldestWaiting.Key != "LIA-1" || rep.OldestWaiting.Status != "backlog" {
		t.Fatalf("report oldest waiting: %+v, want LIA-1 (backlog)", rep.OldestWaiting)
	}

	// log: NDJSON events + the trailing meta line with last_seq.
	c = v.call(t, "log")
	if c.code != 0 {
		t.Fatalf("log: exit %d: %s", c.code, c.stderr)
	}
	lines := strings.Split(strings.TrimSpace(c.stdout), "\n")
	last := lines[len(lines)-1]
	if !strings.Contains(last, "last_seq") {
		t.Fatalf("log: the final line must carry last_seq: %s", last)
	}

	// next: the pool is empty (LIA-1 sits in the start role) → null + 0.
	c = v.call(t, "next")
	if c.code != 0 || c.stdout != "null\n" {
		t.Fatalf("next on empty pool: exit %d out=%q, want 0 / null", c.code, c.stdout)
	}
}

// TestVerbMatrixServeTLSFlags — the serve TLS-flag wiring (LIA-253),
// in-process (package cli) so cmdServe called directly — "serve" is
// not in the dispatch switch — so the flag statements count for the
// package's coverage: the env-var fallbacks (LIAISELY_TLS_CERT /
// LIAISELY_TLS_KEY) are the partial-pair source, and a partial pair is
// a startup refusal (api.New: all-or-nothing, no plain-HTTP fallback).
func TestVerbMatrixServeTLSFlags(t *testing.T) {
	v := newVerbApp(t, "default")
	// The poller/OTEL envs are pinned to unset so the failure, when it
	// comes, is the TLS refusal — not an earlier startup check.
	for _, k := range []string{"LIAISELY_GITHUB_TOKEN", "LIAISELY_GITHUB_APP_ID",
		"LIAISELY_GITHUB_INSTALLATION_ID", "LIAISELY_GITHUB_APP_KEY_FILE", "LIAISELY_OTEL"} {
		t.Setenv(k, "")
	}

	cases := []struct {
		name    string
		envCert string
		envKey  string
	}{
		{"cert env, no key", "/some/cert.pem", ""},
		{"key env, no cert", "", "/some/key.pem"},
	}
	for _, tc := range cases {
		t.Setenv("LIAISELY_TLS_CERT", tc.envCert)
		t.Setenv("LIAISELY_TLS_KEY", tc.envKey)
		c := runCaptured(t, func() int {
			return v.a.cmdServe([]string{"--token", "t",
				"--listen", "127.0.0.1:0", "--db", v.db})
		})
		if c.code != 1 {
			t.Fatalf("serve %s: exit %d, want 1\nstderr: %s", tc.name, c.code, c.stderr)
		}
		if !strings.Contains(c.stderr, "TLS requires BOTH") {
			t.Fatalf("serve %s: stderr must name the pair law: %s", tc.name, c.stderr)
		}
	}
}

// TestVerbMatrixServeBackupFlags — the serve backup-flag validation
// (LIA-252): a bad --backup-every and a non-positive --backup-keep are
// startup failures before any network work (a malformed bound is a
// startup failure, not a silent default — the LIAISELY_OTEL precedent).
// In-process (package cli) and cmdServe called directly — "serve" is
// not in the dispatch switch — so the flag statements in cmdServe
// count for the package's coverage.
func TestVerbMatrixServeBackupFlags(t *testing.T) {
	v := newVerbApp(t, "default")

	c := runCaptured(t, func() int {
		return v.a.cmdServe([]string{"--backup-every", "notaduration", "--db", v.db})
	})
	if c.code != 1 {
		t.Fatalf("serve bad --backup-every: exit %d, want 1\nstderr: %s", c.code, c.stderr)
	}
	if !strings.Contains(c.stderr, "bad --backup-every") {
		t.Fatalf("serve bad --backup-every: stderr must name the flag: %s", c.stderr)
	}

	c = runCaptured(t, func() int {
		return v.a.cmdServe([]string{"--backup-keep", "0", "--db", v.db})
	})
	if c.code != 1 {
		t.Fatalf("serve --backup-keep 0: exit %d, want 1\nstderr: %s", c.code, c.stderr)
	}
	// The JSON envelope escapes the ">" as \u003e, so the match stops
	// before it: the flag name + "must be" still pins the law.
	if !strings.Contains(c.stderr, "--backup-keep must be") {
		t.Fatalf("serve --backup-keep 0: stderr must name the law: %s", c.stderr)
	}
}

// ---- the error paths --------------------------------------------------------

// TestVerbMatrixErrors — the canonical envelope on stderr and the mapped
// exit code for the error classes the claim loop meets.
func TestVerbMatrixErrors(t *testing.T) {
	v := newVerbApp(t, "default")

	// NOT_FOUND → exit 2.
	c := v.call(t, "task", "get", "NOPE-1")
	if c.code != 2 {
		t.Fatalf("task get NOPE-1: exit %d, want 2\nstderr: %s", c.code, c.stderr)
	}
	if !strings.Contains(c.stderr, model.CodeNotFound) {
		t.Fatalf("task get NOPE-1: stderr must carry NOT_FOUND: %s", c.stderr)
	}

	// NOT_READY (the 409 class) → exit 4: claiming a start-role row
	// (the fresh DB: the one row added here is LIA-1).
	v.call(t, "task", "add", "--title", "ready-bound")
	c = v.call(t, "task", "claim", "--agent", "racer", "LIA-1")
	if c.code != 4 {
		t.Fatalf("task claim start-role: exit %d, want 4\nstderr: %s", c.code, c.stderr)
	}
	if !strings.Contains(c.stderr, model.CodeNotReady) {
		t.Fatalf("task claim start-role: stderr must carry NOT_READY: %s", c.stderr)
	}

	// VERSION_CONFLICT → exit 3: a move at the wrong version.
	c = v.call(t, "task", "move", "--agent", "tester", "LIA-1", "--to", "ready", "--version", "999")
	if c.code != 3 {
		t.Fatalf("task move bad version: exit %d, want 3\nstderr: %s", c.code, c.stderr)
	}
	if !strings.Contains(c.stderr, model.CodeVersionConflict) {
		t.Fatalf("task move bad version: stderr must carry VERSION_CONFLICT: %s", c.stderr)
	}

	// BAD_REQUEST → exit 1: a flag-only verb that demands a flag.
	c = v.call(t, "board", "workflow", "set")
	if c.code != 1 {
		t.Fatalf("board workflow set (no --workflow): exit %d, want 1\nstderr: %s", c.code, c.stderr)
	}
	if !strings.Contains(c.stderr, model.CodeBadRequest) {
		t.Fatalf("board workflow set: stderr must carry BAD_REQUEST: %s", c.stderr)
	}
}

// ---- board-arg resolution ---------------------------------------------------

// TestResolveBoard — the board-arg split: the --board flag wins over the
// environment, the environment wins over the sole board, and the two
// failure shapes (no board at all; several boards, no selector) are the
// canonical envelopes, not guesses.
func TestResolveBoard(t *testing.T) {
	v := newVerbApp(t, "alpha")

	// The flag wins over the env.
	t.Setenv("LIAISELY_BOARD", "alpha")
	c := v.call(t, "board", "get", "--board", "alpha")
	if c.code != 0 {
		t.Fatalf("board get with flag+env: exit %d: %s", c.code, c.stderr)
	}

	// The env wins when the flag is absent (one board: the env name must
	// exist).
	c = v.call(t, "board", "get")
	if c.code != 0 {
		t.Fatalf("board get with env: exit %d: %s", c.code, c.stderr)
	}

	// A wrong env value is a real NOT_FOUND (the engine answers).
	t.Setenv("LIAISELY_BOARD", "nope")
	c = v.call(t, "board", "get")
	if c.code != 2 || !strings.Contains(c.stderr, model.CodeNotFound) {
		t.Fatalf("board get bad env: exit %d stderr %s, want 2 / NOT_FOUND", c.code, c.stderr)
	}
	t.Setenv("LIAISELY_BOARD", "alpha")

	// Several boards + no selector: the BAD_REQUEST envelope names both.
	// (The env is pinned above; the no-selector branch needs it gone —
	// t.Setenv's cleanup restores the original state.)
	os.Unsetenv("LIAISELY_BOARD")
	c2 := runCaptured(t, func() int {
		return v.a.cmdInit([]string{"--db", v.db, "--board", "beta"})
	})
	if c2.code != 0 {
		t.Fatalf("init beta: exit %d: %s", c2.code, c2.stderr)
	}
	c = v.call(t, "task", "list")
	if c.code != 1 || !strings.Contains(c.stderr, model.CodeBadRequest) || !strings.Contains(c.stderr, "pass --board") {
		t.Fatalf("task list multi-board: exit %d stderr %s, want 1 / multiple boards", c.code, c.stderr)
	}
	// ...and the flag selects one of them.
	c = v.call(t, "task", "list", "--board", "beta")
	if c.code != 0 {
		t.Fatalf("task list --board beta: exit %d: %s", c.code, c.stderr)
	}

	// No board at all: the NOT_FOUND error points at init.
	a := &App{Version: "t", Agent: "tester"}
	emptyDB := filepath.Join(t.TempDir(), "empty.db")
	if err := a.openLocal(emptyDB); err != nil {
		t.Fatalf("openLocal: %v", err)
	}
	_, err := a.resolveBoard("")
	if err == nil || !strings.Contains(err.Error(), "no board exists") {
		t.Fatalf("resolveBoard with zero boards = %v, want the init hint", err)
	}
}

// ---- the task list truncation hint (in-process) ------------------------------

// TestTaskListHintInProcess — the pagination hint: a full page that still
// has more says so on stderr (row count, next cursor, effective limit).
// 51 rows in-process: faster than 51 subprocess spawns, same law.
func TestTaskListHintInProcess(t *testing.T) {
	v := newVerbApp(t, "default")
	for i := 1; i <= 51; i++ {
		c := v.call(t, "task", "add", "--title", "row")
		if c.code != 0 {
			t.Fatalf("task add %d: exit %d: %s", i, c.code, c.stderr)
		}
	}
	c := v.call(t, "task", "list")
	var page model.Page[model.Task]
	if err := json.Unmarshal([]byte(c.stdout), &page); err != nil {
		t.Fatalf("task list: bad JSON: %v\n%s", err, c.stdout)
	}
	if len(page.Items) != 50 || page.NextCursor == nil || *page.NextCursor != "50" {
		t.Fatalf("default page: items=%d next=%v, want 50 / 50", len(page.Items), page.NextCursor)
	}
	want := "note: 50 rows shown, more available — next page: --cursor 50 --limit 50"
	if !strings.Contains(c.stderr, want) {
		t.Fatalf("stderr must carry the hint %q, got: %s", want, c.stderr)
	}

	// The exhausted page: no hint.
	c = v.call(t, "task", "list", "--cursor", "50")
	if strings.Contains(c.stderr, "note:") {
		t.Fatalf("exhausted page: no hint wanted, got: %s", c.stderr)
	}
}

// flakyListSvc wraps the real service and fails every ListTasks fetch
// past the first (cursor > 0) — the mid-walk fault for the --all
// early-stop test. The Svc == nil seam (M12, LIA-215) keeps a pre-set
// Svc across the per-call open.
type flakyListSvc struct {
	service.Service
}

func (s flakyListSvc) ListTasks(ctx context.Context, board string, flt model.TaskFilter, limit, cursor int) (*model.Page[model.Task], error) {
	if cursor > 0 {
		return nil, model.New(model.CodeInternal, "injected mid-walk fault")
	}
	return s.Service.ListTasks(ctx, board, flt, limit, cursor)
}

// TestTaskListAllWalkInProcess — the --all flag (LIA-475): follow pages
// until exhausted, one merged envelope (rows in page order), no hint when
// exhausted. The walk's page size is --limit if set, else the max
// (200/page — fewest round-trips).
func TestTaskListAllWalkInProcess(t *testing.T) {
	v := newVerbApp(t, "default")
	for i := 1; i <= 51; i++ {
		c := v.call(t, "task", "add", "--title", "row")
		if c.code != 0 {
			t.Fatalf("task add %d: exit %d: %s", i, c.code, c.stderr)
		}
	}

	// The walk's boundaries, from the plain page reads: the default
	// page's first row and the cursor-50 page's sole row. A FRESH page
	// per unmarshal: omitempty next_cursor is absent on an exhausted
	// page, and Unmarshal keeps the pointer a prior page set.
	var first, last model.Task
	c := v.call(t, "task", "list", "--limit", "50")
	var page model.Page[model.Task]
	if err := json.Unmarshal([]byte(c.stdout), &page); err != nil {
		t.Fatalf("task list: bad JSON: %v\n%s", err, c.stdout)
	}
	first = page.Items[0]
	c = v.call(t, "task", "list", "--cursor", "50")
	var page2 model.Page[model.Task]
	if err := json.Unmarshal([]byte(c.stdout), &page2); err != nil {
		t.Fatalf("task list --cursor 50: bad JSON: %v\n%s", err, c.stdout)
	}
	last = page2.Items[0]
	if page2.NextCursor != nil {
		t.Fatalf("cursor-50 page: next=%v, want nil", page2.NextCursor)
	}

	// Default walk page size: 51 rows fit one 200 page — a single fetch;
	// the merged envelope carries all 51 rows, no next_cursor, no hint.
	c = v.call(t, "task", "list", "--all")
	var page3 model.Page[model.Task]
	if err := json.Unmarshal([]byte(c.stdout), &page3); err != nil {
		t.Fatalf("task list --all: bad JSON: %v\n%s", err, c.stdout)
	}
	if len(page3.Items) != 51 || page3.NextCursor != nil {
		t.Fatalf("--all: items=%d next=%v, want 51 / nil", len(page3.Items), page3.NextCursor)
	}
	if strings.Contains(c.stderr, "note:") {
		t.Fatalf("exhausted walk: no hint wanted, got: %s", c.stderr)
	}

	// Multi-page walk: an explicit --limit is the walk's page size
	// (51 rows at 20/page = 3 fetches: 20 + 20 + 11), page order kept.
	c = v.call(t, "task", "list", "--all", "--limit", "20")
	var page4 model.Page[model.Task]
	if err := json.Unmarshal([]byte(c.stdout), &page4); err != nil {
		t.Fatalf("task list --all --limit 20: bad JSON: %v\n%s", err, c.stdout)
	}
	if len(page4.Items) != 51 || page4.NextCursor != nil {
		t.Fatalf("--all --limit 20: items=%d next=%v, want 51 / nil", len(page4.Items), page4.NextCursor)
	}
	if page4.Items[0].Key != first.Key || page4.Items[50].Key != last.Key {
		t.Fatalf("walk order: got %s..%s, want %s..%s",
			page4.Items[0].Key, page4.Items[50].Key, first.Key, last.Key)
	}
}

// TestTaskListAllWalkStoppedEarly — a mid-walk fetch failure (LIA-475):
// the partial read stays visible (the same truncation notice, naming the
// rows shown and the next page), and the canonical envelope follows.
func TestTaskListAllWalkStoppedEarly(t *testing.T) {
	v := newVerbApp(t, "default")
	for i := 1; i <= 51; i++ {
		c := v.call(t, "task", "add", "--title", "row")
		if c.code != 0 {
			t.Fatalf("task add %d: exit %d: %s", i, c.code, c.stderr)
		}
	}
	// Prime the service (the Svc == nil seam, M12 LIA-215, keeps a pre-set
	// Svc across the per-call open), then swap in the mid-walk fault.
	if c := v.call(t, "task", "list"); c.code != 0 {
		t.Fatalf("task list: exit %d: %s", c.code, c.stderr)
	}
	v.a.Svc = flakyListSvc{Service: v.a.Svc}

	c := v.call(t, "task", "list", "--all", "--limit", "20")
	if c.code == 0 {
		t.Fatalf("mid-walk fault: exit 0, want non-zero\nstdout: %s", c.stdout)
	}
	if !strings.Contains(c.stderr, "note: 20 rows shown, more available — next page: --cursor 20 --limit 20") {
		t.Fatalf("early stop: the notice must name the rows shown and the next page, got: %s", c.stderr)
	}
	// The canonical envelope follows the notice on stderr (the CLI's fail
	// surface); stdout stays empty.
	if c.stdout != "" {
		t.Fatalf("early stop: stdout must be empty, got: %s", c.stdout)
	}
	lines := strings.Split(strings.TrimSpace(c.stderr), "\n")
	var env struct {
		Error any `json:"error"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &env); err != nil || env.Error == nil {
		t.Fatalf("early stop: stderr must end with the canonical envelope, got: %s", c.stderr)
	}
}

// ---- arg reordering + exit-code units ---------------------------------------

// TestReorderArgs — flags (and their values) move ahead of the positionals,
// positional order preserved, `--name=value` form self-contained, a flag
// whose value starts with "-" is not swallowed (the stdlib parser decides
// how to handle that value).
func TestReorderArgs(t *testing.T) {
	cases := []struct{ in, want []string }{
		{[]string{"move", "LIA-1", "--to", "ready"}, []string{"--to", "ready", "move", "LIA-1"}},
		{[]string{"--to", "ready", "LIA-1"}, []string{"--to", "ready", "LIA-1"}},
		{[]string{"patch", "LIA-1", "--label", "ops", "--version", "3"}, []string{"--label", "ops", "--version", "3", "patch", "LIA-1"}},
		{[]string{"--to=-x", "LIA-1"}, []string{"--to=-x", "LIA-1"}},
		{[]string{"--to", "-x", "LIA-1"}, []string{"--to", "-x", "LIA-1"}},
		{nil, nil},
	}
	for _, c := range cases {
		if got := reorderArgs(c.in); !equal(got, c.want) {
			t.Fatalf("reorderArgs(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestStripFlags — the global output flags never reach the subcommand
// FlagSets (they would error as undefined).
func TestStripFlags(t *testing.T) {
	in := []string{"--pretty", "list", "--table", "--limit", "5"}
	if got := stripFlags(in, "--pretty", "-pretty", "--table", "-table"); !equal(got, []string{"list", "--limit", "5"}) {
		t.Fatalf("stripFlags(%v) = %v", in, got)
	}
}

// TestParseInterleavedAndExit — the parse-error law: --help/-h is a
// successful lookup (exit 0); every other parse failure is a usage mistake
// (exit 1) and stops the command.
func TestParseInterleavedAndExit(t *testing.T) {
	mkFS := func() *flag.FlagSet {
		fs := flag.NewFlagSet("probe", flag.ContinueOnError)
		fs.String("to", "", "target")
		return fs
	}
	fs := mkFS()
	if err := parseInterleaved(fs, []string{"--help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("--help: err = %v, want flag.ErrHelp", err)
	}
	if code := parseExit(flag.ErrHelp); code != 0 {
		t.Fatalf("parseExit(ErrHelp) = %d, want 0", code)
	}
	fs = mkFS()
	err := parseInterleaved(fs, []string{"--nope"})
	if err == nil || errors.Is(err, flag.ErrHelp) {
		t.Fatalf("--nope: err = %v, want a plain parse error", err)
	}
	if code := parseExit(err); code != 1 {
		t.Fatalf("parseExit(parse error) = %d, want 1", code)
	}
	// The value is only consumed when it does not look like a flag.
	fs = mkFS()
	if err := parseInterleaved(fs, []string{"--to", "ready", "LIA-1"}); err != nil {
		t.Fatalf("parse: %v", err)
	}
}

// TestClaimLabelInProcess (M12, LIA-246): the top-level claim verb's
// optional --label flag: the filtered claim takes the best labelled
// ready row (passing over the unlabelled row that would win the
// unfiltered ordering), a label no row carries is task:null with exit
// 0 (the empty-pool result, not an error class), and the flagless
// claim is the unfiltered one.
func TestClaimLabelInProcess(t *testing.T) {
	v := newVerbApp(t, "default")

	// Two rows: the unlabelled one is created first, so it is BEST in
	// the unfiltered ordering — a filtered claim must still pass over
	// it.
	var unlabeled, labeled model.Task
	c := v.call(t, "task", "add", "--title", "unlabelled row")
	if c.code != 0 {
		t.Fatalf("task add 1: exit %d: %s", c.code, c.stderr)
	}
	if err := json.Unmarshal([]byte(c.stdout), &unlabeled); err != nil {
		t.Fatalf("task add 1: bad JSON: %v\n%s", err, c.stdout)
	}
	c = v.call(t, "task", "add", "--title", "labelled row", "--label", "ops")
	if c.code != 0 {
		t.Fatalf("task add 2: exit %d: %s", c.code, c.stderr)
	}
	if err := json.Unmarshal([]byte(c.stdout), &labeled); err != nil {
		t.Fatalf("task add 2: bad JSON: %v\n%s", err, c.stdout)
	}
	if c = v.call(t, "task", "move", unlabeled.Key, "--to", "ready"); c.code != 0 {
		t.Fatalf("move 1: exit %d: %s", c.code, c.stderr)
	}
	if c = v.call(t, "task", "move", labeled.Key, "--to", "ready"); c.code != 0 {
		t.Fatalf("move 2: exit %d: %s", c.code, c.stderr)
	}

	// The filtered claim: the labelled row is taken (TTL set), the
	// unlabelled row is untouched.
	c = v.call(t, "claim", "--agent", "labeller", "--label", "ops")
	if c.code != 0 {
		t.Fatalf("claim --label: exit %d: %s", c.code, c.stderr)
	}
	var res model.ClaimResult
	if err := json.Unmarshal([]byte(c.stdout), &res); err != nil {
		t.Fatalf("claim --label: bad JSON: %v\n%s", err, c.stdout)
	}
	if res.Held || res.Task == nil || res.Task.Key != labeled.Key || res.Task.ClaimExpiresAt == nil {
		t.Fatalf("claim --label must take the labelled row: %+v", res)
	}

	// A label no row carries: task:null with exit 0 (the empty-pool
	// result, not an error class).
	c = v.call(t, "claim", "--agent", "labeller2", "--label", "nomatch")
	if c.code != 0 {
		t.Fatalf("claim --label nomatch: exit %d: %s", c.code, c.stderr)
	}
	var empty model.ClaimResult
	if err := json.Unmarshal([]byte(c.stdout), &empty); err != nil {
		t.Fatalf("claim --label nomatch: bad JSON: %v\n%s", err, c.stdout)
	}
	if empty.Held || empty.Task != nil {
		t.Fatalf("no labelled match must be {task:null}: %+v", empty)
	}

	// The flagless claim: the unfiltered one — the best remaining
	// ready row (the unlabelled one).
	c = v.call(t, "claim", "--agent", "plain")
	if c.code != 0 {
		t.Fatalf("claim: exit %d: %s", c.code, c.stderr)
	}
	var res2 model.ClaimResult
	if err := json.Unmarshal([]byte(c.stdout), &res2); err != nil {
		t.Fatalf("claim: bad JSON: %v\n%s", err, c.stdout)
	}
	if res2.Held || res2.Task == nil || res2.Task.Key != unlabeled.Key {
		t.Fatalf("flagless claim must take the unlabelled row: %+v", res2)
	}
}

// TestTaskArtifactVerb — task artifact <key> (M13, LIA-312): the task's
// artifact bodies through the CLI face — plan/markdown as inline text,
// diff as the diff text, the header line carrying kind/ref/commit/url/note.
// The read is the same one-board-read as task get (local mode here; the
// remote face rides the same GetTask pack, pinned at the API layer).
func TestTaskArtifactVerb(t *testing.T) {
	v := newVerbApp(t, "default")

	c := v.call(t, "task", "add", "--title", "artifact verb")
	if c.code != 0 {
		t.Fatalf("task add: exit %d: %s", c.code, c.stderr)
	}
	var task model.Task
	if err := json.Unmarshal([]byte(c.stdout), &task); err != nil {
		t.Fatalf("task add: bad JSON: %v\n%s", err, c.stdout)
	}

	// backlog → ready → claimed, so the patch surface is open.
	for _, args := range [][]string{
		{"task", "move", task.Key, "--to", "ready"},
		{"task", "claim", task.Key},
	} {
		c = v.call(t, args[0], args[1:]...)
		if c.code != 0 {
			t.Fatalf("%v: exit %d: %s", args, c.code, c.stderr)
		}
	}

	// The claim refreshed the TTL (a mutation): a fresh version for the
	// patch.
	c = v.call(t, "task", "get", task.Key)
	if c.code != 0 {
		t.Fatalf("task get: exit %d: %s", c.code, c.stderr)
	}
	var state model.TaskState
	if err := json.Unmarshal([]byte(c.stdout), &state); err != nil {
		t.Fatalf("task get: bad JSON: %v\n%s", err, c.stdout)
	}
	// json.Marshal escapes the bodies' newlines: a hand-built JSON
	// string would carry raw control characters.
	arts := []model.Artifact{
		{Kind: "plan", Ref: "docs/plan.md", Body: "# Plan\nstep one"},
		{Kind: "diff", Ref: "a.go", Body: "+added\n-removed",
			Commit: "abc1234", URL: "https://example.com/diff", Note: "the change"},
	}
	artsJSON, err := json.Marshal(arts)
	if err != nil {
		t.Fatalf("marshal artifacts: %v", err)
	}
	c = v.call(t, "task", "patch", task.Key, "--version",
		fmt.Sprintf("%d", state.Task.Version), "--artifacts", string(artsJSON))
	if c.code != 0 {
		t.Fatalf("task patch: exit %d: %s", c.code, c.stderr)
	}

	// The verb: the header line per artifact + the body verbatim.
	c = v.call(t, "task", "artifact", task.Key)
	if c.code != 0 {
		t.Fatalf("task artifact: exit %d: %s", c.code, c.stderr)
	}
	for _, want := range []string{
		task.Key + ":",
		"[0] plan ref=docs/plan.md",
		"# Plan",
		"step one",
		"[1] diff ref=a.go commit=abc1234 url=https://example.com/diff note=the change",
		"+added\n-removed",
	} {
		if !strings.Contains(c.stdout, want) {
			t.Fatalf("task artifact missing %q:\n%s", want, c.stdout)
		}
	}

	// A task without artifacts: the empty marker, still exit 0.
	c = v.call(t, "task", "add", "--title", "no artifacts")
	if c.code != 0 {
		t.Fatalf("task add 2: exit %d: %s", c.code, c.stderr)
	}
	var t2 model.Task
	if err := json.Unmarshal([]byte(c.stdout), &t2); err != nil {
		t.Fatalf("task add 2: bad JSON: %v\n%s", err, c.stdout)
	}
	c = v.call(t, "task", "artifact", t2.Key)
	if c.code != 0 {
		t.Fatalf("task artifact empty: exit %d, want 0: %s", c.code, c.stderr)
	}
	if !strings.Contains(c.stdout, "(no artifacts)") {
		t.Fatalf("task artifact empty: %s", c.stdout)
	}

	// Error paths: the not-found ladder and the usage failure.
	c = v.call(t, "task", "artifact", "NOPE-99")
	if c.code != 2 {
		t.Fatalf("task artifact unknown: exit %d, want 2: %s", c.code, c.stderr)
	}
	c = v.call(t, "task", "artifact")
	if c.code != 1 {
		t.Fatalf("task artifact without key: exit %d, want 1: %s", c.code, c.stderr)
	}
}

// TestExitCodeFor — the exit ladder (0 ok · 1 error · 2 not found ·
// 3 version conflict · 4 the 409-class).
func TestExitCodeFor(t *testing.T) {
	cases := map[string]int{
		model.CodeNotFound:            2,
		model.CodeVersionConflict:     3,
		model.CodeForbiddenTransition: 4,
		model.CodeNotReady:            4,
		model.CodeNoteRequired:        4,
		model.CodeReviewGate:          4,
		model.CodeNotAssignee:         4,
		model.CodeWorkflowInvalid:     4,
		model.CodeConflict:            4,
		model.CodeBadRequest:          1,
		model.CodeInternal:            1,
		// GHOST_WRITE is client-side (the server never emits it); the
		// CLI exits 1 by the default (the 409-class list is untouched).
		model.CodeGhostWrite: 1,
	}
	for code, want := range cases {
		if got := exitCodeFor(code); got != want {
			t.Fatalf("exitCodeFor(%s) = %d, want %d", code, got, want)
		}
	}
}

// TestVerbMatrixNote — the note face (LIA-748, docs/engine-features.md):
// the two read verbs end to end on a local DB. The note is written by
// the board actor inside the done move's transaction (the provenance
// law: the note exists iff the move exists) — the CLI's own `done`
// verb is the writer, `note list` pages the result, and `note get`
// reads it (the sha pin re-verified: the stored sha is the sha256 of
// the stored body). An absent note is the canonical NOT_FOUND envelope.
func TestVerbMatrixNote(t *testing.T) {
	v := newVerbApp(t, "default")

	// The lifecycle: add → ready → claim → done (the note's write).
	c := v.call(t, "task", "add", "--title", "the noted row")
	if c.code != 0 {
		t.Fatalf("task add: exit %d: %s", c.code, c.stderr)
	}
	var task model.Task
	if err := json.Unmarshal([]byte(c.stdout), &task); err != nil {
		t.Fatalf("task add: bad JSON: %v\n%s", err, c.stdout)
	}
	if task.Key != "LIA-1" {
		t.Fatalf("task add: key %s, want LIA-1", task.Key)
	}
	if c = v.call(t, "task", "move", task.Key, "--to", "ready"); c.code != 0 {
		t.Fatalf("task move: exit %d: %s", c.code, c.stderr)
	}
	if c = v.call(t, "task", "claim", task.Key); c.code != 0 {
		t.Fatalf("task claim: exit %d: %s", c.code, c.stderr)
	}
	if c = v.call(t, "done", task.Key, "--note", "the evidence"); c.code != 0 {
		t.Fatalf("done: exit %d: %s", c.code, c.stderr)
	}

	// note list: the page of the one note (creation order, newest last).
	c = v.call(t, "note", "list")
	if c.code != 0 {
		t.Fatalf("note list: exit %d: %s", c.code, c.stderr)
	}
	var npage model.Page[model.Note]
	if err := json.Unmarshal([]byte(c.stdout), &npage); err != nil {
		t.Fatalf("note list: bad JSON: %v\n%s", err, c.stdout)
	}
	if len(npage.Items) != 1 {
		t.Fatalf("note list: %d notes, want 1: %+v", len(npage.Items), npage.Items)
	}
	n := npage.Items[0]
	if n.Key != "NT-1" || n.TaskKey != "LIA-1" || n.CreatedBy != "board" {
		t.Fatalf("note identity: %+v, want NT-1/LIA-1/board", n)
	}
	// The sha pin: the stored sha is the sha256 of the stored body.
	sum := sha256.Sum256([]byte(n.Body))
	if n.Sha != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha = %s, want the sha256 of the body", n.Sha)
	}
	// The rendered body carries the evidence note (the done move's).
	if !strings.Contains(n.Body, "the evidence") {
		t.Fatalf("note body missing the evidence note:\n%s", n.Body)
	}

	// note get: the envelope (the note under "note").
	c = v.call(t, "note", "get", "NT-1")
	if c.code != 0 {
		t.Fatalf("note get: exit %d: %s", c.code, c.stderr)
	}
	var nv struct {
		Note model.Note `json:"note"`
	}
	if err := json.Unmarshal([]byte(c.stdout), &nv); err != nil {
		t.Fatalf("note get: bad JSON: %v\n%s", err, c.stdout)
	}
	if nv.Note.Key != "NT-1" || nv.Note.Sha != n.Sha {
		t.Fatalf("note get: %+v, want the listed note", nv.Note)
	}

	// An absent note: the canonical NOT_FOUND envelope, exit 1.
	c = v.call(t, "note", "get", "NT-99")
	if c.code == 0 {
		t.Fatalf("note get NT-99: exit 0, want a refusal: %s", c.stdout)
	}
	if !strings.Contains(c.stderr, "NOT_FOUND") {
		t.Fatalf("note get NT-99: stderr must carry the NOT_FOUND envelope: %s", c.stderr)
	}
}

// TestBoardStatsBoardFlag pins the CLI face of the board-scoped stats
// read: board stats --board scopes every field to that board,
// an absent flag stays the global view, and an unknown board exits
// non-zero with the NOT_FOUND envelope — never a silent global payload.
// The fixture's two boards carry different shapes, so a dropped flag
// fails every assertion.
func TestBoardStatsBoardFlag(t *testing.T) {
	v := newVerbApp(t, "default")

	// The second board.
	if c := v.call(t, "board", "create", "--name", "Two", "--key", "two"); c.code != 0 {
		t.Fatalf("board create: exit %d: %s", c.code, c.stderr)
	}

	// Board default: two ready rows. Board two: one ready row and one
	// blocked row — the shapes differ, so a leak in either direction is
	// visible.
	addReady := func(board, title string) string {
		t.Helper()
		c := v.call(t, "task", "add", "--title", title, "--board", board, "--status", "ready")
		if c.code != 0 {
			t.Fatalf("task add %s/%s: exit %d: %s", board, title, c.code, c.stderr)
		}
		var task model.Task
		if err := json.Unmarshal([]byte(c.stdout), &task); err != nil {
			t.Fatalf("task add %s: bad JSON: %v\n%s", board, err, c.stdout)
		}
		return task.Key
	}
	addReady("default", "d1 ready")
	addReady("default", "d2 ready")
	addReady("two", "t ready")
	blocked := addReady("two", "t blocked")
	if c := v.call(t, "task", "move", blocked, "--to", "blocked", "--note", "waiting", "--board", "two"); c.code != 0 {
		t.Fatalf("task move blocked: exit %d: %s", c.code, c.stderr)
	}

	statsOf := func(args ...string) model.Stats {
		t.Helper()
		c := v.call(t, "board", append([]string{"stats"}, args...)...)
		if c.code != 0 {
			t.Fatalf("board stats %v: exit %d: %s", args, c.code, c.stderr)
		}
		var st model.Stats
		if err := json.Unmarshal([]byte(c.stdout), &st); err != nil {
			t.Fatalf("board stats %v: bad JSON: %v\n%s", args, err, c.stdout)
		}
		return st
	}

	// Absent flag: the global view across all boards (unchanged).
	if g := statsOf(); g.ByStatus["ready"] != 3 || g.ByStatus["blocked"] != 1 {
		t.Fatalf("global: %+v, want ready=3 blocked=1", g.ByStatus)
	}
	// --board default: scoped to the default board — two's rows must not
	// appear.
	if d := statsOf("--board", "default"); d.ByStatus["ready"] != 2 || d.ByStatus["blocked"] != 0 {
		t.Fatalf("default: %+v, want ready=2 blocked=0", d.ByStatus)
	}
	// --board two: scoped to two — default's rows must not appear, and
	// the blocked_oldest is two's row.
	if o := statsOf("--board", "two"); o.ByStatus["ready"] != 1 || o.ByStatus["blocked"] != 1 {
		t.Fatalf("two: %+v, want ready=1 blocked=1", o.ByStatus)
	}
	if o := statsOf("--board", "two"); o.BlockedOldest == nil || o.BlockedOldest.Key != blocked {
		t.Fatalf("two blocked_oldest: %+v, want %s", o.BlockedOldest, blocked)
	}
	// Unknown board: a non-zero exit with the NOT_FOUND envelope on
	// stderr — never a silent global payload.
	if c := v.call(t, "board", "stats", "--board", "nope"); c.code == 0 {
		t.Fatalf("board stats --board nope must fail: %s", c.stdout)
	} else if !strings.Contains(c.stderr, "NOT_FOUND") {
		t.Fatalf("board stats --board nope: stderr must carry the NOT_FOUND envelope: %s", c.stderr)
	}
}
