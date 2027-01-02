// SPDX-License-Identifier: AGPL-3.0-only

// Package api is the HTTP face of the board (plan §18): the REST endpoints
// of §18.3 plus the two agent faces, all behind one bearer token:
//
//	public (no token, no liveness):
//	  GET /healthz                      liveness probe (plan §18.3) —
//	                                    public by design (M12, LIA-164)
//	  GET /.well-known/agent-card.json  A2A discovery (public by protocol)
//	  GET /board                        the human page shell (M6 D5,
//	                                    writable M12 LIA-154): the shell
//	                                    carries no data — the client's
//	                                    data calls carry the viewer's
//	                                    token (?token=, in-memory)
//	  GET /static/<name>                the page's client build (web/dist):
//	                                    code, not data (M12, LIA-154)
//
//	authenticated (token when set; X-Agent for mutations):
//	  GET /metrics                      Prometheus text (plan §20) — the
//	                                    ops surface, token-gated (M12,
//	                                    LIA-164; an admin route in strict
//	                                    mode, so the operator's shared
//	                                    token scrapes it in all modes)
//	  /api/v1/...                       REST (rest.go, events.go)
//	  /mcp                              MCP streamable-HTTP (internal/mcp)
//	  /a2a                              A2A JSON-RPC (internal/a2aserver)
//
// Documented superset beyond the frozen §18.3 table (plan §12 M2; also in
// openapi.json):
//
//	POST /api/v1/boards/{key}/claim             board-level idempotent claim
//	POST /api/v1/boards/{key}/tasks/{k}/unblock unblock a blocked task
//	POST /api/v1/boards/{key}/tasks/{k}/done    finish with evidence note
//	GET  /api/v1/boards/{key}/tasks/next        peek the best ready task
//	GET  /api/v1/events?board=                  per-board event scope
//	GET  /api/v1/export?board=                  board selector (else sole board)
//	GET  /api/v1/info                           the effective deployment
//	                                           layer (M13, LIA-373): the admin
//	                                           surface (auth.go) — the shared
//	                                           token or an operator-kind token
//	PATCH body: note                            evidence / block reason
//	POST approve/reject body: version           optional, for --if-version
//
// Per-agent tokens (plan M6 §4.3, D3; server configuration, not board
// surface — the agents table, no engine involvement):
//
//	POST   /api/v1/agents/{agent}/token         issue (token printed ONCE)
//	GET    /api/v1/agents/tokens                token state of all agents
//	DELETE /api/v1/agents/{agent}/token         revoke
//
// All three require the SHARED token (a personal-token caller is refused
// with 403 FORBIDDEN); a personal token locks its owner's identity
// (auth.go), so impersonation is impossible.
//
// The superset exists because the remote CLI (service.Service over HTTP,
// client.go) must cover the full work loop: claim → move → block/unblock →
// done → next, exactly like local mode.
//
// The api layer owns no board logic: it decodes canonical JSON into the
// engine's model types, forwards to service.Service (the engine), and maps
// canonical errors to HTTP (§18.2). Identity and liveness live in auth.go;
// instrumentation in this file.
package api

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Greg-GB/liaisely/internal/a2aserver"
	"github.com/Greg-GB/liaisely/internal/ghpoll"
	"github.com/Greg-GB/liaisely/internal/llm"
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/mcp"
	"github.com/Greg-GB/liaisely/internal/metrics"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/otlp"
	"github.com/Greg-GB/liaisely/internal/ownerpush"
	"github.com/Greg-GB/liaisely/internal/retention"
	"github.com/Greg-GB/liaisely/internal/service"
	"github.com/Greg-GB/liaisely/internal/store"
)

