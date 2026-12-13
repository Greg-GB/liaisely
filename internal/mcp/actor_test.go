// SPDX-License-Identifier: AGPL-3.0-only

// actor_test.go — identity resolution for one tool call (LIA-160).
//
// The bug this file pins: on the streamable-HTTP face a caller holding a
// per-agent (locked) token could pass agent="<victim>" as a tool param and
// act as that victim, because actor() resolved param > ctx and the locked
// owner reached the context like any other identity. Resolution order is
// now locked > param > ctx > host: a locked identity outranks every
// caller-chosen value; the param still works for unlocked callers (shared
// token admin use, local mode, the shared default board).
package mcp

import (
	"context"
	"testing"
)

func str(s string) *string { return &s }

func TestActorResolutionOrder(t *testing.T) {
	h := New(nil, "host-agent", "", "test", nil)
	base := context.Background()
	withCtx := WithAgent(base, "ctx-agent")
	withLock := WithLockedAgent(withCtx, "locked-owner")

	cases := []struct {
		name  string
		ctx   context.Context
		param *string
		want  string
	}{
		{"host default when nothing else", base, nil, "host-agent"},
		{"ctx beats host", withCtx, nil, "ctx-agent"},
		{"param beats ctx (unlocked callers keep it)", withCtx, str("param-agent"), "param-agent"},
		{"locked beats param — the LIA-160 hole", withLock, str("victim"), "locked-owner"},
		{"locked beats ctx and host", withLock, nil, "locked-owner"},
		{"no locked marker, param alone", base, str("param-agent"), "param-agent"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := h.actor(c.ctx, c.param); got != c.want {
				t.Fatalf("actor = %q, want %q", got, c.want)
			}
		})
	}
}
