// SPDX-License-Identifier: AGPL-3.0-only

// usagesurface_test.go — the CLI's verb-surface contract (M12):
// the usage-not-envelope law for command/subcommand mistakes, the help
// aliases on the subcommand routers, the stray-positional guards on the
// flag-only verbs (the silent-ignore footgun: `who default` used to run
// the global roster and pretend the argument did not exist), and the
// task list pagination hint (the 168-row-board-reads-as-50 footgun).
//
// Like contract_test.go these run the real binary: the process surface is
// the contract.
package cli_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// notEnvelope asserts stderr is plain text, not a JSON error envelope
// (a usage mistake is a shell-level error; the envelope is for engine
// errors).
func notEnvelope(t *testing.T, what string, stderr []byte) {
	t.Helper()
	var env struct {
		Error any `json:"error"`
	}
	if err := json.Unmarshal(stderr, &env); err == nil {
		t.Fatalf("%s: stderr must be usage text, not a JSON envelope: %s", what, stderr)
	}
}

// TestUsageNotEnvelopeUnknownCommand — the top-level router: an unknown
// command is exit 1, the usage index on stderr, empty stdout, no envelope.
func TestUsageNotEnvelopeUnknownCommand(t *testing.T) {
	code, stdout, stderr := run(t, nil, "frobnicate")
	if code != 1 {
		t.Fatalf("frobnicate: exit %d, want 1\nstderr: %s", code, stderr)
	}
	if len(stdout) != 0 {
		t.Fatalf("frobnicate: stdout must be empty, got %s", stdout)
	}
	if !strings.Contains(string(stderr), `unknown command "frobnicate"`) ||
		!strings.Contains(string(stderr), "COMMANDS") {
		t.Fatalf("frobnicate: stderr must carry the usage index: %s", stderr)
	}
	notEnvelope(t, "frobnicate", stderr)
}

// TestRouterHelpAliases — the subcommand routers (task, board, agent,
// token) treat help/--help/-h as a lookup: exit 0, the index on stderr,
// empty stdout, and nothing runs (no DB is created for a --db path).
func TestRouterHelpAliases(t *testing.T) {
	tmp := t.TempDir()
	for _, router := range []string{"task", "board", "agent", "token"} {
		for _, alias := range []string{"--help", "-h", "help"} {
			db := filepath.Join(tmp, router+"-"+strings.TrimLeft(alias, "-")+".db")
			code, stdout, stderr := run(t, nil, router, alias, "--db", db)
			if code != 0 {
				t.Fatalf("%s %s: exit %d, want 0\nstderr: %s", router, alias, code, stderr)
			}
			if len(stdout) != 0 {
				t.Fatalf("%s %s: stdout must be empty, got %s", router, alias, stdout)
			}
			if !strings.Contains(string(stderr), "COMMANDS") {
				t.Fatalf("%s %s: stderr must carry the usage index: %s", router, alias, stderr)
			}
			if _, err := os.Stat(db); !os.IsNotExist(err) {
				t.Fatalf("%s %s: the router ran (it created %s)", router, alias, db)
			}
		}
	}
}

// TestRouterMissingAndUnknownSubcommand — a router with no subcommand, or
// an unrecognized one: exit 1, the named error line + the index on stderr,
// no envelope.
func TestRouterMissingAndUnknownSubcommand(t *testing.T) {
	cases := []struct {
		args    []string
		wantStr string
	}{
		{[]string{"task"}, "task: need a subcommand"},
		{[]string{"board"}, "board: need a subcommand"},
		{[]string{"agent"}, "agent: need a subcommand"},
		{[]string{"token"}, "token: need a subcommand"},
		{[]string{"task", "frobnicate"}, `task: unknown subcommand "frobnicate"`},
		{[]string{"board", "frobnicate"}, `board: unknown board subcommand "frobnicate"`},
		{[]string{"agent", "frobnicate"}, `agent: unknown subcommand "frobnicate"`},
		{[]string{"token", "frobnicate"}, `token: unknown subcommand "frobnicate"`},
		{[]string{"board", "workflow"}, "board workflow: need get | set"},
		{[]string{"board", "workflow", "frobnicate"}, `board workflow: unknown subcommand "frobnicate"`},
	}
	for _, c := range cases {
		what := strings.Join(c.args, " ")
		code, _, stderr := run(t, nil, c.args...)
		if code != 1 {
			t.Fatalf("%s: exit %d, want 1\nstderr: %s", what, code, stderr)
		}
		if !strings.Contains(string(stderr), c.wantStr) || !strings.Contains(string(stderr), "COMMANDS") {
			t.Fatalf("%s: stderr must carry the named error + the index: %s", what, stderr)
		}
		notEnvelope(t, what, stderr)
	}
}

