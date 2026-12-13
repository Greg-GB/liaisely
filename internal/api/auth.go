// SPDX-License-Identifier: AGPL-3.0-only

// auth.go — identity and authorization for the server faces.
//
// Model (plan §21, LAN trust): ONE shared bearer token. When the server is
// started with --token, every non-public path requires
//
//	Authorization: Bearer <token>   (constant-time compare).
//
// M6 D3 adds per-agent tokens: a bearer token that is NOT the shared one
// is looked up in the agents table by hash; a match authenticates the
// caller as that agent with the identity LOCKED — the X-Agent header is
// ignored (the token IS the identity; impersonation is impossible). A
// request on the shared token honors X-Agent exactly as before, and a
// server without a token is unchanged.
//
// Strict mode (M11 D1, serve --strict-tokens): the shared token
// authenticates the admin surface only (agent/token management, delete
// routes); every work route requires a per-agent token. Default off.
//
// The X-Agent header carries the caller identity:
//   - REQUIRED for mutating calls (POST/PATCH/PUT/DELETE) — a mutation
//     without an actor cannot be stamped in the audit log
//   - optional for reads (a read registers liveness when present)
//
// EVERY authenticated request with an agent refreshes that agent's
// last_seen (P4 liveness), which is why `who` works without a dedicated
// heartbeat call.
//
// The server REFUSES to start on a non-loopback listen address without a
// token (§21) — a LAN board without a password is a foot-gun, not a
// feature.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// Public paths need no token and register no liveness:
//   - /healthz   — container liveness probe. PUBLIC BY DESIGN (M12,
//     LIA-164): the probe must work pre-auth, and the response carries
//     no board data (version + activity seq + uptime).
//   - /api/v1/manifest — the tool manifest (M13, LIA-346). PUBLIC BY
//     DESIGN, like /healthz: tool names are not secrets, and a client
//     that cannot reach the board's data (a fresh pairing, a revoked
//     token) still needs the manifest to run the doctor verb. The
//     response carries no board data (server version + tool names).
//   - /.well-known/agent-card.json — A2A discovery is public by protocol
//   - /board     — the human page shell (M6 D5): it carries no data; the
//     page's own data calls carry the viewer's token (?token=)
//   - /static/   — the page's client build (M12, LIA-154): it carries
//     code, not data (the contract law in board_test.go pins what the
//     code can reach)
//
// /metrics is NOT public (M12, LIA-164): it is the ops surface, and a
// scrape that can see board keys, agent names and task counts is a
// recon map for the rest of the API. The choice — a TOKEN, not a
// second loopback listener — keeps one port and one auth model: the
// scrape carries the board token like any other read (it is an admin
// route, so the operator's shared token works in strict mode too, and
// a tokenless read stamps no liveness). On a tokenless server — which
// is loopback-only by the §21 startup rule — the token check is a
// no-op, so a local scrape is unchanged.
var publicPrefixes = []string{
	"/healthz",
	"/api/v1/manifest",
	"/.well-known/agent-card.json",
	"/board",
	"/static",
	"/pwa", // the PWA manifest + icons (LIA-949): name, theme color, icon paths — no board data
	"/",    // the root redirect target is public like /board (LIA-573)
}

// boardFromRequest reports the board a request touches (M11, LIA-129):
// board-scoped routes carry the key in the path (/api/v1/boards/{key}/...),
// and two global routes accept ?board= (events, export). A request naming
// no board (a purely global route) returns "" — the per-board touch is
// stamped only for requests that touch a board.
func boardFromRequest(r *http.Request) string {
	const prefix = "/api/v1/boards/"
	if strings.HasPrefix(r.URL.Path, prefix) {
		if key := strings.SplitN(r.URL.Path[len(prefix):], "/", 2)[0]; key != "" {
			return key
		}
	}
	return r.URL.Query().Get("board")
}

// isPublic reports whether a path bypasses token + agent auth.
func isPublic(path string) bool {
	for _, p := range publicPrefixes {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// isLoopback reports whether a listen address is loopback-only. A bare
// ":8790" (host "") or an explicit 0.0.0.0/:: binds every interface and is
// therefore NOT loopback.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr // already a bare host
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		return false
	}
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false // unresolvable host: fail closed
}

