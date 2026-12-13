// SPDX-License-Identifier: AGPL-3.0-only

// cost_test.go — the cost report and the cost-bound mark (LIA-445),
// the last safeguard of docs/llm-surfaces.md §1: "no row may cost
// more than X".
//
// The law pinned here:
//   - the report arrives on the done/handover NOTE's pinned `cost:`
//     line (the note is the evidence surface — one law); the value is
//     the row's cost SO FAR (cumulative — a later report overwrites);
//   - a note without a valid field reports nothing (cost is data, not
//     a gate — the move still lands);
//   - the rollup is deterministic: the board total is the sum of the
//     rows' reported costs (unreported rows contribute nothing);
//   - the mark class is OPT-IN (attention.cost_bound, 0/absent = OFF —
//     byte-for-byte) and, when set, marks the over-bound row (the row
//     string) or the waiting rows while the board total is over (the
//     board string); end-role rows are never marked;
//   - the stats carry the per-board rollup only while the bound is set.
package logic

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// TestParseCostNote — the pinned field's parse law (see the package doc
// in cost.go): one line, exactly `cost: <non-negative decimal>` — the
// lowercase token, a colon, an optional run of spaces, the number, and
// nothing after it.
func TestParseCostNote(t *testing.T) {
	ok := []struct {
		note string
		want float64
	}{
		{"cost: 3", 3},
		{"cost: 3.25", 3.25},
		{"cost:3", 3},
		{"cost:   8", 8},
		{"evidence: the fix landed\ncost: 2.5\nthanks", 2.5},
	}
	for _, c := range ok {
		got, reported := parseCostNote(c.note)
		if !reported || got != c.want {
			t.Errorf("parseCostNote(%q) = %v, %v; want %v, true", c.note, got, reported, c.want)
		}
	}
	bad := []string{
		"",               // no field
		"the cost was 3", // a mention, not a field
		"x\ncost: 3\ny",  // exercised below: first match WINS — kept out of bad
		"cost: 3 done",   // trailing word
		"cost: 8 ",       // trailing space — the line ends at the number
		"Cost: 3",        // the token is lowercase
		"COST: 3",
		"cost : 3",    // nothing before the colon
		"cost: -1",    // a negative cost is not a cost
		"cost: 1e3",   // no exponents
		"cost: 1,000", // no thousands separators
		"cost: $5",    // no currency symbols
		"cost:",       // the number is required
		"cost: .5",    // the integer part is required
		"cost: 5.5.5", // one decimal point at most
	}
	for _, note := range bad {
		if note == "x\ncost: 3\ny" {
			continue // first-match case below
		}
		if got, reported := parseCostNote(note); reported {
			t.Errorf("parseCostNote(%q) = %v; want no report", note, got)
		}
	}
	// First match wins.
	if got, _ := parseCostNote("x\ncost: 5\ncost: 7\ny"); got != 5 {
		t.Errorf("first match: got %v, want 5", got)
	}
}

// TestCostReportOnDone — the done note is the primary report surface.
func TestCostReportOnDone(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.add(t, "costed", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "ag1")

	e.done(t, key, "the fix landed\ncost: 12.5", "ag1")
	if task := e.task(t, key); task.Cost == nil || *task.Cost != 12.5 {
		t.Fatalf("done cost = %v, want 12.5", task.Cost)
	}

	// A note without the field reports nothing: the move still lands
	// (data, not a gate) and the row stays unreported.
	key2 := e.add(t, "unreported", nil).Key
	e.move(t, key2, "ready", "", "setup")
	e.claim(t, "ag1")
	e.done(t, key2, "the fix landed, no field", "ag1")
	if task2 := e.task(t, key2); task2.Cost != nil {
		t.Fatalf("unreported row cost = %v, want nil", *task2.Cost)
	}
}

// TestCostReportCumulative — the handover is the second report surface
// (the takeover note: the initiator is a third party — the current
// assignee cannot hand over its own row) and a later report OVERWRITES
// (the row's cost so far).
func TestCostReportCumulative(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	e.register(t, "ag2") // the successor: a named agent
	key := e.add(t, "handed", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "ag1")

	// ag1 vanished; the takeover reports the running total.
	if _, err := e.core.Handover(e.ctx(), e.board, key, "ag2", "part done\ncost: 4", nil, "ops"); err != nil {
		t.Fatalf("handover: %v", err)
	}
	if task := e.task(t, key); task.Cost == nil || *task.Cost != 4 {
		t.Fatalf("handover cost = %v, want 4", task.Cost)
	}
	// The successor reports the whole at done — overwriting.
	e.done(t, key, "finished\ncost: 9", "ag2")
	if task := e.task(t, key); task.Cost == nil || *task.Cost != 9 {
		t.Fatalf("done after handover cost = %v, want 9", task.Cost)
	}
}

