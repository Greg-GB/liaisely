// SPDX-License-Identifier: AGPL-3.0-only

// create_artifact_test.go — M13, LIA-581: the MCP task_create tool
// accepts deliverable artifacts at creation (create-surface parity with
// the CLI -file spec and the REST create body). The real stdio binary on
// a fresh local DB (the stdio_test.go precedent).
package mcp_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Greg-GB/liaisely/internal/model"
)

// newCaMcpSession starts a stdio host on a fresh local DB (no seed —
// the create below goes through the tool, the wire under test).
func newCaMcpSession(t *testing.T) *sdkmcp.ClientSession {
	t.Helper()
	tmp := t.TempDir()
	db := filepath.Join(tmp, "ca.db")
	initCmd := exec.Command(binPath, "init", "--db", db)
	initCmd.Env = mcpEnv(t, nil)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	cmd := exec.Command(binPath, "mcp", "--db", db, "--agent", "ca-it")
	cmd.Env = mcpEnv(t, nil)
	logFile, err := os.Create(filepath.Join(tmp, "mcp.log"))
	if err != nil {
		t.Fatalf("log file: %v", err)
	}
	cmd.Stderr = logFile
	t.Cleanup(func() {
		logFile.Close()
	})
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "ca-client", Version: "test"}, nil)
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

// TestCreateArtifactMCP — a kind-pr artifact lands on the row in the
// SAME create call (AC1); an unknown kind is refused with the patch
// surface's validation (AC1's parity clause).
func TestCreateArtifactMCP(t *testing.T) {
	cs := newCaMcpSession(t)

	res := call(t, cs, "task_create", map[string]any{
		"board": "default",
		"title": "artifact at creation",
		"artifacts": []map[string]any{
			{"kind": "pr", "ref": "42", "url": "https://github.com/Greg-GB/liaisely/pull/42"},
		},
	})
	if res.IsError {
		t.Fatalf("task_create with an artifact: %s", textOf(t, res))
	}
	var task model.Task
	wantTask(t, res, &task)
	if len(task.Artifacts) != 1 || task.Artifacts[0].Kind != "pr" || task.Artifacts[0].Ref != "42" {
		t.Fatalf("create-time artifact did not land on the row: %+v", task.Artifacts)
	}

	// The same validation as the patch surface: an unknown kind is a
	// named refusal, and the row is not created.
	res = call(t, cs, "task_create", map[string]any{
		"board":     "default",
		"title":     "bad kind",
		"artifacts": []map[string]any{{"kind": "binary", "ref": "x"}},
	})
	if !res.IsError {
		t.Fatalf("task_create with an unknown artifact kind must refuse: %s", textOf(t, res))
	}
	if got := textOf(t, res); !strings.Contains(got, "unknown artifact kind") {
		t.Fatalf("refusal does not name the rejected field: %s", got)
	}
}