// TestStrayPositionalRejected — the flag-only verbs reject a stray
// positional with a usage-text error (exit 1, no envelope) instead of
// silently ignoring it. The guard runs before any DB access, so the --db
// file is never created.
func TestStrayPositionalRejected(t *testing.T) {
	tmp := t.TempDir()
	verbs := [][]string{
		{"who", "default"},
		{"task", "list", "default"},
		{"claim", "default"},
		{"next", "default"},
		{"health", "default"},
		{"export", "default"},
		{"log", "default"},
		{"watch", "default"},
		{"metrics", "default"},
		{"digest", "default"},
		{"report", "default"},
		{"backup", "default"},
		{"board", "list", "default"},
		{"board", "get", "default"},
		{"board", "stats", "default"},
		{"board", "workflow", "get", "default"},
		{"board", "workflow", "set", "default"},
	}
	for _, args := range verbs {
		what := strings.Join(args, " ")
		db := filepath.Join(tmp, "stray.db")
		code, _, stderr := run(t, nil, append(append([]string{}, args...), "--db", db)...)
		if code != 1 {
			t.Fatalf("%s: exit %d, want 1\nstderr: %s", what, code, stderr)
		}
		if !strings.Contains(string(stderr), "takes no positional arguments (got: default)") {
			t.Fatalf("%s: stderr must name the stray positional: %s", what, stderr)
		}
		notEnvelope(t, what, stderr)
		if _, err := os.Stat(db); !os.IsNotExist(err) {
			t.Fatalf("%s: the verb ran (it created %s)", what, db)
		}
	}
}