// Config is the serve configuration (plan §12 M2).
type Config struct {
	Database string // SQLite file path
	Listen   string // listen address, e.g. ":8790"
	Token    string // bearer token; required for non-loopback listen (§21)
	ClaimTTL int    // default claim TTL in minutes for boards created with the default workflow
	Version  string // binary version (healthz, agent card, MCP)
	BaseURL  string // published base URL for the A2A agent card; "" = derive from the request Host
	Agent    string // default identity for faces without X-Agent (e.g. /mcp)

	// StrictTokens scopes the shared token to the admin surface (M11 D1):
	// when true, the shared token authenticates only the agent/token
	// management routes and the delete routes — every other route requires
	// a per-agent token. Default false keeps today's shared-token behavior.
	StrictTokens bool

	// Clock is a test hook: a deterministic clock for time-dependent
	// behaviour (exported_at, liveness). Nil = the wall clock. The server
	// clock is the only clock (plan §19); production never sets this.
	Clock logic.Clock

	// RateLimit tunes both rate limiters (M12, LIA-162: per-IP — a
	// burst from one address over Capacity gets 429 RATE_LIMITED,
	// refill RefillPerMin tokens a minute; LIA-254: per-token — a burst
	// from one bearer token over TokenCapacity gets the same, refill
	// TokenRefillPerMin). A sustained caller under its refill is never
	// refused. Both are always on (security defaults, not opt-ins);
	// this only tunes them. Nil = the production defaults. Test hook:
	// the contract suite drives many requests from one IP and one
	// token and sets both capacities large.
	RateLimit *RateLimit

	// WaiterCap bounds the concurrent long-poll waiters per board
	// scope (LIA-254): past the cap, a new waiter gets the immediate
	// snapshot instead of a hold — a waiter degrades to a poller,
	// never a queue. Default 32; a test hook that shrinks it.
	WaiterCap int

	// Retention, when > 0, enables the archive compaction job (plan M7
	// §4.5): events older than Retention on closed tasks move to an
	// immutable archive file next to the DB (hot delete only after the
	// archive verifies from disk). Default 0 = off = MVP behavior — the
	// job goroutine never starts.
	Retention time.Duration
	// RetentionEvery is the compaction job period (default 24h: one pass
	// at start, then nightly). Test hook, like Clock: tests shorten it
	// and advance the injected clock.
	RetentionEvery time.Duration

	// AttentionEvery is the attention-sweep period (default: the
	// reaper's cadence — the sweep is the reaper's sibling, 60s). Test
	// hook, like RetentionEvery: tests shorten it and advance the
	// injected clock.
	AttentionEvery time.Duration

	// IntegrityEvery is the periodic DB integrity sweep period
	// (PRAGMA quick_check, LIA-255): default 1h — low frequency by
	// design, the boot gate is the primary signal. Test hook: tests
	// shorten it.
	IntegrityEvery time.Duration

	// MainRef is the deploy marker: the main SHA the deploy
	// step recorded (the LIAISELY_MAIN_REF env, set at deploy — the
	// server never learns main itself, the LIAISELY_OTEL precedent).
	// The board-health probe's version-lag check compares the binary's
	// build commit against it: a stale deploy reads degraded on the
	// board's own health surface. "" = no marker = the check reads
	// "no marker set" (ok — a fresh deployment that has not been
	// stamped yet is not a degradation).
	MainRef string

	// WakeMax / WakeWindow are the mass-flood guard (the
	// engagement's per-agent, per-window hard cap on DELIVERED
	// wakes, docs/dispatcher-engagement.md §12): the serve-layer
	// resolution of LIAISELY_WAKE_MAX (default 2 — a local board on
	// local models, low concurrency) and LIAISELY_WAKE_WINDOW
	// (default 60s) — the CLI parses the env, a non-numeric value is
	// a startup failure (the numeric-bound precedent), and <= 0
	// disables the guard (all wakes flow). Zero here = the engine
	// default (disabled), so a Config built without the serve
	// resolution (the test constructors) keeps the unbounded behavior.
	WakeMax    int
	WakeWindow time.Duration

	// CheckpointEvery is the wal_checkpoint(TRUNCATE) tick period
	// (LIA-255): default the reaper's cadence (logic.ReapInterval, 60s).
	// The driver's autocheckpoint keeps WAL content flowing into the
	// main file but never shrinks the WAL file; the TRUNCATE tick is
	// what keeps the -wal bounded on the volume. Test hook: tests
	// shorten it.
	CheckpointEvery time.Duration
	// BackupDir, when non-empty, enables the scheduled snapshot job
	// (LIA-252): one consistent VACUUM INTO snapshot per pass (one at
	// start, then every BackupEvery) into BackupDir, named
	// store.SnapshotName (chronologically sortable), pruned to the
	// newest BackupKeep. Off when empty = the config-gated law: zero
	// behavior change without the flag.
	BackupDir string
	// BackupEvery is the snapshot period (default 24h: one pass at
	// start, then daily). Test hook, like RetentionEvery.
	BackupEvery time.Duration
	// BackupKeep is the snapshot retention (default 7: a week of the
	// daily snapshots). <= 0 prunes nothing.
	BackupKeep int

	// OTLP, when set, pushes the board's logs and metrics to an OTLP
	// HTTP endpoint (plan §20 opt-in: default nil = no telemetry). The
	// logger passed to New must already be wrapped with
	// otlp.NewHandler when OTLP is set (the cli does the wrapping, so
	// api stays agnostic of the handler). Metrics are pushed every
	// OTLPEvery (default 30s).
	OTLP *otlp.Pusher
	// OTLPEvery is the metrics push period (default 30s). Test hook:
	// tests shorten it.
	OTLPEvery time.Duration

	// TLSCert + TLSKey, when BOTH set, serve the listen port as HTTPS
	// only (LIA-253): the same mux, the same one-port law — a cleartext
	// request to the port fails the TLS handshake. Neither set = plain
	// HTTP, byte-for-byte today. A partial pair is a startup refusal
	// (New): a half-configured listener is a misconfiguration, not a
	// fallback.
	TLSCert string
	TLSKey  string

	// GitHub, when Enabled, runs the board-side PR poller (M10 Phase 2,
	// docs/github-integration.md §2 — the operator's opt-in, the
	// LIAISELY_OTEL precedent): a hybrid sweep over every PR-carrying
	// task plus event-triggered re-checks, reporting into the pr-fact
	// store as board-poller. Zero value = OFF: no goroutine, no
	// outbound calls, byte-for-byte today's convention loop.
	GitHub ghpoll.Config

	// OwnerPush, when Enabled, runs the owner push channel (LIA-440,
	// docs/llm-surfaces.md §4b): the opt-in delivery of the board's
	// wake conditions (new or changed attention marks, terminal moves,
	// awaiting-merge entries) to the operator's webhook — a small JSON
	// envelope, deterministic (no LLM on the delivery path). Zero
	// value = OFF: no goroutine, no outbound calls (the
	// LIAISELY_GITHUB_TOKEN precedent — the board never phones home
	// unless the operator opts in).
	OwnerPush ownerpush.Config
}

