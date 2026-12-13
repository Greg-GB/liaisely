// SPDX-License-Identifier: AGPL-3.0-only

// union_test.go — the cross-board reads (M13, LIA-347): the task list
// union over the caller's reachable boards (board-key ascending, one
// cursor across the union, filters per board) and the merged stats view
// (per-board attention arrays, combined waiting_on, skipped named).
package logic

import (
	"database/sql"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// addBoard creates a second board in the env (newEnv has exactly one).
func (e *env) addBoard(t *testing.T, key, prefix string) {
	t.Helper()
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: key, Name: key, Prefix: prefix, Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board %s: %v", key, err)
	}
}

// ownBoard installs the mode B ownership row (M12 #3, LIA-153): the
// board admits its owner alone.
func (e *env) ownBoard(t *testing.T, board, owner string) {
	t.Helper()
	if err := store.SetBoardOwner(e.ctx(), e.core.db, board, owner, e.clock.now); err != nil {
		t.Fatalf("own %s: %v", board, err)
	}
}

// addOn creates a task on a named board (e.add is bound to e.board).
func (e *env) addOn(t *testing.T, board, title string, mutate func(*model.TaskSpec)) *model.Task {
	t.Helper()
	spec := model.TaskSpec{Title: title, Priority: 2}
	if mutate != nil {
		mutate(&spec)
	}
	tau, err := e.core.CreateTask(e.ctx(), board, spec, "setup")
	if err != nil {
		t.Fatalf("create task %q on %s: %v", title, board, err)
	}
	return tau
}

// moveOn is MoveTask on a named board (e.move is bound to e.board). The
// board's roster is modeled as connected (see holdAllChannels).
func (e *env) moveOn(t *testing.T, board, key, to, note, actor string) *model.Task {
	t.Helper()
	e.core.RegisterChannel(board, actor)
	out, err := e.core.MoveTask(e.ctx(), board, key, to, note, nil, actor)
	if err != nil {
		t.Fatalf("move %s/%s -> %s: %v", board, key, to, err)
	}
	return out
}

// reviewRowOn seeds one review-gate row on a named board (the
// acceptance core: a row in the review role).
func (e *env) reviewRowOn(t *testing.T, board, title string) string {
	t.Helper()
	task := e.addOn(t, board, title, func(s *model.TaskSpec) { s.Reviewer = "owner" })
	e.moveOn(t, board, task.Key, "ready", "", "setup")
	if _, err := e.core.ClaimTask(e.ctx(), board, task.Key, "alice"); err != nil {
		t.Fatalf("claim %s/%s: %v", board, task.Key, err)
	}
	e.moveOn(t, board, task.Key, "review", "", "alice")
	return task.Key
}

// markOn seeds one attention mark on a named board, written the way the
// sweep writes it (store.SetAttention — engine-written, the U18 pattern
// in stats_test.go): the stats attention arrays read the stored mark.
func (e *env) markOn(t *testing.T, board, title, mark string) string {
	t.Helper()
	task := e.addOn(t, board, title, nil)
	row, err := store.GetTaskByBoardKey(e.ctx(), e.core.db, board, task.Key)
	if err != nil {
		t.Fatalf("get %s/%s: %v", board, task.Key, err)
	}
	m := mark
	if err := store.WriteTx(e.ctx(), e.core.db, func(tx *sql.Tx) error {
		return store.SetAttention(e.ctx(), tx, row.ID, &m, nil)
	}); err != nil {
		t.Fatalf("mark %s/%s: %v", board, task.Key, err)
	}
	return task.Key
}

