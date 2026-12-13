// SPDX-License-Identifier: AGPL-3.0-only

// report_test.go — the LIA-247 CLI gate (process surface): report over a
// seeded board returns the exact deterministic numbers; --json is the
// machine output; the text mode is the fixed line set. No LLM by law —
// there is no prose layer in this verb, so LLM_BASE_URL is irrelevant
// (set in one test to prove the verb ignores it).
package cli_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/report"
)

// seedReportBoard: two created tasks; LIA-1 runs ready → claim → done
// (with an evidence note), LIA-2 stays in the start role (the oldest
// wait). Exact expected state: done 1 · cancelled 0; one task row with a
// defined cycle; oldest waiting LIA-2.
func seedReportBoard(t *testing.T) string {
	t.Helper()
	db := filepath.Join(t.TempDir(), "report.db")
	runOK(t, nil, nil, "init", "--db", db)
	runOK(t, nil, nil, "task", "add", "--db", db, "--agent", "a", "--title", "T1")
	runOK(t, nil, nil, "task", "add", "--db", db, "--agent", "a", "--title", "T2")
	runOK(t, nil, nil, "task", "move", "--db", db, "--agent", "a", "LIA-1", "--to", "ready")
	runOK(t, nil, nil, "task", "claim", "--db", db, "--agent", "a", "LIA-1")
	runOK(t, nil, nil, "done", "--db", db, "--agent", "a", "LIA-1", "--note", "evidence")
	return db
}

// The machine surface: the exact rollup for the seeded state.
func TestReportCLI_JSON(t *testing.T) {
	db := seedReportBoard(t)
	var r report.Report
	runOK(t, nil, &r, "report", "--db", db, "--json")
	if r.Done != 1 || r.Cancelled != 0 {
		t.Fatalf("done/cancelled = %d/%d, want 1/0", r.Done, r.Cancelled)
	}
	if r.Lead.N != 1 || r.Cycle.N != 1 {
		t.Fatalf("lead/cycle series = %d/%d, want 1/1", r.Lead.N, r.Cycle.N)
	}
	if len(r.Tasks) != 1 || r.Tasks[0].Key != "LIA-1" || r.Tasks[0].Actor != "a" || r.Tasks[0].Status != "done" {
		t.Fatalf("tasks = %+v, want one LIA-1 row by a", r.Tasks)
	}
	if r.Tasks[0].CycleH == nil {
		t.Fatal("cycle must be defined (the row was claimed before done)")
	}
	if r.ByAgent["a"].Done != 1 {
		t.Fatalf("by_agent = %v, want a:1", r.ByAgent)
	}
	if r.OldestWaiting == nil || r.OldestWaiting.Key != "LIA-2" || r.OldestWaiting.Status != "backlog" {
		t.Fatalf("oldest waiting = %+v, want LIA-2 (backlog)", r.OldestWaiting)
	}
	if len(r.DonePerDay) != 1 {
		t.Fatalf("done_per_day = %v, want exactly one day", r.DonePerDay)
	}
}

// The text mode: the fixed line set with the exact numbers. LLM_BASE_URL
// is set on purpose: the verb has no prose layer by law and must ignore
// it (no client is built, nothing is dialed).
func TestReportCLI_Text(t *testing.T) {
	db := seedReportBoard(t)
	code, stdout, stderr := run(t, map[string]string{"LLM_BASE_URL": "http://127.0.0.1:1/never"},
		"report", "--db", db)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, want := range []string{
		"window: all history",
		"done 1 · cancelled 0",
		"oldest waiting: LIA-2 (backlog",
		"LIA-1 · a ·",
	} {
		if !strings.Contains(string(stdout), want) {
			t.Fatalf("text missing %q:\n%s", want, stdout)
		}
	}
}

// The window flag: 0 is all history (the default) and finds the fresh
// completion; a positive window does too (the seed is moments old).
func TestReportCLI_SinceFlag(t *testing.T) {
	db := seedReportBoard(t)
	var r0 report.Report
	runOK(t, nil, &r0, "report", "--db", db, "--since", "0", "--json")
	if r0.Done != 1 {
		t.Fatalf("--since 0: done = %d, want 1", r0.Done)
	}
	var rH report.Report
	runOK(t, nil, &rH, "report", "--db", db, "--since", "1h", "--json")
	if rH.Done != 1 {
		t.Fatalf("--since 1h: done = %d, want 1", rH.Done)
	}
}