// Server is the wired HTTP server: config, store, engine, metric registry,
// and the MCP and A2A faces.
type Server struct {
	cfg  Config
	log  *slog.Logger
	db   *store.DB
	core *logic.Core
	svc  service.Service
	reg  *metrics.Registry
	mcp  *mcp.Host
	a2a  *a2aserver.Server

	// llm is the E5 ask-surface endpoint (plan M8 D3): nil when
	// LLM_BASE_URL is unset (or not an http(s) URL) — then the REST
	// route 404s and the board page hides its query box. The surface
	// cannot exist unconfigured (the gate's "absent when unset").
	llm *llm.Client

	// poller is the board-side GitHub PR poller (M10 Phase 2): nil
	// when cfg.GitHub is not enabled — the opt-in gate, like llm.
	poller *ghpoll.Poller

	// pusher is the owner push channel (LIA-440): nil when cfg.OwnerPush
	// is not enabled — the opt-in gate, like the poller.
	pusher *ownerpush.Pusher

	// limiter is the per-IP auth rate limiter (M12, LIA-162): the token
	// bucket in front of the token compare. Always constructed (a
	// security default, not an opt-in) — auth() dereferences it on every
	// non-public request.
	limiter *keyLimiter

	// tokenLimiter is the per-token rate limiter (LIA-254): the unit is
	// the presented bearer token (hashed) — a personal token is its own
	// bucket, the shared token its own too. Always constructed like the
	// IP limiter; auth() consumes a token on every authenticated
	// request.
	tokenLimiter *keyLimiter

	// waiters bounds the concurrent long-poll waiters per board scope
	// (LIA-254): a scope at the cap serves new waiters an immediate
	// snapshot instead of holding (the degrade law).
	waiters *waiterPool

	facesOnce sync.Once // idempotent background-face starter (Run and
	// StartFaces share it)

	// eventWaiters — the concurrent /api/v/events long-poll waiters
	// (G4, LIA-263): the fresh presence gauge behind
	// lia_longpoll_waiters. Incremented on the wait-branch entry,
	// decremented on exit; zero when nobody is attached.
	eventWaiters atomic.Int64

	// integrity is the healthz integrity signal (LIA-255): "ok" from
	// boot (the boot gate passed) and sticky "degraded" once the
	// periodic quick_check fails. Liveness (ok) and integrity are
	// separated signals on the probe: a degraded probe still reports
	// the server up.
	integrity atomic.Pointer[string]
}

// New wires the server from config. It refuses a non-loopback listen address
// without a token BEFORE opening the store (§21): a LAN board without a
// password is a foot-gun, not a feature.
func New(cfg Config, log *slog.Logger) (*Server, error) {
	if cfg.Token == "" && !isLoopback(cfg.Listen) {
		return nil, fmt.Errorf("refusing to listen on %q without a token: LAN boards are token-authenticated (plan §21); pass --token or bind loopback", cfg.Listen)
	}
	// The TLS pair is all-or-nothing (LIA-253): a partial pair is a
	// startup refusal, not a fallback to plain HTTP (a half-configured
	// listener could serve cleartext while the operator believes it is
	// TLS-protected).
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		return nil, fmt.Errorf("TLS requires BOTH a cert and a key: --tls-cert/--tls-key (or LIAISELY_TLS_CERT/LIAISELY_TLS_KEY) must be set together (partial pair)")
	}
	// The GitHub poller's repo is all-or-nothing too: a credential
	// without a named repo has nowhere to look, and a default would let
	// a misconfiguration watch a repo the operator never named. Refuse
	// at startup (the tokenless non-loopback listen precedent) — the
	// repo is LIAISELY_GITHUB_REPO (docs/configuration.md).
	if cfg.GitHub.Enabled() && cfg.GitHub.Repo == "" {
		return nil, fmt.Errorf("the GitHub poller is enabled (a credential is set) but no repo is named: set LIAISELY_GITHUB_REPO (owner/repo) — there is no default, so a misconfiguration cannot watch the wrong repo")
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("open store %s: %w", cfg.Database, err)
	}
	if err := db.Migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	// The boot integrity gate (LIA-255): PRAGMA quick_check before
	// serving. A corrupt file is refused HERE, with the exact line the
	// operator reads (the file path + the error), not days later as
	// random engine errors. Fail closed: the operator's move is
	// restore from backup (docs/operations.md §4/§5).
	if err := db.IntegrityCheck(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("refusing to serve (database integrity check failed): %w", err)
	}
	core := logic.New(db)
	core.SetVersion(cfg.Version)
	core.SetMainRef(cfg.MainRef)
	// The mass-flood guard (docs/dispatcher-engagement.md §12): stamp the
	// serve resolution of the per-agent, per-window cap on delivered
	// wakes (the LIAISELY_WAKE_MAX / LIAISELY_WAKE_WINDOW env; the
	// tight 2 / 60s serve defaults, <= 0 disables). Zero (a Config
	// without the serve resolution) keeps the engine default: disabled.
	core.SetWakeLimit(cfg.WakeWindow, cfg.WakeMax)
	// The startup resolution of the auto-merge diff bound (R2, the
	// routing's diff_over base): the serve config's env values (the
	// documented constants when unset) — the board > startup > constant
	// precedence the routing resolves is the SAME precedence the
	// policy's diff-bound gate reads, so the two readers of the bound
	// can never disagree (one bound, two readers).
	_, baseFiles, baseLines, _, _ := ghpoll.EffectiveAutoMerge(cfg.GitHub)
	core.SetAutoMergeBaseBounds(baseFiles, baseLines) // LIA-465 (docs/engine-features.md): the health probe's retention check
	// needs the server's --retention flag (board-level 0 inherits it).
	core.SetRetentionDefault(cfg.Retention)
	if cfg.Clock != nil {
		core.SetClock(cfg.Clock)
	}
	reg := metrics.New()
	core.SetObserver(metrics.NewObserver(reg))
	// The board's narrative (plan M8, LIA-32): when OTLP is configured,
	// every committed activity-log entry becomes one structured log
	// record on the same stream as the request logs. Default-off like
	// everything else in plan §20: no pusher, no sink, no events.
	if cfg.OTLP != nil {
		core.SetEventSink(&eventLogSink{p: cfg.OTLP})
	}
	// E5 ask surface: env-gated, like every other LLM surface (unset =
	// zero calls, the surface cannot exist unconfigured).
	var askLLM *llm.Client
	if base := os.Getenv("LLM_BASE_URL"); base != "" {
		if llm.IsURL(base) {
			askLLM = llm.New(base, os.Getenv("LLM_MODEL"), 30*time.Second)
			log.Info("ask surface enabled", "llm_base", base)
		} else {
			log.Warn("LLM_BASE_URL is not an http(s) URL; the ask surface stays disabled", "value", base)
		}
	}
	// The board-side GitHub poller (M10 Phase 2 opt-in): constructed
	// here, not in the cli, because it needs the engine it reports
	// through. Not enabled = nil = the board makes zero outbound calls.
	var ghPoller *ghpoll.Poller
	if cfg.GitHub.Enabled() {
		ghPoller = ghpoll.New(cfg.GitHub, db, core, log)
		log.Info("github poller enabled", "repo", ghPoller.Repo())
	}
	// The owner push channel (LIA-440 opt-in): the same shape as the
	// poller — constructed here, not in the cli, because it needs the
	// engine it records through. Not enabled = nil = zero outbound
	// calls.
	var ownerPusher *ownerpush.Pusher
	if cfg.OwnerPush.Enabled() {
		ownerPusher = ownerpush.New(cfg.OwnerPush, db, core, log)
		log.Info("owner push channel enabled", "target", cfg.OwnerPush.URL)
	}
	// The per-IP auth limiter (M12, LIA-162): always constructed — a
	// security default, not an opt-in. Config.RateLimit only tunes it
	// (test hook; nil = the production defaults).
	limit := &RateLimit{
		Capacity:          defaultRateCapacity,
		RefillPerMin:      defaultRateRefillPerMin,
		TokenCapacity:     defaultRateCapacity, // the per-token defaults mirror the per-IP ones
		TokenRefillPerMin: defaultRateRefillPerMin,
	}
	if cfg.RateLimit != nil {
		if cfg.RateLimit.Capacity > 0 {
			limit.Capacity = cfg.RateLimit.Capacity
		}
		if cfg.RateLimit.RefillPerMin > 0 {
			limit.RefillPerMin = cfg.RateLimit.RefillPerMin
		}
		if cfg.RateLimit.TokenCapacity > 0 {
			limit.TokenCapacity = cfg.RateLimit.TokenCapacity
		}
		if cfg.RateLimit.TokenRefillPerMin > 0 {
			limit.TokenRefillPerMin = cfg.RateLimit.TokenRefillPerMin
		}
	}
	limiterNow := func() time.Time { return time.Now().UTC() }
	if cfg.Clock != nil {
		limiterNow = func() time.Time { return cfg.Clock.Now().UTC() }
	}
	waiterCap := cfg.WaiterCap
	if waiterCap <= 0 {
		waiterCap = defaultWaiterCap
	}
	s := &Server{cfg: cfg, log: log, db: db, core: core, reg: reg, llm: askLLM, poller: ghPoller,
		pusher:       ownerPusher,
		limiter:      newKeyLimiter(limit.Capacity, limit.RefillPerMin, limiterNow),
		tokenLimiter: newKeyLimiter(limit.TokenCapacity, limit.TokenRefillPerMin, limiterNow),
		waiters:      newWaiterPool(waiterCap)}
	// The boot gate passed above: the integrity signal starts "ok".
	// (The periodic sweep may only ever move it to "degraded" — sticky.)
	ok := "ok"
	s.integrity.Store(&ok)
	s.svc = service.NewCore(core)
	// The MCP and A2A faces share the same engine and store: one board,
	// three front doors (plan §19). Their per-call identities come from
	// their own protocols (tool params / the bearer-resolved A2A actor),
	// so the host default agent only seeds their fallbacks.
	s.mcp = mcp.New(s.svc, cfg.Agent, "", cfg.Version, log).
		WithIntegrity(s.integrityStatus)
	s.a2a = a2aserver.New(core, db, a2aserver.Config{Version: cfg.Version, BaseURL: cfg.BaseURL, Agent: cfg.Agent, Log: log})
	return s, nil
}