// TestListTasksUnion is the acceptance core: two boards with one review
// row each, board-key ascending, every item tagged with its board, and
// no skipped field (no ownership rows).
func TestListTasksUnion(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.addBoard(t, "t2", "T2")

	k1 := e.reviewRowOn(t, e.board, "review on t")
	k2 := e.reviewRowOn(t, "t2", "review on t2")
	// a ready row must not leak into a status-filtered union
	e.addOn(t, e.board, "ready, filtered out", nil)

	u, err := e.core.ListTasksUnion(e.ctx(), "bob", model.TaskFilter{Status: "review"}, 0, 0)
	if err != nil {
		t.Fatalf("union: %v", err)
	}
	if len(u.Items) != 2 {
		t.Fatalf("union rows: %d, want 2: %+v", len(u.Items), u.Items)
	}
	// board-key ascending: "t" before "t2"
	if u.Items[0].Board != "t" || u.Items[1].Board != "t2" {
		t.Fatalf("union order: %s, %s — want t, t2", u.Items[0].Board, u.Items[1].Board)
	}
	if u.Items[0].Key != k1 || u.Items[1].Key != k2 {
		t.Fatalf("union keys: %s, %s — want %s, %s", u.Items[0].Key, u.Items[1].Key, k1, k2)
	}
	if u.NextCursor != nil {
		t.Fatalf("next_cursor: %v, want absent", *u.NextCursor)
	}
	if u.Skipped != nil {
		t.Fatalf("skipped: %v, want absent (no ownership rows)", u.Skipped)
	}
	// the per-board list is unchanged by the wildcard: the same row,
	// the same board tag, through the per-board face.
	page, err := e.core.ListTasks(e.ctx(), "t2", model.TaskFilter{Status: "review"}, 0, 0)
	if err != nil {
		t.Fatalf("per-board list: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Key != k2 || page.Items[0].Board != "t2" {
		t.Fatalf("per-board list = %+v", page.Items)
	}
}

// TestListTasksUnionCursor pins the pagination law: one offset cursor
// across the concatenation, per-board order inside each board
// (priority descending), limit clamped to MaxListLimit.
func TestListTasksUnionCursor(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.addBoard(t, "t2", "T2")

	// t: priorities 3, 2, 1 (created in that order) -> 3, 2, 1
	p3 := e.addOn(t, e.board, "t p3", func(s *model.TaskSpec) { s.Priority = 3 })
	p2 := e.addOn(t, e.board, "t p2", func(s *model.TaskSpec) { s.Priority = 2 })
	p1 := e.addOn(t, e.board, "t p1", func(s *model.TaskSpec) { s.Priority = 1 })
	// t2: priorities 5, 4 -> 5, 4
	q5 := e.addOn(t, "t2", "t2 p5", func(s *model.TaskSpec) { s.Priority = 5 })
	q4 := e.addOn(t, "t2", "t2 p4", func(s *model.TaskSpec) { s.Priority = 4 })

	want := []string{p3.Key, p2.Key, p1.Key, q5.Key, q4.Key}
	got := func(limit, cursor int) []string {
		u, err := e.core.ListTasksUnion(e.ctx(), "bob", model.TaskFilter{}, limit, cursor)
		if err != nil {
			t.Fatalf("union (limit %d, cursor %d): %v", limit, cursor, err)
		}
		keys := make([]string, 0, len(u.Items))
		for _, it := range u.Items {
			keys = append(keys, it.Key)
		}
		return keys
	}

	all := got(0, 0) // default limit
	if len(all) != 5 {
		t.Fatalf("full union: %v, want %v", all, want)
	}
	for i := range all {
		if all[i] != want[i] {
			t.Fatalf("full union order: %v, want %v", all, want)
		}
	}

	// page through with limit 2: one cursor across the union
	page1 := got(2, 0)
	page2 := got(2, 2)
	page3 := got(2, 4)
	if len(page1) != 2 || page1[0] != want[0] || page1[1] != want[1] {
		t.Fatalf("page 1: %v, want %v", page1, want[:2])
	}
	if len(page2) != 2 || page2[0] != want[2] || page2[1] != want[3] {
		t.Fatalf("page 2: %v, want %v", page2, want[2:4])
	}
	if len(page3) != 1 || page3[0] != want[4] {
		t.Fatalf("page 3: %v, want %v", page3, want[4:])
	}

	// a cursor past the end returns the empty page, no error
	if keys := got(2, 99); len(keys) != 0 {
		t.Fatalf("cursor past end: %v, want empty", keys)
	}

	// limit clamps to MaxListLimit
	if keys := got(MaxListLimit*10, 0); len(keys) != 5 {
		t.Fatalf("clamped limit: %d rows, want 5", len(keys))
	}

	// a label filter applies per board
	e.addOn(t, "t2", "labeled", func(s *model.TaskSpec) { s.Labels = []string{"ops"} })
	u, err := e.core.ListTasksUnion(e.ctx(), "bob", model.TaskFilter{Label: "ops"}, 0, 0)
	if err != nil {
		t.Fatalf("union label filter: %v", err)
	}
	if len(u.Items) != 1 || u.Items[0].Board != "t2" {
		t.Fatalf("label union = %+v, want the one labeled t2 row", u.Items)
	}
}

// TestListTasksUnionReachability pins the mode B ownership law on the
// union: an owned board admits its owner alone, a locked-out board is
// absent from the union and named in skipped (sorted), and ownerless
// boards admit every caller.
func TestListTasksUnionReachability(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.addBoard(t, "t2", "T2")
	e.addBoard(t, "ta", "TA")
	e.ownBoard(t, "ta", "alice")

	kt := e.reviewRowOn(t, e.board, "t review")
	kt2 := e.reviewRowOn(t, "t2", "t2 review")
	kta := e.reviewRowOn(t, "ta", "ta review")

	// a non-owner: ta is skipped (named), the rest is the union.
	u, err := e.core.ListTasksUnion(e.ctx(), "bob", model.TaskFilter{Status: "review"}, 0, 0)
	if err != nil {
		t.Fatalf("union (bob): %v", err)
	}
	if len(u.Items) != 2 {
		t.Fatalf("bob's union: %+v, want the t + t2 rows", u.Items)
	}
	have := map[string]string{} // key -> board
	for _, it := range u.Items {
		have[it.Key] = it.Board
		if it.Board == "ta" {
			t.Fatalf("bob's union carries an owned board's row: %+v", it)
		}
	}
	if have[kt] != "t" || have[kt2] != "t2" {
		t.Fatalf("bob's union rows: %v, want %s(t) + %s(t2)", have, kt, kt2)
	}
	if len(u.Skipped) != 1 || u.Skipped[0] != "ta" {
		t.Fatalf("skipped: %v, want [ta]", u.Skipped)
	}

	// the owner sees the owned board, nothing skipped.
	u, err = e.core.ListTasksUnion(e.ctx(), "alice", model.TaskFilter{Status: "review"}, 0, 0)
	if err != nil {
		t.Fatalf("union (alice): %v", err)
	}
	if len(u.Items) != 3 {
		t.Fatalf("alice's union: %+v, want 3 rows", u.Items)
	}
	if u.Skipped != nil {
		t.Fatalf("skipped: %v, want absent", u.Skipped)
	}
	keys := map[string]string{} // key -> board
	for _, it := range u.Items {
		keys[it.Key] = it.Board
	}
	if keys[kta] != "ta" {
		t.Fatalf("owned row missing from the owner's union: %v", keys)
	}
}

// TestStatsAll pins the merged stats view: per-board attention arrays
// (board-key ascending, an empty array for a quiet board), the combined
// waiting_on across the reachable boards, and the skipped field.
func TestStatsAll(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.addBoard(t, "t2", "T2")

	// one attention mark per board (stored, sweep-shape); the per-board
	// arrays must each name their own board's mark.
	m1 := e.markOn(t, e.board, "t marked", "blocked-stale: no row events since 2026-01-01T12:00:00Z (>=12h)")
	m2 := e.markOn(t, "t2", "t2 marked", "blocked-stale: no row events since 2026-01-01T12:00:00Z (>=12h)")

	st, err := e.core.StatsAll(e.ctx(), "bob")
	if err != nil {
		t.Fatalf("stats all: %v", err)
	}
	// per-board attention, board-key ascending
	if len(st.Boards) != 2 {
		t.Fatalf("boards rows: %+v, want 2", st.Boards)
	}
	if st.Boards[0].Board != "t" || len(st.Boards[0].Attention) != 1 || st.Boards[0].Attention[0] != m1 {
		t.Fatalf("board t row: %+v, want [t [t1...]]", st.Boards[0])
	}
	if st.Boards[1].Board != "t2" || len(st.Boards[1].Attention) != 1 || st.Boards[1].Attention[0] != m2 {
		t.Fatalf("board t2 row: %+v", st.Boards[1])
	}
	// the plain attention array still carries both (combined)
	if len(st.Attention) != 2 {
		t.Fatalf("combined attention: %v, want both marks", st.Attention)
	}
	// the combined waiting_on spans the reachable boards: one oldest row
	// per non-terminal status across BOTH boards (the mark rows sit in
	// backlog, created on the same tick — the tie is the key, so the
	// smaller key wins).
	if st.WaitingOn == nil || st.WaitingOn.OldestByStatus == nil {
		t.Fatalf("waiting_on absent in the merged view")
	}
	got := st.WaitingOn.OldestByStatus["backlog"]
	if got.Key != m1 {
		t.Fatalf("combined waiting_on backlog: %v, want %s (tie: key ascending)", got, m1)
	}
	// both marks must be visible in the per-board arrays AND the
	// combined attention.
	combined := map[string]bool{}
	for _, k := range st.Attention {
		combined[k] = true
	}
	if !combined[m1] || !combined[m2] {
		t.Fatalf("combined attention: %v, want %s and %s", st.Attention, m1, m2)
	}
	if st.Skipped != nil {
		t.Fatalf("skipped: %v, want absent (no ownership rows)", st.Skipped)
	}

	// the plain Stats (no caller) is unchanged: no merged-view fields.
	plain, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("plain stats: %v", err)
	}
	if plain.Boards != nil || plain.Skipped != nil {
		t.Fatalf("plain stats carries merged-view fields: %+v", plain.Boards)
	}
}

