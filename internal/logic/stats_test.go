// SPDX-License-Identifier: AGPL-3.0-only

// stats_test.go — U18 (board stats + who liveness), U19 (export golden).
// See plan §25.1.
package logic

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// U18 — board stats: per-status counts, per-agent done/active flow, the
// oldest blocked task with its age (server clock), and the last event seq.
func TestU18Stats(t *testing.T) {
	e := newEnv(t, model.W1Default)
	k1 := e.add(t, "a", nil).Key
	k2 := e.add(t, "b", nil).Key
	k3 := e.add(t, "c", nil).Key
	e.finish(t, k1, "alice")
	e.move(t, k2, "ready", "", "bob")
	e.move(t, k2, "in_progress", "", "bob")
	e.move(t, k3, "ready", "", "carol")
	e.move(t, k3, "blocked", "waiting", "carol")
	e.clock.advance(3 * time.Hour)

	st, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if st.ByStatus["done"] != 1 || st.ByStatus["in_progress"] != 1 || st.ByStatus["blocked"] != 1 {
		t.Fatalf("by_status: %+v", st.ByStatus)
	}
	if st.ByAgent["alice"].Done != 1 || st.ByAgent["alice"].Active != 0 {
		t.Fatalf("alice: %+v", st.ByAgent["alice"])
	}
	if st.ByAgent["bob"].Active != 1 || st.ByAgent["bob"].Done != 0 {
		t.Fatalf("bob: %+v", st.ByAgent["bob"])
	}
	if st.BlockedOldest == nil || st.BlockedOldest.Key != k3 {
		t.Fatalf("blocked_oldest: %+v", st.BlockedOldest)
	}
	if math.Abs(st.BlockedOldest.AgeH-3) > 0.01 {
		t.Fatalf("blocked age: %v h", st.BlockedOldest.AgeH)
	}
	if st.LastSeq != e.lastSeq(t) {
		t.Fatalf("last_seq: %d vs %d", st.LastSeq, e.lastSeq(t))
	}
}

// TestStatsBoardScoping pins the board-scoped stats read at the engine
// level: StatsBoard scopes EVERY field to the named board — the per-status
// counts, the attention array, the oldest blocked — where the global Stats
// sums across all boards. A board selector must never surface another
// board's rows (the ghost-row defect: a board scan named a blocked row
// that does not exist on the board under scan). The fixture makes the
// boards' shapes differ so a global leak fails every assertion: board t
// carries two ready rows and an older blocked row, board t2 carries one
// ready row and a newer blocked row, and each board carries its own
// attention mark.
func TestStatsBoardScoping(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.addBoard(t, "t2", "T2")

	// Board t: two ready rows, one blocked row, one attention mark.
	e.move(t, e.add(t, "t ready 1", nil).Key, "ready", "", "alice")
	e.move(t, e.add(t, "t ready 2", nil).Key, "ready", "", "alice")
	tBlocked := e.add(t, "t blocked", nil).Key
	e.move(t, tBlocked, "ready", "", "alice")
	e.move(t, tBlocked, "blocked", "waiting on t", "alice")
	tMark := e.markOn(t, e.board, "t marked", "blocked-stale: no row events since 2026-01-01T12:00:00Z (>=12h)")

	// Board t2: one ready row, one blocked row (created an hour later, so
	// t's blocked row is globally older — a scoping leak on t2 would surface
	// it), one attention mark.
	e.clock.advance(time.Hour)
	t2Ready := e.addOn(t, "t2", "t2 ready", nil).Key
	e.moveOn(t, "t2", t2Ready, "ready", "", "bob")
	t2Blocked := e.addOn(t, "t2", "t2 blocked", nil).Key
	e.moveOn(t, "t2", t2Blocked, "ready", "", "bob")
	e.moveOn(t, "t2", t2Blocked, "blocked", "waiting on t2", "bob")
	t2Mark := e.markOn(t, "t2", "t2 marked", "blocked-stale: no row events since 2026-01-01T12:00:00Z (>=12h)")

	// --- board t: every field scoped to t ---
	stT, err := e.core.StatsBoard(e.ctx(), "t")
	if err != nil {
		t.Fatalf("stats board t: %v", err)
	}
	if stT.ByStatus["ready"] != 2 || stT.ByStatus["blocked"] != 1 {
		t.Fatalf("t by_status: %+v, want ready=2 blocked=1", stT.ByStatus)
	}
	if stT.BlockedOldest == nil || stT.BlockedOldest.Key != tBlocked {
		t.Fatalf("t blocked_oldest: %+v, want %s", stT.BlockedOldest, tBlocked)
	}
	if len(stT.Attention) != 1 || stT.Attention[0] != tMark {
		t.Fatalf("t attention: %v, want [%s]", stT.Attention, tMark)
	}

	// --- board t2: every field scoped to t2 (no leak of t's older rows) ---
	stT2, err := e.core.StatsBoard(e.ctx(), "t2")
	if err != nil {
		t.Fatalf("stats board t2: %v", err)
	}
	if stT2.ByStatus["ready"] != 1 || stT2.ByStatus["blocked"] != 1 {
		t.Fatalf("t2 by_status: %+v, want ready=1 blocked=1 (t's rows must not leak)", stT2.ByStatus)
	}
	if stT2.BlockedOldest == nil || stT2.BlockedOldest.Key != t2Blocked {
		t.Fatalf("t2 blocked_oldest: %+v, want %s (t's older blocked row must not leak)", stT2.BlockedOldest, t2Blocked)
	}
	if len(stT2.Attention) != 1 || stT2.Attention[0] != t2Mark {
		t.Fatalf("t2 attention: %v, want [%s] (t's mark must not leak)", stT2.Attention, t2Mark)
	}

	// --- global Stats: the sum across both boards (unchanged behavior) ---
	stAll, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("global stats: %v", err)
	}
	if stAll.ByStatus["ready"] != 3 || stAll.ByStatus["blocked"] != 2 {
		t.Fatalf("global by_status: %+v, want ready=3 blocked=2", stAll.ByStatus)
	}
	if len(stAll.Attention) != 2 {
		t.Fatalf("global attention: %v, want both marks", stAll.Attention)
	}

	// --- unknown board: NOT_FOUND (the board-scoped read contract) ---
	if _, err := e.core.StatsBoard(e.ctx(), "nope"); e.code(t, err) != model.CodeNotFound {
		t.Fatalf("StatsBoard(nope): code %v, want NOT_FOUND", err)
	}
}

