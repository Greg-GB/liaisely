// SPDX-License-Identifier: AGPL-3.0-only

// liveness_claim_test.go — the claim law of liveness (M13, LIA-344):
// an agent is alive when it touched the board within LivenessWindow OR it
// holds a claim that has not expired. The board already knows the claim is
// valid; an agent mid-work on a long silent step (a test run, a build) must
// not read dead while its claim stands. The claim check is per-board: the
// held-task row carries the board, so a claim on another board does not
// keep the agent alive here.
package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// who is the global roster with a test-failing error.
func (e *env) who(t *testing.T) []model.Agent {
	t.Helper()
	agents, err := e.core.Who(e.ctx())
	if err != nil {
		t.Fatalf("who: %v", err)
	}
	return agents
}

// Predicate 1: no board traffic for 10 minutes (past the 5-minute window)
// but 20 minutes left on the claim (the 30-minute W1 TTL) renders the agent
// alive — on both the per-board and the global read.
func TestLivenessHeldClaimKeepsAlive(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "long silent step", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "bob")
	e.clock.advance(10 * time.Minute) // silent; 20 min left on the claim

	a, ok := findAgent(e.whoBoard(t, "t"), "bob")
	if !ok {
		t.Fatalf("bob missing from the t roster")
	}
	if !a.Alive || a.State != AgentStateActive || a.HeldTask == nil || *a.HeldTask != key {
		t.Fatalf("per-board: silent bob with 20 min left on the claim must read alive and active: %+v", a)
	}
	g, ok := findAgent(e.who(t), "bob")
	if !ok {
		t.Fatalf("bob missing from the global roster")
	}
	if !g.Alive || g.State != AgentStateActive {
		t.Fatalf("global: silent bob with 20 min left on the claim must read alive: %+v", g)
	}
}

// Predicate 2: the same shape after the claim has expired — the traffic law
// alone applies again: stale touch, no held task, dead.
func TestLivenessExpiredClaimGoesDead(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "timed out", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "bob")
	e.clock.advance(35 * time.Minute) // past the 30-min TTL and the window

	a, ok := findAgent(e.whoBoard(t, "t"), "bob")
	if !ok {
		t.Fatalf("bob missing from the t roster")
	}
	if a.Alive || a.State != AgentStateDead || a.HeldTask != nil {
		t.Fatalf("bob after its claim expired must read dead with no held task: %+v", a)
	}
}

// Predicate 3: fresh traffic and no claim renders alive and idle —
// byte-for-byte today's case (the law only adds the claim half).
func TestLivenessFreshTrafficNoClaim(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if err := e.core.TouchAgent(e.ctx(), "t", "alice"); err != nil {
		t.Fatalf("touch alice: %v", err)
	}
	a, ok := findAgent(e.whoBoard(t, "t"), "alice")
	if !ok {
		t.Fatalf("alice missing from the t roster")
	}
	if !a.Alive || a.State != AgentStateIdle || a.HeldTask != nil {
		t.Fatalf("fresh alice must read alive and idle: %+v", a)
	}
}
