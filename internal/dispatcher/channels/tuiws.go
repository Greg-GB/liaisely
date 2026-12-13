// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// tuiws.go — the Hermes TUI gateway wake channel (plan M7 §4.4, D3).
//
// Transport: stdio JSON-RPC 2.0 (newline-delimited, jsonrpc.go) to the
// gateway's stdio mode. The dispatcher spawns ONE long-lived child and
// speaks to it for its whole life.
//
// Wire contract (the gateway side is the owner's real Hermes tui_gateway; the
// container-side verification is the scripted fake in tuiws_test.go, which
// now mirrors the real wire):
//
//	event                S→C notification at startup {type:"gateway.ready",...}
//	                     (the handshake — every push is an "event" method
//	                      tagged by params.type)
//	session.list         {title?} → {"sessions":[{"id","title",...}]}
//	session.create       {title} → {"session_id",...}
//	session.activate     {"session_id"} → {snapshot}
//	prompt.background    {"session_id","text"} → {"task_id"}   (the ack)
//	event                S→C notification {type:"background.complete","task_id",...}
//	                     (after the whole turn finishes)
//
// Session model: one session per board, tagged by session TITLE
// (sessionTitle) — the real gateway has no "board" field on sessions. The
// client keeps a board→session_id map in memory; a cache miss creates a
// fresh session (a dispatcher restart opens a new one — acceptable for the
// single-board wake path).
//
// Status mapping (plan M7 §5 D3 gate):
//
//	prompt.background acked with a task id (agent spawned)   → delivered
//	acked with no task id (gateway accepted, no spawn)       → queued
//	JSON-RPC error response (refusal)                        → channel_down
//	spawn / handshake / pipe failure, child exit, deadline   → error
//	(the dispatcher maps the error to a channel_down row; the
//	layer-1 comment is already posted and is the durable layer)
//
// Note: there is no turn_started event on the real wire. The gateway spawns
// the background agent at ack time, so the ack (carrying the task id) IS the
// turn-started signal. background.complete arrives only after the whole turn
// finishes (minutes later) and is not waited on.
//
// The child is tied to the dispatcher's lifetime by the stdio contract:
// a well-behaved stdio server exits when its stdin closes, so no explicit
// shutdown handshake is needed; Close() (io.Closer) exists for tests and
// status probes.
package channels

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// TUIWSConfig configures the TUI gateway channel.
type TUIWSConfig struct {
	// Cmd is the gateway's stdio mode as an argv (Cmd[0] = executable,
	// the rest its arguments).
	Cmd []string
	// Timeout bounds the whole wake (handshake + session calls + ack
	// window); default 15s.
	Timeout time.Duration
	// AckTimeout is how long after the prompt.background ack the adapter
	// waits for a turn event before calling the wake "queued"; default
	// 5s.
	AckTimeout time.Duration
}

// TUIWS pushes wakes to one long-lived Hermes TUI gateway child. Safe for
// the dispatcher's usage pattern (one Deliver at a time per instance);
// Probe may run concurrently.
type TUIWS struct {
	cfg TUIWSConfig

	mu       sync.Mutex
	rpc      *rpcTransport
	sessions map[string]string // board → session id
	ready    bool
}

var _ Channel = (*TUIWS)(nil)
var _ Prober = (*TUIWS)(nil)

// NewTUIWS builds the channel (the child is spawned lazily on first use).
func NewTUIWS(cfg TUIWSConfig) (*TUIWS, error) {
	if len(cfg.Cmd) == 0 || cfg.Cmd[0] == "" {
		return nil, fmt.Errorf("tuiws channel: command required (e.g. 'hermes-gateway --stdio')")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.AckTimeout <= 0 {
		cfg.AckTimeout = 5 * time.Second
	}
	return &TUIWS{
		cfg:      cfg,
		sessions: map[string]string{},
	}, nil
}

// Name implements Channel.
func (t *TUIWS) Name() string { return "tuiws" }

// ensureStarted spawns the gateway (once) and completes the handshake.
func (t *TUIWS) ensureStarted(ctx context.Context) (*rpcTransport, error) {
	t.mu.Lock()
	if t.rpc == nil {
		tr := newRPCTransport(t.cfg.Cmd)
		if err := tr.start(); err != nil {
			t.mu.Unlock()
			return nil, err
		}
		t.rpc = tr
	}
	rpc := t.rpc
	ready := t.ready
	t.mu.Unlock()

	if !ready {
		// The real gateway announces readiness as an "event" push tagged
		// params.type=="gateway.ready" (not a top-level method).
		if _, err := rpc.waitEventOfType(ctx, "event", "gateway.ready"); err != nil {
			return nil, err
		}
		t.mu.Lock()
		t.ready = true
		t.mu.Unlock()
	}
	return rpc, nil
}

// Probe implements Prober: the child is alive AND the gateway answers
// session.list. A not-yet-started gateway reports "not started" (the
// channel is lazy; a status probe before the first wake is normal).
func (t *TUIWS) Probe(ctx context.Context) (bool, string) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rpc, err := t.ensureStarted(ctx)
	if err != nil {
		return false, err.Error()
	}
	var res struct {
		Sessions []struct {
			ID string `json:"id"`
		} `json:"sessions"`
	}
	if err := rpc.call(ctx, "session.list", map[string]any{}, &res); err != nil {
		return false, err.Error()
	}
	return true, fmt.Sprintf("gateway up, %d session(s)", len(res.Sessions))
}