// U18 — who: liveness is last_seen within LivenessWindow (server clock
// only) OR a held, unexpired claim (M13, LIA-344), and the held task lapses
// with the claim TTL.
func TestU18WhoLiveness(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "a", nil).Key
	e.move(t, key, "ready", "", "alice")
	e.move(t, key, "in_progress", "", "alice")

	find := func(t *testing.T, name string) model.Agent {
		t.Helper()
		agents, err := e.core.Who(e.ctx())
		if err != nil {
			t.Fatalf("who: %v", err)
		}
		for _, a := range agents {
			if a.Name == name {
				return a
			}
		}
		t.Fatalf("agent %q not in the roster", name)
		return model.Agent{}
	}

	if a := find(t, "alice"); !a.Alive {
		t.Fatalf("a fresh agent must be alive: %+v", a)
	}
	if a := find(t, "alice"); a.HeldTask == nil || *a.HeldTask != key {
		t.Fatalf("held task: %+v", a)
	}

	e.clock.advance(4 * time.Minute)
	if a := find(t, "alice"); !a.Alive {
		t.Fatalf("alive within the 5-minute window: %+v", a)
	}
	e.clock.advance(2 * time.Minute) // 6 minutes total → stale touch
	// The claim law (M13, LIA-344): the touch is stale but the claim has
	// 24 minutes left — the agent is mid-work, and the board knows the
	// claim is valid, so it reads alive (the false dead alarm this fixes).
	if a := find(t, "alice"); !a.Alive || a.State != AgentStateActive {
		t.Fatalf("stale touch with an unexpired claim must read alive and active: %+v", a)
	}
	// The claim TTL (30 min) lapses too: the held task no longer counts,
	// and with no traffic the agent goes dead.
	e.clock.advance(25 * time.Minute)
	if a := find(t, "alice"); a.HeldTask != nil || a.Alive || a.State != AgentStateDead {
		t.Fatalf("after the claim lapses, the stale agent must read dead with no held task: %+v", a)
	}
}

// U18 — who states: parked vs dead (the M9 incident shape). An agent parked
// on a blocked row stops heartbeating — a blocked row's claim is not
// refreshable — so its last_seen goes stale while it waits correctly on a
// human. Without the blocked-task lookup that shape is indistinguishable
// from a crash (exit retro §2.4, ×2; 2026-11-06: a merge wait read dead for
// an hour). A blocked row keeps its assignee only when blocked from the
// active role, so bob claims before parking.
func TestU18WhoStates(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ka := e.add(t, "a", nil).Key
	e.move(t, ka, "ready", "", "alice")
	e.move(t, ka, "in_progress", "", "alice") // claim: assignee + TTL
	kb := e.add(t, "b", nil).Key
	e.move(t, kb, "ready", "", "bob")
	e.move(t, kb, "in_progress", "", "bob")                 // claim: assignee + TTL
	e.move(t, kb, "blocked", "waiting on the owner", "bob") // assignee kept
	kc := e.add(t, "c", nil).Key
	e.move(t, kc, "ready", "", "carol") // touched the board; holds nothing

	find := func(t *testing.T, name string) model.Agent {
		t.Helper()
		agents, err := e.core.Who(e.ctx())
		if err != nil {
			t.Fatalf("who: %v", err)
		}
		for _, a := range agents {
			if a.Name == name {
				return a
			}
		}
		t.Fatalf("agent %q not in the roster", name)
		return model.Agent{}
	}

	if a := find(t, "alice"); a.State != AgentStateActive || a.HeldTask == nil || *a.HeldTask != ka {
		t.Fatalf("alice must be active with the claimed row: %+v", a)
	}
	if a := find(t, "bob"); a.State != AgentStateParked || a.BlockedTask == nil || *a.BlockedTask != kb || a.HeldTask != nil {
		t.Fatalf("bob must be parked on the blocked row: %+v", a)
	}
	if a := find(t, "carol"); a.State != AgentStateIdle {
		t.Fatalf("carol must be idle (fresh, nothing assigned): %+v", a)
	}

	// Six minutes later: all three are stale past the 5-minute liveness
	// window, but the states still tell the truth about the work.
	e.clock.advance(6 * time.Minute)
	if a := find(t, "alice"); a.State != AgentStateActive {
		t.Fatalf("a live claim is work, not silence — alice must stay active: %+v", a)
	}
	if a := find(t, "bob"); a.Alive || a.State != AgentStateParked {
		t.Fatalf("the incident shape: stale but waiting on a human is parked, not dead: %+v", a)
	}
	if a := find(t, "carol"); a.State != AgentStateDead {
		t.Fatalf("stale with nothing assigned is the only true dead: %+v", a)
	}
}

