// SPDX-License-Identifier: AGPL-3.0-only

// Package cli is the universal substrate: one dispatcher for every board
// operation, usable in any shell, any harness, for humans, CI, and inside
// the plugins (plan §9.3).
//
// Contract:
//   - JSON output on stdout by default; --pretty indents, --table renders
//     list commands for humans
//   - errors: canonical error envelope (model.ErrorEnvelope) on stderr
//   - stable exit codes: 0 ok · 1 error (bad request / auth / internal /
//     usage / transport) · 2 not found · 3 version conflict · 4 any other
//     409-class code (forbidden transition, not ready, note required,
//     review gate, not assignee, workflow invalid)
//
// Modes:
//   - local (default): the engine in-process on --db (default ./liaisely.db)
//   - remote: LIAISELY_URL set → REST client (M2)
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/ghpoll"
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/mcp"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/otlp"
	"github.com/Greg-GB/liaisely/internal/ownerpush"
	"github.com/Greg-GB/liaisely/internal/service"
	"github.com/Greg-GB/liaisely/internal/store"
)

// App holds the resolved runtime context for one CLI invocation.
type App struct {
	Version string

	Svc   service.Service // nil until opened
	local *store.DB       // non-nil in local mode

	// resolved identity
	Agent  string // LIAISELY_AGENT, else "cli"
	EnvURL string // LIAISELY_URL ("" = local mode)

	// output preferences
	Pretty bool
	Table  bool
}

// Main is the CLI entry point. Returns the process exit code.
func Main(version string) int {
	a := &App{Version: version}
	// Backfill empty LIAISELY_* env from the config file (flag > env >
	// file). A broken tokenFile declaration is a refusal: the config says
	// how this deployment authenticates, and a fault there is surfaced,
	// never swallowed (LIA-735).
	if err := loadConfigFile(); err != nil {
		return a.fail(err)
	}
	a.EnvURL = os.Getenv("LIAISELY_URL")
	if v := os.Getenv("LIAISELY_AGENT"); v != "" {
		a.Agent = v
	} else {
		a.Agent = "cli"
	}
	args := os.Args[1:]
	if len(args) == 0 {
		a.usage()
		return 1
	}
	// Output-style flags are global: pull them out before subcommand
	// parsing so every command honours them without re-declaring them.
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--pretty", "-pretty":
			a.Pretty = true
		case "--table", "-table":
			a.Table = true
		}
	}
	args = stripFlags(args, "--pretty", "-pretty", "--table", "-table")
	cmd, rest := args[0], args[1:]
	if cmd == "version" || cmd == "--version" {
		fmt.Println("liaisely", version)
		return 0
	}
	if cmd == "help" || cmd == "--help" || cmd == "-h" {
		a.usage()
		return 0
	}
	switch cmd {
	case "serve":
		return a.cmdServe(rest)
	case "mcp":
		return a.cmdMcp(rest)
	case "dispatch":
		// The tag split: the untagged build (the serve/mcp front doors)
		// has the stub — a refusal naming the build; the tagged build
		// (the Dockerfile's) has the real command.
		if h, ok := a.dispatchHandler(); !ok {
			return a.usageFail("dispatch is not built into this binary — the dispatcher is a tagged host-side power mode (build with -tags dispatch)")
		} else {
			return h(rest)
		}
	case "token":
		return a.cmdToken(rest)
	case "account":
		return a.cmdAccount(rest)
	case "agent":
		return a.cmdAgent(rest)
	case "compact":
		return a.cmdCompact(rest)
	case "replay":
		return a.cmdReplay(rest)
	case "prune":
		return a.cmdPrune(rest)
	default:
		return a.dispatch(cmd, rest)
	}
}