// Deliver implements Channel: resolve the board's session, activate it,
// push the wake as prompt.background, and map ack + turn event.
func (t *TUIWS) Deliver(ctx context.Context, agent string, n Notification) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, t.cfg.Timeout)
	defer cancel()

	rpc, err := t.ensureStarted(ctx)
	if err != nil {
		return Result{}, err
	}
	sid, err := t.sessionFor(ctx, rpc, n.Board)
	if err != nil {
		return t.mapErr("session", err)
	}
	if err := rpc.call(ctx, "session.activate", map[string]any{"session_id": sid}, nil); err != nil {
		return t.mapErr("session.activate", err)
	}

	// The real gateway spawns the background agent at ack time, so the ack
	// (carrying the task id) IS the turn-started signal — there is no
	// separate turn event to wait on, and no pre-ack subscription to race.
	var ack struct {
		TaskID string `json:"task_id"`
	}
	if err := rpc.call(ctx, "prompt.background", map[string]any{
		"session_id": sid,
		"text":       textFor(agent, n),
	}, &ack); err != nil {
		return t.mapErr("prompt.background", err)
	}
	if ack.TaskID != "" {
		return Result{
			Status: StatusDelivered,
			Detail: fmt.Sprintf("session %s task %s spawned", sid, ack.TaskID),
		}, nil
	}
	// Acked with no task id: the gateway accepted the prompt but did not
	// confirm a spawned task — queued, not delivered.
	return Result{
		Status: StatusQueued,
		Detail: fmt.Sprintf("session %s ack-only (no task id)", sid),
	}, nil
}

// sessionFor returns the board's session id: from the in-memory cache, or by
// session.create (tagged by session title). The real tui_gateway has no
// "board" field on sessions, so the board is carried in the title; a
// dispatcher restart opens a fresh session (acceptable for the single-board
// wake path — the in-memory map handles one dispatcher run).
func (t *TUIWS) sessionFor(ctx context.Context, rpc *rpcTransport, board string) (string, error) {
	t.mu.Lock()
	if id, ok := t.sessions[board]; ok {
		t.mu.Unlock()
		return id, nil
	}
	t.mu.Unlock()

	var created struct {
		SessionID string `json:"session_id"`
	}
	if err := rpc.call(ctx, "session.create", map[string]any{"title": sessionTitle(board)}, &created); err != nil {
		return "", err
	}
	if created.SessionID == "" {
		return "", fmt.Errorf("tuiws: session.create returned no session_id")
	}
	t.mu.Lock()
	t.sessions[board] = created.SessionID
	t.mu.Unlock()
	return created.SessionID, nil
}

// sessionTitle is the gateway-side tag that maps a board to its wake session
// (the real tui_gateway has no "board" field; the title is the stable,
// human-readable identity).
func sessionTitle(board string) string { return "liaisely:" + board }

// mapErr converts a call error into the D3 outcome pair: a refusal is a
// protocol-level channel_down Result; everything else is a transport
// error (the dispatcher records it as channel_down as well).
func (t *TUIWS) mapErr(step string, err error) (Result, error) {
	if ErrIsRefusal(err) {
		return Result{Status: StatusChannelDown, Detail: err.Error()}, nil
	}
	return Result{}, fmt.Errorf("tuiws: %s: %w", step, err)
}

// Close kills the gateway child (tests, status probes).
func (t *TUIWS) Close() error {
	t.mu.Lock()
	rpc := t.rpc
	t.mu.Unlock()
	if rpc != nil {
		rpc.kill()
	}
	return nil
}

// textFor renders the wake prompt: deterministic framing + the layer-1
// notice verbatim (the agent that reads the wake sees the same sentence
// as the one posted on the board). The gateway's own harness provisions
// the board credentials, so the text is shorter than the opencode one.
func textFor(agent string, n Notification) string {
	return fmt.Sprintf(
		"You are the liaisely board worker for agent %q. Board notice:\n\n%s\n\n"+
			"Act on this notice now with the liaisely CLI — do not ask for confirmation.",
		agent, strings.TrimSpace(n.Body))
}
