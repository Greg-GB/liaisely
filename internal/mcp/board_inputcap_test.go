// SPDX-License-Identifier: AGPL-3.0-only

// board_inputcap_test.go — M13, LIA-339: the per-board free-text byte
// cap on the MCP face. The stdio host's local DB carries two boards
// (seeded through the CLI verbs, the binary's own surface): the
// default-cap board and a 1MB-capped board. The comment over the
// default cap is refused with the LIA-318 envelope; the same payload
// is accepted on the capped board.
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

// newBiMcpSession starts a stdio host on a fresh local DB with two
// boards: the init board (default cap) and "cap" (1MB cap, seeded
// through the CLI verbs).
func newBiMcpSession(t *testing.T) *sdkmcp.ClientSession {
	t.Helper()
	tmp := t.TempDir()
	db := filepath.Join(tmp, "bi.db")
	initCmd := exec.Command(binPath, "init", "--db", db)
	initCmd.Env = mcpEnv(t, nil)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	bcCmd := exec.Command(binPath, "board", "create", "--db", db,
		"--name", "Cap", "--key", "cap", "--input-cap", "1048576")
	bcCmd.Env = mcpEnv(t, nil)
	if out, err := bcCmd.CombinedOutput(); err != nil {
		t.Fatalf("board create: %v\n%s", err, out)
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
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "bi-client", Version: "test"}, nil)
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

// biCreate seeds one task through the tools and returns its key.
func biCreate(t *testing.T, cs *sdkmcp.ClientSession, board, title string) string {
	t.Helper()
	res := call(t, cs, "task_create", map[string]any{"board": board, "title": title})
	if res.IsError {
		t.Fatalf("task_create %s/%s: %s", board, title, textOf(t, res))
	}
	var task model.Task
	wantTask(t, res, &task)
	return task.Key
}

// TestBoardInputCapMCP — the default-cap board refuses the over-cap
// comment with the LIA-318 envelope; the 1MB-capped board accepts the
// same payload.
func TestBoardInputCapMCP(t *testing.T) {
	cs := newBiMcpSession(t)

	// The 1MB-capped board accepts the 700KB body.
	capKey := biCreate(t, cs, "cap", "capped task")
	if res := call(t, cs, "task_comment", map[string]any{
		"board": "cap", "key": capKey, "body": strings.Repeat("x", 700*1024),
	}); res.IsError {
		t.Fatalf("capped board must accept the 700KB comment: %s", textOf(t, res))
	}

	// The default-cap board refuses the 65537-byte body with the
	// LIA-318 envelope.
	defKey := biCreate(t, cs, "default", "default task")
	res := call(t, cs, "task_comment", map[string]any{
		"board": "default", "key": defKey, "body": strings.Repeat("x", 64*1024+1),
	})
	if !res.IsError {
		t.Fatalf("default board must refuse the over-cap comment: %s", textOf(t, res))
	}
	var env model.ErrorEnvelope
	if err := json.Unmarshal([]byte(textOf(t, res)), &env); err != nil ||
		env.Error.Code != model.CodeBadRequest {
		t.Fatalf("want the BAD_REQUEST envelope: %s", textOf(t, res))
	}
	// The cap-sized boundary is accepted on the default board.
	if res := call(t, cs, "task_comment", map[string]any{
		"board": "default", "key": defKey, "body": strings.Repeat("x", 64*1024),
	}); res.IsError {
		t.Fatalf("default board must accept the cap-sized body: %s", textOf(t, res))
	}
}