// usage prints the command index (the skill and README carry the how-to).
func (a *App) usage() {
	fmt.Fprintln(os.Stderr, `liaisely — agent-first kanban board (`+a.Version+`)

New here? docs/quickstart.md walks the full loop (claim to done);
docs/agent-quickstart.md brings up a board server.

USAGE
  liaisely <command> [flags]

COMMANDS
  init                              create the local DB + default board
  board create|list|get|export|stats
  board delete <key> [--force]      delete a board + its tasks (event log untouched)
  board workflow get|set            inspect / replace a board workflow
  board automerge get|set           inspect / set the live auto-merge bounds
                                     (operator surface)
  board github-repo get|set         inspect / set the board's GitHub repo binding
                                     — the repo its URL-less PR artifacts observe
                                     (operator surface)
  task add|list|get|delete|claim|move|patch|comment|comments|block|unblock|release|approve|reject
  task get <key> [--resume]         resume brief: facts / open questions / decisions (prose when LLM_BASE_URL is set)
  task artifact <key>               the task's artifact bodies: plan/markdown inline text, diff text
  task delete <board> <task>        delete a terminal or never-started task
  doc create|list|get|update|transfer|delete|search
                                    the board-scoped document entity (docs/product-direction.md):
                                    a versioned, sha-pinned reference — not a work item
  done <key> --note <evidence>      finish a task (note required)
  ceiling-reset <key> --note "…"    the operator's attempt-ceiling reset:
                                    one durable reset event starts a new counting
                                    epoch (operator surface; note required)
  handover <key> --to <agent> --note "…" [--branch <ref>]
                                      hand a held task to a named successor (active role only;
                                      you cannot hand over a task you hold; note required)
  claim                             idempotent: held task, else best ready
  next                              peek the best ready task (no claim)
  ask "<question>"                  natural-language query: LLM translates to the
                                    closed query vocabulary, deterministic executor
                                    (LLM_BASE_URL gated; local: this env, remote: server's)
  log [--since <seq>] [--limit N]   activity snapshot
  watch [--since <seq>]             follow the activity stream (NDJSON)
  wait [--since <seq>] [--timeout N]   one bounded long-poll (event_wait parity; NDJSON)
  who                               agent roster + liveness
  attention [--board B] [--agent X] [--limit N] [--cursor C]
                                    pending-decision window: the rows
                                    whose decision needs the actor's click (review-gate,
                                    mention, ops-block, merge-gate); pure read
  health                            liveness + build identity (remote: /healthz, no token)
  metrics --board KEY [--agent N]   per-agent flow (read-only view)
  digest [--since DUR] [--json]     window rollup: exact counts (deterministic;
                                    prose appended when LLM_BASE_URL is set)
  report [--since DUR] [--json]
  [--forecast] [--forecast-window DUR] [--seed N] [--include-backlog]
                                    time-series rollup: lead/cycle p50/p90,
                                    done per day, oldest waiting (deterministic);
                                    --forecast adds the seeded Monte Carlo
                                    projection of the finish date
  export                            full board snapshot
  backup --to FILE [--db PATH]      consistent online snapshot (local only;
                                    remote: GET /api/v1/backup, the owner's route)
  serve                             board server (REST + MCP + A2A, one port)
  mcp                               stdio MCP host (local DB or --url)
  dispatch                          attention dispatcher (push wakes; remote-only)
  dispatch status                   delivery log + cursors + pending mentions
  token add|list|revoke|new         agent/operator tokens (shared token required remotely);
                                    "new" prints a fresh bootstrap/shared token
  account add|list|revoke|delete    mode B owner accounts (shared token required remotely);
                                    add prints the token exactly once
  pair <agent>                      mint the agent's personal token + print the
                                    self-contained pairing block — the text you hand
                                    your agent verbatim (--json: the same fields)
  agent set|show|delete             capability + role registry (shared token required remotely)
  config init                       dump the current effective setup into the
                                    config file (the explicit act: mode 0600,
                                    refuses an existing file — v1 has no
                                    --force; docs/configuration.md "The config file")
  compact                           archive retention pass (local only)
  replay                            gapless replay check (local only)
  prune                             delete old archive payloads, manifest-gated (local only)
  doctor [--db PATH] [--surface S]  local: schema version + migration state
                                    (read-only — never migrates);
                                    remote (LIAISELY_URL): the toolset drift
                                    gate against GET /api/v1/manifest —
                                    exit 0 in sync, 1 on drift (--surface
                                    hermes | opencode, repeatable; default all)
  board-health [--board B] [--db PATH]
                                    board health probe: verdict
                                    healthy|degraded + five checks (local or
                                    remote); exit 1 = degraded
  scan [--root DIR] [--paths F1,F2] [--json]
                                    credential-leak gate: key shapes + high entropy over
                                    what a push exposes; exit 0 clean, 1 findings, 2 error
  scope check --base SHA --head SHA [--scope LINE]
                                    scope-drift check: the PR's changed files vs the
                                    declared scope; exit 0 in scope, 1 drift hits, 2 error
  skill [--out DIR]                 install the repo's own skill (skills/liaisely-usage/):
                                    stamped SKILL.md + references/ into DIR; bare
                                    prints the stamped SKILL.md to stdout
  version

FLAGS (most commands)
  --board <key>     board key (else $LIAISELY_BOARD, else the sole board)
  --agent <name>    identity (else $LIAISELY_AGENT, else "cli")
  --db <path>       local DB file (default ./liaisely.db)
  --pretty          indented JSON output
  --table           table output for list commands

serve FLAGS
  --listen ADDR     listen address (default :8790; non-loopback needs --token)
  --token T         bearer token (else $LIAISELY_TOKEN)
  --strict-tokens   shared token authenticates only the admin surface (agent/token
                    management, delete routes); every other route requires a
                    per-agent token
  --claim-ttl D     default claim TTL for new default-workflow boards
  --base-url URL    published base URL for the A2A agent card
  --retention D     archive compaction window for the server job (0 = off,
                    the default): 0, a Go duration, Nd or Nw
  --tls-cert F      TLS cert file: the port serves HTTPS only (set together
                    with --tls-key; else $LIAISELY_TLS_CERT)
  --tls-key F       TLS key file (else $LIAISELY_TLS_KEY)
  --log-level L     debug | info | warn | error (default info)

mcp FLAGS
  --url URL         board server URL (else $LIAISELY_URL; unset = local DB)
  --board <key>     default board key
  --agent <name>    host identity

compact/replay/prune FLAGS (local mode only: they touch the DB file + archive dir)
  --board <key>     compact: which board (default: every board)
                    replay: per-board report line (the check is global)
                    prune:  which board (default: every board; prunes only
                            that board's single-board archives)
  --older-than D    compact: retention window (default 30d; 0 = off)
  --window D        prune: archive prune window (default 0 = off, nothing is
                    deleted; 30d, 24h, 2w)
  --dry-run         prune: verify and report what would be pruned; change
                    nothing

dispatch FLAGS (remote-only; identity is fixed to "dispatcher")
  --url URL         board server URL (default $LIAISELY_URL; required)
  --token T         bearer token (default $LIAISELY_TOKEN)
  --board <key|*>   board to watch, or * for every board (required)
  --state PATH      dispatcher state file (default liaisely.dispatch.db)
  --tick D          aging tick period (default 30s)
  --review-stale D  review age before pinging (default 10m)
  --mention-stale D mention age before re-pinging (default 15m)
  --routing P       routing policy: capability (default) | rr (plain round-robin)
  --triage T        triage: on (advisory comment on create/relabel, default) | off
  --pre-expiry P    pre-expiry claim warning: on (one ping per claim in
                    the window) | off (default)
  --pre-expiry-window D
                    claim expiry before which to warn (default 5m)
  --log-level L     debug | info | warn | error (default info)
  LLM rationale (env only; the only LLM surface — unset = zero calls):
  LLM_BASE_URL      OpenAI-compatible endpoint (rationale on triage comments)
  LLM_MODEL         model id the endpoint expects
  wake channels (layer 2; an agent with no channel gets layer 1 only):
  --opencode URL    OpenCode service URL (default $LIAISELY_WAKE_OPENCODE)
  --opencode-agent  agent served by it (default opencode)
  --opencode-dir    project dir for the wake session (default: dispatcher cwd)
  --hermes URL      Hermes API server URL (default $LIAISELY_WAKE_HERMES)
  --hermes-agent    agent served by it (default hermes)
  --hermes-session-id / --hermes-session-key   Hermes session pair
  --tuiws CMD       TUI gateway stdio command, e.g. 'hermes-gateway --stdio'
                    (default $LIAISELY_WAKE_TUIWS); long-lived child
  --tuiws-agent     agent served by it (default hermes)

ENV
  LIAISELY_URL      board server URL; unset = local mode
  LIAISELY_TOKEN    bearer token (serve --token, remote clients)
  LIAISELY_TLS_CERT   serve: TLS cert file (HTTPS-only port;
                      set together with LIAISELY_TLS_KEY, else plain HTTP)
  LIAISELY_TLS_KEY    serve: TLS key file (with LIAISELY_TLS_CERT)
  LIAISELY_BOARD    default board key
  LIAISELY_AGENT    default agent identity
  GH_TOKEN          pr: the AGENT-side GitHub credential (the pr verb group's
                    open/status — the agent's own token, e.g. a fine-grained PAT
                    with PR read+write on the repo). Set via the env, or the
                    config file's env section — NEVER parsed from the
                    remote URL. Distinct from LIAISELY_GITHUB_TOKEN: that one is
                    the server-side poller/merge credential
  GH_API_URL        pr: test hook — point the pr verbs at a stub GitHub API
                    (default https://api.github.com; the otlp/ghpoll precedent)
  LIAISELY_GITHUB_TOKEN   serve: the GitHub PAT's value (classic,
                          repo scope) — the board-side PR poller
                          AND the auto-merge
                          policy's merge credential (one credential,
                          one opt-in, docs/operations.md §3/§11; unset
                          or empty = zero outbound calls; the policy's
                          kill-switch is LIAISELY_AUTO_MERGE_FROZEN)
  LIAISELY_GITHUB_ISSUES    serve: the issue bridge — 1/true = the repo's
                          open issues seed board tasks (layered on the
                          credential: no LIAISELY_GITHUB_TOKEN, no bridge)
  LIAISELY_ISSUES_BOARD     serve: the issue bridge's target board key
                          (absent = the sole board, when there is
                          exactly one; else the bridge stays off)
  LIAISELY_GITHUB_COMMENTS  serve: the PR comment surfacing
                          (docs/github-integration.md): 1/true = new
                          comments on a row's PR land in the task
                          thread as poller-authored comments (layered
                          on the credential: no LIAISELY_GITHUB_TOKEN,
                          no surfacing)
   LIAISELY_GITEA_URL      serve: the Gitea observation endpoint
                          (docs/github-integration.md §6) —
                          a foreign-forge artifact ref is observed
                          ONLY when its host(:port) names this
                          endpoint (host->forge resolution); set
                          TOGETHER with LIAISELY_GITEA_TOKEN (both, or
                          neither); layered on the credential: no
                          LIAISELY_GITHUB_TOKEN, no poller
   LIAISELY_GITEA_TOKEN    serve: the Gitea observation token — MUST
                          be read-only (the observation client has no
                          write methods; the merge act stays
                          GitHub-only)
  LIAISELY_GITHUB_APP_ID    serve: GitHub App credential mode
                          (docs/operations.md §3) — the app's
                          client/application ID. Set TOGETHER with
                          LIAISELY_GITHUB_INSTALLATION_ID and
                          LIAISELY_GITHUB_APP_KEY_FILE (all three, or
                          none): the self-refreshing installation token
                          serves BOTH the read and the merge credential,
                          and supersedes the two static token envs
  LIAISELY_GITHUB_INSTALLATION_ID serve: the installation's ID (set
                          together with the other two app envs)
  LIAISELY_GITHUB_APP_KEY_FILE serve: the app's PEM private key FILE
                          (in data/, mode 600 — the key itself is never
                          carried in env; set together with the other
                          two app envs)
  LIAISELY_AUTO_MERGE      serve: the auto-merge posture (the
                          perimeter law: the merge act is opt-in) —
                          on enables the full path (gate chain +
                          merge), off (the default) keeps the policy
                          read-only: refusals recorded, rows park in
                          the owner's queue. The former default-on
                          behavior is now this flag, explicitly set
  LIAISELY_AUTO_MERGE_*    serve: the auto-merge policy's operator
                          config (docs/operations.md §11) —
                          read only when the policy is on (a GitHub
                          credential of either kind):
                          _NO_AUTO_LABEL (default "no-auto" — the opt-out
                          label: a row carrying it is never auto-merged —
                          a stricter overlay on the posture), _MAX_FILES
                          (20), _MAX_LINES (1000),
                          _BAR_CHECK ("standing-bar"),
                          _FROZEN ("true"/"1" = the kill switch: the
                          policy refuses every row; unset = off)
  LIAISELY_BUILD_CHECK_DIR serve: the post-merge build check's
                          local checkout dir — set together with
                          LIAISELY_BUILD_CHECK_CMD; the dir must be a git
                          repo whose origin names LIAISELY_GITHUB_REPO (a
                          mismatch is a named refusal at startup, the
                          check stays off)
  LIAISELY_BUILD_CHECK_CMD serve: the build command the check runs in the
                          checkout (shell form; the operator's own
                          config). Both dir and cmd set = the check on,
                          either absent = off
  LIAISELY_BUILD_CHECK_TIMEOUT one check's bound (a Go duration, e.g.
                          "10m"); default 10m
  LIAISELY_OTEL           serve: "true" or "1" pushes logs + metrics to
                          the OTel/LGTM stack (default off — an opt-in;
                          docs/observability.md)
  LIAISELY_OTEL_ENDPOINT  OTLP/HTTP endpoint for LIAISELY_OTEL, e.g.
                          http://host:4318
  LIAISELY_MAIN_REF       serve: the deploy marker — the main
                          SHA the deploy step recorded. The board-health
                          probe's version-lag check compares the binary's
                          build commit against it: a stale deploy reads
                          degraded (docs/operations.md §2/§18,
                          docs/engine-features.md). Unset = no marker (the
                          check reads "no marker" as ok). The server never
                          learns main itself — the marker is set at deploy
                          (the LIAISELY_OTEL precedent: the board never
                          phones home)
  LIAISELY_WAKE_MAX     serve: the mass-flood guard's per-agent cap —
                          the max DELIVERED wakes one agent may get per
                          window (docs/dispatcher-engagement.md §12; the
                          delivery seam records wake-limited, board-
                          visible, when the cap is hit — the work is
                          never lost: the claim/pull path is independent
                          of the wake). Default 2 (a local board on
                          local models, low concurrency); <= 0 disables
                          the guard (all wakes flow); a non-numeric
                          value is a startup failure
  LIAISELY_WAKE_WINDOW  serve: the mass-flood guard's window in
                          seconds (with LIAISELY_WAKE_MAX). Default 60;
                          <= 0 disables the guard; a non-numeric value
                          is a startup failure
  LLM_BASE_URL      (dispatch, digest) OpenAI-compatible endpoint for the
                    optional triage rationale / digest prose; unset = zero LLM calls
  LLM_MODEL         (dispatch, digest) model id for LLM_BASE_URL`)
}