// isAdminRoute reports whether a request targets the operator (admin)
// surface the shared token may touch in strict mode: the agent-config +
// token routes under /api/v1/agents/, the delete surface (DELETE
// /api/v1/boards/...), /metrics — the ops surface (M12, LIA-164): the
// scrape belongs to the operator, and in strict mode it must not need an
// agent token (and a tokenless read stamps no liveness) — and
// /api/v1/backup (LIA-252): the consistent snapshot of the whole board
// DB is an ops act, and a personal (agent) token must not be able to
// pull it (the data is the board's; the operator owns the backup).
// Everything else is a work route and requires a per-agent token
// (M11 D1).
func isAdminRoute(method, path string) bool {
	if strings.HasPrefix(path, "/api/v1/agents/") {
		return true
	}
	// The mode B account surface (M12 #3, LIA-153): the operator's
	// bootstrap routes — admin surface, like the token routes.
	if path == "/api/v1/accounts" || strings.HasPrefix(path, "/api/v1/accounts/") {
		return true
	}
	if path == "/metrics" || path == "/api/v1/backup" {
		return true
	}
	// The deployment-config read (M13, LIA-373): the effective
	// deployment layer, read-only. Admin surface like /metrics — the
	// operator's shared token reaches it in strict mode, and the
	// handler's own refusal keeps the agent-class tokens out in every
	// mode (an operator-kind token passes: the human authority reads
	// its own deployment).
	if path == "/api/v1/info" {
		return true
	}
	// The session surface (LIA-401): the one-time-token-entry exchange
	// and session management. The operator's shared token reaches it in
	// strict mode (sign-in with the shared token); a personal token
	// reaches it in every mode (the handlers' own class ACL applies).
	if path == "/api/v1/sessions" || strings.HasPrefix(path, "/api/v1/sessions/") {
		return true
	}
	// The read-only roster routes (LIA-706): `who`, `agent show` (which
	// reads through /who), and the board roster are READS — who is alive,
	// what they carry, their roles/capabilities (since LIA-691). The shared
	// token may do them in strict mode: a read is a read, and refusing it
	// forces the heaviest fallback (a full board export) to answer "who is
	// alive?" (the 2026-12-03 incident). GET-only — the agent MUTATIONS
	// (set/delete under /api/v1/agents/) stay admin-gated, and the roster
	// paths carry no writes. A personal token already reaches them in every
	// mode, so this makes the reads work with ANY valid board token.
	if method == http.MethodGet {
		if path == "/api/v1/who" {
			return true
		}
		if strings.HasPrefix(path, "/api/v1/boards/") && strings.HasSuffix(path, "/roster") {
			return true
		}
	}
	return method == http.MethodDelete && strings.HasPrefix(path, "/api/v1/boards/")
}