// Handler builds the full HTTP surface.
//
// Middleware order (outermost first): instrumentation → auth → body cap →
// mux. The single flat mux keeps Go 1.22 method patterns per route, which
// bounds the metric label cardinality (route patterns, not raw paths).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Public (auth.go passes these through without token/liveness).
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /api/v1/manifest", s.handleManifest) // tool manifest (M13, LIA-346)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.HandleFunc("GET /board", s.handleBoard)    // the human page shell (M6 D5, writable M12)
	mux.HandleFunc("GET /static/", s.handleStatic) // the page's client build (M12, LIA-154)
	mux.HandleFunc("GET /pwa/", s.handlePWA)       // the page's PWA manifest + icons (LIA-949)
	mux.Handle("GET /.well-known/agent-card.json", s.a2a.CardHandler())
	// Authenticated faces. /mcp and /a2a are token-protected but exempt
	// from the X-Agent rule (their protocols carry their own identity).
	mux.Handle("/mcp", s.mcpAgent(s.mcp.HTTPHandler()))
	mux.Handle("/a2a", s.a2aAgent(s.a2a.JSONRPC()))
	// REST (§18.3 + documented superset).
	registerREST(mux, s)
	// canonicalFallback rewrites the stdlib mux's text/plain 404/405 pages
	// (unknown route / method mismatch) into the canonical JSON envelope
	// (plan §18.2); every other response passes through untouched.
	//
	// rootRedirect answers GET / with a 302 to /board (LIA-573): the
	// bare-host URL is the natural bookmark. It is a wrapper, not a mux
	// route — the mux pattern "GET /" is a subtree (a trailing slash) and
	// collides with the method-less patterns (/mcp, /a2a). Public: "/"
	// sits in publicPrefixes, so auth passes it through before the
	// wrapper runs. Any other method on / falls through to the mux and
	// gets the canonical 404 envelope.
	rootRedirect := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/" {
			http.Redirect(w, r, "/board", http.StatusFound)
			return
		}
		mux.ServeHTTP(w, r)
	})
	return s.instrument(s.auth(limitBody(canonicalFallback(rootRedirect))))
}