// dispatch routes a command verb to its handler.
func (a *App) dispatch(cmd string, args []string) int {
	switch cmd {
	case "init":
		return a.cmdInit(args)
	case "board":
		return a.cmdBoard(args)
	case "task":
		return a.cmdTask(args)
	case "doc":
		return a.cmdDoc(args)
	case "note":
		return a.cmdNote(args)
	case "done":
		return a.cmdDone(args)
	case "ceiling-reset":
		return a.cmdCeilingReset(args)
	case "handover":
		return a.cmdHandover(args)
	case "claim":
		return a.cmdClaim(args)
	case "next":
		return a.cmdNext(args)
	case "pair":
		return a.cmdPair(args)
	case "ask":
		return a.cmdAsk(args)
	case "log":
		return a.cmdLog(args)
	case "watch":
		return a.cmdWatch(args)
	case "wait":
		return a.cmdWait(args)
	case "who":
		return a.cmdWho(args)
	case "attention":
		return a.cmdAttention(args)
	case "summary":
		return a.cmdSummary(args)
	case "health":
		return a.cmdHealth(args)
	case "metrics":
		return a.cmdMetrics(args)
	case "digest":
		return a.cmdDigest(args)
	case "report":
		return a.cmdReport(args)
	case "export":
		return a.cmdExport(args)
	case "backup":
		return a.cmdBackup(args)
	case "doctor":
		return a.cmdDoctor(args)
	case "board-health":
		return a.cmdBoardHealth(args)
	case "scan":
		return a.cmdScan(args)
	case "scope":
		return a.cmdScope(args)
	case "trailer":
		return a.cmdTrailer(args)
	case "skill":
		return a.cmdSkill(args)
	case "config":
		return a.cmdConfig(args)
	default:
		return a.usageFail("unknown command %q%s", cmd, suggestSub(cmd, nil))
	}
}

