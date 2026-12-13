// SPDX-License-Identifier: AGPL-3.0-only

// host.go — the two MCP transports: stdio (the `liaisely mcp` command) and
// streamable-HTTP (mounted at /mcp by the api server).
package mcp

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// RunStdio runs the MCP server over stdin/stdout until ctx is done or the
// transport closes. stdout is the protocol channel: all logging MUST go to
// stderr (the caller configures slog accordingly; the SDK's own Logger here
// is pointed at the same logger, which the cli wires to stderr).
func (h *Host) RunStdio(ctx context.Context) error {
	return h.Server().Run(ctx, &mcp.StdioTransport{})
}

// HTTPHandler returns the streamable-HTTP handler for /mcp.
//
// Stateless mode (SEP-2567): every POST runs in a fresh temporary session,
// no session ids, no GET/DELETE. That matches this deployment: stateless
// agent clients over a token-authenticated LAN endpoint, and it removes an
// entire class of session-bookkeeping state (there is nothing to persist or
// replay — the board's SQLite is the durable state).
func (h *Host) HTTPHandler() http.Handler {
	srv := h.Server()
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{
			Stateless:      true,
			JSONResponse:   true, // plain JSON responses; no SSE needed (no push from this server)
			Logger:         h.log,
			SessionTimeout: 10 * time.Minute,
			// The board is token-authenticated; the SDK's own body cap
			// (4 MiB) sits inside our 1 MiB limitBody, which binds first.
		})
}

// Log is the host's logger (exposed for the api layer's request logging).
func (h *Host) Log() *slog.Logger { return h.log }