// auth wraps a handler with rate limiting, token + identity auth, and
// liveness.
//
// Public paths pass through untouched. Everything else:
//  0. rate limit (M12, LIA-162): a per-IP token bucket in front of the
//     token compare — a burst over the capacity gets 429 RATE_LIMITED
//     (the error envelope, Retry-After header) before any token work;
//     a slow caller never touches the ceiling.
//  1. token check (when the server has one) → 401 AUTH_REQUIRED.
//     The shared token authenticates as the X-Agent identity (today's
//     behavior); any other token is resolved to its owner agent via the
//     per-agent token table (M6 D3) and LOCKS the identity — X-Agent is
//     ignored.
//  2. X-Agent present → liveness upsert (best-effort: a liveness failure is
//     an internal error, not an auth decision)
//  3. X-Agent required for mutations → 401 AUTH_REQUIRED (never triggered
//     for a locked identity — the token carries its own actor)
//
// The agent (and, for a per-agent token, the locked flag) is attached to
// the context for the handlers.
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPublic(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		// 0. rate limit (M12, LIA-162): a per-IP token bucket in front
		//    of the token compare. A brute-force of the shared token is
		//    a burst from one address: it spends the bucket and gets
		//    429 RATE_LIMITED before any token work happens — while a
		//    slow caller is never refused (the refill covers its rate).
		//    Refusals carry the canonical envelope + a Retry-After
		//    header (seconds until the next token).
		if ok, wait := s.limiter.allow(clientIP(r)); !ok {
			// wait > 0 always (a refusal means tokens < 1): int() + 1 is
			// the ceiling in whole seconds for Retry-After.
			secs := int(wait.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			s.writeError(w, model.New(model.CodeRateLimited,
				"too many requests from this address: slow down (per-IP limit; see Retry-After)"))
			return
		}
		// 1. token
		var locked, lockedKind, sessAgent string
		if s.cfg.Token != "" {
			got := bearerToken(r)
			if got == "" {
				s.authRejected(r, r.Header.Get("X-Agent"))
				s.writeError(w, model.New(model.CodeAuthRequired, "missing or invalid bearer token"))
				return
			}
			// 1.5 per-token rate limit (LIA-254): the unit is the
			// PRESENTED bearer token, hashed — a personal token is its
			// own bucket, the shared token its own, and an invalid token
			// value still gets one (a brute-force of per-agent tokens is
			// a burst from one value and spends that bucket like the IP
			// limiter spends an address). An authenticated caller is
			// unbounded behind the IP limiter alone; this closes the
			// stuck-agent-loop hole. The hash is the bucket key, never
			// the raw token (no credential in the limiter's map).
			tokKey := store.HashToken(got)
			if ok, wait := s.tokenLimiter.allow(tokKey); !ok {
				secs := int(wait.Seconds()) + 1
				w.Header().Set("Retry-After", strconv.Itoa(secs))
				s.writeError(w, model.New(model.CodeRateLimited,
					"too many requests from this token: slow down (per-token limit; see Retry-After)"))
				return
			}
			switch {
			case subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.Token)) == 1:
				// shared token: X-Agent honored. In strict mode the shared
				// token authenticates the admin surface only — every other
				// route needs a per-agent token (M11 D1).
				if s.cfg.StrictTokens && !isAdminRoute(r.Method, r.URL.Path) {
					s.writeError(w, model.New(model.CodeAuthRequired,
						"shared token is admin-only in strict mode: mint a per-agent token (liaisely token add <agent>)"))
					return
				}
			case strings.HasPrefix(got, store.SessionIDPrefix):
				// session bearer (LIA-401): the one-time-token-entry
				// credential — resolves through the sessions table (unknown:
				// 401; expired: pruned on sight, then 401). The session
				// carries the identity its exchange fixed.
				subject, kind, sharedClass, ok := s.resolveSession(w, r, got)
				if !ok {
					return
				}
				if sharedClass {
					// the shared class: the strict-mode admin-only law rides
					// the session exactly as it rides the shared token.
					if s.cfg.StrictTokens && !isAdminRoute(r.Method, r.URL.Path) {
						s.writeError(w, model.New(model.CodeAuthRequired,
							"session (shared class) is admin-only in strict mode: sign in with a per-agent token"))
						return
					}
					// X-Agent ignored: frozen at login. The class marker
					// "shared" (no X-Agent at login) leaves agent empty —
					// exactly a raw shared token without X-Agent (no
					// liveness row, mutations still need an actor).
					if subject != "shared" {
						sessAgent = subject
					}
				} else {
					// a locked class (agent/operator/account): exactly the
					// personal-token rules (X-Agent ignored, the owner row's
					// class everywhere).
					locked = subject
					lockedKind = kind
				}
			default:
				// per-agent token: identity locked to the owner (M6 D3).
				// The owner row's kind (LIA-282) names the principal class
				// — agent (the worker default) or operator (the human
				// authority). Both lock the identity identically; an
				// operator token is a personal-token-shaped credential, so
				// it is accepted on work routes in strict mode exactly like
				// a personal one, and joins the gate-field operator class
				// (the caller-class law reads lockedKind).
				//
				// Mode B (M12 #3, LIA-153): when the agents table has no
				// match, the accounts table is the one other place a
				// personal token can live — the owner/operator principal.
				// Same lock law: the token IS the identity, X-Agent
				// ignored. The kind is "account" — a per-board, not an
				// operator: the engine's operator-bypass law reads the
				// agents table (an account is never there), so an account
				// carries no board-wide authority, and the liveness-skip
				// law (store.IsAccount) keeps it out of the roster.
				hash := store.HashToken(got)
				owner, kind, err := store.LookupAgentByTokenHash(r.Context(), s.db, hash)
				if err != nil {
					s.writeError(w, model.Internalf("token lookup: %v", err))
					return
				}
				if owner == "" {
					acct, aerr := store.LookupAccountByTokenHash(r.Context(), s.db, hash)
					if aerr != nil {
						s.writeError(w, model.Internalf("account lookup: %v", aerr))
						return
					}
					if acct == "" {
						s.authRejected(r, r.Header.Get("X-Agent"))
						s.writeError(w, model.New(model.CodeAuthRequired, "missing or invalid bearer token"))
						return
					}
					locked = acct
					lockedKind = string(model.AgentKindAccount)
				} else {
					locked = owner
					lockedKind = kind
				}
			}
		}
		agent := r.Header.Get("X-Agent")
		if locked != "" {
			agent = locked // X-Agent is ignored: the token IS the identity
		} else if sessAgent != "" {
			agent = sessAgent // X-Agent is ignored: a shared session froze it at login
		}
		// LIA-464: the client's own host:pid registration (opt-in:
		// absent or malformed headers = not registered — the liveness
		// law is byte-for-byte today's). Both the request-path touch
		// (TouchAgent, below) and the mutation-path touch (the engine's
		// touchAgentTx, via the context) read it from the context.
		r = r.WithContext(logic.SetClientLiveness(r.Context(),
			strings.TrimSpace(r.Header.Get("X-Liaisely-Host")),
			strings.TrimSpace(r.Header.Get("X-Liaisely-PID"))))
		// 2. liveness: every authenticated, identity-bearing request. The
		//    request's board (path key or ?board=) also stamps the
		//    per-board touch — the board-scoped roster's liveness (M11,
		//    LIA-129). Global routes name no board and stamp the global
		//    row only.
		if agent != "" {
			if err := s.core.TouchAgent(r.Context(), boardFromRequest(r), agent); err != nil {
				s.writeError(w, model.Internalf("liveness: %v", err))
				return
			}
		}
		// 3. mutations need an actor (audit trail is stamped per call).
		//    The agent faces are exempt: their protocols carry their own
		//    identity (see identityExempt).
		if !readMethod(r.Method) && agent == "" && !identityExempt(r.URL.Path) {
			s.writeError(w, model.New(model.CodeAuthRequired,
				"mutating calls require the X-Agent header"))
			return
		}
		ctx := withAgent(r.Context(), agent)
		if locked != "" {
			ctx = withTokenLocked(ctx)
			ctx = withAgentKind(ctx, lockedKind)
		}
		// WithContext returns a copy; the mux sets the route pattern on
		// that copy, while the instrumentation outside us reads the
		// original request. Propagate the pattern back so metric labels
		// carry the normalized route pattern (bounded cardinality,
		// plan §20) instead of "unmatched".
		cr := r.WithContext(ctx)
		// The instrumentation layer outside us logs the resolved agent
		// from the statusWriter: this context copy never reaches the
		// original request (same return channel as r.Pattern, LIA-37).
		if sw, ok := w.(*statusWriter); ok {
			sw.agent = agent
		}
		next.ServeHTTP(w, cr)
		r.Pattern = cr.Pattern
	})
}

