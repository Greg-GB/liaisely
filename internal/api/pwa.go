// SPDX-License-Identifier: AGPL-3.0-only

// pwa.go — the installable-PWA surface of the board page (LIA-949).
//
// The manifest and the two icons are embedded beside board.html and
// served from the /pwa/ prefix: public like /board and /static/ (they
// carry no board data — the manifest is a name, a theme color, and
// icon paths). Deliberately NO service worker and no offline cache:
// the board is a LAN tool whose whole value is liveness, and a stale
// cache would show dead rows (the product-perimeter's liveness law).
// On an http:// LAN origin Chrome will not fire the formal install
// prompt (secure-context requirement); the manifest, theme-color, and
// add-to-homescreen metadata still apply, and an https deployment
// gains installability with zero further changes.
package api

import (
	"embed"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
)

//go:embed pwa
var pwaAssets embed.FS

// handlePWA — GET /pwa/<name> → the embedded manifest or icon. Only
// the three known names are served; anything else gets the canonical
// 404 envelope (no filesystem leak, like /static/).
func (s *Server) handlePWA(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/pwa/")
	switch name {
	case "manifest.webmanifest":
		s.writePWAAsset(w, name, "application/manifest+json; charset=utf-8")
	case "icon-192.png", "icon-512.png":
		s.writePWAAsset(w, name, "image/png")
	default:
		s.writeError(w, model.New(model.CodeNotFound, "pwa asset not found"))
	}
}

func (s *Server) writePWAAsset(w http.ResponseWriter, name, ct string) {
	f, err := pwaAssets.Open("pwa/" + name)
	if err != nil {
		s.writeError(w, model.New(model.CodeNotFound, "pwa asset not found"))
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, err := io.Copy(w, f); err != nil {
		slog.Debug("pwa asset write", "err", err)
	}
}
