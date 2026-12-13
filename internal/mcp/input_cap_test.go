// SPDX-License-Identifier: AGPL-3.0-only

// input_cap_test.go — M13, LIA-318: the 64KB byte cap on the free-text
// mutation inputs, proven on the MCP face: the stdio tool result surfaces
// the engine's refusal verbatim (the bound lives in the engine, so every
// face that drives the same Core agrees on the same error).
package mcp_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Greg-GB/liaisely/internal/model"
)

// newCapSession starts a stdio host on a fresh local DB with one task
// seeded (the real binary — the process surface is the contract, the
// stdio_test.go precedent).
func newCapSession(t *testing.T) *sdkmcp.ClientSession {
	t.Helper()
	tmp := t.TempDir()
	db := filepath.Join(tmp, "it.db")

	// Seed a local board (the stdio host's local mode): one board, prefix
	// LIA, the w1 workflow; one task to comment on.
	initCmd := exec.Command(binPath, "init", "--db", db)
	initCmd.Env = mcpEnv(t, nil)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	addCmd := exec.Command(binPath, "task", "add", "--db", db, "--title", "cap")
	addCmd.Env = mcpEnv(t, nil)
	if out, err := addCmd.CombinedOutput(); err != nil {
		t.Fatalf("task add: %v\n%s", err, out)
	}

	cmd := exec.Command(binPath, "mcp", "--db", db, "--agent", "mcp-it")
	cmd.Env = mcpEnv(t, nil)
	logFile, err := os.Create(filepath.Join(tmp, "mcp.log"))
	if err != nil {
		t.Fatalf("log file: %v", err)
	}
	cmd.Stderr = logFile
	t.Cleanup(func() {
		logFile.Close()
	})

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "it-client", Version: "test"}, nil)
	cs, err := client.Connect(t.Context(), &sdkmcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect stdio host: %v", err)
	}
	t.Cleanup(func() {
		if err := cs.Close(); err != nil {
			t.Errorf("close session: %v", err)
		}
		done := make(chan struct{})
		go func() {
			cmd.Wait()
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
	return cs
}

// TestInputCapMCP — task_comment over the cap: an IsError result carrying
// the engine's named error verbatim (same message the REST wire carries).
func TestInputCapMCP(t *testing.T) {
	cs := newCapSession(t)

	over := strings.Repeat("x", 65537)
	res := call(t, cs, "task_comment", map[string]any{"key": "LIA-1", "body": over})
	if !res.IsError {
		t.Fatalf("over-cap body must be refused: %s", textOf(t, res))
	}
	var env model.ErrorEnvelope
	if err := json.Unmarshal([]byte(textOf(t, res)), &env); err != nil {
		t.Fatalf("error result is not a canonical envelope: %v\n%s", err, textOf(t, res))
	}
	if env.Error.Code != model.CodeBadRequest {
		t.Fatalf("code: %q, want %q\n%s", env.Error.Code, model.CodeBadRequest, textOf(t, res))
	}
	if want := "comment body exceeds 65536 bytes"; !strings.Contains(env.Error.Message, want) {
		t.Fatalf("message %q must carry the named bound %q", env.Error.Message, want)
	}
}