// ---- open / resolve -------------------------------------------------------

// openLocal opens the local-mode engine (direct on the DB file).
func (a *App) openLocal(dbPath string) error {
	db, err := store.Open(dbPath)
	if err != nil {
		return model.Internalf("open %s: %v", dbPath, err)
	}
	core := logic.New(db)
	core.SetVersion(a.Version)
	a.local = db
	// The Svc == nil seam (M12, LIA-215): every production path arrives
	// here with a nil Svc (Main builds a fresh App), so the guard changes
	// nothing in the field; a pre-set Svc is a test injection and stays.
	if a.Svc == nil {
		a.Svc = service.NewCore(core)
	}
	return nil
}

// open prepares the service for a command that needs one.
func (a *App) open(dbPath string) error {
	if a.EnvURL != "" {
		// Remote mode (plan §9.3): drive the board over REST. The token
		// comes from LIAISELY_TOKEN; identity is App.Agent (per-call
		// --agent still wins in every command).
		r := api.NewRemote(a.EnvURL, os.Getenv("LIAISELY_TOKEN"), a.Agent)
		a.Svc = r
		a.warnDrift(r)
		return nil
	}
	return a.openLocal(dbPath)
}

// warnDrift is the client-drift check (M11, LIA-122): the deployed server
// moves when its PRs merge; the local binary does not. Once per session
// start (one call per CLI process), compare the client's stamp against
// the server's /healthz version — on mismatch, warn to stderr. It never
// fails the command: a working client keeps working (drift warns, does
// not fail). The probe is public (no token) and inconclusive — silent —
// when the server is unreachable: the command's own call surfaces that.
func (a *App) warnDrift(r *api.Remote) {
	if server := api.DriftCheck(ctx(), r, a.Version); server != "" {
		fmt.Fprintln(os.Stderr, "liaisely: warning: "+api.DriftMessage(a.Version, server))
	}
}

// ---- server faces -----------------------------------------------------------

// cmdServe runs the board server (plan §9.3 / §12 M2): REST + MCP
// streamable-HTTP + A2A on one port, one bearer token. Structured logs go
// to stdout (Docker captures them); stdout carries no protocol bytes, so
// this command is safe to compose.
// serveFlags is the serve flag set's values (addServeFlags).
type serveFlags struct {
	db          *string
	listen      *string
	token       *string
	strict      *bool
	claimTTL    *time.Duration
	baseURL     *string
	agent       *string
	retention   *string
	tlsCert     *string
	tlsKey      *string
	backupDir   *string
	backupEvery *string
	backupKeep  *int
	logLevel    *string
}

// addServeFlags registers the serve flag set on fs. The registration is the
// single source of truth for the serve deployment surface: the drift guard
// (configdoc_test.go) walks it, so a flag added here must land in
// docs/configuration.md in the same change.
func addServeFlags(fs *flag.FlagSet) *serveFlags {
	s := &serveFlags{}
	s.db = fs.String("db", defaultDB, "SQLite DB file")
	s.listen = fs.String("listen", ":8790", "listen address (non-loopback requires --token)")
	s.token = fs.String("token", "", "bearer token (default: $LIAISELY_TOKEN)")
	s.strict = fs.Bool("strict-tokens", true, "the shared token authenticates only the admin surface (agent/token management, delete routes); every other route requires a per-agent token. ON by default — pass --strict-tokens=false to run the legacy shared-token-everything mode")
	s.claimTTL = fs.Duration("claim-ttl", 0, "default claim TTL for new boards on the default workflow (0 = workflow default)")
	s.baseURL = fs.String("base-url", "", "published base URL for the A2A agent card (default: the request Host)")
	s.agent = fs.String("agent", "", "default identity for faces without their own (default: $LIAISELY_AGENT)")
	s.retention = fs.String("retention", "", "archive compaction window for the server job (0 = off, the default): 0, a Go duration, Nd or Nw")
	s.tlsCert = fs.String("tls-cert", "", "TLS cert file: the listen port serves HTTPS only (no cleartext on the port); set together with --tls-key (default: $LIAISELY_TLS_CERT)")
	s.tlsKey = fs.String("tls-key", "", "TLS key file (default: $LIAISELY_TLS_KEY)")
	s.backupDir = fs.String("backup-dir", "", "scheduled snapshot job: the snapshot directory (empty = off, the default)")
	s.backupEvery = fs.String("backup-every", "", "snapshot period (default 24h): a Go duration, Nd or Nw")
	s.backupKeep = fs.Int("backup-keep", 7, "snapshot retention: keep the newest K (default 7)")
	s.logLevel = fs.String("log-level", "info", "log level: debug, info, warn or error")
	return s
}

