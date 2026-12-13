// SPDX-License-Identifier: AGPL-3.0-only

// deletes.go — the D5 delete surface (plan M7 §4.6): three operator
// verbs, all shared-token-only.
//
//	DELETE /api/v1/boards/{key}                (force via ?force=true)
//	DELETE /api/v1/boards/{key}/tasks/{taskkey}
//	DELETE /api/v1/agents/{agent}
//
// Like token management and agent configuration (tokens.go, agents.go),
// these bypass the Service interface and the engine: they are server
// configuration (row deletion with explicit store-level cascades), not
// board law. The engine's event log is never touched (plan §2.4: the
// audit log is reconstructable forever). Refusals are CONFLICT (409) —
// a state problem, not a version problem — and the cascade is
// check-and-delete in ONE store WriteTx (no TOCTOU; store/deletes.go).
//
// Identity: the X-Agent requirement on mutations is enforced in
// auth.go exactly like every other mutation; the actor is stamped in
// the audit trail by the auth layer, but no engine event is created
// for a delete (it is an operator act, like a token revoke).
package api

import (
	"net/http"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// requireOperatorToken — same refusal as requireSharedToken with a
// verb-accurate message (shared helper, per-verb wording).
func (s *Server) requireOperatorToken(w http.ResponseWriter, r *http.Request, verb string) bool {
	if tokenLocked(r.Context()) {
		s.writeError(w, model.New(model.CodeForbidden,
			verb+" requires the shared token"))
		return false
	}
	return true
}

// deleteBoard — DELETE /api/v1/boards/{key} → 204. force=true (query)
// deletes a board with live tasks; without it, a board that still has
// non-terminal work is refused with CONFLICT.
func (s *Server) deleteBoard(w http.ResponseWriter, r *http.Request) {
	if !s.requireOperatorToken(w, r, "board delete") {
		return
	}
	key := r.PathValue("key")
	force := r.URL.Query().Get("force") == "true"
	if err := store.DeleteBoard(r.Context(), s.db, key, force, ctxAgent(r.Context())); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteTask — DELETE /api/v1/boards/{key}/tasks/{taskkey} → 204.
// Only terminal or never-started tasks are deletable; anything with
// history is refused with CONFLICT (the event log keeps the record).
func (s *Server) deleteTask(w http.ResponseWriter, r *http.Request) {
	if !s.requireOperatorToken(w, r, "task delete") {
		return
	}
	board := r.PathValue("key")
	task := r.PathValue("taskkey")
	if err := store.DeleteTask(r.Context(), s.db, board, task, ctxAgent(r.Context())); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteAgent — DELETE /api/v1/agents/{agent} → 204. Refused with
// CONFLICT while the agent is alive (M6 P4 liveness window) or holds a
// live claim; NOT_FOUND when never registered. The personal token is
// on the same row and goes with it.
func (s *Server) deleteAgent(w http.ResponseWriter, r *http.Request) {
	if !s.requireOperatorToken(w, r, "agent delete") {
		return
	}
	agent := r.PathValue("agent")
	// The server clock is the only clock (plan §19): the injected test
	// hook when set, else the wall clock — same pattern as the
	// retention job.
	now := time.Now().UTC()
	if s.cfg.Clock != nil {
		now = s.cfg.Clock.Now().UTC()
	}
	if err := store.DeleteAgentChecked(r.Context(), s.db, agent, now, logic.LivenessWindow, ctxAgent(r.Context())); err != nil {
		s.writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
