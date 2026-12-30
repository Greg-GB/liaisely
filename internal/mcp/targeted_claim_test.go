// SPDX-License-Identifier: AGPL-3.0-only

// targeted_claim_test.go — the targeted claim (M13, LIA-550, CLI parity):
// task_claim accepts an optional key and routes to the per-key engine path
// (svc.ClaimTask — the same claim laws the REST route and the CLI verb
// already use). Key absent: today's pool claim, byte-for-byte unchanged.
// The test drives the REAL stdio binary the same way TestStdioRoundTrip
// does — the point is the wire, not the in-process engine.
package mcp_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestTargetedClaimMCP(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	db := filepath.Join(tmp, "it.db")

	initCmd := exec.Command(binPath, "init", "--db", db)
	initCmd.Env = mcpEnv(t, nil)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}

	// Start the stdio host: stdout is the protocol channel (the SDK's
	// CommandTransport pipes it), the host's logs go to a temp file.
	logFile, err := os.Create(filepath.Join(tmp, "mcp.log"))
	if err != nil {
		t.Fatalf("log file: %v", err)
	}
	t.Cleanup(func() { logFile.Close() })

	// The CommandTransport starts the process and owns the stdout pipe —
	// pass the UNSTARTED command, exactly as TestStdioRoundTrip does.
	cmd := exec.Command(binPath, "mcp", "--db", db, "--agent", "mcp-it")
	cmd.Env = mcpEnv(t, nil)
	cmd.Stderr = logFile

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "targeted-claim-client", Version: "test"}, nil)
	cs, err := client.Connect(ctx, &sdkmcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect stdio host: %v", err)
	}
	t.Cleanup(func() {
		if err := cs.Close(); err != nil {
			t.Errorf("close session: %v", err)
		}
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		// 90s shutdown-join ceiling (load-calibrated 2026-12-01 flake fix)
		case <-time.After(90 * time.Second):
			cmd.Process.Kill()
			t.Error("stdio host did not exit after close")
		}
	})

	// Two ready rows at the same priority: the pool's best is LIA-1
	// (oldest). LIA-3 stays in the backlog (non-ready).
	var task model.Task
	wantTask(t, call(t, cs, "task_create", map[string]any{"title": "First"}), &task)
	if task.Key != "LIA-1" || task.Status != "backlog" {
		t.Fatalf("create LIA-1: %+v", task)
	}
	wantTask(t, call(t, cs, "task_create", map[string]any{"title": "Second"}), &task)
	if task.Key != "LIA-2" || task.Status != "backlog" {
		t.Fatalf("create LIA-2: %+v", task)
	}
	for _, k := range []string{"LIA-1", "LIA-2"} {
		wantTask(t, call(t, cs, "task_move", map[string]any{"key": k, "to": "ready"}), &task)
		if task.Key != k || task.Status != "ready" {
			t.Fatalf("move %s: %+v", k, task)
		}
	}
	wantTask(t, call(t, cs, "task_create", map[string]any{"title": "Third"}), &task)
	if task.Key != "LIA-3" || task.Status != "backlog" {
		t.Fatalf("create LIA-3: %+v", task)
	}

	var cr model.ClaimResult

	// Unknown key: the usual claim-law refusal (NOT_FOUND), nothing held.
	assertEnvCode(t, call(t, cs, "task_claim", map[string]any{"key": "LIA-99"}), model.CodeNotFound)

	// Targeting beats the pool: key=LIA-2 claims LIA-2, while the pool's
	// best (same priority, oldest) is LIA-1.
	wantText(t, call(t, cs, "task_claim", map[string]any{"key": "LIA-2"}), &cr)
	if cr.Task == nil || cr.Held || cr.Task.Key != "LIA-2" || cr.Task.Assignee != "mcp-it" ||
		cr.Task.Status != "in_progress" || cr.Task.ClaimExpiresAt == nil {
		t.Fatalf("targeted claim: %+v", cr)
	}

	// The keyed law: a keyed claim never substitutes. While holding
	// LIA-2, a key claim of LIA-1 fails loudly — cap pressure names the
	// held row and the cap, and LIA-1 stays in the pool.
	assertEnvCode(t, call(t, cs, "task_claim", map[string]any{"key": "LIA-1"}), model.CodeForbiddenTransition)
	// ...while a key claim of the caller's OWN hold heartbeats it
	// (held=true, TTL refreshed).
	wantText(t, call(t, cs, "task_claim", map[string]any{"key": "LIA-2"}), &cr)
	if !cr.Held || cr.Task == nil || cr.Task.Key != "LIA-2" {
		t.Fatalf("own-hold heartbeat: %+v", cr)
	}

	// Back to the pool: release the held row.
	var moved model.Task
	wantTask(t, call(t, cs, "task_release",
		map[string]any{"key": "LIA-2", "note": "back to the pool"}), &moved)
	if moved.Key != "LIA-2" || moved.Status != "ready" {
		t.Fatalf("release: %+v", moved)
	}

	// A non-ready row: the usual claim-law refusal (NOT_READY).
	assertEnvCode(t, call(t, cs, "task_claim", map[string]any{"key": "LIA-3"}), model.CodeNotReady)

	// The pool filters do not apply with key: a named refusal, not a
	// silent ignore.
	assertEnvCode(t, call(t, cs, "task_claim",
		map[string]any{"key": "LIA-2", "label": "review"}), model.CodeBadRequest)
	assertEnvCode(t, call(t, cs, "task_claim",
		map[string]any{"key": "LIA-2", "caps": "coding"}), model.CodeBadRequest)

	// The key form is repeatable: the same targeted claim works again.
	wantText(t, call(t, cs, "task_claim", map[string]any{"key": "LIA-2"}), &cr)
	if cr.Task == nil || cr.Held || cr.Task.Key != "LIA-2" {
		t.Fatalf("repeat targeted claim: %+v", cr)
	}
	wantTask(t, call(t, cs, "task_release",
		map[string]any{"key": "LIA-2", "note": "done with the key form"}), &moved)

	// Key absent: today's pool claim is unchanged — the best ready row is
	// LIA-1 (same priority as LIA-2, older).
	wantText(t, call(t, cs, "task_claim", map[string]any{}), &cr)
	if cr.Task == nil || cr.Held || cr.Task.Key != "LIA-1" {
		t.Fatalf("pool claim must be unchanged: %+v", cr)
	}
}
