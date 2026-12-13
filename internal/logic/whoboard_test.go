// SPDX-License-Identifier: AGPL-3.0-only

// whoboard_test.go — the board-scoped roster law (M11, LIA-129):
// membership and liveness are per-board facts. WhoBoard lists only the
// agents that have touched the board; alive is the per-board touch against
// LivenessWindow (an agent alive elsewhere is dead here if it has not
// touched this board in the window); held/blocked are scoped to this
// board; an unknown board is NOT_FOUND; a deleted global agent leaves no
// roster row.
package logic

import (
	"reflect"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// whoBoard is WhoBoard with a test-failing error.
func (e *env) whoBoard(t *testing.T, board string) []model.Agent {
	t.Helper()
	agents, err := e.core.WhoBoard(e.ctx(), board)
	if err != nil {
		t.Fatalf("who %s: %v", board, err)
	}
	return agents
}

func findAgent(agents []model.Agent, name string) (model.Agent, bool) {
	for _, a := range agents {
		if a.Name == name {
			return a, true
		}
	}
	return model.Agent{}, false
}

// Membership: a request to a board is what joins an agent to it. An agent
// that touched only board "t" is in "t"'s roster and absent from board
// "u"'s; an agent that touched both is in both.
func TestWhoBoard_Membership(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "u", Name: "u", Prefix: "U", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create u: %v", err)
	}
	if err := e.core.TouchAgent(e.ctx(), "t", "alice"); err != nil {
		t.Fatalf("touch t/alice: %v", err)
	}
	if err := e.core.TouchAgent(e.ctx(), "t", "bob"); err != nil {
		t.Fatalf("touch t/bob: %v", err)
	}
	if err := e.core.TouchAgent(e.ctx(), "u", "bob"); err != nil {
		t.Fatalf("touch u/bob: %v", err)
	}

	tAgents := e.whoBoard(t, "t")
	if _, ok := findAgent(tAgents, "alice"); !ok {
		t.Fatalf("alice (touched t) missing from t roster: %+v", tAgents)
	}
	if _, ok := findAgent(tAgents, "bob"); !ok {
		t.Fatalf("bob (touched t) missing from t roster: %+v", tAgents)
	}
	if _, ok := findAgent(tAgents, "carol"); ok {
		t.Fatalf("carol (never touched t) present in t roster: %+v", tAgents)
	}

	uAgents := e.whoBoard(t, "u")
	if _, ok := findAgent(uAgents, "bob"); !ok {
		t.Fatalf("bob (touched u) missing from u roster: %+v", uAgents)
	}
	if _, ok := findAgent(uAgents, "alice"); ok {
		t.Fatalf("alice (never touched u) present in u roster — cross-board bleed: %+v", uAgents)
	}
}

// Liveness is the per-board touch: bob touches t early and u later. After
// the window passes t's touch (but not u's), bob is dead on t and alive on
// u — the refusal that makes cross-board routing safe.
func TestWhoBoard_PerBoardLiveness(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "u", Name: "u", Prefix: "U", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create u: %v", err)
	}
	if err := e.core.TouchAgent(e.ctx(), "t", "bob"); err != nil {
		t.Fatalf("touch t/bob: %v", err)
	}
	e.clock.advance(LivenessWindow + 2*time.Minute)
	if err := e.core.TouchAgent(e.ctx(), "u", "bob"); err != nil {
		t.Fatalf("touch u/bob: %v", err)
	}

	a, ok := findAgent(e.whoBoard(t, "t"), "bob")
	if !ok {
		t.Fatalf("bob missing from t roster")
	}
	if a.Alive {
		t.Fatalf("bob touched t %s ago but reads alive on t: %+v", LivenessWindow+2*time.Minute, a)
	}
	b, ok := findAgent(e.whoBoard(t, "u"), "bob")
	if !ok {
		t.Fatalf("bob missing from u roster")
	}
	if !b.Alive {
		t.Fatalf("bob touched u 2 min ago but reads dead on u: %+v", b)
	}
}

// The response's last_seen is the per-board touch, not the global row's
// last_seen (the two diverge when the agent works on another board).
func TestWhoBoard_LastSeenIsPerBoardTouch(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "u", Name: "u", Prefix: "U", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create u: %v", err)
	}
	if err := e.core.TouchAgent(e.ctx(), "t", "bob"); err != nil {
		t.Fatalf("touch t/bob: %v", err)
	}
	touched := e.clock.now
	e.clock.advance(10 * time.Minute)
	if err := e.core.TouchAgent(e.ctx(), "u", "bob"); err != nil {
		t.Fatalf("touch u/bob: %v", err)
	}
	a, ok := findAgent(e.whoBoard(t, "t"), "bob")
	if !ok {
		t.Fatalf("bob missing from t roster")
	}
	if !a.LastSeen.Equal(touched) {
		t.Fatalf("t last_seen = %s, want the per-board touch %s (not the global %s)",
			a.LastSeen, touched, e.clock.now)
	}
}