// identityExempt reports whether a path is exempt from the X-Agent
// mutation rule: those faces carry their own identity protocol.
//   - /a2a — the A2A protocol identifies the sender by the shared bearer
//     token (LAN trust, §21); the A2A executor stamps board mutations with
//     its own actor ("a2a"), so the audit trail is still stamped per call.
//   - /mcp — tool calls resolve identity per call (tool param > X-Agent
//     context > host default), and the tool layer refuses a mutation with
//     no resolved actor (same rule, enforced where the identity lives).
//   - /api/v1/sessions — the session face (LIA-401): the bearer itself is
//     the identity protocol (a session or the credential it was exchanged
//     from); a shared-class exchange without an X-Agent is a legitimate
//     mutation (sign-in), so the rule is enforced by the handlers' own
//     class ACL instead.
func identityExempt(path string) bool {
	return strings.HasPrefix(path, "/a2a") ||
		strings.HasPrefix(path, "/mcp") ||
		strings.HasPrefix(path, "/api/v1/sessions")
}

// readMethod is a method that changes nothing.
func readMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// authRejected logs one info line per invalid/missing-token rejection
// (M13, LIA-334): at the default log level, an invalid-credential attempt
// is visible in the log, not only in the 401 metric and the rate-limit
// 429s. The line is bounded by the always-on per-IP limiter (allow() runs
// before the token work), so a flood cannot drown the log unboundedly.
// The token value never appears (no credential in any log line, the
// standing law).
func (s *Server) authRejected(r *http.Request, agent string) {
	args := []any{"ip", clientIP(r), "method", r.Method, "path", r.URL.Path}
	if agent != "" {
		args = append(args, "agent", agent)
	}
	s.log.Info("auth rejected", args...)
}

// bearerToken extracts the bearer credential ("" when absent/malformed).
func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
}

// ctxAgent returns the authenticated agent from the context.
func ctxAgent(ctx context.Context) string {
	v, _ := ctx.Value(agentKey{}).(string)
	return v
}

type agentKey struct{}

func withAgent(ctx context.Context, agent string) context.Context {
	return context.WithValue(ctx, agentKey{}, agent)
}