func (a *App) cmdServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	s := addServeFlags(fs)
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if *s.token == "" {
		*s.token = os.Getenv("LIAISELY_TOKEN")
	}
	if *s.agent == "" {
		*s.agent = a.Agent
	}
	if *s.tlsCert == "" {
		*s.tlsCert = os.Getenv("LIAISELY_TLS_CERT")
	}
	if *s.tlsKey == "" {
		*s.tlsKey = os.Getenv("LIAISELY_TLS_KEY")
	}
	ret, err := parseRetention(*s.retention)
	if err != nil {
		a.failf(model.CodeBadRequest, "%v", err)
		return 1
	}
	backupEveryDur, err := parseRetention(*s.backupEvery) // 0 = the server's 24h default
	if err != nil {
		a.failf(model.CodeBadRequest, "bad --backup-every %v", err)
		return 1
	}
	if *s.backupKeep <= 0 {
		a.failf(model.CodeBadRequest, "--backup-keep must be > 0 (keep the newest K)")
		return 1
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(*s.logLevel)); err != nil {
		a.failf(model.CodeBadRequest, "invalid --log-level %q (want debug|info|warn|error)", *s.logLevel)
		return 1
	}
	inner := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})
	log := slog.New(inner)
	// GitHub poller (M10 Phase 2 opt-in, env-only — no flag, the
	// LIAISELY_OTEL precedent): LIAISELY_GITHUB_TOKEN carries the
	// operator's GitHub PAT — the same transport serve already uses
	// for LIAISELY_TOKEN (the board token). Unset = off = zero
	// outbound calls, byte-for-byte today's convention loop. Rotation
	// is an env change + restart (design §4). The auto-merge policy
	// rides on the SAME credential (single-credential mode, LIA-208 —
	// now the only PAT mode, design §9): the read client has no write
	// methods, so the read path stays read-only regardless, and the
	// write capability lives in the Merger alone. The policy's
	// kill-switch is LIAISELY_AUTO_MERGE_FROZEN, not a credential.
	ghCfg := resolveGitHubConfig()
	// GitHub App credential mode (M12, LIA-168, operations §3): three
	// env vars, ALL-OR-NOTHING — the app ID and installation ID (numeric)
	// plus the PEM key FILE path (the key itself lives in data/, mode
	// 600 — the token-file ops pattern; it is never carried in env).
	// App mode supersedes the static tokens: the self-refreshing
	// installation token serves BOTH the read credential and the merge
	// credential (the app's repo permissions are what the credential
	// grants), and the auto-merge policy is wired on its own. A partial
	// set (1–2 of the 3) or a broken ID/key file is a startup failure —
	// a partial credential can never work, and it must say so at boot
	// (the LIAISELY_OTEL endpoint precedent).
	appIDSet := strings.TrimSpace(os.Getenv("LIAISELY_GITHUB_APP_ID")) != ""
	instSet := strings.TrimSpace(os.Getenv("LIAISELY_GITHUB_INSTALLATION_ID")) != ""
	keyFileSet := strings.TrimSpace(os.Getenv("LIAISELY_GITHUB_APP_KEY_FILE")) != ""
	if appIDSet != instSet || appIDSet != keyFileSet {
		a.failf(model.CodeBadRequest, "github app credential mode: LIAISELY_GITHUB_APP_ID, LIAISELY_GITHUB_INSTALLATION_ID, and LIAISELY_GITHUB_APP_KEY_FILE must be set together (partial set)")
		return 1
	}
	if appIDSet {
		appID, err := strconv.Atoi(strings.TrimSpace(os.Getenv("LIAISELY_GITHUB_APP_ID")))
		if err != nil || appID <= 0 {
			a.failf(model.CodeBadRequest, "LIAISELY_GITHUB_APP_ID: not a positive integer")
			return 1
		}
		installationID, err := strconv.Atoi(strings.TrimSpace(os.Getenv("LIAISELY_GITHUB_INSTALLATION_ID")))
		if err != nil || installationID <= 0 {
			a.failf(model.CodeBadRequest, "LIAISELY_GITHUB_INSTALLATION_ID: not a positive integer")
			return 1
		}
		keyBytes, err := os.ReadFile(strings.TrimSpace(os.Getenv("LIAISELY_GITHUB_APP_KEY_FILE")))
		if err != nil {
			a.failf(model.CodeBadRequest, "LIAISELY_GITHUB_APP_KEY_FILE: %v", err)
			return 1
		}
		key, err := ghpoll.ParseAppKey(keyBytes)
		if err != nil {
			a.failf(model.CodeBadRequest, "LIAISELY_GITHUB_APP_KEY_FILE: %v", err)
			return 1
		}
		ghCfg.App = ghpoll.NewAppToken(appID, installationID, key)
		if ghCfg.Token != "" {
			log.Info("github poller: app credential mode supersedes the static token env (LIAISELY_GITHUB_TOKEN ignored)")
		}
	}
	// The Gitea observation config (layer 2 of the forge law): the
	// host->forge RESOLUTION boundary (pi's design read on the
	// forge-law thread) — a foreign-forge ref is observed through the Gitea
	// client ONLY when its host(:port) names this endpoint; non-matching
	// foreign hosts stay skipped (the layer-1 forge law). ZERO-CONFIG-
	// OFF: both unset = no client = byte-for-byte the layer-1 skip.
	// ALL-OR-NOTHING: a partial set is a startup failure (the
	// app-credential precedent above — a partial credential can never
	// work, and it must say so at boot). The token must be READ-ONLY
	// (token law: the observation client has no write methods; the merge
	// act stays GitHub-only — Policy.consider() skips every foreign ref;
	// docs/operations.md). Layered on the poller's credential opt-in: no
	// LIAISELY_GITHUB_TOKEN/APP, no poller, whatever these say (the
	// Issues/Comments layering law).
	giteaURL, giteaTok, giteaErr := resolveGiteaConfig()
	if giteaErr != nil {
		a.failf(model.CodeBadRequest, "gitea observation config: %v", giteaErr)
		return 1
	}
	if giteaURL != "" {
		ghCfg.GiteaBaseURL = giteaURL
		ghCfg.GiteaToken = giteaTok
	}
	// The auto-merge policy's operator config (M11, LIA-137, design
	// §9 — the gate law): parsed ONLY when the policy is on (a GitHub
	// credential of either kind — the policy rides on the poller's own
	// opt-in) — the knobs configure the policy, so they are a no-op
	// elsewhere. Unset = the documented defaults (zero config = the
	// LIA-130 behavior, byte-for-byte). A malformed numeric is a
	// startup failure (the LIAISELY_OTEL_ENDPOINT precedent): a
	// silently-defaulted bound is a bound nobody chose.
	if ghCfg.Token != "" || ghCfg.App != nil {
		if v := strings.TrimSpace(os.Getenv("LIAISELY_AUTO_MERGE_NO_AUTO_LABEL")); v != "" {
			ghCfg.NoAutoLabel = v
		}
		for _, spec := range []struct {
			name string
			dst  *int
		}{
			{"LIAISELY_AUTO_MERGE_MAX_FILES", &ghCfg.MaxChangedFiles},
			{"LIAISELY_AUTO_MERGE_MAX_LINES", &ghCfg.MaxDiffLines},
		} {
			if v := strings.TrimSpace(os.Getenv(spec.name)); v != "" {
				n, err := strconv.Atoi(v)
				if err != nil || n <= 0 {
					a.failf(model.CodeBadRequest, "%s: %q is not a positive integer", spec.name, v)
					return 1
				}
				*spec.dst = n
			}
		}
		if v := strings.TrimSpace(os.Getenv("LIAISELY_AUTO_MERGE_BAR_CHECK")); v != "" {
			ghCfg.BarCheckName = v
		}
		if v := os.Getenv("LIAISELY_AUTO_MERGE_FROZEN"); strings.EqualFold(v, "true") || v == "1" {
			ghCfg.Frozen = true
		}
		// The auto-merge posture (the perimeter law: the merge act is
		// opt-in, default off — LIAISELY_AUTO_MERGE=on enables the
		// 2026-11-14 path). "off"/"false"/"0" are the explicit off;
		// any other non-empty value is a startup failure (a posture
		// nobody chose, the numeric-bound precedent).
		if v := strings.TrimSpace(os.Getenv("LIAISELY_AUTO_MERGE")); v != "" {
			switch {
			case strings.EqualFold(v, "on") || strings.EqualFold(v, "true") || v == "1":
				ghCfg.AutoMergeOn = true
			case !strings.EqualFold(v, "off") && !strings.EqualFold(v, "false") && v != "0":
				a.failf(model.CodeBadRequest, "LIAISELY_AUTO_MERGE: %q is not on or off", v)
				return 1
			}
		}
		// The post-merge build check (LIA-1213): the checkout dir and
		// the build command — BOTH set wires the checker (either absent
		// = OFF); the timeout bounds one check (zero = the default).
		// The checker validates the checkout at startup (the fail-closed
		// origin law) — a validation failure is a named refusal and the
		// check stays off, never a startup crash (the poller runs; the
		// tree just goes unchecked). A malformed timeout is a startup
		// failure (the numeric-bound precedent: a silently-defaulted
		// bound is a bound nobody chose).
		ghCfg.BuildDir = strings.TrimSpace(os.Getenv("LIAISELY_BUILD_CHECK_DIR"))
		ghCfg.BuildCmd = strings.TrimSpace(os.Getenv("LIAISELY_BUILD_CHECK_CMD"))
		if v := strings.TrimSpace(os.Getenv("LIAISELY_BUILD_CHECK_TIMEOUT")); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				a.failf(model.CodeBadRequest, "LIAISELY_BUILD_CHECK_TIMEOUT: %q is not a positive duration", v)
				return 1
			}
			ghCfg.BuildTimeout = d
		}
	}
	// Owner push channel (LIA-440, docs/llm-surfaces.md §4b): the
	// opt-in delivery of the board's wake conditions to the operator's
	// webhook. LIAISELY_OWNER_PUSH_URL enables it — the board never
	// phones home unless the operator opts in (the LIAISELY_OTEL
	// precedent). A target that cannot be an http(s) URL is a startup
	// failure: a push channel that cannot work must say so at boot (the
	// LIAISELY_OTEL_ENDPOINT precedent).
	var ownerPushCfg ownerpush.Config
	if up := strings.TrimSpace(os.Getenv("LIAISELY_OWNER_PUSH_URL")); up != "" {
		u, err := url.Parse(up)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			a.failf(model.CodeBadRequest, "LIAISELY_OWNER_PUSH_URL: %q is not an http(s) URL", up)
			return 1
		}
		ownerPushCfg = ownerpush.Config{URL: up}
	}
	// OTLP push (plan §20 opt-in, env-only — no flag): LIAISELY_OTEL
	// "true"/"1" enables it, LIAISELY_OTEL_ENDPOINT carries the URL.
	// Wrap the stdout logger so every record the board writes is also
	// exported; the pusher's own failure logs go to the plain stdout
	// handler (no recursion).
	var pusher *otlp.Pusher
	if otel := os.Getenv("LIAISELY_OTEL"); strings.EqualFold(otel, "true") || otel == "1" {
		endpoint := os.Getenv("LIAISELY_OTEL_ENDPOINT")
		if endpoint == "" {
			a.failf(model.CodeBadRequest, "LIAISELY_OTEL is set but LIAISELY_OTEL_ENDPOINT is empty")
			return 1
		}
		pusher, err = otlp.New(otlp.Config{
			Endpoint:       endpoint,
			ServiceName:    "liaisely",
			ServiceVersion: a.Version,
			Log:            slog.New(inner),
		})
		if err != nil {
			a.failf(model.CodeBadRequest, "%v", err)
			return 1
		}
		log = slog.New(otlp.NewHandler(inner, pusher, level))
	}
	// Deploy marker (the LIAISELY_OTEL precedent: env-only, no
	// flag): the main SHA the deploy step recorded. The server never
	// learns main itself — the marker is set at deploy. A marker the
	// health probe cannot verify (a typo, an unstamped build) degrades
	// the probe's version-lag check; it never fails the serve (a broken
	// marker is a monitoring gap, not a serve failure — the probe is
	// where it says so).
	mainRef := strings.TrimSpace(os.Getenv("LIAISELY_MAIN_REF"))
	// The mass-flood guard (docs/dispatcher-engagement.md §12): the
	// per-agent, per-window hard cap on delivered wakes. The serve
	// default is the tight 2 per 60s (a local board on local models:
	// low concurrency); LIAISELY_WAKE_MAX / LIAISELY_WAKE_WINDOW tune
	// it, and <= 0 on either disables the guard (all wakes flow). A
	// non-numeric value is a startup failure (the numeric-bound
	// precedent: a silently-defaulted bound is a bound nobody chose).
	wakeMax, wakeWindow := 2, 60*time.Second
	if v := strings.TrimSpace(os.Getenv("LIAISELY_WAKE_MAX")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			a.failf(model.CodeBadRequest, "LIAISELY_WAKE_MAX: %q is not an integer", v)
			return 1
		}
		wakeMax = n
	}
	if v := strings.TrimSpace(os.Getenv("LIAISELY_WAKE_WINDOW")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			a.failf(model.CodeBadRequest, "LIAISELY_WAKE_WINDOW: %q is not an integer", v)
			return 1
		}
		wakeWindow = time.Duration(n) * time.Second
	}
	cfg := api.Config{
		Database:     *s.db,
		Listen:       *s.listen,
		Token:        *s.token,
		ClaimTTL:     int(s.claimTTL.Minutes()),
		Version:      a.Version,
		BaseURL:      *s.baseURL,
		Agent:        *s.agent,
		StrictTokens: *s.strict,
		Retention:    ret,
		OTLP:         pusher,
		GitHub:       ghCfg,
		OwnerPush:    ownerPushCfg,
		TLSCert:      *s.tlsCert,
		TLSKey:       *s.tlsKey,
		BackupDir:    *s.backupDir,
		BackupEvery:  backupEveryDur,
		BackupKeep:   *s.backupKeep,
		MainRef:      mainRef,
		WakeMax:      wakeMax,
		WakeWindow:   wakeWindow,
	}
	srv, err := api.New(cfg, log)
	if err != nil {
		a.failf(model.CodeBadRequest, "%v", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := srv.Run(ctx); err != nil && ctx.Err() == nil {
		a.failf(model.CodeInternal, "%v", err)
		return 1
	}
	return 0
}

// cmdMcp runs the stdio MCP host (plan §9.1): the board's 20 tools + 3
// resource templates over stdin/stdout, for a single machine. With --url
// (or $LIAISELY_URL) it drives a board server over REST instead of a local
// DB — same tools either way, because the engine is the law.
//
// stdout is the MCP protocol channel: all logging goes to stderr.
func (a *App) cmdMcp(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local SQLite DB file (ignored with --url)")
	url := fs.String("url", "", "board server URL (default: $LIAISELY_URL; unset = local mode)")
	board := fs.String("board", "", "default board key (default: $LIAISELY_BOARD, else the sole board)")
	agent := fs.String("agent", "", "host identity (default: $LIAISELY_AGENT)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if *url == "" {
		*url = os.Getenv("LIAISELY_URL")
	}
	if *agent == "" {
		*agent = a.Agent
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	var svc service.Service
	if *url != "" {
		// The mcp host is the agent's long-lived board client (it lives
		// for the session), so it is the liveness registrant (LIA-464):
		// a dead host lapses its claims on the next tick, not the TTL.
		remote := api.NewRemoteLiveness(*url, os.Getenv("LIAISELY_TOKEN"), *agent)
		svc = remote
		// Client drift (M11, LIA-122): once at host start, into the host
		// log (stderr — stdout is the MCP protocol channel). Drift warns,
		// does not fail: a working client keeps serving.
		if server := api.DriftCheck(context.Background(), remote, a.Version); server != "" {
			log.Warn(api.DriftMessage(a.Version, server))
		}
	} else {
		if err := a.openLocal(*db); err != nil {
			return a.fail(err)
		}
		defer a.local.Close()
		svc = a.Svc
	}
	host := mcp.New(svc, *agent, *board, a.Version, log)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := host.RunStdio(ctx); err != nil && ctx.Err() == nil {
		log.Error("mcp host", "err", err)
		return 1
	}
	return 0
}

// resolveBoard finds the target board: flag > env > sole board.
func (a *App) resolveBoard(flagVal string) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	if key := os.Getenv("LIAISELY_BOARD"); key != "" {
		return key, nil
	}
	boards, err := a.Svc.ListBoards(context.Background())
	if err != nil {
		return "", err
	}
	switch len(boards) {
	case 0:
		return "", model.New(model.CodeNotFound, "no board exists; run: liaisely init")
	case 1:
		return boards[0].Key, nil
	default:
		return "", model.New(model.CodeBadRequest, fmt.Sprintf("multiple boards exist (%s); pass --board", strings.Join(keys(boards), ", ")))
	}
}

// parseInterleaved parses flags given at ANY position (interspersed with
// positional arguments). It reorders the arguments so all flags (and their
// values) lead, positional arguments trail in their original order, then
// hands off to the stdlib parser.
//
// This exists because the stdlib flag package stops at the first positional
// argument, but agents (and humans) naturally write
// `task move LIA-1 --to ready --agent bob`.
//
// Safe only for LEAF commands: subcommand dispatch (board/task) inspects the
// raw argument slice before any flag parsing, so it is unaffected.
func parseInterleaved(fs *flag.FlagSet, args []string) error {
	// The parse error is law: --help/-h (flag.ErrHelp, usage already
	// printed) and unknown/malformed flags must stop the command. Swallowing
	// it here used to let every verb run after --help — `token add --help`
	// minted a token and `watch --help` started the stream.
	if err := fs.Parse(reorderArgs(args)); err != nil {
		// The closest-match suggestion (LIA-704): the flag package has
		// already printed the bare line and the usage; this line lands
		// after them (nothing when nothing is close — the bare message
		// stays the fallback).
		if name := unknownFlagName(err); name != "" {
			suggestFlag(fs, name)
		}
		return err
	}
	return nil
}

// unknownFlagName extracts the flag name from the flag package's
// unknown-flag error ("flag provided but not defined: -name"); "" for
// any other parse error.
func unknownFlagName(err error) string {
	const prefix = "flag provided but not defined: "
	msg := err.Error()
	if !strings.HasPrefix(msg, prefix) {
		return ""
	}
	return strings.TrimPrefix(msg[len(prefix):], "-")
}

// parseExit maps a flag-parse failure to a process exit code: --help/-h
// (flag.ErrHelp; the flag package has already printed the usage) is a
// successful lookup; any other parse error is a usage mistake.
func parseExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 1
}

