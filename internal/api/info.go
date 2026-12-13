// SPDX-License-Identifier: AGPL-3.0-only

// info.go — the deployment-config read (M13, LIA-373): the effective
// deployment layer of the three-layer law as the server runs it
// (docs/configuration.md).
//
// Routes (a documented superset; admin surface like /metrics — the
// auth.go isAdminRoute rule):
//
//	GET /api/v1/info   the effective deployment configuration
//
// Caller law: the shared token (or the tokenless local surface, which
// the auth layer treats as the operator's credential by construction)
// and the locked operator-kind token (LIA-282) may read; a locked
// agent-kind or account-kind token is refused with FORBIDDEN — the
// deployment layer is the operator's, and an agent-class token must
// not read the machine's configuration (the principal-kind roster is
// a map of the admin surface).
//
// Secret law: no secret value leaves the store. The shared token is
// reported as set/unset only; the agent roster carries name + kind
// (the store keeps token hashes, never values).
package api

import (
	"net/http"
	"time"

	"github.com/Greg-GB/liaisely/internal/ghpoll"
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// info — GET /api/v1/info → model.Info. The deployment layer of the
// three-layer law, read as the server runs it: the effective config
// the process started with. There is no runtime mutation of
// deployment settings (they change on restart), so the read is the
// whole surface.
func (s *Server) info(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// The caller class (the portal's admin section renders it): the
	// auth layer has already distinguished the token classes — a
	// locked (personal) token carries its owner's kind on the
	// context; the shared token and the tokenless local surface carry
	// no lock.
	caller := "shared"
	if s.cfg.Token == "" {
		// The tokenless local surface (loopback-only by the §21
		// startup rule): the operator's credential by construction.
		caller = "operator"
	}
	if tokenLocked(ctx) {
		switch agentKind(ctx) {
		case string(model.AgentKindOperator):
			caller = "operator"
		case string(model.AgentKindAgent), string(model.AgentKindAccount):
			s.writeError(w, model.New(model.CodeForbidden,
				"/api/v1/info is the deployment-config read: the shared token or an operator-kind token (an agent-kind or account-kind token is refused)"))
			return
		default:
			s.writeError(w, model.Internalf("locked token with unknown principal kind %q", agentKind(ctx)))
			return
		}
	}

	agents, err := store.ListAgents(ctx, s.db)
	if err != nil {
		s.writeError(w, model.Internalf("agent roster: %v", err))
		return
	}
	roster := make([]model.InfoAgent, 0, len(agents))
	for _, a := range agents {
		kind := a.Kind
		if kind == "" {
			kind = string(model.AgentKindAgent) // schema default, for pre-v12 rows
		}
		// The current configuration (LIA-691): the admin roster editor
		// pre-populates from these, so a save never clears what the
		// operator can see. ListAgents decodes both to non-nil slices
		// (store.decodeJSONStringSlice), so the wire shape is stable.
		roster = append(roster, model.InfoAgent{
			Name:         a.Name,
			Kind:         kind,
			Capabilities: a.Capabilities,
			Roles:        a.Roles,
			LastSeen:     a.LastSeen,
			Alive:        time.Since(a.LastSeen) <= logic.LivenessWindow,
		})
	}

	var backup *model.InfoBackup
	if s.cfg.BackupDir != "" {
		backup = &model.InfoBackup{
			Dir:   s.cfg.BackupDir,
			Every: int64(s.cfg.BackupEvery / time.Second),
			Keep:  s.cfg.BackupKeep,
		}
	}

	// The effective auto-merge policy (M11, LIA-576): the bounds the
	// poller's gate chain actually reads, resolved through the
	// policy's law (zero config = the documented defaults); nil = the
	// poller's opt-in is off.
	var autoMerge *model.InfoAutoMerge
	if s.cfg.GitHub.Enabled() {
		label, maxFiles, maxLines, on, frozen := ghpoll.EffectiveAutoMerge(s.cfg.GitHub)
		autoMerge = &model.InfoAutoMerge{
			On:          on,
			MaxLines:    maxLines,
			MaxFiles:    maxFiles,
			Frozen:      frozen,
			NoAutoLabel: label,
		}
	}

	writeJSON(w, http.StatusOK, model.Info{
		Server:          s.cfg.Version,
		DBPath:          s.cfg.Database,
		Listen:          s.cfg.Listen,
		StrictTokens:    s.cfg.StrictTokens,
		TokenSet:        s.cfg.Token != "",
		ClaimTTL:        s.cfg.ClaimTTL,
		BaseURL:         s.cfg.BaseURL,
		DefaultAgent:    s.cfg.Agent,
		TLS:             s.cfg.TLSCert != "" && s.cfg.TLSKey != "",
		RetentionS:      int64(s.cfg.Retention / time.Second),
		RetentionEveryS: int64(s.cfg.RetentionEvery / time.Second),
		Backup:          backup,
		GitHubPoller:    s.cfg.GitHub.Enabled(),
		AutoMerge:       autoMerge,
		OTLP:            s.cfg.OTLP != nil,
		Agents:          roster,
		Caller:          caller,
		// The running state (M13, LIA-391): the two limiters' effective
		// settings in the limiter's own units (capacity/refill are set
		// once at construction and never mutated — read without the
		// limiter's lock), the engine's attention defaults, and the
		// uptime (the engine process's clock).
		Rate: model.InfoRateLimits{
			IP:    model.InfoRate{Capacity: s.limiter.capacity, RefillPerS: s.limiter.refill},
			Token: model.InfoRate{Capacity: s.tokenLimiter.capacity, RefillPerS: s.tokenLimiter.refill},
		},
		AttentionDefaults: model.InfoAttention{
			ActiveStaleMin:  logic.DefaultActiveStaleMin,
			BlockedStaleMin: logic.DefaultBlockedStaleMin,
			ReviewStaleMin:  logic.DefaultReviewStaleMin,
		},
		UptimeS: s.core.UptimeS(),
	})
}