// held/blocked are scoped to this board: bob holds a task on u, so on u he
// is active with the held task; on t (where he also touched) he holds
// nothing — a claim on another board does not park him here.
func TestWhoBoard_HeldScopedToBoard(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "u", Name: "u", Prefix: "U", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create u: %v", err)
	}
	key := e.add(t, "task", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "bob")
	// bob now holds t's task. Move him to u's roster without a u task.
	if err := e.core.TouchAgent(e.ctx(), "u", "bob"); err != nil {
		t.Fatalf("touch u/bob: %v", err)
	}

	a, ok := findAgent(e.whoBoard(t, "t"), "bob")
	if !ok {
		t.Fatalf("bob missing from t roster")
	}
	if a.HeldTask == nil || *a.HeldTask != key || a.State != AgentStateActive {
		t.Fatalf("bob on t: held=%v state=%s, want held=%s active", a.HeldTask, a.State, key)
	}
	b, ok := findAgent(e.whoBoard(t, "u"), "bob")
	if !ok {
		t.Fatalf("bob missing from u roster")
	}
	if b.HeldTask != nil || b.State != AgentStateIdle {
		t.Fatalf("bob on u: held=%v state=%s, want no hold / idle (the claim is t's)", b.HeldTask, b.State)
	}
}

// An assigned blocked row parks the agent on THAT board only.
func TestWhoBoard_BlockedScopedToBoard(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "u", Name: "u", Prefix: "U", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create u: %v", err)
	}
	key := e.add(t, "wait", nil).Key
	e.move(t, key, "ready", "", "carol")
	e.move(t, key, "in_progress", "", "carol")
	e.move(t, key, "blocked", "waiting on a human", "carol")
	if err := e.core.TouchAgent(e.ctx(), "u", "carol"); err != nil {
		t.Fatalf("touch u/carol: %v", err)
	}

	a, ok := findAgent(e.whoBoard(t, "t"), "carol")
	if !ok {
		t.Fatalf("carol missing from t roster")
	}
	if a.BlockedTask == nil || *a.BlockedTask != key || a.State != AgentStateParked {
		t.Fatalf("carol on t: blocked=%v state=%s, want parked on %s", a.BlockedTask, a.State, key)
	}
	b, ok := findAgent(e.whoBoard(t, "u"), "carol")
	if !ok {
		t.Fatalf("carol missing from u roster")
	}
	if b.BlockedTask != nil || b.State != AgentStateIdle {
		t.Fatalf("carol on u: blocked=%v state=%s, want no block / idle", b.BlockedTask, b.State)
	}
}

// Unknown board: the board-scoped read contract is NOT_FOUND (a roster for
// a board that does not exist is a client error, not an empty list).
func TestWhoBoard_UnknownBoard(t *testing.T) {
	e := newEnv(t, model.W1Default)
	_, err := e.core.WhoBoard(e.ctx(), "nope")
	if e2, ok := model.As(err); !ok || e2.Code != model.CodeNotFound {
		t.Fatalf("who nope: err = %v, want NOT_FOUND", err)
	}
}

// A board_agents row whose global agent row has since been deleted is
// skipped: the roster lists agents, not ghosts.
func TestWhoBoard_SkipsDeletedAgents(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if err := e.core.TouchAgent(e.ctx(), "t", "ghost"); err != nil {
		t.Fatalf("touch ghost: %v", err)
	}
	if ok, err := store.DeleteAgent(e.ctx(), e.core.db, "ghost"); err != nil {
		t.Fatalf("delete ghost: %v", err)
	} else if !ok {
		t.Fatal("delete ghost reported no row")
	}
	if a, ok := findAgent(e.whoBoard(t, "t"), "ghost"); ok {
		t.Fatalf("deleted agent still in the roster: %+v", a)
	}
}

// A storage fault while stamping the per-board touch (the table is
// missing): the mutation fails with an Internal error and rolls back — the touch
// rides the mutation's own transaction, so a failed stamp leaves no half
// of the mutation behind (the touch-or-fail invariant, M11 LIA-129).
func TestWhoBoard_TouchFaultRollsBack(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if _, err := e.core.db.ExecContext(e.ctx(), "DROP TABLE board_agents"); err != nil {
		t.Fatalf("drop board_agents: %v", err)
	}
	_, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{Title: "fault"}, "alice")
	if e2, ok := model.As(err); !ok || e2.Code != model.CodeInternal {
		t.Fatalf("create = %v, want an INTERNAL error (the per-board touch failed)", err)
	}
	var n int
	if err := e.core.db.QueryRowContext(e.ctx(), "SELECT COUNT(*) FROM tasks").Scan(&n); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	if n != 0 {
		t.Fatalf("tasks after a failed create = %d, want 0 (the tx rolled back)", n)
	}
}

// TestWhoUnaffectedByChannelRegistry — the touch-based reading is
// untouched (LIA-755's law): the held-channel registry is the routing
// gate's read surface only. Registering and clearing channels changes
// nothing about who's output — the byte-for-byte regression pin for the
// roster law (membership, liveness, held) beside the new routing
// surface.
func TestWhoUnaffectedByChannelRegistry(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.touchBoard(t, "alice")
	e.touchBoard(t, "bob")
	before := e.whoBoard(t, e.board)

	e.core.RegisterChannel(e.board, "alice")
	e.core.RegisterChannel(e.board, "bob")
	if !e.core.HasChannel(e.board, "alice") || !e.core.HasChannel(e.board, "bob") {
		t.Fatal("the registry did not hold the registered channels")
	}
	mid := e.whoBoard(t, e.board)
	e.core.UnregisterChannel(e.board, "alice")
	after := e.whoBoard(t, e.board)

	if !reflect.DeepEqual(before, mid) {
		t.Fatalf("registering channels changed who:\nbefore %+v\nmid    %+v", before, mid)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("clearing channels changed who:\nbefore %+v\nafter  %+v", before, after)
	}
}
