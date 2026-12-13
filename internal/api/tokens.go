// SPDX-License-Identifier: AGPL-3.0-only

// tokens.go — per-agent token management (plan M6 §4.3, D3).
//
// Routes (a documented superset beyond §18.3, like the claim/next
// additions):
//
//	POST   /api/v1/agents/{agent}/token   issue (the token is returned ONCE)
//	GET    /api/v1/agents/tokens          list the token state of all agents
//	DELETE /api/v1/agents/{agent}/token   revoke
//
// v1 requires the SHARED token: a caller authenticated with a personal
// token is refused with FORBIDDEN — its identity is locked to its own
// agent, and one agent's token must not be able to mint or revoke
// another's. Token management is server configuration (agents table),
// not board law: the engine and its event log are untouched.
package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// requireSharedToken lets through only shared-token callers (the shared token, or the tokenless local
// faces, which are the operator by construction); a per-agent-token
// caller (locked identity) is refused.
func (s *Server) requireSharedToken(w http.ResponseWriter, r *http.Request) bool {
	if tokenLocked(r.Context()) {
		s.writeError(w, model.New(model.CodeForbidden,
			"this route requires the shared token"))
		return false
	}
	return true
}

// requireAdminToken — the token and account routes' admin rule
// (LIA-400): the shared token, the tokenless local faces, or a LOCKED
// OPERATOR-kind token (the LIA-282 human authority — the shared-token
// authority with a locked identity: "a locked operator token is
// operator-class on the wire"). A locked agent- or account-kind token
// is refused 403 — one principal's credential must not mint or revoke
// another's. The other admin routes (the agent capabilities patch, the
// backup) keep requireSharedToken: the LIA-400 decision is the token +
// account routes only.
func (s *Server) requireAdminToken(w http.ResponseWriter, r *http.Request) bool {
	if tokenLocked(r.Context()) {
		if agentKind(r.Context()) == string(model.AgentKindOperator) {
			return true
		}
		s.writeError(w, model.New(model.CodeForbidden,
			"token management requires the shared or an operator token"))
		return false
	}
	return true
}

// tokenACL is the token routes' admin-surface rule, extended per board
// (M12 #3, LIA-153, mode B): the ?board=<key> parameter names the target
// board. A board WITH an owner is owned — its agent tokens are issued
// and revoked by the owner account: never by anyone holding a shared
// token (or operator token), never by another account (403 class),
// never by a personal (agent) token. A board WITHOUT an owner — or no
// board named at all — keeps the mode A rule (requireAdminToken: the
// shared token or a locked operator-kind token, LIA-400), which is what
// makes a no-account deployment byte-for-byte mode A: with no
// ownership rows, every request falls through to the rule as it stands.
func (s *Server) tokenACL(w http.ResponseWriter, r *http.Request, board string) bool {
	owner, err := store.BoardOwner(r.Context(), s.db, board)
	if err != nil {
		s.writeError(w, model.Internalf("board owner: %v", err))
		return false
	}
	if owner == "" {
		return s.requireAdminToken(w, r)
	}
	if tokenLocked(r.Context()) &&
		agentKind(r.Context()) == string(model.AgentKindAccount) &&
		ctxAgent(r.Context()) == owner {
		return true // the owner manages its board's agent tokens
	}
	if tokenLocked(r.Context()) {
		s.writeError(w, model.New(model.CodeForbidden,
			"board "+board+" is owned by "+owner+": its agent tokens are managed by the owner account, not by this credential"))
		return false
	}
	s.writeError(w, model.New(model.CodeForbidden,
		"board "+board+" is owned by "+owner+": its agent tokens are issued by the owner, never by anyone holding a shared token (mode B)"))
	return false
}