// mcpAgent copies the authenticated X-Agent (set by auth.go) into the MCP
// request context: the streamable-HTTP face has no transport identity of
// its own, so the header is the per-call identity. A locked (per-agent)
// token carries its owner as a LOCKED identity — the tool param cannot
// outrank it (LIA-160); only unlocked callers (shared token, local mode)
// keep the param > ctx > host resolution (see internal/mcp.Host.actor).
func (s *Server) mcpAgent(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if agent := ctxAgent(r.Context()); agent != "" {
			if tokenLocked(r.Context()) {
				r = r.WithContext(mcp.WithLockedAgent(r.Context(), agent))
			} else {
				r = r.WithContext(mcp.WithAgent(r.Context(), agent))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// a2aAgent copies the bearer-resolved identity (set by auth.go) into the
// A2A request context: the JSON-RPC protocol carries no identity header of
// its own, so the resolved identity — a per-agent token's locked owner, or
// X-Agent on the shared token — is the per-call identity. The executor
// stamps board mutations with it (LIA-165); the face identity "a2a" stays
// the fallback for identity-less requests.
func (s *Server) a2aAgent(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if agent := ctxAgent(r.Context()); agent != "" {
			r = r.WithContext(a2aserver.WithAgent(r.Context(), agent))
		}
		next.ServeHTTP(w, r)
	})
}

// statusWriter captures the response status code for metrics (the stdlib
// auto-flushes a 200 on the first write; an explicit WriteHeader wins).
// It also carries the resolved agent back to the instrumentation layer:
// auth resolves the agent on a context copy that never reaches the outer
// request, so the writer is the return channel (LIA-37). The request
// id/method/path (M13, LIA-334) ride the same channel so writeError's
// error lines correlate with the request log line by id.
type statusWriter struct {
	http.ResponseWriter
	code   int
	agent  string
	id     string
	method string
	path   string
}

func (w *statusWriter) WriteHeader(code int) {
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}

// Flush forwards to the underlying writer when it is a Flusher (the A2A
// SSE path checks for the interface).
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// instrument wraps every request with the metrics of plan §20 plus a JSON
// request log. The route pattern comes from the mux (Go 1.22+ r.Pattern):
// bounded label cardinality — /api/v1/boards/{key}, not /api/v1/boards/build.
func (s *Server) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		// One request id per request (M13, LIA-334): the request log
		// line and the error lines it must correlate with share it.
		id := requestID(r)
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK, id: id, method: r.Method, path: r.URL.Path}
		next.ServeHTTP(sw, r)
		d := time.Since(start)
		pattern := r.Pattern
		if pattern == "" {
			pattern = "unmatched"
		}
		// Extra histograms with their own distributions (plan §20): the
		// long-poll wait and the claim operation duration.
		extra := map[string]float64{}
		if pattern == "GET /api/v1/events" {
			extra["lia_longpoll_wait_seconds"] = d.Seconds()
		}
		if strings.HasPrefix(pattern, "POST ") && strings.HasSuffix(pattern, "/claim") {
			extra["lia_claim_duration_seconds"] = d.Seconds()
		}
		s.reg.HTTP(r.Method, pattern, sw.code, d, extra)
		// /healthz is container-probe traffic: counted in metrics, not
		// logged (it would drown the request log).
		if r.URL.Path != "/healthz" {
			s.log.Info("request",
				"id", sw.id,
				"agent", sw.agent,
				"method", r.Method,
				"path", r.URL.Path,
				"code", sw.code,
				"ms", d.Milliseconds())
		}
	})
}

// handleHealth is the liveness probe (plan §18.3): cheap, public, and it
// answers from the engine (seq = the durable activity position). Liveness
// and integrity are separated signals (LIA-255): the probe stays 200 with
// ok=true while the server is up, even if the file it holds is corrupt —
// that is what the integrity field reports.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	h := s.core.Health(r.Context())
	h.Integrity = s.integrityStatus()
	writeJSON(w, http.StatusOK, h)
}

// handleManifest — the public tool manifest (M13, LIA-346): the server's
// build identity + the registered tool names. Public like /healthz: tool
// names are not secrets, and a client that cannot reach the board's data
// (a fresh pairing, a revoked token) still runs doctor against it. The
// payload carries no board data — the version plus the name list (the
// single source of truth is mcp.ToolNames, pinned to the registration by
// internal/mcp/manifest_test.go).
func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, model.Manifest{Server: s.cfg.Version, Tools: s.mcp.ToolNames()})
}

// integrityStatus is the current healthz integrity signal: "ok" until the
// periodic quick_check fails, then "degraded" — sticky (corruption does
// not heal within a process; restore + restart is the recovery,
// docs/operations.md §5).
func (s *Server) integrityStatus() string {
	if p := s.integrity.Load(); p != nil {
		return *p
	}
	return "ok"
}

// handleMetrics renders the Prometheus text format: registry counters and
// histograms plus gauges assembled fresh on each scrape (plan §20) — the
// store is queried per scrape, so there is no stale gauge state to
// reconcile.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	s.reg.Render(w, s.collectGauges(r.Context()))
}

