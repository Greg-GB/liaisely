// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// tuiws_test.go — the D3 gate for the tuiws adapter (plan M7 §4.4/§5),
// over the scripted fake gateway (testdata/fake_gateway.go.txt), which now
// mirrors the REAL Hermes tui_gateway wire:
//
//	status mapping   prompt.background ack w/ task_id ⇒ delivered;
//	                 ack w/o task_id ⇒ queued;
//	                 JSON-RPC refusal ⇒ channel_down (nil error);
//	                 child exit       ⇒ error (transport)
//	frame shape      every request frame on the wire is JSON-RPC 2.0
//	                 (jsonrpc "2.0", numeric id) with the expected
//	                 method order: session.create → session.activate →
//	                 prompt.background (no session.list on the wake path)
//	session reuse    one session.create across two wakes on a board
//	probe            alive + session.list ⇒ ok; dead child ⇒ not ok
package channels

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// wakeFor is one standard notification for the tests.
var wakeFor = Notification{
	Rule:  "work-ready",
	Board: "d1",
	Task:  "D1-1",
	Agent: "hermes",
	Body:  "task D1-1 is ready — claim it and go.",
}

// newFakeTUIWS builds a tuiws channel bound to the fake gateway in the
// given mode, with a per-test frame log. The child is killed on cleanup.
func newFakeTUIWS(t *testing.T, mode, logPath string) *TUIWS {
	t.Helper()
	ch, err := NewTUIWS(TUIWSConfig{
		Cmd:        []string{fakeGateway(t), "-mode", mode, "-log", logPath},
		Timeout:    5 * time.Second,
		AckTimeout: 300 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewTUIWS: %v", err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	return ch
}

// frames reads the fake's frame log (one raw JSON-RPC line per request).
func frames(t *testing.T, logPath string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read frame log: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var f map[string]any
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			t.Fatalf("bad frame %q: %v", line, err)
		}
		out = append(out, f)
	}
	return out
}

// checkJSONRPC2 asserts the frame-shape gate on every frame: the jsonrpc
// constant, a numeric request id, and a known method.
func checkJSONRPC2(t *testing.T, fs []map[string]any) []string {
	t.Helper()
	var methods []string
	for i, f := range fs {
		if f["jsonrpc"] != "2.0" {
			t.Fatalf("frame %d: jsonrpc = %v, want \"2.0\": %v", i, f["jsonrpc"], f)
		}
		if _, ok := f["id"].(float64); !ok {
			t.Fatalf("frame %d: id missing or not numeric: %v", i, f)
		}
		m, _ := f["method"].(string)
		if m == "" {
			t.Fatalf("frame %d: no method: %v", i, f)
		}
		methods = append(methods, m)
	}
	return methods
}

func wantOrder(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("methods = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("methods = %v, want %v (first mismatch at %d)", got, want, i)
		}
	}
}

// TestTUIWS_NewRequiresCmd — the config boundary.
func TestTUIWS_NewRequiresCmd(t *testing.T) {
	if _, err := NewTUIWS(TUIWSConfig{}); err == nil {
		t.Fatalf("empty Cmd must be rejected")
	}
}