// TestForeignFlagIsUsageError — the standing principle: any
// flag a verb does not act on is a usage error, never a silent no-op.
// The incident: `task unblock <key> --board X --version N --note ...` on
// a stale binary accepted the flag, did nothing, and exited 0 — the row
// looked unblocked, wasn't; the claim failed NOT_READY a minute later,
// and the gap cost a full diagnostic cycle. The law: an unknown flag is
// a BAD_REQUEST usage error (exit 1, the flag named, usage text — not an
// envelope), and the verb never runs (the --db file is never created).
// The matrix covers EVERY verb with a flag surface: one foreign flag per
// verb (a flag from the global vocabulary the verb does not declare —
// `version` for the verbs that do not take it; `label` for the six that
// do, except `task patch` which declares `--label` itself and gets
// `note`). A verb that starts swallowing a flag is a red test, not a
// discovery. Verbs with no flag surface at all (board export, account
// list, config) have nothing to reject and stay out of the matrix;
// `dispatch` is excluded (the untagged build refuses it before parsing —
// the tag law, pinned in buildtag_dispatch_test.go).
func TestForeignFlagIsUsageError(t *testing.T) {
	tmp := t.TempDir()
	type foreignCase struct {
		verb  []string // the verb path + its normal positionals
		flag  string   // a flag the verb does not declare
		hasDB bool     // the verb declares --db (the no-run proof applies)
	}
	cases := []foreignCase{
		// The incident case first: unblock acts on
		// --board/--agent/--note — never --version.
		{[]string{"task", "unblock", "X-1"}, "version", true},
		// task
		{[]string{"task", "add"}, "version", true},
		{[]string{"task", "list"}, "version", true},
		{[]string{"task", "search", "x"}, "version", true},
		{[]string{"task", "get", "X-1"}, "version", true},
		{[]string{"task", "claim", "X-1"}, "version", true},
		{[]string{"task", "move", "X-1"}, "label", true},
		{[]string{"task", "patch", "X-1"}, "note", true},
		{[]string{"task", "comment", "X-1"}, "version", true},
		{[]string{"task", "comments", "X-1"}, "version", true},
		{[]string{"task", "block", "X-1"}, "version", true},
		{[]string{"task", "release", "X-1"}, "version", true},
		{[]string{"task", "approve", "X-1"}, "label", true},
		{[]string{"task", "reject", "X-1"}, "label", true},
		{[]string{"task", "delete", "default", "X-1"}, "version", true},
		{[]string{"task", "pr", "X-1"}, "version", true},
		{[]string{"task", "why", "X-1"}, "version", true},
		{[]string{"task", "artifact", "X-1"}, "version", true},
		// doc
		{[]string{"doc", "create"}, "version", true},
		{[]string{"doc", "list"}, "version", true},
		{[]string{"doc", "get", "D-1"}, "version", true},
		{[]string{"doc", "search", "x"}, "version", true},
		{[]string{"doc", "update", "D-1"}, "label", true},
		{[]string{"doc", "transfer", "D-1"}, "version", true},
		{[]string{"doc", "delete", "D-1"}, "version", true},
		// note
		{[]string{"note", "list"}, "version", true},
		{[]string{"note", "get", "NT-1"}, "version", true},
		// board
		{[]string{"board", "create"}, "version", true},
		{[]string{"board", "list"}, "version", true},
		{[]string{"board", "get"}, "version", true},
		{[]string{"board", "stats"}, "version", true},
		{[]string{"board", "delete", "default"}, "version", true},
		{[]string{"board", "workflow", "get"}, "version", true},
		{[]string{"board", "workflow", "set"}, "version", true},
		{[]string{"board", "automerge", "get"}, "version", true},
		{[]string{"board", "automerge", "set"}, "version", true},
		{[]string{"board", "stale", "get"}, "version", true},
		{[]string{"board", "stale", "set"}, "version", true},
		{[]string{"board", "github-repo", "get"}, "version", true},
		{[]string{"board", "github-repo", "set"}, "version", true},
		// the top-level agent verbs
		{[]string{"init"}, "version", true},
		{[]string{"done", "X-1"}, "label", true},
		{[]string{"ceiling-reset", "X-1"}, "version", true},
		{[]string{"handover", "X-1"}, "version", true},
		{[]string{"claim"}, "version", true},
		{[]string{"next"}, "version", true},
		{[]string{"pair"}, "version", true},
		{[]string{"ask", "q"}, "version", true},
		{[]string{"log"}, "version", true},
		{[]string{"watch"}, "version", true},
		{[]string{"wait"}, "version", true},
		{[]string{"who"}, "version", true},
		{[]string{"attention"}, "version", true},
		{[]string{"summary"}, "version", true},
		{[]string{"health"}, "version", true},
		{[]string{"metrics"}, "version", true},
		{[]string{"digest"}, "version", true},
		{[]string{"report"}, "version", true},
		{[]string{"export"}, "version", true},
		{[]string{"backup"}, "version", true},
		{[]string{"doctor"}, "version", true},
		{[]string{"board-health"}, "version", true},
		{[]string{"scan"}, "version", true},
		{[]string{"scope", "check"}, "version", false},
		{[]string{"trailer", "check"}, "version", false},
		{[]string{"skill"}, "version", true},
		// the operator verbs (the same parse law, the same face)
		{[]string{"serve"}, "version", true},
		{[]string{"mcp"}, "version", true},
		{[]string{"token", "add", "alice"}, "version", true},
		{[]string{"token", "list"}, "version", true},
		{[]string{"token", "revoke", "alice"}, "version", true},
		{[]string{"token", "new"}, "version", false},
		{[]string{"agent", "set", "alice"}, "version", true},
		{[]string{"agent", "show", "alice"}, "version", true},
		{[]string{"agent", "delete", "alice"}, "version", true},
		{[]string{"account", "add", "alice"}, "version", true},
		{[]string{"account", "delete", "alice"}, "version", true},
		{[]string{"account", "revoke", "alice"}, "version", true},
		{[]string{"compact"}, "version", true},
		{[]string{"replay"}, "version", true},
		{[]string{"prune"}, "version", true},
	}
	for _, c := range cases {
		args := append(append([]string{}, c.verb...), "--"+c.flag, "3")
		var db string
		if c.hasDB {
			db = filepath.Join(tmp, "foreign.db")
			args = append(args, "--db", db)
		}
		code, _, stderr := run(t, nil, args...)
		what := strings.Join(args, " ")
		if code != 1 {
			t.Fatalf("%s --%s: exit %d, want 1\nstderr: %s", what, c.flag, code, stderr)
		}
		if !strings.Contains(string(stderr), "flag provided but not defined: -"+c.flag) {
			t.Fatalf("%s --%s: stderr must name the flag: %s", what, c.flag, stderr)
		}
		notEnvelope(t, what, stderr)
		if c.hasDB {
			if _, err := os.Stat(db); !os.IsNotExist(err) {
				t.Fatalf("%s --%s: the verb ran (it created %s) — a foreign flag is a usage error, not a no-op", what, c.flag, db)
			}
		}
	}

	// The --name=value form: the same law on a self-contained token
	// (reorderArgs keeps the pair together).
	db := filepath.Join(tmp, "foreigneq.db")
	code, _, stderr := run(t, nil, "task", "unblock", "X-1", "--version=3", "--db", db)
	if code != 1 || !strings.Contains(string(stderr), "flag provided but not defined: -version") {
		t.Fatalf("task unblock --version=3: exit %d\nstderr: %s", code, stderr)
	}
	notEnvelope(t, "task unblock --version=3", stderr)
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("task unblock --version=3: the verb ran (it created %s)", db)
	}
}