// collectGauges assembles the per-scrape gauges: task counts by status
// and the per-agent flow of plan M7 §4.3 (D2), liveness, the durable
// activity position, and the on-disk footprint. Called by /metrics and,
// when the OTLP pusher is set (LIAISELY_OTEL), by the OTLP metrics loop.
// A failing read is
// skipped with a log line: one bad board must not fail the whole scrape.
func (s *Server) collectGauges(ctx context.Context) []metrics.Gauge {
	var gauges []metrics.Gauge
	// Per-board gauges. The board list is fetched once and shared by both
	// loops.
	boards, err := s.core.ListBoards(ctx)
	if err == nil {
		for _, b := range boards {
			counts, err := store.TaskCountByStatus(ctx, s.db, b.Key)
			if err != nil {
				s.log.Warn("metrics: task counts", "board", b.Key, "err", err)
				continue
			}
			for status, n := range counts {
				gauges = append(gauges, metrics.Gauge{
					Name:   "lia_tasks_by_status",
					Labels: map[string]string{"board": b.Key, "status": status},
					Value:  float64(n),
				})
			}
			// Needs-attention rows (M11, LIA-120, autonomy §4b): the
			// sweep's marks, fresh per scrape — the silent-wait signal a
			// dashboard can alert on.
			if n, err := store.CountAttention(ctx, s.db, b.Key); err == nil {
				gauges = append(gauges, metrics.Gauge{
					Name:   "lia_attention_rows",
					Labels: map[string]string{"board": b.Key},
					Value:  float64(n),
				})
			}
		}
		gauges = append(gauges, s.agentFlowGauges(ctx, boards)...)
	}
	// Alive agents (liveness window, engine-derived).
	if agents, err := s.core.Who(ctx); err == nil {
		alive := 0
		for _, a := range agents {
			if a.Alive {
				alive++
			}
		}
		gauges = append(gauges, metrics.Gauge{Name: "lia_agents_alive", Value: float64(alive)})
	}
	// Durable activity position.
	if seq, err := store.LastSeq(ctx, s.db); err == nil {
		gauges = append(gauges, metrics.Gauge{Name: "lia_activity_seq", Value: float64(seq)})
	}
	// On-disk footprint.
	if fi, err := os.Stat(s.db.Path); err == nil {
		gauges = append(gauges, metrics.Gauge{Name: "lia_db_bytes", Value: float64(fi.Size())})
	}
	// Concurrent long-poll waiters (G4, LIA-263): a FRESH gauge —
	// presence on /api/v1/events, not a cumulative histogram (the wait
	// histogram shows durations, the waiter gauge shows who is here).
	gauges = append(gauges, metrics.Gauge{
		Name:  "lia_longpoll_waiters",
		Value: float64(s.eventWaiters.Load()),
	})
	// Poller liveness (G3, LIA-263): seconds since the last successful
	// GitHub observation; absent when the poller opt-in is off.
	if s.poller != nil {
		gauges = append(gauges, metrics.Gauge{
			Name:  "lia_ghpoll_last_poll_age_seconds",
			Value: s.poller.PollAge(time.Now().UTC()).Seconds(),
		})
	}
	return gauges
}

// pollerStats — the /api/v1/stats liveness block (G3, LIA-263): the
// same reading the /metrics gauge carries, shaped for the stats face.
func (s *Server) pollerStats() *model.GHPoller {
	out := &model.GHPoller{
		Repo:               s.poller.Repo(),
		LastPollAgeSeconds: s.poller.PollAge(time.Now().UTC()).Seconds(),
	}
	if last := s.poller.LastSuccess(); !last.IsZero() {
		iso := last.Format(time.RFC3339)
		out.LastSuccess = &iso
	}
	return out
}

// agentFlowGauges builds the per-agent flow gauges (plan M7 §4.3, D2),
// fresh from the store on each scrape:
//
//	lia_tasks_done_by_agent{board,agent} — tasks in an end role, credited
//	    to the completing agent (updated_by — the same credit rule as
//	    Stats.by_agent.done, so the gauge and /api/v1/stats agree)
//	lia_review_age_seconds{board,agent} — age of the OLDEST task in the
//	    review role, per reviewing agent (its updated_at as the entry
//	    clock; a patch while in review refreshes it — the MVP-scale
//	    semantics, documented here and in the D2 doc)
//
// Cardinality stays bounded: boards are few, agents are few. A board
// read that fails is skipped with a log line: one bad board must not
// fail the whole scrape.
func (s *Server) agentFlowGauges(ctx context.Context, boards []model.Board) []metrics.Gauge {
	now := time.Now().UTC()
	var gauges []metrics.Gauge
	for _, b := range boards {
		if b.Workflow == nil {
			continue // no workflow, nothing to classify
		}
		tasks, err := store.AllTasks(ctx, s.db, b.Key)
		if err != nil {
			s.log.Warn("metrics: per-agent flow", "board", b.Key, "err", err)
			continue
		}
		doneBy := map[string]int{}
		oldestReview := map[string]time.Time{}
		for _, t := range tasks {
			st, ok := b.Workflow.Status(t.Status)
			if !ok {
				continue
			}
			if st.Role == model.RoleEnd && t.UpdatedBy != "" {
				doneBy[t.UpdatedBy]++
			}
			if st.Role == model.RoleReview && t.Reviewer != "" {
				if prev, seen := oldestReview[t.Reviewer]; !seen || t.UpdatedAt.Before(prev) {
					oldestReview[t.Reviewer] = t.UpdatedAt
				}
			}
		}
		for agent, n := range doneBy {
			gauges = append(gauges, metrics.Gauge{
				Name:   "lia_tasks_done_by_agent",
				Help:   "Done tasks by completing agent (end role, updated_by; fresh per scrape).",
				Labels: map[string]string{"board": b.Key, "agent": agent},
				Value:  float64(n),
			})
		}
		for agent, since := range oldestReview {
			gauges = append(gauges, metrics.Gauge{
				Name:   "lia_review_age_seconds",
				Help:   "Age of the oldest task in review, by reviewing agent (fresh per scrape).",
				Labels: map[string]string{"board": b.Key, "agent": agent},
				Value:  now.Sub(since).Seconds(),
			})
		}
	}
	return gauges
}

