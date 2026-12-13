// SPDX-License-Identifier: AGPL-3.0-only

// members.go — the per-board membership tiers (LIA-446, stage 2): the
// mode B board's gate and management routes.
//
// The tiers: owner (today's mode B law — everything), editor (the board
// work verbs + the reads), viewer (the reads only: the same
// board-scoped reads the owner has, byte-for-byte).
//
// The gate (boardGuard, wrapped around the board sub-mux):
//
//   - a board with ZERO member rows is mode A — no gate (byte-for-byte
//     the pre-tiers behavior);
//   - only ACCOUNT credentials are gated: an agent token (the board's
//     worker surface — today's law, unchanged) and the shared-token
//     identities (the operator surface) pass the gate;
//   - an account member is admitted per the route class: read = any
//     tier; work = editor or owner; owner = the owner;
//   - an account with no membership on a tiered board is refused on
//     EVERY board route (reads and writes) with the named FORBIDDEN.
//
// The management routes (the owner class): list / upsert / remove the
// editor and viewer memberships. The owner row is engine-set (board
// creation, the operator's re-set) — never managed (transfer is out of
// scope; the refusal is named).

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// The route classes (LIA-446).
const (
	aclRead  = "read"
	aclWork  = "work"
	aclOwner = "owner"
)

// boardACLClass derives the route class from method + path (LIA-446).
// The owner class: the admin surface — the board delete, the workflow
// edit, ceiling-reset (operator class, LIA-449) and the member
// management. The read class: every GET (the board's reads, the
// monitoring reads) — the viewer's surface. Everything else is a work
// verb: the board's own workflow law applies below the gate.
func boardACLClass(method, path string) string {
	rest := strings.TrimPrefix(path, "/api/v1/boards/")
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[i+1:]
	}
	switch {
	case rest == "" && method == http.MethodDelete:
		return aclOwner
	case rest == "workflow":
		return aclOwner
	case strings.Contains(rest, "ceiling-reset"):
		return aclOwner
	case rest == "members":
		return aclRead
	case strings.HasPrefix(rest, "members/"):
		return aclOwner
	case strings.HasPrefix(rest, "tasks/") && method == http.MethodDelete:
		return aclOwner
	case method == http.MethodGet:
		return aclRead
	}
	return aclWork
}

// boardACL is the per-board membership gate (LIA-446): the board must
// have no members (mode A — pass) or the caller must carry the tier the
// class admits. Only account credentials are gated — see the file
// header for the law.
func (s *Server) boardACL(w http.ResponseWriter, r *http.Request, board, class string) bool {
	if board == "" {
		return true
	}
	members, err := store.BoardMembers(r.Context(), s.db, board)
	if err != nil {
		s.writeError(w, model.Internalf("board members: %v", err))
		return false
	}
	if len(members) == 0 {
		return true // mode A board: no gate (byte-for-byte)
	}
	if !tokenLocked(r.Context()) || agentKind(r.Context()) != string(model.AgentKindAccount) {
		return true // an agent or shared-token identity: today's law, unchanged
	}
	caller := ctxAgent(r.Context())
	need := "editor or owner"
	switch class {
	case aclRead:
		need = "a membership (any tier)"
	case aclOwner:
		need = "the owner role"
	}
	for _, m := range members {
		if m.Member != caller {
			continue
		}
		ok := class == aclRead || m.Role == "owner" || (class == aclWork && m.Role == "editor")
		if !ok {
			s.writeError(w, model.New(model.CodeForbidden,
				"board "+board+": account "+caller+" is a "+m.Role+"; this route requires "+need))
		}
		return ok
	}
	s.writeError(w, model.New(model.CodeForbidden,
		"board "+board+" is tiered: account "+caller+" carries no membership (the board admits only its members)"))
	return false
}

// boardGuard wraps the board sub-mux with the membership gate
// (LIA-446): the board key comes from the path, the class from
// method + path. The bare board path (no key) reaches the sub-mux only
// as a method mismatch (the list/create exact patterns take the GET and
// POST first): the stdlib 405, rewritten into the canonical envelope by
// the fallback.
func (s *Server) boardGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasPrefix(path, "/api/v1/boards/") {
			key := strings.TrimPrefix(path, "/api/v1/boards/")
			if i := strings.IndexByte(key, '/'); i >= 0 {
				key = key[:i]
			}
			if key == "" {
				http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
				return
			}
			if !s.boardACL(w, r, key, boardACLClass(r.Method, path)) {
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// ---- the management routes (the owner class; the guard applied) --------

// listBoardMembers — GET /api/v1/boards/{key}/members: the membership,
// sorted by name (any member — the read class).
func (s *Server) listBoardMembers(w http.ResponseWriter, r *http.Request) {
	rows, err := store.BoardMembers(r.Context(), s.db, r.PathValue("key"))
	if err != nil {
		s.writeError(w, model.Internalf("board members: %v", err))
		return
	}
	out := make([]model.BoardMember, 0, len(rows))
	for _, m := range rows {
		out = append(out, model.BoardMember{Name: m.Member, Role: m.Role})
	}
	writeJSON(w, http.StatusOK, out)
}

type setMemberBody struct {
	Role string `json:"role"`
}

// putBoardMember — PUT /api/v1/boards/{key}/members/{name}
// {"role": "editor"|"viewer"}: upserts the membership (the owner class).
// The owner row is not managed — touching it is the named refusal.
func (s *Server) putBoardMember(w http.ResponseWriter, r *http.Request) {
	var body setMemberBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.writeError(w, model.BadRequest("the body must be {\"role\": \"editor\"|\"viewer\"}"))
		return
	}
	board := r.PathValue("key")
	name := r.PathValue("name")
	if body.Role != "editor" && body.Role != "viewer" {
		s.writeError(w, model.BadRequest("role must be editor or viewer (the owner row is engine-set)"))
		return
	}
	if role, err := store.BoardRole(r.Context(), s.db, board, name); err != nil {
		s.writeError(w, model.Internalf("board role: %v", err))
		return
	} else if role == "owner" {
		s.writeError(w, model.Conflict("board "+board+": "+name+" is the owner (the owner row is not managed — transfer is out of scope)"))
		return
	}
	if err := store.SetBoardMember(r.Context(), s.db, board, name, body.Role, time.Now()); err != nil {
		s.writeError(w, model.Internalf("set member: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, model.BoardMember{Name: name, Role: body.Role})
}

// deleteBoardMember — DELETE /api/v1/boards/{key}/members/{name}:
// removes the editor/viewer membership (the owner class). The owner row
// is the named refusal; a missing member is NOT_FOUND.
func (s *Server) deleteBoardMember(w http.ResponseWriter, r *http.Request) {
	board := r.PathValue("key")
	name := r.PathValue("name")
	ok, err := store.RemoveBoardMember(r.Context(), s.db, board, name)
	if err != nil {
		if strings.Contains(err.Error(), "owner row is not managed") {
			s.writeError(w, model.Conflict(err.Error()))
			return
		}
		s.writeError(w, model.Internalf("remove member: %v", err))
		return
	}
	if !ok {
		s.writeError(w, model.New(model.CodeNotFound, "no such member on board "+board+": "+name))
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"removed": true})
}
