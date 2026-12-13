// SPDX-License-Identifier: AGPL-3.0-only

// channel_test.go — the held-channel registry unit pins
// (docs/dispatcher-engagement.md §1/§4, LIA-755): the registry is
// in-process and ephemeral — who is long-polling, as which agent
// identity, per board. It is the routing gate's read surface
// (HasChannel is the reachability proof the delivery outcome reads);
// it is NOT a touch surface — the touch-based reading (who, the
// dead-reviewer reflex) never reads it.
package logic

import (
	"fmt"
	"sync"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// TestChannelRegistry — the registry's core contract: register is the
// hold, has is the gate's proof, unregister is the release. Idempotent
// in both directions; per-board and per-identity by law — an empty
// board (the global log) and an empty identity record nothing, so a
// global poll can never count as someone's channel.
func TestChannelRegistry(t *testing.T) {
	r := newChannelRegistry()

	if r.has("b", "a") {
		t.Fatal("fresh registry reports a held channel")
	}

	r.register("b", "a")
	if !r.has("b", "a") {
		t.Fatal("registered channel not visible to has")
	}

	// Idempotent: re-registering is a no-op (nothing to double, nothing
	// to leak).
	r.register("b", "a")
	if !r.has("b", "a") {
		t.Fatal("re-register lost the channel")
	}

	// Per-board: the same identity on another board is a different
	// channel, and registering one never touches the other.
	if r.has("other", "a") {
		t.Fatal("channel leaked across boards before registration")
	}
	r.register("other", "a")
	if !r.has("b", "a") || !r.has("other", "a") {
		t.Fatal("board isolation broken")
	}

	// Per-identity: a board's other agent holds no channel.
	if r.has("b", "z") {
		t.Fatal("channel leaked across identities")
	}

	// Unregister clears; idempotent (clearing an absent channel, on a
	// board that never had one, is a no-op).
	r.unregister("b", "a")
	if r.has("b", "a") {
		t.Fatal("unregister left the channel held")
	}
	r.unregister("b", "a")
	r.unregister("nowhere", "nobody")

	// The law's exclusions: an empty board (the global log) and an
	// empty identity record nothing.
	r.register("", "a")
	r.register("b", "")
	if r.has("", "a") || r.has("b", "") || r.has("b", "a") {
		t.Fatal("empty board/identity must record nothing")
	}
}

// TestChannelRegistryConcurrent — the registry sits on the hot path of
// every long-poll open/close and of every publish (the delivery gate
// reads it mid-publish); the mutex contract is pinned by a parallel
// walk (the suite runs under -race).
func TestChannelRegistryConcurrent(t *testing.T) {
	r := newChannelRegistry()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			board := fmt.Sprintf("b%d", i%3)
			agent := fmt.Sprintf("a%d", i%4)
			for j := 0; j < 50; j++ {
				r.register(board, agent)
				r.has(board, agent)
				r.unregister(board, agent)
			}
		}(i)
	}
	wg.Wait()
}

// TestCoreChannelSeams — the Core's seams over the registry:
// register/unregister/has route to it, and a Core without a registry
// (the fixture shape) is total — has is false and the set/clear seams
// are no-ops (a nil registry must never panic a seam call).
func TestCoreChannelSeams(t *testing.T) {
	c := &Core{} // no registry: the nil shape
	if c.HasChannel("b", "a") {
		t.Fatal("nil registry reports a held channel")
	}
	c.RegisterChannel("b", "a")   // must not panic
	c.UnregisterChannel("b", "a") // must not panic
	if c.HasChannel("b", "a") {
		t.Fatal("nil registry gained a channel")
	}

	e := newEnv(t, model.W1Default)
	e.core.RegisterChannel(e.board, "a1")
	if !e.core.HasChannel(e.board, "a1") {
		t.Fatal("registered channel not visible through the seam")
	}
	if e.core.HasChannel("other", "a1") {
		t.Fatal("seam leaked the channel across boards")
	}
	e.core.UnregisterChannel(e.board, "a1")
	if e.core.HasChannel(e.board, "a1") {
		t.Fatal("unregister through the seam left the channel held")
	}
}