// costBoardWF returns a W1 workflow with the opt-in cost bound set.
func costBoardWF(bound float64) model.Workflow {
	wf := model.W1Default
	wf.Claim.TTLMin = 1440
	wf.Attention.CostBound = bound
	return wf
}

// TestCostStatsRollup — the per-board rollup (deterministic exact sum)
// and the OFF law (absent fields byte-for-byte).
func TestCostStatsRollup(t *testing.T) {
	e := newEnv(t, costBoardWF(10))
	// Three reported rows (1.5 + 2.25 + 2.5 = 6.25) and one
	// unreported row (contributes nothing).
	for _, note := range []string{"done a\ncost: 1.5", "done b\ncost: 2.25", "done c\ncost: 2.5", "done d, no field"} {
		key := e.add(t, "rollup row", nil).Key
		e.move(t, key, "ready", "", "setup")
		e.claim(t, "ag1")
		e.done(t, key, note, "ag1")
	}
	st, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if st.CostTotal == nil || *st.CostTotal != 6.25 {
		t.Fatalf("cost total = %v, want 6.25", st.CostTotal)
	}
	if st.CostBound == nil || *st.CostBound != 10 {
		t.Fatalf("cost bound = %v, want 10", st.CostBound)
	}

	// The OFF law: no bound set — the rollup is absent, byte-for-byte,
	// while the report itself still stored (the column is data; the
	// rollup is its opt-in face).
	e2 := newEnv(t, longTTLWorkflow())
	key := e2.add(t, "off board row", nil).Key
	e2.move(t, key, "ready", "", "setup")
	e2.claim(t, "ag1")
	e2.done(t, key, "done a\ncost: 100", "ag1")
	st2, err := e2.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats (off): %v", err)
	}
	if st2.CostTotal != nil || st2.CostBound != nil {
		t.Fatalf("OFF board stats carry cost fields: total=%v bound=%v", st2.CostTotal, st2.CostBound)
	}
	if task := e2.task(t, key); task.Cost == nil || *task.Cost != 100 {
		t.Fatalf("OFF board row cost = %v, want 100", task.Cost)
	}
}

// TestCostMarkRow — the over-bound ROW (the row string) and the waiting
// rows while the BOARD total is over (the board string); end-role rows
// are never marked.
func TestCostMarkRow(t *testing.T) {
	e := newEnv(t, costBoardWF(10))
	e.register(t, "ag2") // the successor: a named agent
	// Row 1: the takeover reports past the bound (active role).
	key1 := e.add(t, "over row", nil).Key
	e.move(t, key1, "ready", "", "setup")
	e.claim(t, "ag1")
	if _, err := e.core.Handover(e.ctx(), e.board, key1, "ag2", "part done\ncost: 12", nil, "ops"); err != nil {
		t.Fatalf("handover: %v", err)
	}
	// Row 2: a ready row with no report of its own.
	key2 := e.add(t, "waiting row", nil).Key
	e.move(t, key2, "ready", "", "setup")
	// Row 3: a done row reporting past the bound (the end role).
	key3 := e.add(t, "done row", nil).Key
	e.move(t, key3, "ready", "", "setup")
	e.claim(t, "ag1")
	e.done(t, key3, "finished\ncost: 30", "ag1")

	e.sweep(t)

	if task := e.task(t, key1); task.AttentionReason == nil ||
		*task.AttentionReason != "cost-bound: row cost 12 > bound 10" {
		t.Fatalf("row 1 mark = %v, want the row string", markOf(task))
	}
	// The board total is 12 + 30 = 42 (the done row's report counts
	// into the total).
	if task := e.task(t, key2); task.AttentionReason == nil ||
		*task.AttentionReason != "cost-bound: board total 42 > bound 10" {
		t.Fatalf("row 2 mark = %v, want the board string (12 + 30)", markOf(task))
	}
	if task := e.task(t, key3); task.AttentionReason != nil {
		t.Fatalf("row 3 (end role) mark = %v, want none", markOf(task))
	}
}

