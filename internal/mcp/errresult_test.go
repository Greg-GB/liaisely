// SPDX-License-Identifier: AGPL-3.0-only

package mcp

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Greg-GB/liaisely/internal/model"
)

// TestErrResultGhostWrite — the MCP envelope pass-through (M14, LIA-615):
// the client-side GHOST_WRITE refusal surfaces as the canonical envelope
// (IsError, code GHOST_WRITE) with no provider-side mapping — errResult
// decodes any model.Error verbatim.
func TestErrResultGhostWrite(t *testing.T) {
	err := model.New(model.CodeGhostWrite,
		"write not backed by the live store: T-1 reports status in_progress, want done")
	res := errResult(err)
	if !res.IsError {
		t.Fatal("the refusal must be an IsError result")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content = %T, want *mcp.TextContent", res.Content[0])
	}
	var env model.ErrorEnvelope
	if err := json.Unmarshal([]byte(tc.Text), &env); err != nil {
		t.Fatalf("decode the envelope: %v", err)
	}
	if env.Error.Code != model.CodeGhostWrite {
		t.Fatalf("code = %q, want GHOST_WRITE", env.Error.Code)
	}
	if env.Error.Message == "" {
		t.Fatal("the envelope must carry the refusal message")
	}
}