// U19 — export: the full board snapshot is a stable golden artifact — version
// stamped, tasks in id order, comments keyed, agents name-sorted — and with a
// frozen clock two exports are byte-identical (the backup guarantee).
func TestU19ExportGolden(t *testing.T) {
	e := newEnv(t, model.W1Default)
	a := e.add(t, "first", func(s *model.TaskSpec) { s.Priority = 3 }).Key
	b := e.add(t, "second", func(s *model.TaskSpec) { s.Parent = a }).Key
	// The container law (M13, LIA-342): the parent cannot close while b
	// is open — the child closes first, and the rollup reflex ends a
	// (all children terminal).
	e.finish(t, b, "bob")
	if _, err := e.core.AddComment(e.ctx(), e.board, b, "handoff to bob", "bob", "alice"); err != nil {
		t.Fatalf("comment: %v", err)
	}

	exp1, err := e.core.Export(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if exp1.Version != "1.1" {
		t.Fatalf("version: %q", exp1.Version)
	}
	if len(exp1.Tasks) != 2 || exp1.Tasks[0].Key != a || exp1.Tasks[1].Key != b {
		t.Fatalf("tasks must be id-ordered: %+v", exp1.Tasks)
	}
	if len(exp1.Comments) != 1 || exp1.Comments[0].Task != b ||
		exp1.Comments[0].At == nil || *exp1.Comments[0].At != "bob" {
		t.Fatalf("comments: %+v", exp1.Comments)
	}
	// Agents are name-sorted: alice < bob < setup (the harness actor).
	if len(exp1.Agents) != 3 ||
		exp1.Agents[0].Name != "alice" || exp1.Agents[1].Name != "bob" || exp1.Agents[2].Name != "setup" {
		names := make([]string, 0, len(exp1.Agents))
		for _, ag := range exp1.Agents {
			names = append(names, ag.Name)
		}
		t.Fatalf("agents: %v", names)
	}
	if exp1.LastSeq != e.lastSeq(t) {
		t.Fatalf("last_seq: %d vs %d", exp1.LastSeq, e.lastSeq(t))
	}

	// Frozen clock → byte-identical round-trip.
	b1, err := json.Marshal(exp1)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	exp2, err := e.core.Export(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	b2, err := json.Marshal(exp2)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatal("exports differ; the backup artifact must be byte-stable")
	}
}

// U18 — stats attention list: the rows carrying a sweep mark are listed by
// key (sorted), the mark written the way the sweep writes it
// (store.SetAttention — engine-written, never agent-set).
func TestU18StatsAttention(t *testing.T) {
	e := newEnv(t, model.W1Default)
	k1 := e.add(t, "a", nil).Key
	k2 := e.add(t, "b", nil).Key
	k3 := e.add(t, "c", nil).Key
	mark := "blocked-stale: no row events since 2026-01-01T12:00:00Z (>=12h)"
	for _, k := range []string{k3, k1} { // unsorted on purpose; k2 stays unmarked
		row, err := store.GetTaskByBoardKey(e.ctx(), e.core.db, e.board, k)
		if err != nil {
			t.Fatalf("get %s: %v", k, err)
		}
		m := mark
		if err := store.WriteTx(e.ctx(), e.core.db, func(tx *sql.Tx) error {
			return store.SetAttention(e.ctx(), tx, row.ID, &m, nil)
		}); err != nil {
			t.Fatalf("mark %s: %v", k, err)
		}
	}

	st, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if len(st.Attention) != 2 || st.Attention[0] != k1 || st.Attention[1] != k3 {
		t.Fatalf("attention = %v, want [%s %s] — the unmarked %s stays out", st.Attention, k1, k3, k2)
	}
}

// U18 — stats over a row whose status the workflow does not know (a
// pre-migration shape): the per-status loop skips it, stats still work.
func TestU18StatsUnknownStatus(t *testing.T) {
	e := newEnv(t, model.W1Default)
	k := e.add(t, "a", nil).Key
	if _, err := e.core.db.ExecContext(e.ctx(),
		"UPDATE tasks SET status = 'bogus_status' WHERE key = ?", k); err != nil {
		t.Fatalf("force unknown status: %v", err)
	}
	st, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats must skip unknown statuses, got: %v", err)
	}
	if len(st.Attention) != 0 {
		t.Fatalf("attention = %v, want empty", st.Attention)
	}
}

// U18 — stats with a dead connection: the first read (board list) fails
// with the canonical internal error, not a panic.
func TestU18StatsListBoardsError(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if err := e.core.db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := e.core.Stats(e.ctx()); err == nil {
		t.Fatal("stats on a closed db must error")
	}
}

