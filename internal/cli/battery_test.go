// SPDX-License-Identifier: AGPL-3.0-only

package cli

// battery_test.go — the in-process command coverage (M14, LIA-608):
// the verbs the black-box binary tests leave uncovered in package. The
// process surface is the contract (cli_test runs the real binary); the
// coverage floor needs these same statements executed in process, so
// the battery drives them through dispatch on the verbApp harness.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandBattery(t *testing.T) {
	v := newVerbApp(t, "default")

	// account and agent route in Main, not dispatch: drive their
	// routers directly on the same harness.
	acct := func(args ...string) captured {
		full := append(append([]string{}, args...), "--db", v.db)
		return runCaptured(t, func() int { return v.a.cmdAccount(full) })
	}
	ag := func(args ...string) captured {
		full := append(append([]string{}, args...), "--db", v.db)
		return runCaptured(t, func() int { return v.a.cmdAgent(full) })
	}

	// account: the local-mode lifecycle. add prints the token exactly
	// once; list shows it; revoke clears it; delete removes the
	// boardless row; a second delete is a named failure.
	if c := acct("add", "alice"); c.code != 0 {
		t.Fatalf("account add: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := acct("list"); c.code != 0 {
		t.Fatalf("account list: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := acct("revoke", "alice"); c.code != 0 {
		t.Fatalf("account revoke: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := acct("delete", "alice"); c.code != 0 {
		t.Fatalf("account delete: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := acct("delete", "alice"); c.code == 0 {
		t.Fatal("re-deleting a deleted account: want a failure")
	}

	// agent: the roster verbs + the capability-set parse.
	if c := ag("set", "w2", "--cap", "go,review"); c.code != 0 {
		t.Fatalf("agent set: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := ag("show", "w2"); c.code != 0 {
		t.Fatalf("agent show: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := ag("show", "ghost"); c.code == 0 {
		t.Fatal("agent show of a ghost: want a failure")
	}
	if c := ag("delete", "w2"); c.code != 0 {
		t.Fatalf("agent delete: exit %d\nstderr: %s", c.code, c.stderr)
	}

	// board: create on the w2 workflow, the automerge bounds
	// (get + set), export, then delete (positional key).
	if c := v.call(t, "board", "create", "--name", "W", "--key", "w1", "--prefix", "W1", "--workflow", "w2"); c.code != 0 {
		t.Fatalf("board create: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := v.call(t, "board", "automerge", "get", "--board", "w1"); c.code != 0 {
		t.Fatalf("board automerge get: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := v.call(t, "board", "automerge", "set", "--board", "w1", "--files", "5", "--lines", "200"); c.code != 0 {
		t.Fatalf("board automerge set: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := v.call(t, "board", "github-repo", "get", "--board", "w1"); c.code != 0 {
		t.Fatalf("board github-repo get: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := v.call(t, "board", "github-repo", "set", "--board", "w1", "--repo", "acme/widgets"); c.code != 0 {
		t.Fatalf("board github-repo set: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := v.call(t, "board", "export", "--board", "w1"); c.code != 0 {
		t.Fatalf("board export: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := v.call(t, "board", "delete", "w1"); c.code != 0 {
		t.Fatalf("board delete: exit %d\nstderr: %s", c.code, c.stderr)
	}

	// backup: the snapshot file appears; a second backup to the same
	// destination is refused (a backup never overwrites).
	snap := filepath.Join(t.TempDir(), "snap.db")
	if c := v.call(t, "backup", "--to", snap); c.code != 0 {
		t.Fatalf("backup: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if _, err := os.Stat(snap); err != nil {
		t.Fatalf("backup file missing: %v", err)
	}
	if c := v.call(t, "backup", "--to", snap); c.code == 0 {
		t.Fatal("backup over an existing file: want a refusal")
	}

	// board-health: the local probe. A verdict is 0 (healthy) or
	// 1 (degraded); anything else is a transport error class.
	if c := v.call(t, "board-health"); c.code > 1 {
		t.Fatalf("board-health: exit %d\nstderr: %s", c.code, c.stderr)
	}

	// ask layer 1: a pinned deterministic intent answers without any
	// LLM (the board's blocked list).
	if c := v.call(t, "ask", "what's blocked"); c.code != 0 ||
		strings.Contains(c.stdout, "no intent matched") {
		t.Fatalf("ask (intent hit): exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}

	// ask layer 2: a question that matches no deterministic intent
	// hits the LLM layer; with no LLM surface configured the contract
	// is that the absence is an ANSWER, not a failure — the verb list,
	// exit 0.
	if c := v.call(t, "ask", "tell me about the weather on mars"); c.code != 0 ||
		!strings.Contains(c.stdout, "no intent matched") {
		t.Fatalf("ask (no surface): exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
}