// TestStatsAllReachability pins the merged view under the ownership law:
// the owned board's marks stay out of the merged aggregates and its key
// lands in skipped.
func TestStatsAllReachability(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.addBoard(t, "ta", "TA")
	e.ownBoard(t, "ta", "alice")

	mT := e.markOn(t, e.board, "t marked", "blocked-stale: no row events since 2026-01-01T12:00:00Z (>=12h)")
	mTA := e.markOn(t, "ta", "ta marked", "blocked-stale: no row events since 2026-01-01T12:00:00Z (>=12h)")

	// a non-owner: ta absent, named.
	st, err := e.core.StatsAll(e.ctx(), "bob")
	if err != nil {
		t.Fatalf("stats all (bob): %v", err)
	}
	if len(st.Boards) != 1 || st.Boards[0].Board != "t" {
		t.Fatalf("boards rows: %+v, want the t row alone", st.Boards)
	}
	if len(st.Boards[0].Attention) != 1 || st.Boards[0].Attention[0] != mT {
		t.Fatalf("t attention: %+v, want [%s]", st.Boards[0].Attention, mT)
	}
	for _, k := range st.Attention {
		if k == mTA {
			t.Fatalf("the owned board's mark leaked into the combined attention: %v", st.Attention)
		}
	}
	if len(st.Skipped) != 1 || st.Skipped[0] != "ta" {
		t.Fatalf("skipped: %v, want [ta]", st.Skipped)
	}

	// the owner: ta in, nothing skipped.
	st, err = e.core.StatsAll(e.ctx(), "alice")
	if err != nil {
		t.Fatalf("stats all (alice): %v", err)
	}
	if len(st.Boards) != 2 {
		t.Fatalf("alice's boards rows: %+v, want 2", st.Boards)
	}
	if st.Skipped != nil {
		t.Fatalf("skipped: %v, want absent", st.Skipped)
	}
}