// holdKey moves a fresh row to ready and claims it BY KEY (the per-key
// claim API): the actor holds this row no matter what the ready pool
// contains — the plain claim would take the pool's best row, not this one.
func holdKey(t *testing.T, e *env, title, actor string) string {
	t.Helper()
	key := e.add(t, title, nil).Key
	e.move(t, key, "ready", "", "setup")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, actor); err != nil {
		t.Fatalf("claim %s: %v", key, err)
	}
	return key
}

// patchReviewer sets the row's reviewer directly on the patch surface
// (setReviewer in attention_test.go hardcodes a single reviewer; the
// waiting-on fixture needs several).
func patchReviewer(t *testing.T, e *env, key, reviewer, actor string) {
	t.Helper()
	qualifyReviewer(t, e, reviewer) // LIA-441: the qualification law
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key,
		TaskPatch{Reviewer: &reviewer}, &v, actor); err != nil {
		t.Fatalf("patch reviewer on %s: %v", key, err)
	}
}

// nearlyEqual compares two ages in hours with a float tolerance (the age
// fields are computed by float division on the engine's side).
func nearlyEqual(got, want float64) bool { return math.Abs(got-want) < 1e-6 }

// LIA-186 — the "waiting on whom" block of the stats payload: the stall
// classes the per-status counts cannot see, all named in one board read.
//
// Fixture (the clock starts 2026-01-01T12:00Z, W1Default, claim TTL 30m,
// liveness window 5m):
//
//	kA  ready since 12:00                — the old non-blocked row
//	kB  ready since 14:00                — a younger ready row (kA must win)
//	kH  claimed by bob at 14:00          — an aging claim
//	kH2 claimed by dan at 14:05          — a younger claim (sort check)
//	kR  in review, reviewer dave         — dave never touched the board:
//	                                         no roster row at all, dead
//	kL  in review, reviewer erin         — erin touches the board at 14:10,
//	                                         inside the window: alive, NOT flagged
//	kM  in review, reviewer bob          — bob's per-board touch is 14:00,
//	                                         stale at 14:10: the LIA-145 class
//
// Stats at 14:10 must name kA (oldest ready, 2h10m), kH/kH2 (claim ages
// 10m/5m, oldest first), and kR+kM (dead reviewers) — and must NOT flag
// kL. The pre-existing fields stay exactly as before (U18's law).
func TestWaitingOnTopology(t *testing.T) {
	e := newEnv(t, model.W1Default)

	kA := e.add(t, "old ready row", nil).Key
	e.move(t, kA, "ready", "", "setup") // ready since 12:00

	e.clock.advance(2 * time.Hour) // 14:00

	kB := e.add(t, "young ready row", nil).Key
	e.move(t, kB, "ready", "", "setup")

	kH := holdKey(t, e, "held row", "bob") // claim start 14:00
	// frank touched at 14:00 and holds no claim: 10 minutes stale at the
	// 14:10 read — the stale-roster case under the claim law (LIA-344):
	// a stale reviewer WITHOUT a held claim is still flagged; bob (kM's
	// old reviewer) is no longer a fixture case, because his live claim
	// on kH keeps him alive.
	if err := e.core.TouchAgent(e.ctx(), e.board, "frank"); err != nil {
		t.Fatalf("touch frank: %v", err)
	}
	kR := holdKey(t, e, "review row (dead)", "a1")
	patchReviewer(t, e, kR, "dave", "a1")
	e.move(t, kR, "review", "ready for review", "a1")
	kL := holdKey(t, e, "review row (live)", "carol")
	patchReviewer(t, e, kL, "erin", "a1")
	e.move(t, kL, "review", "ready for review", "carol")
	kM := holdKey(t, e, "review row (stale)", "eve")
	patchReviewer(t, e, kM, "frank", "a1")
	e.move(t, kM, "review", "ready for review", "eve")

	e.clock.advance(5 * time.Minute)            // 14:05
	kH2 := holdKey(t, e, "held row two", "dan") // claim start 14:05

	e.clock.advance(5 * time.Minute) // 14:10
	if err := e.core.TouchAgent(e.ctx(), e.board, "erin"); err != nil {
		t.Fatalf("touch erin: %v", err)
	}

	st, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}

	// The pre-existing fields are untouched (U18's law, re-asserted on the
	// richer fixture). (kH2 was claimed into in_progress by holdKey — it
	// is not a ready row.)
	if st.ByStatus["ready"] != 2 || st.ByStatus["in_progress"] != 2 || st.ByStatus["review"] != 3 {
		t.Fatalf("by_status: %+v", st.ByStatus)
	}
	if st.BlockedOldest != nil {
		t.Fatalf("blocked_oldest = %+v, want nil", st.BlockedOldest)
	}

	// --- the "waiting on whom" block --------------------------------------
	if st.WaitingOn == nil {
		t.Fatal("waiting_on: nil, want the block (always present)")
	}
	w := st.WaitingOn

	// Oldest per non-terminal status: terminal statuses do not wait, and a
	// status with no rows has no entry.
	if len(w.OldestByStatus) != 3 {
		t.Fatalf("oldest_by_status = %+v, want exactly ready/in_progress/review", w.OldestByStatus)
	}
	if o := w.OldestByStatus["ready"]; o.Key != kA || !nearlyEqual(o.AgeH, 2+10.0/60.0) {
		t.Fatalf("oldest ready = %+v, want %s @ 2h10m", o, kA)
	}
	if o := w.OldestByStatus["in_progress"]; o.Key != kH || !nearlyEqual(o.AgeH, 10.0/60.0) {
		t.Fatalf("oldest in_progress = %+v, want %s @ 10m", o, kH)
	}
	// kR, kL and kM all entered review at 14:00: the tie breaks on the
	// key, so kR (created first) is the oldest review row.
	if o := w.OldestByStatus["review"]; o.Key != kR || !nearlyEqual(o.AgeH, 10.0/60.0) {
		t.Fatalf("oldest review = %+v, want %s @ 10m", o, kR)
	}

	// Held rows with claim age (claim start = expiry minus the workflow
	// TTL), closest to lapse first.
	if len(w.Held) != 2 {
		t.Fatalf("held = %+v, want exactly kH and kH2", w.Held)
	}
	if w.Held[0].Key != kH || w.Held[0].Assignee != "bob" || !nearlyEqual(w.Held[0].ClaimAgeH, 10.0/60.0) {
		t.Fatalf("held[0] = %+v, want %s/bob @ 10m", w.Held[0], kH)
	}
	if w.Held[1].Key != kH2 || w.Held[1].Assignee != "dan" || !nearlyEqual(w.Held[1].ClaimAgeH, 5.0/60.0) {
		t.Fatalf("held[1] = %+v, want %s/dan @ 5m", w.Held[1], kH2)
	}

	// Dead reviewers, in key order: the absent-roster case (dave) and the
	// stale-roster case (frank — touched 10 min ago, no claim). The live
	// reviewer's row (kL) must NOT be flagged. Under the claim law
	// (LIA-344) a reviewer with a held, unexpired claim on the board is
	// alive — bob (who holds kH) would no longer be flagged.
	if len(w.DeadReviewer) != 2 {
		t.Fatalf("dead_reviewer = %+v, want exactly kR and kM", w.DeadReviewer)
	}
	if w.DeadReviewer[0].Key != kR || w.DeadReviewer[0].Reviewer != "dave" || !nearlyEqual(w.DeadReviewer[0].AgeH, 10.0/60.0) {
		t.Fatalf("dead_reviewer[0] = %+v, want %s/dave @ 10m", w.DeadReviewer[0], kR)
	}
	if w.DeadReviewer[1].Key != kM || w.DeadReviewer[1].Reviewer != "frank" || !nearlyEqual(w.DeadReviewer[1].AgeH, 10.0/60.0) {
		t.Fatalf("dead_reviewer[1] = %+v, want %s/frank @ 10m", w.DeadReviewer[1], kM)
	}
}

