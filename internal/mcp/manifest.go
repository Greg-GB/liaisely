// SPDX-License-Identifier: AGPL-3.0-only

// manifest.go — the tool manifest: the single source of
// truth for the names of the tools the MCP face registers.
//
// The public manifest route (GET /api/v1/manifest, api.Server's
// handleManifest) serves this list plus the server's build identity; the
// client surfaces diff their installed tool lists against it (the `doctor`
// verb). Tool names are not secrets — the surface is public by design,
// like /healthz — and it carries no board data.
//
// The list is DERIVED from the registration: every addTools call site
// (tools.go) records its tool's name through Host.add, so the manifest
// cannot drift from the surface — a tool registered is in the list, and
// nothing else is. The exact 27 names are pinned end-to-end by the stdio
// contract test (internal/mcp/stdio_test.go, tools/list through a real
// MCP client).
package mcp

import "github.com/modelcontextprotocol/go-sdk/mcp"

// add registers one tool and records its name in registration order
// (the manifest's single source of truth).
func add[In, Out any](h *Host, s *mcp.Server, t *mcp.Tool, hnd mcp.ToolHandlerFor[In, Out]) {
	h.toolNames = append(h.toolNames, t.Name)
	mcp.AddTool[In, Out](s, t, hnd)
}

// ToolNames — the registered board tools, in addTools registration
// order. Safe to call before the server is built: it builds it (the
// construction is once-guarded and the manifest route may be the first
// request the server ever serves).
func (h *Host) ToolNames() []string {
	h.Server()
	return h.toolNames
}
