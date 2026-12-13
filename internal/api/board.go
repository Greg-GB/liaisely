// SPDX-License-Identifier: AGPL-3.0-only

// board.go — the human board page (M6 D5, made writable M12, LIA-154):
//
//	GET /board           → the page shell: static HTML + inline CSS,
//	                       served publicly. The shell carries no data:
//	                       every data call is the client's own request
//	                       to the board's routes, carrying the bearer
//	                       token the viewer passes via ?token= (or the
//	                       in-page field) — in-memory only, never
//	                       persisted. Same LAN threat model as the
//	                       shared token (§21).
//	GET /static/<name>  → the client build (web/dist — committed,
//	                       go:embed'd): the TS client over the
//	                       contracted REST (reads + the M12 minimal
//	                       write surface: create, comment, move,
//	                       claim). Public: the build carries code,
//	                       not data.
//
// The contract law (board_test.go, replacing M6 D5's read-only pin):
// the emitted dist/ has exactly one reference to the platform fetch,
// uses no other network primitive and holds no client-side storage,
// and every /api/v1/ route literal in it is on the allowlist — the
// board's GET routes plus the M12 write surface. The write verbs are
// pinned verb by verb in the client's own suite (web/tests).

package api

import (
	_ "embed"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/web"
)

//go:embed board.html
var boardHTML []byte

// handleBoard — GET /board → the page shell. Public: the shell carries
// no data (see the file-level note). The script is the external client
// build (/static/), so the CSP pins scripts to 'self' — no inline JS.
func (s *Server) handleBoard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; script-src 'self'; connect-src 'self'; manifest-src 'self'; img-src 'self'")
	_, _ = w.Write(boardHTML)
}

// handleStatic — GET /static/<name> → the client build from the web
// package's embed (the committed dist/). Public: the build carries
// code, not data (the contract law above pins what it can reach).
// Unknown names get the canonical 404 envelope; the embed's path
// validation keeps the lookup inside dist/ (no traversal).
func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/static/")
	if name == "" || name == "/" {
		s.writeError(w, model.New(model.CodeNotFound, "static asset not found"))
		return
	}
	f, err := web.Assets.Open("dist/" + name)
	if err != nil {
		s.writeError(w, model.New(model.CodeNotFound, "static asset not found"))
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, err := io.Copy(w, f); err != nil {
		slog.Debug("static asset write", "err", err)
	}
}