// addAgentToken — POST /api/v1/agents/{agent}/token → 201 {agent, token,
// issued_at}. The token is printed exactly once: only its hash is stored.
func (s *Server) addAgentToken(w http.ResponseWriter, r *http.Request) {
	// Mode B (M12 #3, LIA-153): ?board=<key> names the target board for
	// the per-board ownership ACL; absent, the mode A rule applies.
	if !s.tokenACL(w, r, r.URL.Query().Get("board")) {
		return
	}
	agent := r.PathValue("agent")
	if agent == "" {
		s.writeError(w, model.New(model.CodeBadRequest, "token add requires an agent name"))
		return
	}
	// The principal kind (LIA-282): an explicit ?kind= sets the row's
	// class (operator = the human authority token, agent = the worker
	// class); absent is the kindless mint — an existing row's kind is
	// preserved, a new row defaults to agent (LIA-531). The store
	// validates the value; an unknown kind is a 400.
	kind := r.URL.Query().Get("kind")
	token, err := store.MintToken()
	if err != nil {
		s.writeError(w, model.Internalf("mint token: %v", err))
		return
	}
	// Same WriteTx as the audit row (LIA-163): the token and its durable
	// audit event commit together or not at all.
	var info store.TokenInfo
	actor := ctxAgent(r.Context())
	if err := store.WriteTx(r.Context(), s.db, func(tx *sql.Tx) error {
		var err error
		info, err = store.SetAgentToken(r.Context(), tx, agent, kind, token, time.Now())
		if err != nil {
			return err
		}
		_, err = store.AppendAuditTx(r.Context(), tx, string(model.EventTokenIssued), actor,
			fmt.Sprintf(`{"agent":%q,"kind":%q}`, agent, info.Kind), time.Now())
		return err
	}); err != nil {
		if strings.Contains(err.Error(), "unknown principal kind") {
			s.writeError(w, model.BadRequest("unknown token kind: "+err.Error()))
			return
		}
		s.writeError(w, model.Internalf("store token: %v", err))
		return
	}
	writeJSON(w, http.StatusCreated, model.TokenResult{
		Agent: info.Agent, Kind: info.Kind, Token: token, IssuedAt: info.IssuedAt,
	})
}

// listAgentTokens — GET /api/v1/agents/tokens → {items:[TokenInfo...]}.
// Reads the agents table only; a token issue or revoke never changes
// who/stats/log (regression gate, plan M6 §5).
func (s *Server) listAgentTokens(w http.ResponseWriter, r *http.Request) {
	if !s.tokenACL(w, r, r.URL.Query().Get("board")) {
		return
	}
	rows, err := store.ListAgentTokens(r.Context(), s.db)
	if err != nil {
		s.writeError(w, model.Internalf("list tokens: %v", err))
		return
	}
	items := make([]model.TokenInfo, 0, len(rows))
	for _, row := range rows {
		items = append(items, model.TokenInfo{
			Agent: row.Agent, Kind: row.Kind, HasToken: row.HasToken, IssuedAt: row.IssuedAt,
		})
	}
	writeJSON(w, http.StatusOK, struct {
		Items []model.TokenInfo `json:"items"`
	}{items})
}

// revokeAgentToken — DELETE /api/v1/agents/{agent}/token → 204.
// NOT_FOUND when the agent was never registered.
func (s *Server) revokeAgentToken(w http.ResponseWriter, r *http.Request) {
	if !s.tokenACL(w, r, r.URL.Query().Get("board")) {
		return
	}
	agent := r.PathValue("agent")
	if agent == "" {
		s.writeError(w, model.New(model.CodeBadRequest, "token revoke requires an agent name"))
		return
	}
	// Same WriteTx as the audit row (LIA-163). A miss (no such agent)
	// writes nothing — no event for a no-op.
	var revoked bool
	actor := ctxAgent(r.Context())
	if err := store.WriteTx(r.Context(), s.db, func(tx *sql.Tx) error {
		var err error
		revoked, err = store.RevokeAgentToken(r.Context(), tx, agent)
		if err != nil || !revoked {
			return err
		}
		_, err = store.AppendAuditTx(r.Context(), tx, string(model.EventTokenRevoked), actor,
			fmt.Sprintf(`{"agent":%q}`, agent), time.Now())
		return err
	}); err != nil {
		s.writeError(w, model.Internalf("revoke token: %v", err))
		return
	}
	if !revoked {
		s.writeError(w, model.New(model.CodeNotFound, "no such agent: "+agent))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
