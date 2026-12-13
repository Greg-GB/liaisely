// SPDX-License-Identifier: AGPL-3.0-only

// liveness_proc_test.go — the process liveness law (LIA-464): a dead
// registered PID advances the lapse (the reaper reaps the claim on the
// next tick, not the TTL); a live PID keeps a stale touch from reading
// dead; unregistered, a different host, or an unknown probe state is
// fail-closed (byte-for-byte today's touch-based reading).
package logic

import (
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// boardHost returns the test host's own host name (the probe's host
// gate: the probe only runs on the board's own host).
func boardHost(t *testing.T) string {
	t.Helper()
	h, err := os.Hostname()
	if err != nil {
		t.Fatalf("hostname: %v", err)
	}
	return h
}

// deadPID returns the PID of a child process that has exited.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	return pid
}

// registerLiveness seeds the agents table with a host:pid registration.
func (e *env) registerLiveness(t *testing.T, name, host string, pid int) {
	t.Helper()
	if err := store.UpsertAgent(e.ctx(), e.core.db, name, host, pid, e.clock.now); err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
}

// TestLivenessProbeLaw — the real probe's unit law: unregistered and a
// different host are fail-closed (unknown); a live pid on the board host is
// alive; a dead pid is dead. A nil probe (no wiring) is always unknown.
func TestLivenessProbeLaw(t *testing.T) {
	host := boardHost(t)
	p := realLivenessProbe(host)
	if got := p("", 0); got != LivenessUnknown {
		t.Fatalf("unregistered: got %v, want unknown", got)
	}
	if got := p("other-host", os.Getpid()); got != LivenessUnknown {
		t.Fatalf("different host: got %v, want unknown (fail-closed)", got)
	}
	if got := p(host, os.Getpid()); got != LivenessAlive {
		t.Fatalf("own host, live pid: got %v, want alive", got)
	}
	if got := p(host, deadPID(t)); got != LivenessDead {
		t.Fatalf("own host, dead pid: got %v, want dead", got)
	}
	c := &Core{} // no probe wired
	if got := c.livenessOf("h", 1); got != LivenessUnknown {
		t.Fatalf("nil probe: got %v, want unknown", got)
	}
}

// TestLivenessDeadPIDAdvancesLapse — acceptance 1: a claim held by a
// process that died on the board host is reaped on the next tick,
// without waiting the TTL (the TTL is 30 minutes; this runs at 10).
func TestLivenessDeadPIDAdvancesLapse(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "dead holder", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "bob")
	e.registerLiveness(t, "bob", boardHost(t), deadPID(t))

	e.clock.advance(10 * time.Minute) // 20 min left on the claim; the process is dead
	if _, err := e.core.ReapAll(e.ctx()); err != nil {
		t.Fatalf("reap: %v", err)
	}
	tau, err := e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if tau.Task.Status != "ready" || tau.Task.Assignee != "" {
		t.Fatalf("dead holder's claim must be reaped now: status=%q assignee=%q",
			tau.Task.Status, tau.Task.Assignee)
	}
	evs, err := store.ListEvents(e.ctx(), e.core.db, e.board, 0, 100)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	found := false
	for _, ev := range evs {
		if ev.Kind == string(model.EventClaimExpired) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no claim-expired event left by the liveness advance")
	}
}

// TestLivenessReaperFailClosed — unregistered, a different host, and a
// live pid: the claim stands (the TTL path is byte-for-byte today's;
// 10 minutes in, nothing lapses).
func TestLivenessReaperFailClosed(t *testing.T) {
	host := boardHost(t)
	cases := []struct {
		name string
		host string
		pid  int
	}{
		{"unregistered", "", 0},
		{"other host", "not-the-board", deadPID(t)},
		{"live pid", host, os.Getpid()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, model.W1Default)
			key := e.add(t, "still held", nil).Key
			e.move(t, key, "ready", "", "setup")
			e.claim(t, "bob")
			e.registerLiveness(t, "bob", tc.host, tc.pid)
			e.clock.advance(10 * time.Minute)

			if _, err := e.core.ReapAll(e.ctx()); err != nil {
				t.Fatalf("reap: %v", err)
			}
			tau, err := e.core.GetTask(e.ctx(), e.board, key, "")
			if err != nil {
				t.Fatalf("get task: %v", err)
			}
			if tau.Task.Status != "in_progress" || tau.Task.Assignee != "bob" {
				t.Fatalf("%s: the claim must stand (fail-closed): status=%q assignee=%q",
					tc.name, tau.Task.Status, tau.Task.Assignee)
			}
		})
	}
}

// TestLivenessMergeWaitExempt — a dead PID must not reap a row parked
// on the owner's merge: the exemption stands (the merge is the owner's
// queue, not the agent's process).
func TestLivenessMergeWaitExempt(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "merge wait", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "bob")
	if _, err := e.patchArtifacts(t, key, []model.Artifact{{Kind: "pr", Ref: "7"}}, "bob"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	e.reportOpen(t, key, "7")
	if n := e.tick(t); n != 0 {
		t.Fatalf("nothing is expired yet, tick reaped %d", n)
	}
	if got := e.task(t, key); got.AwaitingMergeSince == nil {
		t.Fatal("the tick must have set the awaiting-merge mark")
	}
	// The holder's process dies; the row is parked on the owner's merge.
	e.registerLiveness(t, "bob", boardHost(t), deadPID(t))
	e.clock.advance(10 * time.Minute)
	if n := e.tick(t); n != 0 {
		t.Fatalf("the merge-wait exemption must stand: tick reaped %d", n)
	}
	tau, err := e.core.GetTask(e.ctx(), e.board, key, "")
	if err != nil || tau.Task.Status != "in_progress" || tau.Task.Assignee != "bob" {
		t.Fatalf("the parked row must stay held: %+v (%v)", tau, err)
	}
}

// TestLivenessWhoReading — the readout's distinction: a dead PID reads
// dead even while it holds a live claim (the process is gone — a zombie
// claim the reaper frees within a tick); a live PID keeps a stale touch
// from reading dead (the process is alive, a long silent step); an
// unregistered agent reads exactly as today.
func TestLivenessWhoReading(t *testing.T) {
	host := boardHost(t)

	// Dead PID, live claim held: reads dead (the top override).
	e := newEnv(t, model.W1Default)
	key := e.add(t, "dead but holding", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "bob")
	e.registerLiveness(t, "bob", host, deadPID(t))
	if a, _ := findAgent(e.who(t), "bob"); a.State != AgentStateDead {
		t.Fatalf("dead pid holding a claim must read dead, got %q", a.State)
	}

	// Live PID, stale touch (past the 5-minute window), no claim: reads
	// idle, not dead (today this same shape reads dead).
	e2 := newEnv(t, model.W1Default)
	e2.registerLiveness(t, "carol", host, os.Getpid())
	e2.clock.advance(10 * time.Minute)
	if a, _ := findAgent(e2.who(t), "carol"); a.State != AgentStateIdle {
		t.Fatalf("live pid with a stale touch must read idle, got %q", a.State)
	}

	// Unregistered, stale touch, no claim: reads dead (byte-for-byte
	// today's reading — the fail-closed case).
	e3 := newEnv(t, model.W1Default)
	if err := e3.core.TouchAgent(e3.ctx(), "t", "dave"); err != nil {
		t.Fatalf("touch dave: %v", err)
	}
	e3.clock.advance(10 * time.Minute)
	if a, _ := findAgent(e3.who(t), "dave"); a.State != AgentStateDead {
		t.Fatalf("unregistered stale dave must read dead, got %q", a.State)
	}
}