// LIA-186 — the empty shapes: a board with nothing waiting still carries
// the block (an empty map says "nothing waits"), with no held rows and no
// dead reviewers.
func TestWaitingOnEmpty(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.finish(t, e.add(t, "done row", nil).Key, "alice")
	e.finish(t, e.add(t, "other done", nil).Key, "alice")

	st, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if st.WaitingOn == nil {
		t.Fatal("waiting_on: nil, want the block")
	}
	if len(st.WaitingOn.OldestByStatus) != 0 {
		t.Fatalf("oldest_by_status = %+v, want empty (only terminal rows)", st.WaitingOn.OldestByStatus)
	}
	if len(st.WaitingOn.Held) != 0 || len(st.WaitingOn.DeadReviewer) != 0 {
		t.Fatalf("held = %+v, dead_reviewer = %+v, want both empty", st.WaitingOn.Held, st.WaitingOn.DeadReviewer)
	}
}

// pr_poller surfaces the poller's visibility health (M12, LIA-206):
// every PR fact on the board, and the ones with no observed state (the
// blind-poller drift: the token lost access to the repo and every PR
// 404s, so the merged-pr / terminal-prs marks cannot fire for them).
// Absent when the board has no PR facts.
func TestStatsPRPoller(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())

	st, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if st.PRPoller != nil {
		t.Fatalf("pr_poller = %+v, want absent (no PR facts)", st.PRPoller)
	}

	k1 := e.holdActive(t, "poller seen it", "a1")
	e.patchArtifacts(t, k1, []model.Artifact{{Kind: "pr", Ref: "21"}}, "a1")
	ts := e.clock.now.Add(-time.Hour)
	e.report(t, k1, model.PRFactReport{PR: "21", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "c1"}, "a1")

	k2 := e.holdActive(t, "poller blind", "a2")
	e.patchArtifacts(t, k2, []model.Artifact{{Kind: "pr", Ref: "22"}}, "a2")
	e.report(t, k2, model.PRFactReport{PR: "22", ErrorClass: model.PRErrorNotFound}, "a2")

	st, err = e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if st.PRPoller == nil || st.PRPoller.Facts != 2 || st.PRPoller.Stateless != 1 {
		t.Fatalf("pr_poller = %+v, want {facts:2 stateless:1}", st.PRPoller)
	}
}

