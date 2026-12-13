// SPDX-License-Identifier: AGPL-3.0-only

// attention_view_test.go — M13, LIA-311: the attention projection on
// the MCP face. The real stdio binary on a fresh local DB (the process
// surface is the contract, the stdio_test.go precedent). Seeds the
// classes the MCP face can build (review-gate, mention, ops-block —
// the merge-gate's artifact lives on the assignee's patch surface,
// which the tool catalog deliberately omits), then asserts the
// per-actor window: the actor-dependent classes need the actor, the
// actor-independent ones stand alone.
package mcp_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// newAttMcpSession starts a stdio host on a fresh local DB (no seed —
// the seed below goes through the tools, the wire under test). Returns
// the session and the DB path (for fixtures the tool catalog does not
// expose, e.g. agent config).
func newAttMcpSession(t *testing.T) (*sdkmcp.ClientSession, string) {
	t.Helper()
	tmp := t.TempDir()
	db := filepath.Join(tmp, "att.db")
	initCmd := exec.Command(binPath, "init", "--db", db)
	initCmd.Env = mcpEnv(t, nil)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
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
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "att-client", Version: "test"}, nil)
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
	return cs, db
}

// mcpCreate seeds one task through the tools and returns its key.
func mcpCreate(t *testing.T, cs *sdkmcp.ClientSession, args map[string]any) string {
	t.Helper()
	res := call(t, cs, "task_create", args)
	if res.IsError {
		t.Fatalf("task_create %v: %s", args, textOf(t, res))
	}
	var task model.Task
	wantTask(t, res, &task)
	return task.Key
}

func mcpMove(t *testing.T, cs *sdkmcp.ClientSession, key, to string, args map[string]any) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	args["key"] = key
	args["to"] = to
	res := call(t, cs, "task_move", args)
	if res.IsError {
		t.Fatalf("task_move %s -> %s: %s", key, to, textOf(t, res))
	}
}

// TestAttentionMCP — the seedable reason classes over the stdio wire,
// per actor and without one.
func TestAttentionMCP(t *testing.T) {
	cs, db := newAttMcpSession(t)

	// 1. review-gate: a review row whose reviewer is the actor (the
	//    submitter claims it first: review is only reachable from the
	//    active role).
	k1 := mcpCreate(t, cs, map[string]any{"title": "review row", "reviewer": "alice"})
	mcpMove(t, cs, k1, "ready", nil)
	if res := call(t, cs, "task_claim", map[string]any{"agent": "bob"}); res.IsError {
		t.Fatalf("task_claim: %s", textOf(t, res))
	}
	mcpMove(t, cs, k1, "review", map[string]any{"agent": "bob"})

	// The review row's reviewer is a LIVE reviewer (LIA-702): this test
	// pins the other classes — a dead reviewer would add the
	// review-gate-empty standing mark to the review row (that mark has
	// its own test: TestAttentionGateEmptyMark in internal/logic). The
	// tool catalog has no agent-config verb (deliberate), so the fixture
	// goes through the raw store: the agent row + the role + the board
	// touch (liveness) for the init's default board.
	{
		raw, err := store.Open(db)
		if err != nil {
			t.Fatalf("open raw store: %v", err)
		}
		if err := store.UpsertAgent(t.Context(), raw, "alice", "", 0, time.Now()); err != nil {
			raw.Close()
			t.Fatalf("upsert alice: %v", err)
		}
		if err := store.SetAgentRoles(t.Context(), raw, "alice", []string{model.RoleReviewer}, time.Now()); err != nil {
			raw.Close()
			t.Fatalf("set alice's role: %v", err)
		}
		if err := store.TouchAgentBoard(t.Context(), raw, "default", "alice", time.Now()); err != nil {
			raw.Close()
			t.Fatalf("touch alice: %v", err)
		}
		raw.Close()
	}

	// 2. mention: a ready row @mentioned by someone else.
	k2 := mcpCreate(t, cs, map[string]any{"title": "mention row"})
	mcpMove(t, cs, k2, "ready", nil)
	if res := call(t, cs, "task_comment", map[string]any{"key": k2, "body": "ping", "at": "alice"}); res.IsError {
		t.Fatalf("task_comment: %s", textOf(t, res))
	}

	// 3. ops-block: a blocked row with the [ops] label.
	k3 := mcpCreate(t, cs, map[string]any{"title": "ops row", "labels": []string{"ops"}})
	mcpMove(t, cs, k3, "ready", nil)
	mcpMove(t, cs, k3, "blocked", map[string]any{"note": "needs a human"})

	want := map[string][]string{
		k1: {model.AttentionReviewGate},
		k2: {model.AttentionMention},
		k3: {model.AttentionOpsBlock},
	}
	res := call(t, cs, "attention", map[string]any{"actor": "alice"})
	if res.IsError {
		t.Fatalf("attention: %s", textOf(t, res))
	}
	var page model.Page[model.AttentionEntry]
	if err := json.Unmarshal([]byte(textOf(t, res)), &page); err != nil {
		t.Fatalf("attention page: %v\n%s", err, textOf(t, res))
	}
	if len(page.Items) != len(want) {
		t.Fatalf("want %d entries, got %d: %s", len(want), len(page.Items), textOf(t, res))
	}
	for _, en := range page.Items {
		wantReasons, ok := want[en.Key]
		if !ok {
			t.Fatalf("unexpected entry %q: %s", en.Key, textOf(t, res))
		}
		if len(en.Reasons) != len(wantReasons) {
			t.Fatalf("entry %s: %d reasons, want %d: %s", en.Key, len(en.Reasons), len(wantReasons), textOf(t, res))
		}
		for _, wr := range wantReasons {
			found := false
			for _, r := range en.Reasons {
				if r.Reason == wr {
					found = true
				}
			}
			if !found {
				t.Fatalf("entry %s: reason %q missing: %s", en.Key, wr, textOf(t, res))
			}
		}
	}

	// No actor: only the actor-independent reasons can hold.
	res = call(t, cs, "attention", map[string]any{})
	if res.IsError {
		t.Fatalf("attention (no actor): %s", textOf(t, res))
	}
	page = model.Page[model.AttentionEntry]{}
	if err := json.Unmarshal([]byte(textOf(t, res)), &page); err != nil {
		t.Fatalf("attention page: %v\n%s", err, textOf(t, res))
	}
	if len(page.Items) != 1 || page.Items[0].Key != k3 {
		t.Fatalf("want only the ops row without an actor, got: %s", textOf(t, res))
	}
}
