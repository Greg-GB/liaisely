// SPDX-License-Identifier: AGPL-3.0-only

// agents.go — agent configuration routes (plan M7 §4.1, D0).
//
//	POST   /api/v1/agents/{agent}/token   (M6 D3, tokens.go)
//	GET    /api/v1/agents/tokens          (M6 D3, tokens.go)
//	DELETE /api/v1/agents/{agent}/token   (M6 D3, tokens.go)
//	PATCH  /api/v1/agents/{agent}         (M7 D0) set capabilities
//	DELETE /api/v1/agents/{agent}         (M7 D5) delete the agent row
//
// Like token management, agent configuration is server configuration
// (agents table), not board law: the engine and its event log are
// untouched. v1 requires the SHARED token on every route here — a
// personal (locked) token must not be able to configure or delete agents
// (requireSharedToken, tokens.go).
package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// agentPatchBody — the D0 set-capabilities body (LIA-441: roles joined).
// Unknown fields are rejected (version-mismatch hygiene, rest.go).
// Semantics: capabilities is always set (the D0 law: a missing field
// clears the set — the CLI's `agent set` always sends it); roles is
// optional — nil = unchanged, an empty slice clears.
type agentPatchBody struct {
	Capabilities []string `json:"capabilities"`
	Roles        []string `json:"roles"`
}

// patchAgent — PATCH /api/v1/agents/{agent} → 200 agent. Sets the
// capability set (normalized: trimmed, deduped, bounded — model.
// NormalizeCapabilities is the single validation entry point) and, when
// provided, the role set (model.NormalizeRoles: the same hygiene plus
// the closed-vocabulary law — an unknown role token is a named 400 at
// write time, the fail-closed posture the design spike §2 requires).
// The agent row is created on first write: registering capabilities or
// roles pre-registers the agent (it shows in `who` as not-alive until
// its first request).
func (s *Server) patchAgent(w http.ResponseWriter, r *http.Request) {
	if !s.requireSharedToken(w, r) {
		return
	}
	agent := r.PathValue("agent")
	if agent == "" {
		s.writeError(w, model.New(model.CodeBadRequest, "agent name required"))
		return
	}
	var body agentPatchBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	caps, err := model.NormalizeCapabilities(body.Capabilities)
	if err != nil {
		s.writeError(w, model.BadRequest("capabilities: "+err.Error()))
		return
	}
	var roles []string
	if body.Roles != nil {
		if roles, err = model.NormalizeRoles(body.Roles); err != nil {
			s.writeError(w, model.BadRequest("roles: "+err.Error()))
			return
		}
	}
	settingRoles := body.Roles != nil
	// Same WriteTx as the audit row (LIA-163).
	if err := store.WriteTx(r.Context(), s.db, func(tx *sql.Tx) error {
		if err := store.SetAgentCapabilities(r.Context(), tx, agent, caps, time.Now()); err != nil {
			return err
		}
		if settingRoles {
			if err := store.SetAgentRoles(r.Context(), tx, agent, roles, time.Now()); err != nil {
				return err
			}
		}
		data := map[string]any{"agent": agent, "capabilities": strings.Join(caps, ",")}
		if settingRoles {
			data["roles"] = strings.Join(roles, ",")
		}
		audit, aerr := json.Marshal(data) // map keys marshal sorted: deterministic
		if aerr != nil {
			return aerr
		}
		_, err := store.AppendAuditTx(r.Context(), tx, string(model.EventAgentConfigured), ctxAgent(r.Context()),
			string(audit), time.Now())
		return err
	}); err != nil {
		s.writeError(w, model.Internalf("set agent configuration: %v", err))
		return
	}
	row, err := store.GetAgent(r.Context(), s.db, agent)
	if err != nil {
		s.writeError(w, model.Internalf("load agent: %v", err))
		return
	}
	if row == nil {
		// Impossible (the upsert just ran); fail closed.
		s.writeError(w, model.Internalf("agent %s vanished after upsert", agent))
		return
	}
	writeJSON(w, http.StatusOK, model.Agent{
		Name:         row.Name,
		Capabilities: row.Capabilities,
		Roles:        row.Roles,
		FirstSeen:    row.FirstSeen,
		LastSeen:     row.LastSeen,
		Alive:        time.Since(row.LastSeen) <= logic.LivenessWindow,
	})
}