// The stats waiting_on_merge member (M12, LIA-220): the in_progress rows
// carrying an open-PR artifact — the actionable wait parked on the
// owner's merge that the per-status counts read as "work happening".
// The predicate (waitingmerge.go) is shared with the claim-TTL exemption
// (LIA-218): active status + kind "pr" artifact + the poller's fact
// observing the open state, joined on task key and PR ref.
func TestStatsWaitingOnMerge(t *testing.T) {
	e := newEnv(t, model.W1Default)

	// k1: in_progress + open-PR artifact + the poller's open fact → counts.
	k1 := e.holdActive(t, "waiting on the merge", "a1")
	if _, err := e.patchArtifacts(t, k1, []model.Artifact{{Kind: "pr", Ref: "7"}}, "a1"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, k1,
		model.PRFactReport{PR: "7", State: model.PRStateOpen}); err != nil {
		t.Fatalf("report open fact: %v", err)
	}

	// k2: in_progress, no PR artifact — work in flight, not a merge wait.
	k2 := e.holdActive(t, "plain active work", "a2")

	// k3: in_progress + artifact, but the fact is already merged — the
	// wait is over.
	k3 := e.holdActive(t, "already merged", "a3")
	if _, err := e.patchArtifacts(t, k3, []model.Artifact{{Kind: "pr", Ref: "8"}}, "a3"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, k3,
		model.PRFactReport{PR: "8", State: model.PRStateOpen}); err != nil {
		t.Fatalf("report open fact: %v", err)
	}
	ts := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, k3,
		model.PRFactReport{PR: "8", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "abc"}); err != nil {
		t.Fatalf("report merged fact: %v", err)
	}

	// k4: READY + open-PR artifact — the wait must sit on an active row;
	// a row parked in the pool is not parked on a merge.
	k4 := e.holdActive(t, "parked in ready", "a4")
	if _, err := e.patchArtifacts(t, k4, []model.Artifact{{Kind: "pr", Ref: "9"}}, "a4"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	if _, err := e.core.Release(e.ctx(), e.board, k4, "", nil, "a4"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, k4,
		model.PRFactReport{PR: "9", State: model.PRStateOpen}); err != nil {
		t.Fatalf("report open fact: %v", err)
	}

	st, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if st.WaitingOnMerge == nil {
		t.Fatal("waiting_on_merge = nil, want the count+keys block")
	}
	if st.WaitingOnMerge.Count != 1 || len(st.WaitingOnMerge.Keys) != 1 || st.WaitingOnMerge.Keys[0] != k1 {
		t.Fatalf("waiting_on_merge = %+v, want count 1 keys [%s] (no-artifact %s, merged-fact %s, and ready %s stay out)",
			st.WaitingOnMerge, k1, k2, k3, k4)
	}

	// The wait ends when the fact goes terminal: after the merge the row
	// is plain active work again, and the field is absent (omitempty).
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, k1,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &ts, MergeCommit: "def"}); err != nil {
		t.Fatalf("report merged fact: %v", err)
	}
	st, err = e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if st.WaitingOnMerge != nil {
		t.Fatalf("waiting_on_merge = %+v after the last open PR merged, want absent (omitempty)", st.WaitingOnMerge)
	}
}

// Empty state: a board with active rows but no open-PR facts shows
// nothing new — the field is omitempty.
func TestStatsWaitingOnMergeEmpty(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.holdActive(t, "active without a PR", "a1")

	st, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if st.WaitingOnMerge != nil {
		t.Fatalf("waiting_on_merge = %+v on a board with no open-PR rows, want absent (omitempty)", st.WaitingOnMerge)
	}
}

// LIA-530 — terminal rows carry no pending decision: none of the stats
// attention lists (fail_pending, done_open_pr, attention) surfaces a
// terminal row. The shapes that used to surface — a done row with an
// open PR fact (the M12 LIA-275 signal, retired) and a FAIL verdict
// beside an open PR on a done row (the fail_pending shape) — now
// surface nothing, while the same shape on a live row still does:
// quiet where the row is closed, live where the row waits.
func TestStatsTerminalRowSurfacesNothing(t *testing.T) {
	e := newEnv(t, model.W1Default)

	// The stale shapes, on a terminal row: a done row with an open PR
	// fact (the LIA-275 entry) and a FAIL verdict beside it.
	k1 := e.add(t, "done, pr open, fail verdict", nil).Key
	e.finish(t, k1, "a1")
	e.patchArtifacts(t, k1, []model.Artifact{{Kind: "pr", Ref: "31"}}, "a1")
	e.report(t, k1, model.PRFactReport{PR: "31", State: model.PRStateOpen}, "a1")
	e.verdict(t, k1, model.PRFactReport{PR: "31", ReviewVerdict: model.PRVerdictFail, ReviewNote: "findings"}, "a1")

	// The same shape on a live row: the lists still surface it (the
	// non-terminal entries stay — the lists are not blinded, the
	// terminal noise is).
	k2 := e.holdActive(t, "active, pr open, fail verdict", "a2")
	e.patchArtifacts(t, k2, []model.Artifact{{Kind: "pr", Ref: "33"}}, "a2")
	e.report(t, k2, model.PRFactReport{PR: "33", State: model.PRStateOpen}, "a2")
	e.verdict(t, k2, model.PRFactReport{PR: "33", ReviewVerdict: model.PRVerdictFail, ReviewNote: "findings"}, "a2")

	st, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	// fail_pending: the live row only — the terminal row's FAIL is
	// history, not a pending decision.
	if len(st.FailPending) != 1 || st.FailPending[0] != k2 {
		t.Fatalf("fail_pending = %v, want [%s] (the terminal row's FAIL does not count)",
			st.FailPending, k2)
	}
	// done_open_pr: retired — never set again, even though a terminal
	// row waits on an open PR.
	if st.DoneOpenPR != nil {
		t.Fatalf("done_open_pr = %+v, want absent (retired, M13 LIA-530)", st.DoneOpenPR)
	}
	// attention: the terminal row carries no mark and surfaces nothing.
	for _, key := range st.Attention {
		if key == k1 {
			t.Fatalf("attention = %v, the terminal row must not surface", st.Attention)
		}
	}
}