// reorderArgs moves every flag (and its value) ahead of the positional
// arguments, preserving positional order. Every flag in this CLI takes a
// value, so a flag token consumes the following token as its value unless
// it is in `--name=value` form.
func reorderArgs(args []string) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if len(tok) > 1 && tok[0] == '-' && tok != "--" {
			flags = append(flags, tok)
			if !strings.Contains(tok, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		pos = append(pos, tok)
	}
	return append(flags, pos...)
}

// stripFlags removes every standalone occurrence of the named global flags
// from args, returning the reduced slice (so subcommand FlagSets never see
// them and error on "flag provided but not defined").
func stripFlags(args []string, names ...string) []string {
	drop := map[string]bool{}
	for _, n := range names {
		drop[n] = true
	}
	out := make([]string, 0, len(args))
	for _, a := range args {
		if drop[a] {
			continue
		}
		out = append(out, a)
	}
	return out
}

func keys(boards []model.Board) []string {
	out := make([]string, len(boards))
	for i, b := range boards {
		out[i] = b.Key
	}
	return out
}

// resolveAgent returns the caller identity: flag > env > "cli".
func resolveAgent(flagVal string) string {
	if flagVal != "" {
		return flagVal
	}
	if v := os.Getenv("LIAISELY_AGENT"); v != "" {
		return v
	}
	return "cli"
}

