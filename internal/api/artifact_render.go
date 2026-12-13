// SPDX-License-Identifier: AGPL-3.0-only

// artifact_render.go — the read-only artifact render route (M13, LIA-312).
//
// GET /api/v1/boards/{key}/tasks/{taskkey}/artifacts/{index}/render serves
// one artifact's deliverable by its position in the task's artifact list
// (0-based):
//
//	kind plan / markdown  →  text/html;  the deliverable rendered as HTML
//	                      (internal/markdown: escape-first, safe by
//	                      construction)
//	kind diff             →  text/plain; the diff text verbatim
//	kind pr / gate        →  404 (the reference kind has no render)
//	index out of range    →  404
//
// The pinned-document law (M13, LIA-365): when the artifact carries a sha,
// the deliverable is the file the ref names — the route reads it and
// verifies its sha256 before serving. A mismatch (or an unreadable file)
// is the named sha-mismatch error (CONFLICT, the task key) and nothing is
// served. Without a sha the inline body is served, byte-for-byte as before.
//
// There is NO write route in v1: a method mismatch on this path is the
// mux's 405 (Allow: GET), rewritten into the canonical envelope by
// canonicalFallback (the Allow header survives). Annotation is the
// existing mechanism — a task comment with @assignee (the mention
// protocol); no new feedback channel.
package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strconv"

	"github.com/Greg-GB/liaisely/internal/markdown"
	"github.com/Greg-GB/liaisely/internal/model"
)

// renderArtifact — see the file comment. The task read rides the service
// (one board read); the render is presentation, not board logic — the
// face owns it, the engine owns nothing new.
func (s *Server) renderArtifact(w http.ResponseWriter, r *http.Request) {
	idx, ok := parseArtifactIndex(r.PathValue("index"))
	if !ok {
		s.writeError(w, model.BadRequest("artifact index must be a non-negative base-10 integer (e.g. 0), got "+strconv.Quote(r.PathValue("index"))))
		return
	}
	ts, err := s.svc.GetTask(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	arts := ts.Task.Artifacts
	if idx >= len(arts) {
		s.writeError(w, model.NotFound(fmt.Sprintf("artifact %d of task %s (it carries %d)", idx, ts.Task.Key, len(arts))))
		return
	}
	a := arts[idx]
	switch a.Kind {
	case model.ArtifactKindPlan, model.ArtifactKindMarkdown, model.ArtifactKindDiff:
		content := a.Body
		if a.Sha != "" {
			// The pinned-document law (M13, LIA-365): the file the ref
			// names is the deliverable, and the sha pins it — verify
			// before serving. Drift (or an unreadable file) is the named
			// sha-mismatch error, and nothing is served.
			data, err := os.ReadFile(a.Ref)
			if err != nil {
				s.writeError(w, model.Keyf(model.CodeConflict,
					fmt.Sprintf("sha-mismatch: artifact %d pins sha256 %s, but the file at %s could not be read (%s) — the pinned document is not served", idx, a.Sha, a.Ref, err),
					ts.Task.Key))
				return
			}
			sum := sha256.Sum256(data)
			if got := hex.EncodeToString(sum[:]); got != a.Sha {
				s.writeError(w, model.Keyf(model.CodeConflict,
					fmt.Sprintf("sha-mismatch: artifact %d pins sha256 %s, but the file at %s hashes to %s — the pinned document has drifted and its content is not served", idx, a.Sha, a.Ref, got),
					ts.Task.Key))
				return
			}
			content = string(data)
		}
		if a.Kind == model.ArtifactKindDiff {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprint(w, content)
		} else {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, markdown.Render(content))
		}
	default:
		s.writeError(w, model.NotFound(fmt.Sprintf("kind %q has no render (renderable kinds: plan, markdown, diff)", a.Kind)))
	}
}

// parseArtifactIndex — a non-negative base-10 integer in canonical form
// (no sign, no leading zeros — the same shape law as the pr ref).
func parseArtifactIndex(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
		if c == '0' && i == 0 && len(s) > 1 {
			return 0, false // "007" is not canonical
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}