// TestStatsReviewFunnel — the review visibility funnel (R5 of the
// review-rules rollout, LIA-729): the in-review rows (the recorded
// class, the reviewer, the time in review from the entry move, the
// firing mark) and the trailing-24h completions by path (the
// auto-merge act by proof, the review exits by the actor's kind, the
// rejection) — the system's recycles are not verdicts, and the
// out-of-window events are not counted. The member is pure
// composition: it reads, it writes nothing.
func TestStatsReviewFunnel(t *testing.T) {
	e := newAutoEnv(t)
	now := time.Now().UTC()

	// The two principal classes: the agent-kind reviewer and the
	// operator-kind owner (the funnel buckets the review exits by the
	// acting agent's kind).
	if _, err := store.SetAgentToken(e.ctx, e.db, "dave", string(model.AgentKindAgent), "tok-dave", now); err != nil {
		t.Fatalf("register dave: %v", err)
	}
	if err := store.SetAgentRoles(e.ctx, e.db, "dave", []string{model.RoleReviewer}, now); err != nil {
		t.Fatalf("roles dave: %v", err)
	}
	if err := store.TouchAgentBoard(e.ctx, e.db, e.board, "dave", now); err != nil {
		t.Fatalf("touch dave: %v", err)
	}
	if _, err := store.SetAgentToken(e.ctx, e.db, "owner", string(model.AgentKindOperator), "tok-owner", now); err != nil {
		t.Fatalf("register owner: %v", err)
	}
	if err := store.TouchAgentBoard(e.ctx, e.db, e.board, "owner", now); err != nil {
		t.Fatalf("touch owner: %v", err)
	}

	// Row A: the agent-class review row (the R4 admission shape) —
	// claimed, reviewed, and the decision recorded.
	e.addPRArtifact(t) // claim (a1) + the PR artifact
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	dave := "dave"
	if _, err := e.core.PatchTask(e.ctx, e.board, e.task, TaskPatch{Reviewer: &dave}, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("name reviewer: %v", err)
	}
	st, _ = e.core.GetTask(e.ctx, e.board, e.task, "")
	if _, err := e.core.MoveTask(e.ctx, e.board, e.task, "review", "ready for review", &st.Task.Version, "a1"); err != nil {
		t.Fatalf("move to review: %v", err)
	}
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task,
		model.ReviewDecision{Class: model.ReviewClassAgent, Reviewer: "dave", Reason: "the routing said agent", Rule: "r5-test"}, "owner"); err != nil {
		t.Fatalf("record agent decision: %v", err)
	}

	// Row B: the human-class review row (the owner's verdict is the
	// pending decision).
	bk, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "funnel human row", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, e.board, bk.Key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("B to ready: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx, e.board, bk.Key, "a1"); err != nil {
		t.Fatalf("claim B: %v", err)
	}
	st, _ = e.core.GetTask(e.ctx, e.board, bk.Key, "")
	if _, err := e.core.PatchTask(e.ctx, e.board, bk.Key, TaskPatch{Reviewer: &dave}, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("B name reviewer: %v", err)
	}
	st, _ = e.core.GetTask(e.ctx, e.board, bk.Key, "")
	if _, err := e.core.MoveTask(e.ctx, e.board, bk.Key, "review", "ready", &st.Task.Version, "a1"); err != nil {
		t.Fatalf("B to review: %v", err)
	}
	if err := e.core.RecordReviewDecision(e.ctx, e.board, bk.Key,
		model.ReviewDecision{Class: model.ReviewClassHuman, Reviewer: "owner", Reason: "the routing said human", Rule: "r5-test"}, "owner"); err != nil {
		t.Fatalf("record human decision: %v", err)
	}

	// Row C: the uncomputed review row (no recorded decision — the
	// pre-routing world; the funnel shows the em dash for the class).
	ck, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "funnel uncomputed row", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create C: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx, e.board, ck.Key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("C to ready: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx, e.board, ck.Key, "a2"); err != nil {
		t.Fatalf("claim C: %v", err)
	}
	st, _ = e.core.GetTask(e.ctx, e.board, ck.Key, "")
	if _, err := e.core.PatchTask(e.ctx, e.board, ck.Key, TaskPatch{Reviewer: &dave}, &st.Task.Version, "a2"); err != nil {
		t.Fatalf("C name reviewer: %v", err)
	}
	st, _ = e.core.GetTask(e.ctx, e.board, ck.Key, "")
	if _, err := e.core.MoveTask(e.ctx, e.board, ck.Key, "review", "ready", &st.Task.Version, "a2"); err != nil {
		t.Fatalf("C to review: %v", err)
	}

	// Backdate row A's entry move: 26 hours in review (the funnel's
	// time-in-review reads the entry event, not the last activity).
	if _, err := e.db.ExecContext(e.ctx,
		`UPDATE events SET at = ? WHERE board = ? AND kind = 'task-moved'
		  AND data_json LIKE '%"to":"review"%' AND task_id = (
		    SELECT id FROM tasks WHERE board = ? AND key = ?)`,
		now.Add(-26*time.Hour).Format(time.RFC3339), e.board, e.board, e.task); err != nil {
		t.Fatalf("backdate entry: %v", err)
	}

	// The trailing-24h completions (direct event inserts — the
	// funnel's source is the event log): the auto-merge act by proof,
	// the review exits by the actor's kind, the rejection, the
	// system's recycle (NOT a verdict), and the out-of-window event
	// (NOT counted).
	taskID, err := e.db.QueryContext(e.ctx, `SELECT id FROM tasks WHERE board = ? AND key = ?`, e.board, e.task)
	if err != nil {
		t.Fatalf("task id: %v", err)
	}
	var id int64
	if taskID.Next() {
		if err := taskID.Scan(&id); err != nil {
			t.Fatalf("scan id: %v", err)
		}
	}
	taskID.Close()
	insert := func(kind, actor, data string, at time.Time) {
		if _, err := e.db.ExecContext(e.ctx,
			`INSERT INTO events (board, task_id, kind, actor, data_json, at)
			  VALUES (?, ?, ?, ?, ?, ?)`,
			e.board, id, kind, actor, data, at.Format(time.RFC3339)); err != nil {
			t.Fatalf("insert %s/%s: %v", kind, actor, err)
		}
	}
	insert(string(model.EventAutoMerge), "board-merge",
		`{"pr":"900","merge_commit":"a","changed_files":1,"diff_lines":10,"proof":"bar"}`, now.Add(-2*time.Hour))
	insert(string(model.EventAutoMerge), "board-merge",
		`{"pr":"901","merge_commit":"b","changed_files":1,"diff_lines":10,"proof":"relaxed"}`, now.Add(-3*time.Hour))
	insert(string(model.EventTaskMoved), "dave",
		`{"from":"review","to":"done","note":"approved"}`, now.Add(-4*time.Hour))
	insert(string(model.EventTaskMoved), "owner",
		`{"from":"review","to":"done","note":"approved"}`, now.Add(-5*time.Hour))
	insert(string(model.EventTaskMoved), "dave",
		`{"from":"review","to":"in_progress","note":"reject"}`, now.Add(-6*time.Hour))
	insert(string(model.EventTaskMoved), "board",
		`{"from":"review","to":"in_progress"}`, now.Add(-7*time.Hour)) // the system's recycle: not a verdict
	insert(string(model.EventAutoMerge), "board-merge",
		`{"pr":"902","merge_commit":"c","changed_files":1,"diff_lines":10,"proof":"bar"}`, now.Add(-25*time.Hour)) // out of the window

	st2, err := e.core.Stats(e.ctx)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	f := st2.ReviewFunnel
	if f == nil {
		t.Fatal("review funnel: absent, want present (the board has review rows)")
	}
	// The in-review rows: the three, task-key ascending, with their
	// recorded classes (the uncomputed row's is empty).
	if len(f.InReview) != 3 {
		t.Fatalf("in_review = %d rows, want 3: %+v", len(f.InReview), f.InReview)
	}
	byKey := map[string]model.ReviewFunnelRow{}
	for _, r := range f.InReview {
		byKey[r.Key] = r
	}
	if f.InReview[0].Key > f.InReview[1].Key || f.InReview[1].Key > f.InReview[2].Key {
		t.Fatalf("in_review not key-ascending: %+v", f.InReview)
	}
	a := byKey[e.task]
	if a.Class != "agent" || a.Reviewer != "dave" {
		t.Fatalf("row A: class %q reviewer %q, want agent/dave", a.Class, a.Reviewer)
	}
	if a.AgeH < 25.9 || a.AgeH > 27 {
		t.Fatalf("row A age = %.2fh, want ~26h (the entry move backdated)", a.AgeH)
	}
	b := byKey[bk.Key]
	if b.Class != "human" {
		t.Fatalf("row B: class %q, want human", b.Class)
	}
	c := byKey[ck.Key]
	if c.Class != "" {
		t.Fatalf("row C: class %q, want empty (uncomputed)", c.Class)
	}
	// The trailing-24h counts by path: the system's recycle and the
	// out-of-window event are not counted.
	got := f.Last24h
	if got.AutoMergedBar != 1 || got.AutoMergedRelaxed != 1 {
		t.Fatalf("auto-merged: bar %d relaxed %d, want 1/1 (the 25h event is out of the window)", got.AutoMergedBar, got.AutoMergedRelaxed)
	}
	if got.AgentApproved != 1 || got.HumanApproved != 1 {
		t.Fatalf("approved: agent %d human %d, want 1/1 (the actor's kind is the bucket)", got.AgentApproved, got.HumanApproved)
	}
	if got.Rejected != 1 {
		t.Fatalf("rejected = %d, want 1 (the board's recycle is not a verdict)", got.Rejected)
	}
}