// ---- output / errors ------------------------------------------------------

// emit writes a value as JSON to stdout and returns the exit code (0 on
// success, mapped code on encode failure). The workhorse of every command.
func (a *App) emit(v any) int {
	if err := a.out(v); err != nil {
		return a.fail(err)
	}
	return 0
}

// out writes a value as JSON to stdout (pretty or compact).
func (a *App) out(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	if a.Pretty {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return model.Internalf("encode output: %v", err)
	}
	return nil
}

// usageFail is the usage-error contract: the message plus the command
// index on stderr, exit 1, and NO JSON envelope. Envelopes are for engine
// errors; a usage mistake (unknown command or subcommand, a stray
// positional on a flag-only verb) is a shell-level error, and agents parse
// the stderr line, not a BAD_REQUEST envelope.
func (a *App) usageFail(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "liaisely: "+format+"\n\n", args...)
	a.usage()
	return 1
}

// fail prints the canonical error envelope to stderr.
func (a *App) failf(code, format string, args ...any) {
	env := model.ErrorEnvelope{Error: model.ErrorBody{
		Code:    code,
		Message: fmt.Sprintf(format, args...),
	}}
	b, _ := json.Marshal(env)
	fmt.Fprintln(os.Stderr, string(b))
}

// fail prints a canonical (or unknown) error to stderr and returns the
// mapped exit code.
func (a *App) fail(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0 // usage already printed; help is not a failure
	}
	code := "INTERNAL"
	var ce *model.Error
	if ok := errors.As(err, &ce); ok {
		code = ce.Code
		env := model.ErrorEnvelope{Error: model.ErrorBody{
			Code:      ce.Code,
			Message:   ce.Message,
			Key:       ce.Key,
			Retryable: ce.Retryable,
		}}
		b, _ := json.Marshal(env)
		fmt.Fprintln(os.Stderr, string(b))
	} else {
		env := model.ErrorEnvelope{Error: model.ErrorBody{Code: code, Message: err.Error()}}
		b, _ := json.Marshal(env)
		fmt.Fprintln(os.Stderr, string(b))
	}
	return exitCodeFor(code)
}

