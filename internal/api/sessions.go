// SPDX-License-Identifier: AGPL-3.0-only

// sessions.go — server-side sessions (LIA-401): one-time token entry.
//
// The board page exchanges its bearer token ONCE for a session and then
// rides the session — the raw token never needs to touch durable
// storage. Routes:
//
//	POST   /api/v1/sessions        exchange the caller's credential for a session (the id is shown once)
//	GET    /api/v1/sessions        the caller's sessions (operator/shared see all; a locked caller sees its own)
//	DELETE /api/v1/sessions/{id}   revoke (the session's own subject, or the operator/shared class)
//
// The auth layer (auth.go) resolves a "sess_"-prefixed bearer through
// the sessions table: the request then carries exactly the identity the
// token carried — the same class rules everywhere (an agent-kind
// session cannot touch the admin surface, an operator-kind session can
// set the gate field, a shared-kind session is the shared class —
// admin-only in strict mode — with the X-Agent frozen at login).
package api

import (
	"net/http"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// createSession — POST /api/v1/sessions → 201 {id, subject, kind,
// created_at, expires_at, last_used_at}. The caller's credential (the
// bearer in the Authorization header) is exchanged ONCE for the
// session: the full id is shown exactly here; only its hash is stored.
// The identity is locked at login — the class rules ride the session
// for its 30 days. An open server (no token at all, and no locked
// credential) has nothing to exchange: 401.
func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	var subject, kind string
	switch {
	case tokenLocked(r.Context()):
		// a locked credential (personal token or a locked-class
		// session): the identity and class it carries, exactly.
		subject = ctxAgent(r.Context())
		kind = agentKind(r.Context())
	case s.cfg.Token != "":
		// the shared class (the shared token, or a shared-class
		// session): the actor at login, or the class marker "shared"
		// when the credential names none.
		subject = ctxAgent(r.Context())
		if subject == "" {
			subject = "shared"
		}
		kind = string(model.AgentKindShared)
	default:
		// open mode: no credential to exchange for a session.
		s.writeError(w, model.New(model.CodeAuthRequired,
			"no credential to exchange for a session (tokenless server)"))
		return
	}
	sess, err := store.CreateSession(r.Context(), s.db, subject, kind, time.Now())
	if err != nil {
		s.writeError(w, model.Internalf("create session: %v", err))
		return
	}
	writeJSON(w, http.StatusCreated, model.Session{
		ID:         sess.ID,
		Subject:    sess.Subject,
		Kind:       sess.Kind,
		CreatedAt:  sess.CreatedAt,
		ExpiresAt:  sess.ExpiresAt,
		LastUsedAt: sess.LastUsedAt,
	})
}

// listSessions — GET /api/v1/sessions → {items: [...]}. The caller's
// sessions: the operator and shared classes see them all; a locked
// caller (agent/operator/account kind) sees its own subject's only. An
// open caller (no credential) sees nothing — a session is a
// credential's, and the open server has none. Entries carry the id
// prefix, never the full credential.
func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	locked := tokenLocked(r.Context())
	kind := agentKind(r.Context())
	all := (locked && kind == string(model.AgentKindOperator)) ||
		(!locked && s.cfg.Token != "")
	subject := ""
	if !all {
		subject = ctxAgent(r.Context())
		if subject == "" {
			// open caller: no subject, nothing to list.
			writeJSON(w, http.StatusOK, model.SessionPage{Items: []model.SessionView{}})
			return
		}
	}
	rows, err := store.ListSessions(r.Context(), s.db, subject)
	if err != nil {
		s.writeError(w, model.Internalf("list sessions: %v", err))
		return
	}
	items := make([]model.SessionView, 0, len(rows))
	for _, row := range rows {
		items = append(items, model.SessionView{
			IDPrefix:   row.IDPrefix,
			Subject:    row.Subject,
			Kind:       row.Kind,
			CreatedAt:  row.CreatedAt,
			ExpiresAt:  row.ExpiresAt,
			LastUsedAt: row.LastUsedAt,
		})
	}
	writeJSON(w, http.StatusOK, model.SessionPage{Items: items})
}

// revokeSession — DELETE /api/v1/sessions/{id} → 204. The session's own
// subject, or the operator/shared class, revokes: the row is gone at
// once and the next request with it is a 401. An unknown id is 404
// (no such session — revoking a gone session reports the miss).
func (s *Server) revokeSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	hash := store.HashToken(id)
	row, err := store.LookupSession(r.Context(), s.db, hash)
	if err != nil {
		s.writeError(w, model.Internalf("session lookup: %v", err))
		return
	}
	if row == nil {
		s.writeError(w, model.New(model.CodeNotFound, "no such session"))
		return
	}
	locked := tokenLocked(r.Context())
	kind := agentKind(r.Context())
	shared := !locked && s.cfg.Token != ""
	allowed := (locked && kind == string(model.AgentKindOperator)) ||
		shared ||
		(locked && ctxAgent(r.Context()) == row.Subject)
	if !allowed {
		s.writeError(w, model.New(model.CodeForbidden,
			"session revocation: the session's own subject, or the operator or shared class"))
		return
	}
	if _, err := store.DeleteSession(r.Context(), s.db, hash); err != nil {
		s.writeError(w, model.Internalf("revoke session: %v", err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// resolveSession is the auth layer's session path (called from auth.go
// on a "sess_"-prefixed bearer): it resolves the credential, refuses an
// unknown one (401), prunes an expired one on sight (the row is deleted
// as it is seen, then the 401), and returns the identity to attach to
// the context:
//
//   - a locked class (agent/operator/account): subject + kind, X-Agent
//     ignored — exactly the personal-token rules;
//   - the shared class: subject (the X-Agent frozen at login, or
//     "shared"), not locked — the shared-token class rules ride the
//     session (the strict-mode admin-only law included, applied in
//     auth.go), with the X-Agent header ignored from here on.
//
// ok is false when the response was already written (401 or 500).
func (s *Server) resolveSession(w http.ResponseWriter, r *http.Request, got string) (subject, kind string, sharedClass, ok bool) {
	now := time.Now()
	row, err := store.LookupSession(r.Context(), s.db, store.HashToken(got))
	if err != nil {
		s.writeError(w, model.Internalf("session lookup: %v", err))
		return "", "", false, false
	}
	if row == nil {
		s.authRejected(r, "")
		s.writeError(w, model.New(model.CodeAuthRequired, "missing or invalid bearer token"))
		return "", "", false, false
	}
	if now.After(row.ExpiresAt) {
		// expired: pruned on sight, then refused (the design's law —
		// the prune and the refusal ride one decision).
		if _, derr := store.DeleteSession(r.Context(), s.db, row.IDHash); derr != nil {
			s.log.Info("session expiry prune failed", "err", derr)
		}
		s.authRejected(r, row.Subject)
		s.writeError(w, model.New(model.CodeAuthRequired,
			"session expired: sign in again (the token form exchanges a fresh session)"))
		return "", "", false, false
	}
	// last-used refresh: best-effort, outside any board transaction —
	// a miss (a concurrent revoke) is a no-op, like a liveness touch on
	// a gone row.
	if terr := store.TouchSession(r.Context(), s.db, row.IDHash, now); terr != nil {
		s.log.Info("session last-used touch failed", "err", terr)
	}
	if row.Kind == string(model.AgentKindShared) {
		return row.Subject, row.Kind, true, true
	}
	return row.Subject, row.Kind, false, true
}