// tokenLocked marks a request authenticated with a per-agent token (M6
// D3): its identity is locked, so the token-management routes refuse it —
// one agent's token must not mint or revoke another agent's.
type tokenLockedKey struct{}

func withTokenLocked(ctx context.Context) context.Context {
	return context.WithValue(ctx, tokenLockedKey{}, true)
}

func tokenLocked(ctx context.Context) bool {
	v, _ := ctx.Value(tokenLockedKey{}).(bool)
	return v
}

// agentKind carries the principal class of a locked (per-agent or
// operator) token (LIA-282): "agent" (the worker default) or "operator"
// (the human authority). The gate-field caller-class law reads it: a
// locked operator token is the operator class on the wire face, like the
// shared token.
type agentKindKey struct{}

func withAgentKind(ctx context.Context, kind string) context.Context {
	return context.WithValue(ctx, agentKindKey{}, kind)
}

func agentKind(ctx context.Context) string {
	v, _ := ctx.Value(agentKindKey{}).(string)
	if v == "" {
		v = string(model.AgentKindAgent)
	}
	return v
}

// writeJSON emits a canonical JSON value.
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		// headers are out; nothing left to do but log
		slog.Error("write response", "err", err)
	}
}

// writeError maps a canonical model.Error to its HTTP status + envelope
// (plan §18.2). Unknown errors become 500 INTERNAL and are logged.
func (s *Server) writeError(w http.ResponseWriter, err error) {
	code, httpStatus := model.CodeInternal, http.StatusInternalServerError
	// Request context for the error lines (M13, LIA-334): the
	// statusWriter carries the request id/agent/method/path from the
	// instrument middleware, so an error line correlates with the request
	// log line by id, not by timestamp alone. Absent writer (or a writer
	// without an id) = no context fields, the lines stand alone.
	var ctx []any
	if sw, ok := w.(*statusWriter); ok && sw.id != "" {
		ctx = []any{"id", sw.id, "agent", sw.agent, "method", sw.method, "path", sw.path}
	}
	if e, ok := model.As(err); ok {
		code = e.Code
		httpStatus = statusForCode(e.Code)
		if e.Code == model.CodeInternal {
			s.log.Error("internal error", append([]any{"err", err.Error()}, ctx...)...)
		} else {
			slog.Debug("request error", "code", e.Code, "key", e.Key, "msg", e.Message)
		}
	} else {
		s.log.Error("unwrapped error", append([]any{"err", err.Error()}, ctx...)...)
	}
	writeJSON(w, httpStatus, model.ErrorEnvelope{Error: model.ErrorBody{
		Code: code,
		// message: canonical errors carry their own; unknowns get the raw
		Message:   messageFor(err, code),
		Key:       keyFor(err),
		Retryable: retryableFor(err),
	}})
}

// statusForCode is the canonical code → HTTP status map (§18.2).
func statusForCode(code string) int {
	switch code {
	case model.CodeBadRequest:
		return http.StatusBadRequest
	case model.CodeAuthRequired:
		return http.StatusUnauthorized
	case model.CodeNotAssignee, model.CodeForbidden:
		return http.StatusForbidden
	case model.CodeNotFound:
		return http.StatusNotFound
	case model.CodeRateLimited:
		return http.StatusTooManyRequests
	case model.CodeVersionConflict, model.CodeForbiddenTransition,
		model.CodeNotReady, model.CodeNoteRequired, model.CodeReviewGate,
		model.CodeWorkflowInvalid, model.CodeConflict, model.CodeGateFailed,
		model.CodeArtifactRequired, model.CodeChildrenOpen, model.CodeAmendForbidden,
		model.CodePRNotMerged:
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func messageFor(err error, code string) string {
	if e, ok := model.As(err); ok {
		return e.Message
	}
	return err.Error()
}

func keyFor(err error) string {
	if e, ok := model.As(err); ok {
		return e.Key
	}
	return ""
}

func retryableFor(err error) bool {
	if e, ok := model.As(err); ok {
		return e.Retryable
	}
	return false
}

// limitBody caps a request body at the plan's 1 MB limit (§21) and
// short-circuits with BAD_REQUEST when it is exceeded.
func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		}
		next.ServeHTTP(w, r)
	})
}

// requestID gives each request a short id for the logs (errors carry it,
// plan §20). Kept dependency-free: counter + process start time.
var requestSeq int64

func requestID(r *http.Request) string {
	n := atomic.AddInt64(&requestSeq, 1)
	return fmt.Sprintf("%x-%d", time.Now().UnixNano(), n)
}