// exitCodeFor maps a canonical error code to the CLI exit code (§9.3).
func exitCodeFor(code string) int {
	switch code {
	case model.CodeNotFound:
		return 2
	case model.CodeVersionConflict:
		return 3
	case model.CodeForbiddenTransition, model.CodeNotReady, model.CodeNoteRequired,
		model.CodeReviewGate, model.CodeNotAssignee, model.CodeWorkflowInvalid,
		model.CodeConflict, model.CodeGateFailed, model.CodeArtifactRequired,
		model.CodeChildrenOpen, model.CodeAmendForbidden, model.CodePRNotMerged:
		return 4
	default:
		return 1
	}
}

// ctx is the standard CLI request context (no deadline: the user can
// Ctrl-C; local mode work is millisecond-scale).
func ctx() context.Context { return context.Background() }

// resolveGitHubConfig maps the GitHub credential env to the poller
// config: LIAISELY_GITHUB_TOKEN is the poller's ONE operator
// credential — the gate reads and the auto-merge policy's merge act
// both ride on it (single-credential mode, LIA-208 — now the only PAT
// mode, operations §11). Unset or whitespace-only yields the zero
// Config: no poller, no policy, zero outbound calls.
func resolveGitHubConfig() ghpoll.Config {
	var cfg ghpoll.Config
	if tok := strings.TrimSpace(os.Getenv("LIAISELY_GITHUB_TOKEN")); tok != "" {
		cfg = ghpoll.Config{Token: tok}
	}
	// The repo the poller watches (owner/repo): REQUIRED when the
	// poller is enabled — api.New refuses a credential without it (no
	// default: a misconfiguration must not watch the wrong repo).
	cfg.Repo = strings.TrimSpace(os.Getenv("LIAISELY_GITHUB_REPO"))
	// The issue bridge (M14, LIA-454, design §10): its own opt-in,
	// layered on the credential (no token, no bridge, whatever the
	// flag says). The target board names the seed's home.
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LIAISELY_GITHUB_ISSUES"))) {
	case "1", "true", "yes", "on":
		cfg.Issues = true
	}
	cfg.IssuesBoard = strings.TrimSpace(os.Getenv("LIAISELY_ISSUES_BOARD"))
	// The PR comment surfacing (LIA-469): its own opt-in, layered on
	// the credential (no token, no surfacing, whatever the flag says).
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LIAISELY_GITHUB_COMMENTS"))) {
	case "1", "true", "yes", "on":
		cfg.Comments = true
	}
	return cfg
}

// resolveGiteaConfig parses the Gitea observation knobs (layer 2 of
// the forge law): both unset = OFF (the zero values — no client, the
// layer-1 skip byte-for-byte); both set = the endpoint + the read-only
// token (the URL validated http(s) with a host); a PARTIAL set or a
// malformed URL is the named error (the all-or-nothing law — the
// app-credential precedent: a partial credential can never work, and it
// must say so at boot, never silently default).
func resolveGiteaConfig() (baseURL, token string, err error) {
	baseURL = strings.TrimSpace(os.Getenv("LIAISELY_GITEA_URL"))
	token = strings.TrimSpace(os.Getenv("LIAISELY_GITEA_TOKEN"))
	if (baseURL == "") != (token == "") {
		return "", "", errors.New("LIAISELY_GITEA_URL and LIAISELY_GITEA_TOKEN must be set together (partial set)")
	}
	if baseURL != "" {
		u, uerr := url.Parse(baseURL)
		if uerr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return "", "", errors.New("LIAISELY_GITEA_URL: not an http(s) URL with a host")
		}
	}
	return baseURL, token, nil
}
