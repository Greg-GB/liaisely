// SPDX-License-Identifier: AGPL-3.0-only

// config_remote_test.go — the config file's remote surface (LIA-735):
// the CLI reads $LIAISELY_CONFIG (url/board/agent/tokenFile) as a
// fallback for the env vars — precedence flag > env > file, and a
// broken tokenFile declaration is a refusal, fail-closed. The two
// acceptance scenarios the line asks for: the precedence law pinned
// through the real binary, and the scratch-board work loop completed
// end-to-end with ONLY the config file (no env at all). Same harness
// as the other remote tests: the same database file served over an
// in-process REST server, driven through the real binary.
package cli_test

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// scratchBoard inits a fresh database and serves it over an in-process
// REST server (the shared token "it-token"); it returns the server URL.
func scratchBoard(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	db := filepath.Join(tmp, "scratch.db")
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
	t.Cleanup(func() { srv.Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts.URL
}

// TestConfigPrecedenceFlagEnvFile pins the three-level precedence law
// (flag > env > file) through the real binary, on the board axis: the
// config file's "board" backfills LIAISELY_BOARD only when the env var
// is empty, a set env var wins over the file, and the --board flag wins
// over both. The probe is `who` against a board key that exists
// nowhere: the NOT_FOUND envelope names the key the resolution landed
// on, so every rung of the ladder is observable. The positive control
// (the file's board is the server's real board) exits 0. The file
// carries the shared "token" (the read-only roster route admits it in
// strict mode) so the probe reaches the board-resolution law, not the
// auth gate.
func TestConfigPrecedenceFlagEnvFile(t *testing.T) {
	url := scratchBoard(t)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	writeCfg := func(body string) {
		t.Helper()
		if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	probe := func(over map[string]string, args ...string) model.ErrorEnvelope {
		t.Helper()
		code, _, stderr := run(t, over, args...)
		env, ok := stderrEnvelope(stderr)
		if code != 2 || !ok || env.Error.Code != model.CodeNotFound {
			t.Fatalf("who %v: exit %d, envelope %+v (want NOT_FOUND)", args, code, env)
		}
		return env
	}

	// File only: the file's board key is the one who resolves to.
	writeCfg(`{"url":"` + url + `","board":"file-board","token":"it-token"}`)
	env := probe(map[string]string{"LIAISELY_CONFIG": cfg}, "who")
	if !strings.Contains(env.Error.Message, "board file-board not found") {
		t.Fatalf("file-only who must resolve to the file's board, got %q", env.Error.Message)
	}

	// A set env var beats the file.
	env = probe(map[string]string{"LIAISELY_CONFIG": cfg, "LIAISELY_BOARD": "env-board"}, "who")
	if !strings.Contains(env.Error.Message, "board env-board not found") {
		t.Fatalf("a set LIAISELY_BOARD must beat the file's board, got %q", env.Error.Message)
	}

	// The --board flag beats the env var and the file.
	env = probe(map[string]string{"LIAISELY_CONFIG": cfg, "LIAISELY_BOARD": "env-board"}, "who", "--board", "flag-board")
	if !strings.Contains(env.Error.Message, "board flag-board not found") {
		t.Fatalf("the --board flag must beat env and file, got %q", env.Error.Message)
	}

	// Positive control: the file's board is the server's real board.
	writeCfg(`{"url":"` + url + `","board":"default","token":"it-token"}`)
	var wp model.WhoPage
	runOK(t, map[string]string{"LIAISELY_CONFIG": cfg}, &wp, "who")
}

// TestConfigFileOnlyWorkLoop — the acceptance scenario the line asks
// for: a scratch board with ONLY the config file (no LIAISELY_URL /
// LIAISELY_TOKEN / LIAISELY_BOARD / LIAISELY_AGENT in the environment
// at all) completes the full work loop end-to-end — create → ready →
// claim → done — with the token arriving through the file's tokenFile
// (the recommended secret home, a path relative to the config file's
// directory) and the identity through the file's agent key.
func TestConfigFileOnlyWorkLoop(t *testing.T) {
	url := scratchBoard(t)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")

	// The operator half (the deployment's shape): the personal token is
	// minted on the admin surface (the shared token in the env), then
	// placed in the token file next to the config.
	var tr model.TokenResult
	runOK(t, map[string]string{"LIAISELY_URL": url, "LIAISELY_TOKEN": "it-token"}, &tr, "token", "add", "cfg-agent")
	if tr.Token == "" {
		t.Fatal("token add: no token")
	}
	if err := os.WriteFile(filepath.Join(dir, "cfg-agent.token"), []byte(tr.Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(`{"url":"`+url+`","board":"default","agent":"cfg-agent","tokenFile":"cfg-agent.token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fileEnv := map[string]string{"LIAISELY_CONFIG": cfg}

	// The work loop: every call with the config file as the SOLE
	// configuration surface (no env at all).
	var created model.Task
	runOK(t, fileEnv, &created, "task", "add", "--title", "config-file-only work loop")
	if created.Key == "" {
		t.Fatal("task add: no key")
	}
	var moved model.Task
	runOK(t, fileEnv, &moved, "task", "move", created.Key, "--to", "ready", "--version", strconv.Itoa(created.Version))
	var cr model.ClaimResult
	runOK(t, fileEnv, &cr, "claim")
	if cr.Task == nil {
		t.Fatal("claim: no task claimed")
	}
	if cr.Task.Assignee != "cfg-agent" {
		t.Fatalf("claim: the file's agent must be the claim's identity, got %q", cr.Task.Assignee)
	}
	if cr.Task.Status != "in_progress" {
		t.Fatalf("claim: status = %q, want in_progress", cr.Task.Status)
	}
	var done model.Task
	runOK(t, fileEnv, &done, "done", created.Key, "--note", "Evidence: the loop ran end-to-end on the config file alone.", "--version", strconv.Itoa(cr.Task.Version))
	if done.Status != "done" {
		t.Fatalf("done: status = %q, want done", done.Status)
	}
}

// TestConfigBrokenTokenFileRefuses — a config file whose tokenFile
// cannot be read is a named refusal, not a silent anonymous call:
// fail-closed at the binary level (the unit level is
// TestLoadConfigFileTokenFile). The refusal happens at CLI start,
// before any network call — no server needed.
func TestConfigBrokenTokenFileRefuses(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfg, []byte(`{"url":"http://127.0.0.1:1","board":"default","tokenFile":"missing-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := run(t, map[string]string{"LIAISELY_CONFIG": cfg}, "who")
	env, ok := stderrEnvelope(stderr)
	if code != 1 || !ok || env.Error.Code != model.CodeBadRequest {
		t.Fatalf("broken tokenFile: exit %d, envelope %+v (want BAD_REQUEST refusal)", code, env)
	}
	for _, want := range []string{"tokenFile", "missing-token"} {
		if !strings.Contains(env.Error.Message, want) {
			t.Fatalf("refusal must name the fault (%q): %q", want, env.Error.Message)
		}
	}
}
