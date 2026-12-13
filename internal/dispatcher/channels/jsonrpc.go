// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// jsonrpc.go — the shared stdio JSON-RPC 2.0 client behind the D3
// channels (plan M7 §4.4): the tuiws gateway (one long-lived child)
// speaks newline-delimited JSON-RPC over a spawned process's stdio, so
// the frame plumbing, request/response correlation, notification
// dispatch, and child-exit detection live here once.
//
// Frame shape (both transports):
//
//	request      {"jsonrpc":"2.0","id":N,"method":"M","params":{...}}
//	response     {"jsonrpc":"2.0","id":N,"result":{...}}
//	refusal      {"jsonrpc":"2.0","id":N,"error":{"code":C,"message":"M"}}
//	notification {"jsonrpc":"2.0","method":"M","params":{...}}   (no id)
//
// Outcome mapping used by the adapters (D3 gate): a REFUSAL (a well-formed
// JSON-RPC error response) is a protocol-level channel_down (Result); a
// TRANSPORT failure (spawn, pipe, child exit, deadline) is a Go error —
// the dispatcher maps the error to a channel_down delivery row, layer 1
// untouched.
package channels

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
)

// rpcMsg is one JSON-RPC 2.0 frame (request, response, or notification).
// Outgoing frames carry the jsonrpc constant ("2.0"); decoding is lenient
// about its presence (a gateway that omits it still works).
type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      *uint64         `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// rpcError is the error member of a refusal response.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// rpcRefusal is a protocol-level refusal: the child answered with a
// well-formed JSON-RPC error. Adapters map it to StatusChannelDown.
type rpcRefusal struct {
	Method  string
	Code    int
	Message string
}

func (e *rpcRefusal) Error() string {
	return fmt.Sprintf("%s refused (code %d): %s", e.Method, e.Code, e.Message)
}

// ErrIsRefusal reports whether err is a *rpcRefusal.
func ErrIsRefusal(err error) bool {
	var r *rpcRefusal
	return errors.As(err, &r)
}

// paramsInto unmarshals a notification's params into v.
func paramsInto(m rpcMsg, v any) error {
	if len(m.Params) == 0 {
		return fmt.Errorf("notification carried no params")
	}
	if err := json.Unmarshal(m.Params, v); err != nil {
		return fmt.Errorf("bad notification params: %w", err)
	}
	return nil
}

// rpcTransport is one JSON-RPC client bound to a spawned child process:
// newline-delimited frames on stdin/stdout, responses correlated by id,
// server notifications dispatched to a single subscriber per method
// (buffered; a full buffer stashes the notification until the subscriber
// attaches), and child exit surfaced on Done(). The dispatcher's usage
// pattern is one in-flight call at a time per instance; calls are
// individually synchronized anyway, so a Probe racing a Deliver is safe.
type rpcTransport struct {
	argv  []string
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{} // closed when the child's stdio ends

	mu     sync.Mutex
	nextID uint64
	pend   map[uint64]chan rpcMsg // in-flight responses, by id
	subs   map[string]chan rpcMsg // one notification subscriber per method
	stash  map[string][]rpcMsg    // notifications waiting for a subscriber
	dead   bool
}

// newRPCTransport builds an unstarted transport for argv (argv[0] = the
// executable, the rest its arguments).
func newRPCTransport(argv []string) *rpcTransport {
	return &rpcTransport{
		argv:  argv,
		done:  make(chan struct{}),
		pend:  map[uint64]chan rpcMsg{},
		subs:  map[string]chan rpcMsg{},
		stash: map[string][]rpcMsg{},
	}
}

// start spawns the child and begins reading its stdio. The child's stderr
// goes to /dev/null (a full stderr pipe would block a gateway that logs).
func (t *rpcTransport) start() error {
	cmd := exec.Command(t.argv[0], t.argv[1:]...)
	cmd.Stderr = nil
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("stdio rpc: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdio rpc: stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("stdio rpc: spawn %v: %w", t.argv, err)
	}
	t.mu.Lock()
	t.cmd = cmd
	t.stdin = stdin
	t.mu.Unlock()
	go t.read(stdout)
	return nil
}

// read is the child's stdio pump: route responses to their callers and
// notifications to subscribers; on EOF/error reap the child.
func (t *rpcTransport) read(stdout io.Reader) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m rpcMsg
		if err := json.Unmarshal(line, &m); err != nil {
			continue // a malformed frame is noise, not a protocol outcome
		}
		if m.ID != nil && m.Method == "" {
			// response: deliver to the waiting caller (buffered 1; the id
			// is unique, so no one else can take it)
			t.mu.Lock()
			ch, ok := t.pend[*m.ID]
			t.mu.Unlock()
			if ok {
				ch <- m
			}
			continue
		}
		if m.Method != "" {
			t.dispatch(m)
		}
	}
	t.finish()
}

// finish marks the child dead, reaps it, and closes Done. Pending calls
// observe Done (they never receive a synthetic frame — a refusal-shaped
// frame would be misread as protocol-level).
func (t *rpcTransport) finish() {
	t.mu.Lock()
	if t.dead {
		t.mu.Unlock()
		return
	}
	t.dead = true
	cmd := t.cmd
	t.mu.Unlock()
	close(t.done)
	if cmd != nil {
		_ = cmd.Wait() // the reader owns the reap
	}
}

// dispatch delivers one notification to its method's subscriber, stashing
// it until one attaches (the buffered subscriber channel absorbs bursts).
func (t *rpcTransport) dispatch(m rpcMsg) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ch, ok := t.subs[m.Method]; ok {
		select {
		case ch <- m:
			return
		default:
		}
	}
	t.stash[m.Method] = append(t.stash[m.Method], m)
}

// subscribe attaches a single subscriber to a method's notifications,
// draining anything already stashed. Returns the channel and a cleanup
// func (unsubscribe; remaining notifications are dropped — best effort).
// Subscribe twice for one method is a bug; the second call gets an error.
func (t *rpcTransport) subscribe(method string) (<-chan rpcMsg, func(), error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dead {
		return nil, nil, fmt.Errorf("stdio rpc: child already exited")
	}
	if _, ok := t.subs[method]; ok {
		return nil, nil, fmt.Errorf("stdio rpc: %s already subscribed", method)
	}
	ch := make(chan rpcMsg, 64)
	for _, m := range t.stash[method] {
		select {
		case ch <- m:
		default:
		}
	}
	delete(t.stash, method)
	t.subs[method] = ch
	cleanup := func() {
		t.mu.Lock()
		if t.subs[method] == ch {
			delete(t.subs, method)
		}
		t.mu.Unlock()
	}
	return ch, cleanup, nil
}

// call performs one request/response round-trip. A JSON-RPC error
// response returns a *rpcRefusal (protocol-level channel_down); spawn
// failures, pipe errors, child exit, and deadlines return other errors
// (transport-level → also channel_down at the dispatcher).
func (t *rpcTransport) call(ctx context.Context, method string, params, result any) error {
	t.mu.Lock()
	if t.dead {
		t.mu.Unlock()
		return fmt.Errorf("stdio rpc: %s: child already exited", method)
	}
	id := t.nextID
	t.nextID++
	ch := make(chan rpcMsg, 1)
	t.pend[id] = ch
	stdin := t.stdin
	t.mu.Unlock()

	frame := rpcMsg{JSONRPC: "2.0", ID: &id, Method: method}
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.dropPending(id)
			return fmt.Errorf("stdio rpc: encode %s: %w", method, err)
		}
		frame.Params = b
	}
	b, err := json.Marshal(frame)
	if err != nil {
		t.dropPending(id)
		return err
	}
	if _, err := stdin.Write(append(b, '\n')); err != nil {
		t.dropPending(id)
		return fmt.Errorf("stdio rpc: write %s: %w", method, err)
	}

	var m rpcMsg
	select {
	case m = <-ch:
	case <-t.done:
		t.dropPending(id)
		return fmt.Errorf("stdio rpc: %s: child process exited", method)
	case <-ctx.Done():
		t.dropPending(id)
		return fmt.Errorf("stdio rpc: %s: %w", method, ctx.Err())
	}
	if m.Error != nil {
		return &rpcRefusal{Method: method, Code: m.Error.Code, Message: m.Error.Message}
	}
	if result != nil && len(m.Result) > 0 {
		if err := json.Unmarshal(m.Result, result); err != nil {
			return fmt.Errorf("stdio rpc: bad %s response: %w", method, err)
		}
	}
	return nil
}

// dropPending removes a caller that went away (timeout/cancel) so the
// response pump never blocks on a dead channel.
func (t *rpcTransport) dropPending(id uint64) {
	t.mu.Lock()
	delete(t.pend, id)
	t.mu.Unlock()
}

// waitEvent blocks for one notification of method (draining the stash
// first, via the subscriber) or the deadline.
func (t *rpcTransport) waitEvent(ctx context.Context, method string) (rpcMsg, error) {
	ch, cleanup, err := t.subscribe(method)
	if err != nil {
		return rpcMsg{}, err
	}
	defer cleanup()
	select {
	case m := <-ch:
		return m, nil
	case <-t.done:
		return rpcMsg{}, fmt.Errorf("stdio rpc: child exited waiting for %s", method)
	case <-ctx.Done():
		return rpcMsg{}, fmt.Errorf("stdio rpc: timeout waiting for %s: %w", method, ctx.Err())
	}
}

// waitEventOfType blocks for one notification of method whose params carry
// the given "type" tag, or the deadline. The real TUI gateway multiplexes
// every push onto a single "event" method and tags it with params.type
// (gateway.ready, background.complete, ...), so a bare waitEvent("event")
// could return the wrong push; this filters by the tag. Non-matching
// notifications are consumed and dropped (fine at handshake time, where
// only the tagged push matters).
func (t *rpcTransport) waitEventOfType(ctx context.Context, method, eventType string) (rpcMsg, error) {
	ch, cleanup, err := t.subscribe(method)
	if err != nil {
		return rpcMsg{}, err
	}
	defer cleanup()
	for {
		select {
		case m := <-ch:
			var p struct {
				Type string `json:"type"`
			}
			if len(m.Params) > 0 {
				_ = json.Unmarshal(m.Params, &p)
			}
			if p.Type == eventType {
				return m, nil
			}
		case <-t.done:
			return rpcMsg{}, fmt.Errorf("stdio rpc: child exited waiting for %s/%s", method, eventType)
		case <-ctx.Done():
			return rpcMsg{}, fmt.Errorf("stdio rpc: timeout waiting for %s/%s: %w", method, eventType, ctx.Err())
		}
	}
}

// Done is closed when the child's stdio ends (exit or pipe error).
func (t *rpcTransport) Done() <-chan struct{} { return t.done }

// IsDead reports whether the child's stdio has ended.
func (t *rpcTransport) IsDead() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dead
}

// kill terminates the child (adapter cleanup; idempotent). The stdio pump
// observes the EOF and reaps.
func (t *rpcTransport) kill() {
	t.mu.Lock()
	cmd := t.cmd
	t.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
