// SPDX-License-Identifier: AGPL-3.0-only

// liveness.go — roster registration outside of board mutations (P4).
//
// The engine already upserts the actor inside every mutating transaction
// (touchAgentTx), so local-mode rosters track real work. Server mode adds
// a second, TouchAgent, for the transport layer: EVERY authenticated request
// carrying an identity refreshes it, so `who` shows agents that are merely
// reading (or long-polling) the board. The two paths are idempotent — the
// upsert is keyed on name with last_seen = now — so a mutation that both
// touches and mutates simply stamps the roster twice with the same clock.
//
// Both paths also stamp the per-board touch (board_agents, M11, LIA-129):
// the board-scoped roster's liveness, and the dispatcher's cross-board
// refusal. A request that names no board (a global route) stamps the global
// row only.
package logic

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strconv"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// TouchAgent registers (or refreshes) the agent's liveness. It runs its
// own tiny write transaction — it is called from the request path, outside
// any board mutation. Empty actors and the board itself are no-ops (the
// board is not an agent). board is the request's board ("" for global
// routes): the per-board touch is stamped only when it names one.
//
// LIA-464: the request may carry the client's own host:pid (the
// X-Liaisely-Host / X-Liaisely-PID headers, set on the context by the
// transport layer): they ride this upsert alongside last_seen.
func (c *Core) TouchAgent(ctx context.Context, board, agent string) error {
	if agent == "" || agent == boardActor {
		return nil
	}
	host, pid := ClientLiveness(ctx)
	now := c.clock.Now()
	return store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		if c.isOperatorActor(ctx, tx, agent) || c.isAccountActor(ctx, tx, agent) {
			// LIA-282: operators take no part in liveness (authority,
			// not a worker) — no global row, no per-board touch. LIA-153:
			// accounts (the mode B owners) the same — they are humans,
			// not workers: no agents-table row, no who entry.
			return nil
		}
		if err := store.UpsertAgent(ctx, tx, agent, host, pid, now); err != nil {
			// The name-shape law (roster hygiene): a malformed name is a
			// client bug — a BAD_REQUEST naming the name, not a 500 (the
			// row is refused, nothing is written).
			if errors.Is(err, store.ErrBadAgentName) {
				return model.New(model.CodeBadRequest, err.Error())
			}
			return err
		}
		return store.TouchAgentBoard(ctx, tx, board, agent, now)
	})
}

// ---- LIA-464: the process liveness law --------------------------------------
//
// The roster's touch-based reading (last_seen within the window, or a
// held unexpired claim) cannot see a process that died mid-step: the
// claim lapses on its TTL (30 minutes by default). This law sharpens it
// with the agent's own process registration:
//
//   - the agent CLI registers its host:pid with the liveness traffic
//     (opt-in: a client that sends neither is untouched — the stored
//     registration stays '' / 0 and every reading below is
//     byte-for-byte today's)
//   - the board probes the PID ONLY when the registered host is the
//     board's own host (a single-container deployment): a process on
//     another host is invisible to the probe — fail-closed, the
//     touch-based reading stands
//   - the probe may ADVANCE a lapse, never extend one: a dead PID lets
//     the reaper reap the claim now (the next tick, not the TTL); an
//     alive PID changes nothing the TTL does not already do. The TTL
//     remains the arbiter
//   - fail-closed everywhere: unregistered, a different host, or an
//     unknown probe state leaves the touch-based path byte-identical
//
// The who readout gains the distinction: a dead PID reads dead (the
// process is gone — a held claim is a zombie the reaper frees within a
// tick); a live PID keeps a stale touch from reading dead (the process
// is alive; a long silent step is not a death). A live PID on a blocked
// row reads parked, as today.

// LivenessState is one probe answer.
type LivenessState string

const (
	LivenessAlive   LivenessState = "alive"
	LivenessDead    LivenessState = "dead"
	LivenessUnknown LivenessState = "unknown" // fail-closed: the touch-based reading stands
)

// LivenessProbe answers one (host, pid) registration. Tests swap it
// (SetLiveness); New wires the real probe (realLivenessProbe).
type LivenessProbe func(host string, pid int) LivenessState

// realLivenessProbe is the production probe: the host gate first
// (fail-closed on another host or an unresolvable board host), then the
// platform PID check (probePID).
func realLivenessProbe(boardHost string) LivenessProbe {
	return func(host string, pid int) LivenessState {
		if host == "" || pid <= 0 {
			return LivenessUnknown
		}
		if boardHost == "" || host != boardHost {
			return LivenessUnknown
		}
		return probePID(pid)
	}
}

// SetLiveness swaps the probe (tests; nil = no probe, every reading
// falls back to the touch-based law).
func (c *Core) SetLiveness(p LivenessProbe) { c.liveness = p }

// clientLivenessKey carries the request's own host:pid registration
// (LIA-464): the transport layer sets it from the
// X-Liaisely-Host / X-Liaisely-PID headers; the liveness paths (the
// TouchAgent request path and touchAgentTx's mutation path) read it.
type clientLivenessKey struct{}

// WithClientLiveness attaches the request's host:pid registration to the
// context (both empty/zero = the client does not register — the context
// is left unchanged and the law is byte-for-byte today's).
func WithClientLiveness(ctx context.Context, host string, pid int) context.Context {
	if host == "" || pid <= 0 {
		return ctx
	}
	return context.WithValue(ctx, clientLivenessKey{}, clientLiveness{host: host, pid: pid})
}

type clientLiveness struct {
	host string
	pid  int
}

// ClientLiveness reads the request's host:pid registration ("" / 0 when
// the client did not send it).
func ClientLiveness(ctx context.Context) (string, int) {
	v, _ := ctx.Value(clientLivenessKey{}).(clientLiveness)
	return v.host, v.pid
}

// SetClientLiveness parses the two registration headers (the transport
// layer's entry point): absent or malformed values are treated as
// "not registered" (fail-closed: a malformed pid must not become 1).
func SetClientLiveness(ctx context.Context, hostHeader, pidHeader string) context.Context {
	pid, err := strconv.Atoi(pidHeader)
	if err != nil {
		pid = 0
	}
	return WithClientLiveness(ctx, hostHeader, pid)
}

// livenessOf runs the board's probe for one stored registration
// (LivenessUnknown when no probe is wired — the fixtures' default).
func (c *Core) livenessOf(host string, pid int) LivenessState {
	if c.liveness == nil {
		return LivenessUnknown
	}
	return c.liveness(host, pid)
}

// boardHost is the board's own host name (the probe's host gate):
// resolved once at construction; "" when unresolvable (fail-closed:
// nothing is ever probed).
func defaultBoardHost() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}