// TestTaskListPaginationHint — the list caps at the effective limit
// (default 50, max 200) and a page that still has more must say so on
// stderr with the cursor to continue with. The hint carries the row count,
// the next cursor, and the effective limit.
func TestTaskListPaginationHint(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "hint.db")
	runOK(t, nil, nil, "init", "--db", db)
	const total = 55
	for i := 1; i <= total; i++ {
		runOK(t, nil, nil, "task", "add", "--db", db, "--title", fmt.Sprintf("row %d", i))
	}

	type page struct {
		Items      []map[string]any `json:"items"`
		NextCursor *string          `json:"next_cursor"`
	}

	// --limit 5: five rows, cursor 5, the hint names it.
	var p5 page
	code, out, errOut := run(t, nil, "task", "list", "--db", db, "--limit", "5")
	if code != 0 {
		t.Fatalf("task list --limit 5: exit %d\nstderr: %s", code, errOut)
	}
	if err := json.Unmarshal(out, &p5); err != nil {
		t.Fatalf("task list --limit 5: bad JSON: %v\n%s", err, out)
	}
	if len(p5.Items) != 5 || p5.NextCursor == nil || *p5.NextCursor != "5" {
		t.Fatalf("--limit 5: items=%d next=%v, want 5 / 5", len(p5.Items), p5.NextCursor)
	}
	if !strings.Contains(string(errOut), "note: 5 rows shown, more available — next page: --cursor 5 --limit 5") {
		t.Fatalf("--limit 5: stderr must carry the pagination hint: %s", errOut)
	}

	// Default limit: the page is the default 50, the hint names it.
	var pDef page
	code, out, errOut = run(t, nil, "task", "list", "--db", db)
	if code != 0 {
		t.Fatalf("task list: exit %d\nstderr: %s", code, errOut)
	}
	if err := json.Unmarshal(out, &pDef); err != nil {
		t.Fatalf("task list: bad JSON: %v\n%s", err, out)
	}
	if len(pDef.Items) != 50 || pDef.NextCursor == nil || *pDef.NextCursor != "50" {
		t.Fatalf("default page: items=%d next=%v, want 50 / 50", len(pDef.Items), pDef.NextCursor)
	}
	if !strings.Contains(string(errOut), "note: 50 rows shown, more available — next page: --cursor 50 --limit 50") {
		t.Fatalf("default page: stderr must carry the pagination hint: %s", errOut)
	}

	// The exhausted page: the last five rows, no cursor, no hint.
	var pLast page
	code, out, errOut = run(t, nil, "task", "list", "--db", db, "--limit", "5", "--cursor", "50")
	if code != 0 {
		t.Fatalf("task list --cursor 50: exit %d\nstderr: %s", code, errOut)
	}
	if err := json.Unmarshal(out, &pLast); err != nil {
		t.Fatalf("task list --cursor 50: bad JSON: %v\n%s", err, out)
	}
	if len(pLast.Items) != 5 || pLast.NextCursor != nil {
		t.Fatalf("last page: items=%d next=%v, want 5 / none", len(pLast.Items), pLast.NextCursor)
	}
	if strings.Contains(string(errOut), "note:") {
		t.Fatalf("exhausted page: no hint wanted, got: %s", errOut)
	}
}
