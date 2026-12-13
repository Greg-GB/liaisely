// SPDX-License-Identifier: AGPL-3.0-only

// help_test.go — --help is a lookup, not a command.
//
// The flag package prints usage and returns flag.ErrHelp for -h/--help.
// Before the parse-error fix, parseInterleaved swallowed that error and the
// verb ran anyway: `token add --help` minted a token for an agent named
// "--help", `watch --help` started following the stream, and every
// local-mode probe created a stray DB. These tests pin the contract:
// --help prints the usage, exits 0, and runs nothing.
package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// helpRunsNothing asserts exit 0, usage on stderr, empty stdout, and that
// the command touched nothing: no DB file was created at db.
func helpRunsNothing(t *testing.T, db string, args ...string) {
	t.Helper()
	code, stdout, stderr := run(t, nil, append([]string{}, args...)...)
	if code != 0 {
		t.Fatalf("%v: exit %d, want 0\nstdout: %s\nstderr: %s", args, code, stdout, stderr)
	}
	if len(stdout) != 0 {
		t.Fatalf("%v: stdout must be empty, got %s", args, stdout)
	}
	if !strings.Contains(string(stderr), "Usage of") {
		t.Fatalf("%v: stderr must carry the usage, got %q", args, stderr)
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("%v: the verb ran (it created/used %s)", args, db)
	}
}

// TestHelpDoesNotRun — the three historic foot-guns, one assertion each.
// (Each check gets its own DB path: a later token list would create the
// file and poison the "nothing ran" assertion.)
func TestHelpDoesNotRun(t *testing.T) {
	tmp := t.TempDir()

	// token add --help must not mint a token named "--help".
	addDB := filepath.Join(tmp, "add.db")
	helpRunsNothing(t, addDB, "token", "add", "--help", "--db", addDB)
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	runOK(t, nil, &list, "token", "list", "--db", addDB)
	for _, it := range list.Items {
		if bytes.Contains(it, []byte("--help")) {
			t.Fatalf("a token was minted for the --help agent: %s", it)
		}
	}

	// claim --help must not claim (and the unopened DB must not exist).
	helpRunsNothing(t, filepath.Join(tmp, "claim.db"), "claim", "--help", "--db", filepath.Join(tmp, "claim.db"))

	// watch --help must not start the stream: bounded run, exit 0.
	// (Start/Wait + select: a hung command means the stream started.)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.Command(binPath, "watch", "--help", "--db", filepath.Join(tmp, "watch.db"))
	cmd.Env = testEnv(t, nil)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		t.Fatalf("watch --help: start: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("watch --help: %v (exit 0 wanted)\nstderr: %s", err, errb.String())
		}
	case <-ctx.Done():
		cmd.Process.Kill()
		t.Fatalf("watch --help: still running after 5s — it started the stream")
	}
	if !strings.Contains(errb.String(), "Usage of") {
		t.Fatalf("watch --help: no usage on stderr: %q", errb.String())
	}
}

// TestHelpOnEveryVerbShape — a spread of verbs, including the ones that
// need a server to actually do anything.
func TestHelpOnEveryVerbShape(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "help.db")
	for _, args := range [][]string{
		{"task", "get", "--help"},
		{"task", "move", "--help"},
		{"task", "patch", "--help"},
		{"board", "delete", "--help"},
		// dispatch is the tag-split verb: its --help contract lives in the
		// dispatch_tag tests (untagged: the stub's refusal; tagged: the
		// flag set's usage) — not in this untagged list.
		{"compact", "--help"},
		{"prune", "--help"},
		{"doctor", "--help"},
		{"scan", "--help"},
		{"wait", "--help"},
	} {
		code, stdout, stderr := run(t, nil, append(append([]string{}, args...), "--db", db)...)
		if code != 0 || len(stdout) != 0 || !strings.Contains(string(stderr), "Usage of") {
			t.Fatalf("%v: exit %d, stdout %s, stderr %s — help must be a no-op lookup", args, code, stdout, stderr)
		}
	}
}

// TestUnknownFlagStops — a misspelled flag is a usage mistake: exit 1, and
// the command does not proceed (the old swallow made it run with defaults).
func TestUnknownFlagStops(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "bogus.db")
	code, stdout, stderr := run(t, nil, "claim", "--bogus", "--db", db)
	if code != 1 {
		t.Fatalf("claim --bogus: exit %d, want 1\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("claim --bogus: the verb ran (it created/used %s)", db)
	}
}

// TestHelpRemoteSendsNothing — in remote mode, --help exits before any HTTP
// request is made.
func TestHelpRemoteSendsNothing(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	code, _, _ := run(t, map[string]string{"LIAISELY_URL": srv.URL, "LIAISELY_TOKEN": "t"},
		"token", "add", "--help")
	if code != 0 {
		t.Fatalf("token add --help (remote): exit %d, want 0", code)
	}
	if requests != 0 {
		t.Fatalf("--help made %d request(s) against the board", requests)
	}
}