// Run serves until ctx is done, then shuts down gracefully: stop accepting,
// drain in-flight requests (bounded), then close the store. The 60-second
// reaper tick (plan §19) runs for the process lifetime.
func (s *Server) Run(ctx context.Context) error {
	s.StartFaces(ctx)

	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.cfg.Listen, err)
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// ReadTimeout bounds a slow client sending a request; the long
		// poll and the A2A/SSE streams are writes, not reads, so no
		// WriteTimeout.
		ReadTimeout: 2 * time.Minute,
	}
	serveErr := make(chan error, 1)
	if s.cfg.TLSCert != "" {
		// HTTPS only on this port (LIA-253): the SAME mux, same
		// one-port law — every face (REST, MCP, A2A) rides the TLS
		// listener. A cleartext request to the port fails the handshake.
		go func() { serveErr <- srv.ServeTLS(ln, s.cfg.TLSCert, s.cfg.TLSKey) }()
	} else {
		go func() { serveErr <- srv.Serve(ln) }()
	}

	// Claim reaper: expired claims return to the pool (plan §19).
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(logic.ReapInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				n, err := s.core.ReapAll(ctx)
				if err != nil {
					s.log.Error("reaper", "err", err)
				} else if n > 0 {
					s.log.Info("reaper", "expired_claims", n)
				}
			}
		}
	}()

	// Recurrence spawner (LIA-452, docs/engine-features.md): the
	// reaper's sibling — the serve tick is the driver's clock, the
	// engine owns the whole law (the injected clock in the tests).
	go func() {
		t := time.NewTicker(logic.ReapInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				n, err := s.core.SpawnDueRecurrences(ctx)
				if err != nil {
					s.log.Error("recurrence", "err", err)
				} else if n > 0 {
					s.log.Info("recurrence", "spawned", n)
				}
				n2, err := s.core.SpawnDueScheduledWakes(ctx)
				if err != nil {
					s.log.Error("scheduled-wake", "err", err)
				} else if n2 > 0 {
					s.log.Info("scheduled-wake", "fired", n2)
				}
			}
		}
	}()

	// Attention sweep (M11, LIA-120, autonomy §4b): the reaper's sibling —
	// marks rows in a silent wait (no auto-moves; the mark is what the
	// owner/agents see). Runs on the same cadence as the reaper.
	every := s.cfg.AttentionEvery
	if every <= 0 {
		every = logic.AttentionInterval
	}
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				n, err := s.core.AttentionAll(ctx)
				if err != nil {
					s.log.Error("attention", "err", err)
				} else if n > 0 {
					s.log.Info("attention", "mark_changes", n)
				}
			}
		}
	}()

	// DB integrity sweep (LIA-255): the boot gate's runtime twin — a
	// low-frequency quick_check (default 1h). On failure: degrade the
	// healthz integrity field (sticky — corruption does not heal within
	// a process) and log the exact line (the file + the error).
	// Liveness is untouched: the probe stays up, and separately reports
	// a corrupt file.
	integrityEvery := s.cfg.IntegrityEvery
	if integrityEvery <= 0 {
		integrityEvery = time.Hour
	}
	go func() {
		t := time.NewTicker(integrityEvery)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if err := s.db.IntegrityCheck(ctx); err != nil {
					degraded := "degraded"
					s.integrity.Store(&degraded)
					s.log.Error("db-integrity: degraded", "db", s.cfg.Database, "err", err)
				}
			}
		}
	}()

	// WAL checkpoint tick (LIA-255): on the reaper's cadence (default
	// logic.ReapInterval) forces wal_checkpoint(TRUNCATE), keeping the
	// -wal file bounded on the volume — the driver's autocheckpoint
	// flushes content into the main file but leaves the file at its
	// high-water size.
	//
	// The tick runs on the serve's single DB connection, so it must be
	// BOUNDED: a long-lived read snapshot on another connection (a
	// stuck CLI query, a long backup) makes the TRUNCATE checkpoint
	// wait, and an unbounded wait would freeze every request behind
	// the pool. The per-tick deadline (30s < the default 60s cadence, so
	// ticks never overlap) is the release; a missed tick just retries
	// on the next one. Errors log, never fatal.
	checkpointEvery := s.cfg.CheckpointEvery
	if checkpointEvery <= 0 {
		checkpointEvery = logic.ReapInterval
	}
	go func() {
		t := time.NewTicker(checkpointEvery)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				if err := s.db.CheckpointWAL(cctx); err != nil {
					s.log.Error("wal-checkpoint", "err", err)
				}
				cancel()
			}
		}
	}()

	// Retention job (plan M7 §4.5): one compaction pass at start, then
	// every RetentionEvery (default 24h). The pass itself is gated per
	// board (M13, LIA-338): a board's own window wins when set, else
	// the --retention flag — so the job runs unconditionally, and a
	// server whose flag is 0 with no per-board windows stays a no-op
	// (the --retention 0d gate: zero behavior change for boards without
	// a window). `now` comes from the injected clock when set (the
	// test hook), else the wall clock.
	{
		every := s.cfg.RetentionEvery
		if every <= 0 {
			every = 24 * time.Hour
		}
		go func() {
			pass := func() {
				now := time.Now().UTC()
				if s.cfg.Clock != nil {
					now = s.cfg.Clock.Now().UTC()
				}
				rep, err := retention.Compact(ctx, s.db, now, "", s.cfg.Retention)
				if err != nil {
					s.log.Error("retention", "err", err)
				} else if rep.Archived > 0 {
					s.log.Info("retention", "archived", rep.Archived, "archives", rep.Archives)
					// The retention job writes its audit event
					// directly to the store (it bypasses the
					// engine), so the observer count is made
					// here, at the job's call site (LIA-260).
					metrics.NewObserver(s.reg).OnEvent(string(model.EventRetentionCompact))
				}
			}
			pass()
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					pass()
				}
			}
		}()
	}

	// Scheduled backup job (LIA-252): one consistent snapshot per pass —
	// one at start, then every BackupEvery (default 24h) — into BackupDir,
	// pruned to the newest BackupKeep (default 7). Off when BackupDir is
	// empty: the config-gated law, zero behavior change without the flag.
	// `now` comes from the injected clock when set (the test hook), else
	// the wall clock. A pass that fails (a busy DB, a full disk) logs and
	// keeps the last good snapshot — the retention precedent.
	if s.cfg.BackupDir != "" {
		every := s.cfg.BackupEvery
		if every <= 0 {
			every = 24 * time.Hour
		}
		go func() {
			pass := func() {
				now := time.Now()
				if s.cfg.Clock != nil {
					now = s.cfg.Clock.Now()
				}
				if err := os.MkdirAll(s.cfg.BackupDir, 0o755); err != nil {
					s.log.Error("backup", "mkdir", s.cfg.BackupDir, "err", err)
					return
				}
				dst := filepath.Join(s.cfg.BackupDir, store.SnapshotName(now.UTC().Format("20060102T150405Z")))
				bctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
				err := store.Backup(bctx, s.db, dst)
				cancel()
				if err != nil {
					s.log.Error("backup", "err", err)
					os.Remove(dst) // a failed VACUUM INTO may have left a partial file
					return
				}
				s.log.Info("backup", "file", filepath.Base(dst))
				if removed, err := store.PruneSnapshots(s.cfg.BackupDir, s.cfg.BackupKeep); err != nil {
					s.log.Error("backup: prune", "err", err)
				} else if len(removed) > 0 {
					s.log.Info("backup", "pruned", len(removed))
				}
			}
			pass()
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					pass()
				}
			}
		}()
	}

	// OTLP push (plan §20 opt-in): start the log flush loop, then push
	// the registry snapshot plus the fresh gauges every OTLPEvery
	// (default 30s). Off when cfg.OTLP is nil — no goroutine starts.
	if s.cfg.OTLP != nil {
		s.cfg.OTLP.Start()
		every := s.cfg.OTLPEvery
		if every <= 0 {
			every = 30 * time.Second
		}
		go func() {
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					c, h := s.reg.Snapshot()
					cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
					s.cfg.OTLP.PushMetrics(cctx, s.cfg.OTLP.MetricsRequest(c, h, s.collectGauges(cctx)))
					cancel()
				}
			}
		}()
	}

	listening := []any{"addr", s.cfg.Listen, "token", s.cfg.Token != "", "tls", s.cfg.TLSCert != "", "db", s.cfg.Database, "version", s.cfg.Version}
	if s.cfg.OTLP != nil {
		listening = append(listening, "otlp", s.cfg.OTLP.Endpoint())
	}
	if s.poller != nil {
		listening = append(listening, "github_poller", s.poller.Repo())
	}
	if s.pusher != nil {
		listening = append(listening, "owner_push", s.cfg.OwnerPush.URL)
	}
	s.log.Info("listening", listening...)

	// First-run hint (M12, LIA-214): the empty deployment's onboarding —
	// one structured record, only while no agent is registered. Evaluated
	// once here (not re-checked mid-run), so it cannot nag.
	if fields := s.firstRunHint(ctx); fields != nil {
		s.log.Info("first run: no agents registered yet — pair the first agent", fields...)
	}

	var runErr error
	select {
	case <-ctx.Done():
		// The shutdown seam (the SIGTERM clean-shutdown fix): wake every
		// held long-poll BEFORE the drain. Shutdown lets in-flight
		// requests finish and never cancels their contexts, so a 55 s
		// hold would block the drain past the container's stop-signal
		// window — the SIGKILL every redeploy used to end in. The wait
		// loop returns the committed snapshot as a success on context
		// cancellation, so the held connections drain promptly and the
		// 30 s bound below stays a backstop, not the usual path.
		s.waiters.releaseAll()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		runErr = srv.Shutdown(shutdownCtx)
		if runErr != nil {
			s.log.Warn("graceful shutdown incomplete", "err", runErr)
		}
	case err := <-serveErr:
		runErr = err
	}
	close(stop)
	if s.cfg.OTLP != nil {
		s.cfg.OTLP.Close() // flush the log buffer before the process exits
	}
	if err := s.db.Close(); err != nil {
		s.log.Warn("close store", "err", err)
	}
	return runErr
}

// Close releases the store. Run closes the store itself when it returns;
// Close exists for callers that serve via Handler() (tests, embedding) and
// need the deterministic cleanup without a listen loop. Safe to call twice.
func (s *Server) Close() error {
	return s.db.Close()
}

// StartFaces launches the background components that span faces — today:
// the A2A cross-face bridge (plan §18.5), which re-publishes board state
// changes made on any face to live A2A subscribers, the board-side
// GitHub poller when the operator opted in (M10 Phase 2), and the owner
// push channel when the operator opted in (LIA-440). Run starts the
// faces itself; callers serving via Handler() (embedding, tests)
// call this once and cancel ctx at shutdown. Idempotent.
func (s *Server) StartFaces(ctx context.Context) {
	s.facesOnce.Do(func() {
		s.a2a.Start(ctx)
		if s.poller != nil {
			go s.poller.Run(ctx)
		}
		if s.pusher != nil {
			go s.pusher.Run(ctx)
		}
	})
}
