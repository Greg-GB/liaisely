// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// wake_integration_test.go — the D3 gate over the real wire (plan M7
// §4.4/§5): a live board (httptest, fresh DB, token on), a real
// dispatcher, and a tuiws channel bound to hermes whose gateway child
// dies MID-WAKE (it completes the gateway.ready handshake, then exits
// before answering the session calls). The gate proves:
//
//   - the layer-1 comment is still posted (the durable layer is
//     unaffected by the channel failure) and carries the mention
//   - the delivery log carries a wake row with status=channel_down,
//     channel=tuiws, and a Detail that traces back to the failure
//   - the dispatcher keeps running after the dead channel (the next
//     wake re-spawns the gateway — the adapter's child is per-wake
//     resilient: a dead transport is recreated on the next use)
//
// The die gateway is an inline source constant (the channels package's
// scripted fakes are its own testdata, not importable here):
//
//	gateway.ready S→C, then exit — exactly the mid-wake kill.
//
// Routing note: with no capabilities and no labels, R4 falls through to
// the round-robin rotation over idle agents — sorted [hermes, setup] —
// and the pointer advances per fire. So the first fire pings hermes and
// the second pings setup: BOTH agents get a die gateway, and each fire
// must yield a channel_down wake row for ITS agent.
package dispatcher_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/dispatcher"
	"github.com/Greg-GB/liaisely/internal/dispatcher/channels"
	"github.com/Greg-GB/liaisely/internal/model"
)

const dieGatewaySrc = `package main

import (
	"encoding/json"
	"os"
)

func main() {
	enc := json.NewEncoder(os.Stdout)
	_ = enc.Encode(map[string]any{
		"jsonrpc": "2.0",
		"method":  "gateway.ready",
		"params":  map[string]any{"version": "die-fake/1"},
	})
	// mid-wake kill: the handshake completes, then the process exits
}
`

// buildDieGateway compiles the inline die-gateway source into a binary.
func buildDieGateway(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "die_gateway.go")
	binPath := filepath.Join(dir, "die_gateway")
	if err := os.WriteFile(srcPath, []byte(dieGatewaySrc), 0o644); err != nil {
		t.Fatalf("write die gateway: %v", err)
	}
	out, err := exec.Command("go", "build", "-o", binPath, srcPath).CombinedOutput()
	if err != nil {
		t.Fatalf("go build die gateway: %v: %s", err, out)
	}
	return binPath
}

func TestD3_MidWakeKill(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()

	bin := buildDieGateway(t)
	dieCh := func() *channels.TUIWS {
		c, err := channels.NewTUIWS(channels.TUIWSConfig{
			Cmd:        []string{bin},
			Timeout:    5 * time.Second,
			AckTimeout: time.Second,
		})
		if err != nil {
			t.Fatalf("NewTUIWS: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	chHermes := dieCh()
	chSetup := dieCh()

	statePath := filepath.Join(t.TempDir(), "dispatch.db")
	st, err := dispatcher.Open(statePath)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := dispatcher.Config{
		Board:       e.board.Key,
		Triage:      dispatcher.TriageOff, // this gate pins the wake path, not T1
		Tick:        100 * time.Millisecond,
		WaitTimeout: 50 * time.Millisecond,
		AgentCap:    3,
		Channels: map[string]channels.Channel{
			"hermes": chHermes,
			"setup":  chSetup,
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	d := dispatcher.New(api.NewRemote(e.srv.ts.URL, itToken, dispatcher.Identity), st, cfg)
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := d.Run(runCtx); err != nil && runCtx.Err() == nil {
			t.Errorf("Run: %v", err)
		}
	}()
	defer func() {
		cancel()
		<-done
	}()
	waitFor(t, "seeded", wirePatience, func() bool {
		select {
		case <-d.Seeded:
			return true
		default:
			return false
		}
	})

	// A task enters ready: R4 mentions hermes (layer 1) and wakes her
	// over tuiws (layer 2) — the gateway dies mid-wake.
	tsk, err := e.setup.CreateTask(ctx, e.board.Key, model.TaskSpec{Title: "wake-me", Reviewer: "hermes"}, "setup")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := e.setup.MoveTask(ctx, e.board.Key, tsk.Key, "ready", "", &tsk.Version, "setup"); err != nil {
		t.Fatalf("move to ready: %v", err)
	}

	// Layer 1 must be intact: the durable mention comment is posted.
	waitFor(t, "layer-1 comment", wirePatience, func() bool {
		for _, c := range dispatcherComments(e.commentsOn(t, tsk.Key)) {
			if c.At != nil && *c.At == "hermes" && strings.Contains(c.Body, "work-ready") {
				return true
			}
		}
		return false
	})

	// The delivery log must carry BOTH rows for the fire: a delivered
	// comment row and a channel_down wake row (traceable via Detail).
	var commentRow, wakeRow *dispatcher.Delivery
	waitFor(t, "delivery rows", wirePatience, func() bool {
		rows, err := st.ListDeliveries(ctx, 0)
		if err != nil {
			t.Fatalf("list deliveries: %v", err)
		}
		commentRow, wakeRow = nil, nil
		for i := range rows {
			r := &rows[i]
			if r.Rule != "work-ready" || r.Task != tsk.Key {
				continue
			}
			switch r.Layer {
			case dispatcher.LayerComment:
				commentRow = r
			case dispatcher.LayerWake:
				wakeRow = r
			}
		}
		return commentRow != nil && wakeRow != nil
	})
	if commentRow.Status != dispatcher.Delivered {
		t.Fatalf("layer-1 row status = %q, want delivered (detail %q)", commentRow.Status, commentRow.Detail)
	}
	if wakeRow.Status != dispatcher.ChannelDown {
		t.Fatalf("wake row status = %q, want channel_down (detail %q)", wakeRow.Status, wakeRow.Detail)
	}
	if wakeRow.Channel != "tuiws" {
		t.Fatalf("wake row channel = %q, want tuiws", wakeRow.Channel)
	}
	if wakeRow.Detail == "" {
		t.Fatalf("wake row detail must trace the failure")
	}
	if wakeRow.Agent != "hermes" {
		t.Fatalf("wake row agent = %q, want hermes", wakeRow.Agent)
	}

	// The dispatcher survived the dead channel: a second ready entry
	// re-fires R4 and re-spawns the gateway (which dies again) — the
	// log gains a second channel_down wake row, layer 1 again intact.
	tsk2, err := e.setup.CreateTask(ctx, e.board.Key, model.TaskSpec{Title: "wake-me-again", Reviewer: "hermes"}, "setup")
	if err != nil {
		t.Fatalf("create task 2: %v", err)
	}
	if _, err := e.setup.MoveTask(ctx, e.board.Key, tsk2.Key, "ready", "", &tsk2.Version, "setup"); err != nil {
		t.Fatalf("move 2 to ready: %v", err)
	}
	waitFor(t, "second channel_down wake row", wirePatience, func() bool {
		rows, err := st.ListDeliveries(ctx, 0)
		if err != nil {
			t.Fatalf("list deliveries: %v", err)
		}
		var down int
		for _, r := range rows {
			if r.Rule == "work-ready" && r.Layer == dispatcher.LayerWake && r.Status == dispatcher.ChannelDown {
				down++
			}
		}
		return down >= 2
	})
}