// TestTUIWS_Delivered — the happy path: mode=start. The wake acks with a
// task id (the gateway spawns the background agent) ⇒ delivered; the wire
// carries the session handshake in order, all frames JSON-RPC 2.0.
func TestTUIWS_Delivered(t *testing.T) {
	logPath := t.TempDir() + "/frames.jsonl"
	ch := newFakeTUIWS(t, "start", logPath)

	res, err := ch.Deliver(context.Background(), "hermes", wakeFor)
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if res.Status != StatusDelivered {
		t.Fatalf("status = %q, want delivered (detail %q)", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "session sess-1") || !strings.Contains(res.Detail, "task ") {
		t.Fatalf("detail must carry the session and task ids: %q", res.Detail)
	}

	fs := frames(t, logPath)
	methods := checkJSONRPC2(t, fs)
	wantOrder(t, methods, []string{"session.create", "session.activate", "prompt.background"})
	// params carry the session model: create is tagged by title (the real
	// gateway has no "board" field), activate and prompt target the created
	// session.
	byMethod := map[string]map[string]any{}
	for _, f := range fs {
		p, _ := f["params"].(map[string]any)
		byMethod[f["method"].(string)] = p
	}
	if byMethod["session.create"]["title"] != "liaisely:d1" {
		t.Fatalf("session.create params: %v", byMethod["session.create"])
	}
	if byMethod["session.activate"]["session_id"] != "sess-1" {
		t.Fatalf("session.activate params: %v", byMethod["session.activate"])
	}
	text, _ := byMethod["prompt.background"]["text"].(string)
	if byMethod["prompt.background"]["session_id"] != "sess-1" || !strings.Contains(text, wakeFor.Body) {
		t.Fatalf("prompt.background params: %v", byMethod["prompt.background"])
	}
	if !strings.Contains(text, "hermes") {
		t.Fatalf("prompt text must name the agent: %q", text)
	}
}

// TestTUIWS_Queued — mode=queue: the gateway acks with no task id (accepted,
// no spawn confirm) ⇒ queued, still a protocol success (nil error).
func TestTUIWS_Queued(t *testing.T) {
	logPath := t.TempDir() + "/frames.jsonl"
	ch := newFakeTUIWS(t, "queue", logPath)

	res, err := ch.Deliver(context.Background(), "hermes", wakeFor)
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if res.Status != StatusQueued {
		t.Fatalf("status = %q, want queued (detail %q)", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "ack-only") {
		t.Fatalf("detail must say ack-only: %q", res.Detail)
	}
}

// TestTUIWS_Refusal — mode=refuse: the gateway answers session.create
// with a JSON-RPC error ⇒ protocol-level channel_down, nil error (this
// is NOT a transport failure — the dispatcher records a channel_down
// row from the Result, not from an error).
func TestTUIWS_Refusal(t *testing.T) {
	logPath := t.TempDir() + "/frames.jsonl"
	ch := newFakeTUIWS(t, "refuse", logPath)

	res, err := ch.Deliver(context.Background(), "hermes", wakeFor)
	if err != nil {
		t.Fatalf("refusal is a protocol outcome, not a transport error: %v", err)
	}
	if res.Status != StatusChannelDown {
		t.Fatalf("status = %q, want channel_down", res.Status)
	}
	if !strings.Contains(res.Detail, "refused") {
		t.Fatalf("detail must carry the refusal: %q", res.Detail)
	}
}

// TestTUIWS_DieMidWake — mode=die: the gateway exits right after the
// handshake ⇒ the wake fails as a transport error (the dispatcher maps
// it to a channel_down row; layer 1 was already posted by then).
func TestTUIWS_DieMidWake(t *testing.T) {
	logPath := t.TempDir() + "/frames.jsonl"
	ch := newFakeTUIWS(t, "die", logPath)

	res, err := ch.Deliver(context.Background(), "hermes", wakeFor)
	if err == nil {
		t.Fatalf("expected a transport error, got %v", res)
	}
	if res.Status != "" {
		t.Fatalf("failed wake must carry no Result status: %v", res)
	}
}

// TestTUIWS_SessionReuse — two wakes on the same board share the session
// (the opencode adapter's model): exactly ONE session.create on the wire
// across both times, and the second wake goes straight to activate + prompt.
func TestTUIWS_SessionReuse(t *testing.T) {
	logPath := t.TempDir() + "/frames.jsonl"
	ch := newFakeTUIWS(t, "start", logPath)

	for i := 0; i < 2; i++ {
		res, err := ch.Deliver(context.Background(), "hermes", wakeFor)
		if err != nil || res.Status != StatusDelivered {
			t.Fatalf("wake %d: %v %v", i+1, res, err)
		}
	}

	fs := frames(t, logPath)
	methods := checkJSONRPC2(t, fs)
	var creates, activates, prompts int
	for _, m := range methods {
		switch m {
		case "session.create":
			creates++
		case "session.activate":
			activates++
		case "prompt.background":
			prompts++
		}
	}
	if creates != 1 {
		t.Fatalf("session.create frames = %d, want 1 (methods %v)", creates, methods)
	}
	if activates != 2 || prompts != 2 {
		t.Fatalf("activates/prompts = %d/%d, want 2/2 (methods %v)", activates, prompts, methods)
	}
	// The first wake is the full handshake; the second skips create.
	wantOrder(t, methods[:3], []string{"session.create", "session.activate", "prompt.background"})
	wantOrder(t, methods[3:], []string{"session.activate", "prompt.background"})
}

// TestTUIWS_Probe — the status probe: alive + session.list ⇒ ok with the
// session count; a dead child (mode=die) ⇒ not ok.
func TestTUIWS_Probe(t *testing.T) {
	okPath := t.TempDir() + "/frames.jsonl"
	ch := newFakeTUIWS(t, "start", okPath)
	ok, detail := ch.Probe(context.Background())
	if !ok || !strings.Contains(detail, "gateway up") {
		t.Fatalf("probe on live gateway = (%v, %q), want ok with the session count", ok, detail)
	}
	// After one wake the probe sees the created session.
	if _, err := ch.Deliver(context.Background(), "hermes", wakeFor); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	ok, detail = ch.Probe(context.Background())
	if !ok || !strings.Contains(detail, "1 session(s)") {
		t.Fatalf("probe after wake = (%v, %q), want 1 session(s)", ok, detail)
	}

	dead := t.TempDir() + "/frames.jsonl"
	deadCh := newFakeTUIWS(t, "die", dead)
	ok, detail = deadCh.Probe(context.Background())
	if ok {
		t.Fatalf("probe on dead gateway = (%v, %q), want not ok", ok, detail)
	}
	if detail == "" {
		t.Fatalf("failed probe must carry evidence")
	}
}