// TestCostMarkCleared — the mark clears the tick the condition
// resolves: a re-report under bound (the row AND the board total fall
// under) and the row's leaving (done).
func TestCostMarkCleared(t *testing.T) {
	e := newEnv(t, costBoardWF(10))
	e.register(t, "ag1")
	e.register(t, "ag2") // the successors: named agents
	key := e.add(t, "resolve row", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "ag1")
	if _, err := e.core.Handover(e.ctx(), e.board, key, "ag2", "part done\ncost: 12", nil, "ops"); err != nil {
		t.Fatalf("handover: %v", err)
	}
	e.sweep(t)
	if task := e.task(t, key); task.AttentionReason == nil {
		t.Fatal("row not marked before the re-report")
	}
	// The re-report under bound: the row's cost and the board total
	// (this row is the only report) both fall under.
	if _, err := e.core.Handover(e.ctx(), e.board, key, "ag1", "corrected: it was cheap\ncost: 8", nil, "ops"); err != nil {
		t.Fatalf("re-report handover: %v", err)
	}
	e.sweep(t)
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("mark after re-report under bound = %v, want cleared", markOf(task))
	}

	// The row's leaving: a fresh over-bound report, then done (the end
	// role is never marked). ag3 claims: ag1 already holds the resolve
	// row (Claim returns the held task to its holder).
	key2 := e.add(t, "leave row", nil).Key
	e.move(t, key2, "ready", "", "setup")
	e.claim(t, "ag3")
	if _, err := e.core.Handover(e.ctx(), e.board, key2, "ag2", "part done\ncost: 50", nil, "ops"); err != nil {
		t.Fatalf("handover: %v", err)
	}
	e.sweep(t)
	if task := e.task(t, key2); task.AttentionReason == nil {
		t.Fatal("row 2 not marked before done")
	}
	e.done(t, key2, "finished\ncost: 50", "ag2")
	e.sweep(t)
	if task := e.task(t, key2); task.AttentionReason != nil {
		t.Fatalf("mark after done = %v, want cleared (end role)", markOf(task))
	}
}

// TestCostMarkOff — the class is opt-in: with no bound set, over-cost
// reports carry no mark (byte-for-byte today).
func TestCostMarkOff(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	e.register(t, "ag2") // the successor: a named agent
	key := e.add(t, "off mark row", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "ag1")
	if _, err := e.core.Handover(e.ctx(), e.board, key, "ag2", "part done\ncost: 1000", nil, "ops"); err != nil {
		t.Fatalf("handover: %v", err)
	}
	e.sweep(t)
	if task := e.task(t, key); task.AttentionReason != nil {
		t.Fatalf("OFF board row marked %v, want no mark", markOf(task))
	}
}

// TestCostBoundValidation — the opt-in field's range law: 0 (off) or a
// positive value up to 1e9; a negative or absurd bound is refused.
// (No t.Run subtests: their TempDir names carry a "#", which the
// sqlite DSN's file: URI parses as a fragment — subtests would share
// one DB file.)
func TestCostBoundValidation(t *testing.T) {
	cases := []struct {
		bound   float64
		invalid bool
	}{
		{0, false},
		{5, false},
		{1e9, false},
		{-1, true},
		{1e9 + 1, true},
	}
	for i, c := range cases {
		db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
		if err != nil {
			t.Fatalf("open test db: %v", err)
		}
		core := New(db)
		core.SetVersion("test")
		wf := model.W1Default
		wf.Attention.CostBound = c.bound
		_, err = core.CreateBoard(context.Background(), model.BoardSpec{
			Key: "t", Name: "t", Prefix: "T", Workflow: wf,
		}, "setup")
		db.Close()
		if !c.invalid && err != nil {
			t.Fatalf("case %d (bound %v): expected valid, got %v", i, c.bound, err)
		}
		if c.invalid {
			if err == nil {
				t.Fatalf("case %d (bound %v): expected WORKFLOW_INVALID, got nil", i, c.bound)
			}
			me, ok := err.(*model.Error)
			if !ok || me.Code != model.CodeWorkflowInvalid {
				t.Fatalf("case %d: code: %v", i, err)
			}
		}
	}
}

// TestCostMarkStrings — the mark strings and the number rendering are
// deterministic (the shortest exact decimal form).
func TestCostMarkStrings(t *testing.T) {
	if got := costRowMark(12, 10); got != "cost-bound: row cost 12 > bound 10" {
		t.Errorf("row string: %q", got)
	}
	if got := costBoardMark(42, 10); got != "cost-bound: board total 42 > bound 10" {
		t.Errorf("board string: %q", got)
	}
	if got := costFmt(3.5); got != "3.5" {
		t.Errorf("costFmt(3.5) = %q", got)
	}
	if got := costFmt(10); got != "10" {
		t.Errorf("costFmt(10) = %q", got)
	}
}
