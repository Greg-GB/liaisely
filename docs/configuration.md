# Configuration reference

The canonical reference for every configuration surface the board exposes.
It is the answer to "what can I set, where, and can I change it while it
runs?" — deployment flags and env vars, board workflow JSON, board
settings, task fields, and the token classes that gate them.

**The drift guard.** The serve and dispatch flag sets are registered in
`internal/cli` (`addServeFlags`, `addDispatchFlags`, `addChannelFlags`)
and the workflow shape lives in `internal/model.Workflow`. The test
`internal/cli/configdoc_test.go` walks those real registrations and struct
fields and fails if any is missing from the tables in this doc. A new
surface without a row here is red in CI.

**No secret values anywhere.** This doc names variables and shows
placeholder shapes (`<token>`, `<pat>`). A value that could identify a
real credential is a credential-leak hit (`liaisely scan`), not
documentation.

## The three-layer law

There are exactly three configuration layers. No fourth exists — a knob
that is not in one of these layers is not configuration, it is a bug in
the model.

1. **Deployment** — process-level env vars and CLI flags, read at
   `serve` / `dispatch` / CLI startup. Change = edit the flag or env,
   restart the process. The config file is a *transport* for this layer
   (it backfills env vars), not a layer of its own.
2. **Board** — the per-board workflow JSON (`Workflow` struct) and the
   board's own settings. Mutable at runtime through REST/CLI routes,
   subject to the change-safety rules below.
3. **Task** — the per-row task fields. Set at creation, then through the
   patch surface and the move verbs, subject to the write-class rules.

Everything the engine does that is *not* in these layers (transition
law, note gates, the claim TTL's mechanics, liveness) is code, not
configuration.

## Token classes

Authentication is the gate in front of every layer. Three principal
classes, all bearer tokens over HTTP (plus the token-less local faces,
which are the operator by construction).

| class | mint | identity | routes it may touch (strict mode, the default) |
| --- | --- | --- | --- |
| **shared** | `serve --token` / `$LIAISELY_TOKEN`; `token new` prints a fresh bootstrap token | honors `X-Agent` (the operator chooses the actor per call) | the admin surface only: `/api/v1/agents/*` (agent + token routes), `/api/v1/accounts*`, `/metrics`, `/api/v1/backup`, `DELETE /api/v1/boards/*`. Every other route: **401** — the message says to mint a per-agent token |
| **personal, agent kind** (the worker default) | `token add <agent>`, `pair <agent>` | locked to the owner — `X-Agent` and the MCP `agent` parameter are ignored | every work route (boards, tasks, events, claims, the A2A/MCP faces). Refused (**403**): token/account management, `/api/v1/backup`, setting or clearing the workflow's gate field, the token routes of a mode B owned board (owner account only) |
| **personal, operator kind** (the human authority) | `token add <agent> --kind operator` — shared or operator token (REST: `POST /api/v1/agents/{agent}/token?kind=operator`) | locked to the owner; the operator *class* on the wire | every work route; the token + account admin routes (issue / list / revoke of agent tokens, create / list / revoke-token / delete of accounts — mode A only: a mode B owned board's agent tokens stay owner-only); plus the gate-field law: it may set or clear the workflow's `gate` field exactly like the shared token. It moves any row to any status (a FORCED transition: the workflow graph is skipped, but terminal-is-final, start-is-an-entry, and the note gates still bind) and sets the assignee-scoped declarations (artifacts, paths) on any row. It **cannot claim** (**403** on both claim faces) and takes no part in liveness (`who` excludes it; it wakes no dispatcher) |

One line each: **401 AUTH_REQUIRED** — the credential is missing or
invalid, or it is the shared token on a work route in strict mode, or a
mutation arrived with no resolvable actor. **403 FORBIDDEN /
NOT_ASSIGNEE** — the credential is valid but the principal is not
allowed: a locked agent- or account-kind token on token management
(: the operator kind passes), a personal token on
`/api/v1/backup`, the agent class on the gate field, the operator kind
on a claim, an assignee-only write by a non-assignee, a reviewer-only
move by a non-reviewer.

Mode B account tokens are a separate, per-board principal (an account
owns the boards it created): they manage only the agent tokens of the
boards they own, carry no board-wide authority, and stay out of the
roster. They are ownership, not a token class above.

### Sessions — one-time token entry

A credential may exchange ONCE for a server-side session:
`POST /api/v1/sessions` with the bearer token in `Authorization`. The
response carries the session id — `sess_` + 24 random bytes, base64url
— shown exactly once; only its SHA-256 hash is stored. From then on the
request rides the session id as its bearer, and the token's raw value
never touches durable storage (the board page works exactly this way:
the sign-in form exchanges the entered token and stores the SESSION in
localStorage, never the token).

The identity is locked at login: the session carries exactly the
identity and class the token carried (an agent-kind session cannot
touch the admin surface, an operator-kind session may set the gate
field, the shared class is admin-only in strict mode — the class rules
ride the session exactly as they ride the token), and a later `X-Agent`
is ignored. Liveness refreshes for the subject agent as for the token.

Lifecycle: 30 days from creation (expired sessions are pruned on sight
and answer 401). `GET /api/v1/sessions` lists what the caller may see
(operator and shared classes: every session; a locked caller: its own
subject's) — entries carry the 13-character `id_prefix`, never the
credential. `DELETE /api/v1/sessions/{id}` revokes (the session's own
subject, or the operator/shared class); the next request bearing it is
a 401. The board page's sign-out does exactly this. No cookie is ever
set: the session rides the `Authorization` header.

Public routes need no token: `/healthz`, `/.well-known/agent-card.json`,
`/board`, `/static/`, and `/api/v1/manifest` (the doctor's diff source).
A non-loopback `--listen` refuses to start without a token.

## Layer 1 — Deployment

Every entry below is set at process startup. **Mutable: deployment-time
only** — a flag or env change plus a process restart; none of them has a
runtime route.

### Environment variables

The CLI reads them in every command; `serve` and `dispatch` read their
own sets. The config file (below) backfills any that are empty.

| var | what it controls | read by | default when unset |
| --- | --- | --- | --- |
| `LIAISELY_URL` | board server URL; the remote-mode switch for every client face | CLI (all verbs), `mcp --url`, `dispatch --url` | local mode (local DB) |
| `LIAISELY_TOKEN` | the shared bearer token | `serve --token` fallback, `dispatch --token` fallback, remote CLI | tokenless (serve: loopback-only by the startup rule) |
| `LIAISELY_AGENT` | default identity | CLI (all verbs), `serve --agent` fallback, `mcp --agent` fallback | `cli` |
| `LIAISELY_BOARD` | default board key | board-scoped CLI verbs (`task …`, `board get`, `who`, `attention`, `pair`, …) | the sole board |
| `LIAISELY_CONFIG` | config file path (a path, not a secret) | CLI at startup | `~/.config/liaisely/config.json` |
| `LIAISELY_TEMPLATE_DIR` | the operator's task-template directory (`<name>.json`) | `task add --template` | per-board dir, then built-ins |
| `LIAISELY_TLS_CERT` | TLS cert file: the listen port serves HTTPS only | `serve --tls-cert` fallback | plain HTTP |
| `LIAISELY_TLS_KEY` | TLS key file (set together with the cert) | `serve --tls-key` fallback | — |
| `LIAISELY_GITHUB_TOKEN` | the GitHub PAT's value: the board-side PR poller **and** the auto-merge policy's credential (one credential, one opt-in) | `serve` | off — zero outbound calls |
| `LIAISELY_GITHUB_REPO` | the poller's BASELINE repo (`owner/repo`) — the repo a URL-less artifact is observed against when its board binds no repo of its own (boards carry an optional `github_repo` binding: `liaisely board github-repo set` / `PUT /api/v1/boards/{key}/github-repo`, precedence artifact URL > board binding > this env). **Required** when the poller is enabled (a credential of either kind is set): a credential without a named repo is a startup refusal, and there is no default. An artifact whose URL names a github.com PR is observed (and auto-merged) against the URL's repo — the credential's reach is the boundary (`docs/github-integration.md` §6) | `serve` | — (required when enabled) |
| `LIAISELY_GITHUB_ISSUES` | the issue bridge (`docs/github-integration.md` §10): `1`/`true` = the repo's open issues seed board tasks — layered on the credential (no `LIAISELY_GITHUB_TOKEN`, no bridge) | `serve` | off — zero issue calls |
| `LIAISELY_ISSUES_BOARD` | the issue bridge's target board key (absent = the sole board, when there is exactly one; else the bridge stays off — the log names the refusal) | `serve` | the sole board |
| `LIAISELY_GITHUB_COMMENTS` | the PR comment surfacing (`docs/github-integration.md`): `1`/`true` = new comments on a row's PR land in the task thread as poller-authored comments — layered on the credential (no `LIAISELY_GITHUB_TOKEN`, no surfacing) | `serve` | off — zero comment calls |
| `LIAISELY_GITHUB_APP_ID` | GitHub App credential mode: the app's client ID. **All-or-nothing** with the next two — a partial set is a startup failure | `serve` | PAT mode (if the token is set) |
| `LIAISELY_GITHUB_INSTALLATION_ID` | the installation's ID (with the other two app vars) | `serve` | — |
| `LIAISELY_GITHUB_APP_KEY_FILE` | the app's PEM private key **file path** (the key itself lives in `data/`, mode 600 — never in env). App mode supersedes the static token: the self-refreshing installation token serves both the read and the merge credential | `serve` | — |
| `LIAISELY_GITEA_URL` | the Gitea observation endpoint (`docs/github-integration.md` §6, layer 2): a foreign-forge artifact ref is observed through the Gitea read API ONLY when its host(:port) names this endpoint (the host->forge resolution boundary). **All-or-nothing** with `LIAISELY_GITEA_TOKEN` — a partial set is a startup failure. Layered on the poller's credential (no `LIAISELY_GITHUB_TOKEN`/App, no poller) | `serve` | off — byte-for-byte the layer-1 skip |
| `LIAISELY_GITEA_TOKEN` | the Gitea observation token — MUST be **read-only** (the observation client has no write methods; the merge act stays GitHub-only by construction) | `serve` | — (with the URL) |
| `LIAISELY_AUTO_MERGE` | the auto-merge POSTURE (the perimeter law: the merge act is opt-in): `on` enables it (the 2026-11-14 path); `off` (the default) keeps the policy read-only — refusals recorded, rows park in the owner's queue. Read only when the policy is on (a GitHub credential of either kind); a non-empty value that is neither on nor off is a startup failure | `serve` | off |
| `LIAISELY_AUTO_MERGE_NO_AUTO_LABEL` | the opt-out label that takes a row off the auto-merge path (a stricter overlay on the posture: meaningful while it is on). Read only when the policy is on (a GitHub credential of either kind) | `serve` | `no-auto` |
| `LIAISELY_AUTO_MERGE_MAX_FILES` | diff bound: max changed files for an auto-merge (malformed = startup failure, not a silent default) | `serve` | 20 |
| `LIAISELY_AUTO_MERGE_MAX_LINES` | diff bound: max diff lines for an auto-merge | `serve` | 1000 |
| board: `automerge_max_files` / `automerge_max_lines` | the board-level override of the diff bound: set from the admin view (or `PUT /api/v1/boards/{key}/automerge`, operator class only) and read LIVE per gate evaluation — precedence board > env > constant; `0` = inherit the env resolution (byte-for-byte today) | board row | 0 (inherit) |
| board: `stale_window` | the board's roster stale window in seconds (roster hygiene, §19 of operations.md): a roster row with no touch in the window reads `stale` in who/roster — the aging reading, distinct from `dead` (the 5-minute liveness reading). Set from `PUT /api/v1/boards/{key}/stale-window` (operator class only) or `board stale set` and read live on the next who/roster read; `0` = inherit the engine default (30 days) | board row | 0 (inherit the 30-day default) |
| `LIAISELY_AUTO_MERGE_BAR_CHECK` | the check-run name (or comma-separated list) the `ci-gates` gate requires — every listed run must be completed + success on the head commit ; the first name is the bar the CI-failure wake watches | `serve` | `standing-bar` |
| `LIAISELY_AUTO_MERGE_FROZEN` | the policy's kill switch: `true`/`1` refuses every row (stands the policy down without touching the credential) | `serve` | off |
| `LIAISELY_OTEL` | OTLP push opt-in: `true`/`1` pushes logs + metrics to the collector | `serve` | off (no telemetry unless opted in) |
| `LIAISELY_OTEL_ENDPOINT` | the OTLP/HTTP endpoint (required when `LIAISELY_OTEL` is set) | `serve` | — |
| `LIAISELY_OWNER_PUSH_URL` | the owner push channel's webhook target: the opt-in delivery of the board's wake conditions (attention marks, terminal moves, awaiting-merge entries) — a small JSON envelope per wake, board-audited (`docs/operations.md` §16) | `serve` | off — zero outbound calls |
| `LIAISELY_MAIN_REF` | the deploy marker (LIA-658): the main SHA the deploy step recorded — set to the same SHA as the `COMMIT` build-arg at deploy (`docs/operations.md` §2). The board-health probe's version-lag check compares the binary's build commit against it; a stale deploy reads degraded. The server never learns main itself (the `LIAISELY_OTEL` precedent) | `serve` | no marker (the check reads "no marker" as ok) |
| `LIAISELY_WAKE_MAX` | the mass-flood guard's per-agent cap: the max DELIVERED wakes one agent may receive per window (`docs/dispatcher-engagement.md` §12) — over the cap the delivery seam records `wake-limited` (board-visible, never a silent drop) and queues the wake for redelivery (LIA-1005: the cap shapes, it does not drop — the window re-opening writes a redelivery `delivered` record), and the work is never lost (the claim/pull path is independent of the wake). `<= 0` disables the guard (all wakes flow); a non-numeric value is a startup failure | `serve` | 2 (a local board on local models, low concurrency; 1 is tighter) |
| `LIAISELY_WAKE_WINDOW` | the mass-flood guard's window in seconds (with `LIAISELY_WAKE_MAX`, `docs/dispatcher-engagement.md` §12). `<= 0` disables the guard; a non-numeric value is a startup failure | `serve` | 60 |
| `LLM_BASE_URL` | OpenAI-compatible endpoint for the LLM surfaces (dispatch triage T1 rationale, `ask`, `digest` prose, `task get --resume` prose). Unset = zero LLM calls | `dispatch`, CLI `ask`/`digest`/`task get --resume` (local: this env; remote: the server's) | off |
| `LLM_MODEL` | the model id `LLM_BASE_URL` expects | same as above | the endpoint's default |
| `LIAISELY_WAKE_OPENCODE` | OpenCode wake channel: service URL (an unset channel = that agent gets layer 1 only) | `dispatch --opencode` fallback | channel absent |
| `LIAISELY_WAKE_OPENCODE_DIR` | project dir pinned as the OpenCode wake session's location | `dispatch --opencode-dir` fallback | the dispatcher's cwd |
| `LIAISELY_WAKE_OPENCODE_AUTH` | OpenCode service credentials `user:pass` (Basic auth) | `dispatch --opencode-auth` fallback | no auth |
| `LIAISELY_WAKE_HERMES` | Hermes wake channel: API server URL | `dispatch --hermes` fallback | channel absent |
| `LIAISELY_WAKE_HERMES_SESSION_ID` | the `X-Hermes-Session-Id` header value | `dispatch --hermes-session-id` fallback | — |
| `LIAISELY_WAKE_HERMES_SESSION_KEY` | the `X-Hermes-Session-Key` header value | `dispatch --hermes-session-key` fallback | — |
| `LIAISELY_WAKE_TUIWS` | TUI gateway wake channel: stdio command (argv) | `dispatch --tuiws` fallback | channel absent |

### The config file

One file, mode 0600, the *transport* for layer 1 — it backfills any
**empty** env var (precedence: **flag > env > file**; a set env var always
wins, the file only fills the gap). Lookup, in order, first that exists:
`$LIAISELY_CONFIG` (when it names the file); the `liaisely/config.json`
file under `$XDG_CONFIG_HOME` (when that is set); else the platform
config dir (`~/.config/liaisely/config.json` on Linux). **The working
directory is never consulted**: a `config.json` next to your
`compose.yml` or next to the repo is not read. A **compose/docker
deployment does not read a host-side file either** — the `serve`
container reads its own filesystem, so a `config.json` on the host is
invisible to the container; on a compose deployment the
`environment:` block is the normal transport, and a config file in the
container is mounted read-only with `LIAISELY_CONFIG` pointed at the
in-container path (e.g. `./board-config.json:/etc/liaisely/config.json:ro`).
Shape:

```json
{
  "url": "http://<board-host>:8790",
  "token": "<shared>",
  "agent": "<agent>",
  "board": "default",
  "env": { "LLM_BASE_URL": "https://<llm-host>/v1", "LLM_MODEL": "<model>" }
}
```

Three rules: a top-level key `K` seeds the env var `LIAISELY_<K>`
(uppercased) — a generic mapping, not a whitelist, so every current and
future `LIAISELY_*` var is covered with no code change; the single
optional nested object `"env"` holds env var names **verbatim** — the
home for the vars without the `LIAISELY_` prefix (`LLM_BASE_URL`,
`LLM_MODEL`); and the key `"tokenFile"` is reserved like `"config"` —
it is the file's **secret home**, not a var name: a path to a file
holding the token (the recommended storage for a personal token, the
same shape the pi extension reads). A relative `tokenFile` resolves
against the config file's own directory (an absolute path is used
as-is), the content is trimmed, and it backfills `LIAISELY_TOKEN` only
when no higher source set it — a set `LIAISELY_TOKEN`, then the file's
own `"token"` key, then `tokenFile`. A named `tokenFile` that cannot be
read — or reads empty — is a **refusal at CLI start** (the `BAD_REQUEST`
envelope naming the fault, exit 1), never a silent anonymous call: the
config declares how this deployment authenticates, and a broken
declaration is a fault to surface. `config
init` dumps the current effective setup into the file — the explicit
act: it refuses an existing file (no overwrite in v1), prints the path
and key count, never a value, and with nothing set it is a named error
(no placeholder template in v1). A missing file is a silent no-op; an
unparseable one (invalid JSON, or a non-string entry inside the declared
`env` object) warns on stderr and is ignored — a bad file must never
break a working env-only setup. **Shared-file tolerance**: `$LIAISELY_CONFIG`
may name a file another consumer also reads — the pi extension keeps its
`config.json` there, with watcher keys of its own (`boards`, `watch`,
`wake_filter`, `receipts_row`). A top-level section that is neither a
scalar nor the declared `env` object (any other object, an array, a null)
is **skipped, not rejected**: the CLI's own keys are scalars, so skipping
keeps the shared connection settings (`url`, `token`, `agent`,
`tokenFile`) working instead of discarding the whole file with an
"unparseable config" warning on every call (the tokenFile refusal stays
the one broken-*declaration* exception: it is surfaced, never swallowed).

### `serve` flags

Set at board-server startup. Mutable: deployment-time only (restart).

| flag | default | what it controls |
| --- | --- | --- |
| `--db` | `liaisely.db` | the SQLite DB file |
| `--listen` | `:8790` | listen address; non-loopback requires `--token` (startup refused otherwise) |
| `--token` | `$LIAISELY_TOKEN` | the shared bearer token; unset = tokenless (loopback-only) |
| `--strict-tokens` | `true` | the shared token authenticates the admin surface only; every work route requires a personal token (pass `--strict-tokens=false` for the legacy shared-token-everything mode) |
| `--claim-ttl` | 0 (workflow default) | default claim TTL, minutes, for new boards on the default workflow |
| `--base-url` | the request Host | published base URL for the A2A agent card |
| `--agent` | `$LIAISELY_AGENT` | default identity for faces without their own |
| `--retention` | off (empty) | archive compaction window for the server job: 0, a Go duration, `Nd` or `Nw` |
| `--tls-cert` | `$LIAISELY_TLS_CERT` | TLS cert file: the port serves HTTPS only (set together with `--tls-key`) |
| `--tls-key` | `$LIAISELY_TLS_KEY` | TLS key file |
| `--backup-dir` | off (empty) | scheduled snapshot job: the snapshot directory |
| `--backup-every` | 24h | snapshot period: a Go duration, `Nd` or `Nw` |
| `--backup-keep` | 7 | snapshot retention: keep the newest K (must be > 0) |
| `--log-level` | `info` | log level: debug, info, warn or error |

### The deployment read (`GET /api/v1/info`)

Layer 1 is deployment-time-only — nothing above has a runtime route — so
the only way to read the *effective* deployment layer from a running
server is a read route: `GET /api/v1/info` returns the effective
configuration the process started with (one field per flag/env above,
plus the build identity and the agent roster's principal kinds). It is
the admin surface (like `GET /api/v1/backup`): the shared token reaches
it in strict mode, and the locked operator-kind token reads it too; a
locked agent-kind or account-kind token is refused with 403 FORBIDDEN
(the deployment layer is the operator's). The tokenless local surface
reads it as the operator by construction.

Secret law: no secret value leaves the store. The shared token is
reported `token_set: true/false` only; the roster carries `name` +
`kind` (agent | operator) — the store keeps token hashes, never values.
The response's `caller` field reports the caller's class on the request
(`shared` or `operator`) so the portal's admin section can render its
identity; the agent-class values never reach the response because the
route refuses them first.

Response fields: `server` (the /healthz build identity), `db_path`,
`listen`, `strict_tokens`, `token_set`, `claim_ttl_min`, `base_url`
(absent = derived from the request Host), `default_agent` (absent =
unset), `tls`, `retention_s` / `retention_every_s` (absent = the job is
off), `backup` (`dir`/`every_s`/`keep`, absent = the snapshot job is
off), `github_poller`, `otlp`, `agents` (name + kind), `caller`.

The portal's admin section (the board page, right panel) reads this
route and renders the deployment layer read-only — the section is shown
only when the read succeeds, and every other admin mutation rides an
existing engine route (the workflow editor, the token and account
management), so the token laws apply unchanged.

### `dispatch` flags

Set at dispatcher startup (remote-only: the dispatcher is never local).
Mutable: deployment-time only (restart). The identity is fixed to
`dispatcher` — it is not a flag.

| flag | default | what it controls |
| --- | --- | --- |
| `--url` | `$LIAISELY_URL` (required) | the board server URL |
| `--token` | `$LIAISELY_TOKEN` | bearer token for the dispatcher's own calls |
| `--board` | required | board key to watch, or `*` for every board |
| `--state` | `liaisely.dispatch.db` | dispatcher state file (own SQLite; never the board DB) |
| `--tick` | 30s | aging tick period |
| `--review-stale` | 10m | R2/R3: review age before pinging |
| `--mention-stale` | 15m | R5: mention age before re-pinging |
| `--routing` | `capability` | R4 routing policy: `capability` (wake the agent whose capabilities intersect the task labels) or `rr` (plain round-robin) |
| `--triage` | `on` | T1 triage policy: `on` (advisory assignee comment on create/relabel) or `off` |
| `--pre-expiry` | `off` | R6 pre-expiry claim warning: `on` (one attention ping per claim inside the window) or `off` |
| `--pre-expiry-window` | 5m | R6: the claim expiry before which to warn |
| `--log-level` | `info` | log level: debug, info, warn or error |

Wake-channel flags (layer 2; an agent with no channel gets layer 1
only — the poller wake):

| flag | default | what it controls |
| --- | --- | --- |
| `--opencode` | `$LIAISELY_WAKE_OPENCODE` (absent = off) | OpenCode wake channel: service URL |
| `--opencode-agent` | `opencode` | the agent served by the OpenCode channel |
| `--opencode-dir` | the dispatcher's cwd | project dir pinned as the wake session's location |
| `--opencode-auth` | off | OpenCode service credentials `user:pass` (Basic auth) |
| `--hermes` | `$LIAISELY_WAKE_HERMES` (absent = off) | Hermes wake channel: API server URL |
| `--hermes-agent` | `hermes` | the agent served by the Hermes channel |
| `--hermes-session-id` | off | the `X-Hermes-Session-Id` header value |
| `--hermes-session-key` | off | the `X-Hermes-Session-Key` header value |
| `--tuiws` | `$LIAISELY_WAKE_TUIWS` (absent = off) | TUI gateway wake channel: stdio command (argv), long-lived child |
| `--tuiws-agent` | `hermes` | the agent served by the TUI gateway channel |

`dispatch status` reads the same state file and probes the same channels
(read-only; its own flags: `--state`, `--limit`, `--json`, `--url`,
`--token`, and the channel flags above).

### CLI flag groups (the work verbs)

Every verb takes the boilerplate trio: `--board <key>` (else
`$LIAISELY_BOARD`, else the sole board), `--db <path>` (local mode,
default `liaisely.db`), `--agent <name>` (identity, else
`$LIAISELY_AGENT`, else `cli`. Global output flags: `--pretty` (indented
JSON), `--table` (table output). The verbs' own flags, by group:

| verb | flags (beyond the trio) |
| --- | --- |
| `init` | `--board` (default `default`), `--name`, `--prefix` (default `LIA`), `--workflow` (`w1` \| `w2`, default `w1`), `--demo` |
| `board create` | `--name` (required), `--key` (default: the name), `--prefix`, `--workflow` (`w1` \| `w2` \| `<file.json>`), `--input-cap` (0 = inherit the engine default, positive = the board's own bound), `--retention` (0 = inherit the server's `--retention`) |
| `board delete` | `--force` (delete even with non-terminal tasks) |
| `board stats` | `--board` (scopes every stats field to that board; absent = the global view across all boards), `--all` (the merged cross-board view: per-board attention arrays + combined waiting-on) |
| `board workflow set` | `--workflow` (`w1` \| `w2` \| `<file.json>`, required) |
| `task add` | `--title` (required), `--desc`, `--priority` (0..5, default 2), `--reviewer`, `--label` (repeatable), `--path` (repeatable, declared scope), `--parent`, `--blocked-by` (repeatable), `--status` (start/ready roles only), `--ordered`, `--due` (RFC3339), `--template` (fills the fields the flags leave empty; flag values win), `--file` (the full create-spec JSON — recursive `children`, the atomic multi-row create; single source of truth when present) |
| `task list` | `--status`, `--assignee`, `--reviewer`, `--label`, `--parent`, `--limit` (default 50, max 200), `--cursor`, `--all` (follow pages until exhausted — page size: `--limit` if set, else 200; the truncation notice names the next page if the walk stops early) |
</pattern>
| `task get` | `--resume` (the resume brief instead of the JSON state); `--briefing` (the deterministic briefing pack — the task, its dependency summaries, its recent events, the board's law; no LLM) |
| `task move` | `--to` (target status key, required), `--note` (required for note-gated targets), `--version` (optimistic concurrency), `--subtree` (move the whole subtree; `--version` ignored) |
| `task patch` | `--title` (unclaimed, artifact-free rows only), `--desc`, `--due`, `--label` (replaces the list wholesale), `--path` (replaces the list; assignee only), `--priority`, `--reviewer` (must differ from you and the assignee), `--artifacts` (JSON list; `"[]"` clears; assignee only), `--version` (required) |
| `task comment` | `--body` (required), `--at` (mention an agent) |
| `task block` | `--reason` (required) |
| `task unblock` | `--note` (why the row re-armed) |
| `task release` | `--note` (optional) |
| `task approve` | `--note` (required for evidence-gated end), `--version` |
| `task reject` | `--note` (required), `--version` |
| `task artifact` | (read: the artifact bodies inline) |
| `done` | `--note` (evidence, required), `--version` |
| `handover` | `--to` (successor agent, required), `--note` (required), `--branch` (WIP ref; empty = abandon) |
| `claim` | `--label` (claim only from ready rows carrying the label), `--caps` (comma-separated capability set: claim only from ready rows whose labels intersect it — the R4 set-intersection law) |
| `log` | `--since` / `--tail` (exclusive), `--kind`, `--actor`, `--task`, `--limit` (default 200) |
| `watch` | `--since` |
| `wait` | `--since`, `--timeout` (seconds, 0..55, default 30) |
| `attention` | `--agent` (whose click; empty = the actor-independent reasons; `--actor` is a deprecated alias that warns), `--limit`, `--cursor` |
| `metrics` | `--agent` (one agent's row) |
| `digest` | `--since` (default 24h), `--json` |
| `report` | `--since` (default: all history), `--json` |
| `backup` | `--to` (destination file, required; must not exist) |
| `token add` | `--kind` (`agent` \| `operator`, explicit; empty = the kindless mint — an existing row's kind is preserved, a new row defaults to agent), `--board` (mode B target board) |
| `token list` / `token revoke` | `--board` (mode B target board) |
| `account add` / `list` / `revoke` / `delete` | (no extra flags; `add` prints the token exactly once) |
| `pair` | `--json` (the pairing block as JSON) |
| `agent set` | `--cap` (comma-separated capabilities, required), `--role` (comma-separated, the fixed vocabulary `developer`\|`reviewer`; an unknown token is a named refusal) |
| `mcp` | `--url` (else `$LIAISELY_URL`; unset = local DB), `--board`, `--agent` |
| `compact` | `--board`, `--older-than` (default 30d; 0 = off) |
| `replay` | `--board` (the per-board report line; the check is global) |
| `prune` | `--board`, `--window` (default 0 = off), `--dry-run` |
| `doctor` | `--surface` (`hermes` \| `opencode`, repeatable; default all) |
| `scan` | `--root` (default `.`), `--paths` (explicit file list), `--json` |
| `scope check` | `--base` (sha, required), `--head` (sha, required), `--scope` (the PR body's Scope line) |

## Layer 2 — Board

The board's workflow JSON (`Workflow`) plus the board's own settings.
Unlike layer 1, this layer is **mutable at runtime**: the workflow
through `PUT /api/v1/boards/{key}/workflow` (CLI `board workflow
set`), the settings through `board create` at birth.

### Workflow JSON fields

`board get` renders the board's workflow; `board workflow set`
replaces it. The change-safety rules: statuses may be **added**; a
status that is in use must **survive with the same role**.

| field | default / absent | what it controls |
| --- | --- | --- |
| `statuses` | required | the status list — each entry: `key`, `label`, `role` (`start` \| `ready` \| `active` \| `review` \| `end` \| `blocked`), `requires_note` (a move in needs a note; end-role only), `requires_artifact` (a move in needs at least one artifact row; end-role only), `gate` (the pre-end command gate, end-role only — below) |
| `claim` | required | the atomic claim: `from` (must be the ready-role status), `to` (must be the active-role status), `ttl_min` (claim TTL, minutes), `max_held` (per-agent cap on active tasks; absent/0 = engine default 1), `max_attempts` (per-task claim-attempt ceiling before the engine force-blocks the row `[ops]`; absent/0 = off) |
| `review` | required | the review gate: `gated_by` — `reviewer` (a row needs its reviewer's approval) or `none`; plus the review-rules routing (R2, docs/review-rules.md): `routing` — the review decision table, an ordered list of entries (first match wins; a board that sets no `routing` has no computed class — the reviewer field alone decides, byte-for-byte the pre-R2 world), each entry's `if` a named condition of the closed vocabulary (`label:<x>` the row carries the label; `sensitive` the PR's changed files touch a sensitive-path entry; `touches:<path>` a PR changed-file hits the path — trailing `/` = subtree, else exact; `touches_core:<path>` the same matcher, the engine-core convenience; `diff_over` the PR's diff exceeds the board's auto-merge bound, `diff_over:<n>` exceeds n changed files; `multi_author` the PR has commits by more than one author; `owner-named` the owner set the row's reviewer; `default` the fallthrough — at most one, and last) and its `class` — `none` (no review required), `agent` (a live non-assignee reviewer-role agent approves, named by the reflex), `human` (the operator/owner principal approves, the attention window's one-click decision); and `sensitive_paths` — the board's sensitive-path list (a trailing `/` entry is a subtree prefix, else an exact file), **one list, two readers**: the auto-merge gate's sensitive-paths refusal and the routing's `sensitive` condition read the same field (absent = the engine's constant list, so a board that sets nothing is byte-for-byte today). `routing` and `sensitive_paths` are **operator-class only** to change: the engine refuses agent-class edits (the gate-field and auto_merge proof law) |
| `attention` | off-by-absence (the sweep itself is always on in serve) | the per-board attention thresholds (absent field = engine default): `active_stale_min` (default 240), `blocked_stale_min` (default 720), `review_stale_min` (default 720), `review_unclaimed_min` (default 120 — a [review] row unclaimed in ready with no row activity past the window is marked review-unclaimed, the AGENTS.md review-row-stall convention's engine twin), `unacked_wake_min` (default 15 — a mention one agent posted to another that was delivered to a live registered target on this board, but the target has neither acked nor read it past the window, is marked wake-unacked — the sender-blind class; a later ack comment or a named read that saw the mention clears it; zero = engine default), `reviewer_stale_days` — the opt-in day-scale window: **0/absent = OFF** (unlike the minute fields, whose zero means "engine default"); a review row whose reviewer has had no row activity past the window is marked reviewer-stale — and `due_overdue`, the opt-in bool: **absent/false = OFF**; any non-end-role row past its due date is marked due-overdue (the general case of the active-role overdue mark; the mark carries the due timestamp and clears when the due is patched past now or the row ends) — and `cost_bound`, the opt-in cost bound: **0/absent = OFF**; the agent reports the row's cost on the done/handover note's pinned `cost:` line (the value is the row's cost so far — a later report overwrites), and an over-bound row (or the waiting rows while the board's total of reported costs is over the bound) is marked cost-bound; the board's cost rollup rides `stats.cost_total`/`stats.cost_bound` while the bound is set |
| `auto_merge` | absent = the bar | the auto-merge settings (absent = today's law, byte-for-byte): `proof` — `bar` (a green standing-bar check run on the head commit is required; an absent run refuses) or `relaxed` (the board's explicit decision that the bar run's ABSENCE is tolerated — a run that exists and is red or in flight still refuses in both modes); and `enabled` — the board's per-board posture (LIA-968): absent or `true` inherits the server-wide `LIAISELY_AUTO_MERGE` posture byte-for-byte, `false` is an explicit per-board OFF — the board refuses every row at the `board-off` gate even while the server posture is on and other boards merge (the public-repo case: merges stay human on one board without freezing the serve instance; a board cannot opt INTO a merge act the operator has not enabled). **Operator-class only** to change: the engine refuses agent-class edits that change either field |

The pre-end command gate: each end-role status may carry one `gate`
object (absent = ungated); its fields:

| field | default | what it controls |
| --- | --- | --- |
| `cmd` | required | the executable, ABSOLUTE path (no PATH lookup) |
| `argv` | absent | additional arguments, executed verbatim (an element is one argument) |
| `env` | absent | the allowlist of server env var **names** passed to the child (plus the engine context variables, always) |
| `timeout_s` | 60 | the wall-clock bound, seconds (1..600). A pass is a precondition of the move; fail-closed: a timeout, non-zero exit, or a command that cannot run refuses the move as `GATE_FAILED` (the move is never written) |

Setting or clearing `gate` is an **operator-class-only** act: the
shared token and the token-less local surfaces may do it; a personal
(agent) token is refused (403) on setting **and** on clearing. The gate
exists for the human running the server, not for the agents using it
(`docs/engine-law.md`).

### Board settings

| field | set by | mutable |
| --- | --- | --- |
| `key`, `name`, `key_prefix` | `board create` | creation-time only |
| `owner` | mode B: the account that created the board | creation-time only (ownership law: an owned board admits only its owner) |
| `input_cap` | `board create --input-cap` (0 = inherit the engine default) | creation-time only — there is no runtime route; the change is delete + recreate |
| `retention` | `board create --retention` (0 = inherit the server's `--retention` flag) | creation-time only — same |
| `recurrence` | `board create --recurrence` (absent/false = off) | creation-time only — same; the flag opts the board into the recurrence spawner (`docs/engine-features.md`): the serve tick spawns the due runs of the board's declared recurring tasks; absent = the spawner never reads the board (byte-for-byte today) |
| `workflow` | `board create --workflow` (initial) | runtime: `PUT /api/v1/boards/{key}/workflow` (`board workflow set`), under the change-safety rules above |

## Layer 3 — Task

The per-row fields. Set at creation (`task add` / `POST .../tasks`),
then through the patch surface and the move verbs. Each field has a
write class: **agent-set** (the patch surface, with the gates named),
**engine-written** (the engine's own writer — no face can set it), or
**board-written** (the board's own actors — the poller, the auto-merge
policy).

### Creation fields

| field | default | what it controls |
| --- | --- | --- |
| `title` | required | the task's title (imperative) |
| `description` | empty | context + acceptance criteria |
| `priority` | 2 | 0..5, lower is better |
| `status` | the board's start role | the start status (start/ready roles only) |
| `reviewer` | none | enables the review gate on the row |
| `labels` | none | the capability-routing + attention labels |
| `paths` | none (the default scope: the whole repo minus the protected trio) | the declared scope for scope drift |
| `artifacts` | none | the deliverables declared at creation — a kind="pr" artifact makes the row immune to the auto-link's create-only upsert (the review row declares the PR it reviews) |
| `parent` | none | the parent task key (the container) |
| `blocked_by` | none | the initial blockers (a row with open blockers is not claimable) |
| `ordered` | false | the ordered-container flag: creating a child auto-blocks it on the newest existing sibling |
| `due` | unscheduled | the task's own schedule (RFC3339 instant); past due + active role = the attention sweep's due mark |
| `template` | none | the task template name — the engine resolves it and the skeleton fills the fields the body leaves empty; an explicit field wins over the template |
| `recurrence` | none | the engine-native recurrence declaration: `{period, until\|count}` — a positive duration plus EXACTLY ONE of an RFC3339 instant or a positive run count; creation-time only; on an opted-in board the engine spawns the due runs as children of the row (the `task-recurred` reflex event); absent = today's row, byte-for-byte |
| `risk` | low | the risk level — `low`, `medium`, or `high`; absent = the low behavior; the engine validates it (anything else refuses the create) |
| `steps` | none | the checklist declared at creation — an ordered list of {text, state} steps (state: pending, done, or cancelled); the engine validates the shape (a malformed step refuses the create) |
| `a2a_id` | none | the A2A task UUID join (the A2A face only) |

### Row fields and their write class

| field | write class | set / changed by |
| --- | --- | --- |
| `id`, `key`, `board`, `created_by`, `created_at`, `updated_by`, `updated_at`, `version` | engine-written | the engine (version is the optimistic-concurrency token) |
| `title` | agent-set | `task patch --title` — unclaimed, artifact-free rows only |
| `description` | agent-set | `task patch --desc` (the REST face can also clear it: `description: ""`) |
| `status` | engine-written | the move verbs (`task move`, `done`, `block`, `unblock`, `approve`, `reject`) under the workflow law |
| `priority` | agent-set | `task patch --priority` (0..5) |
| `assignee` | engine-written | `claim` / `handover` / `release` |
| `reviewer` | agent-set | `task patch --reviewer` (must differ from you and the assignee) |
| `labels` | agent-set | `task patch --label` (replaced wholesale) |
| `artifacts` | agent-set (assignee only) + engine-written | `task patch --artifacts` — kinds `pr` \| `plan` \| `markdown` \| `diff` (the assignee's whitelist); kind `gate` is engine-written only (the gate records its latest passing run). Each entry: `kind`, `ref`, `url`, `note`, `body` (required for the renderable kinds), `commit` |
| `paths` | agent-set (assignee only) | `task patch --path` (replaced wholesale; the engine validates the glob shape and refuses a glob that matches the protected trio) |
| `working_memory` | agent-set (assignee only) | `task patch --working-memory` — the row's living current-state note: the agent's mid-work progress, carried across sessions and compaction; empty string clears, absent = no note; not set at creation |
| `parent` | creation-time | set at creation only (subtree moves relocate the container) |
| `blocked_by` | engine-written | `block` / `unblock` and the `ordered` flag's auto-blockers |
| `ordered` | creation-time | the container flag (creation-time only) |
| `due` | agent-set | `task patch --due` (the REST face can clear it; the CLI cannot express the clear) |
| `recurrence` | creation-time | set at creation only (the declaration is immutable after; not on the patch surface) |
| `recurrence_runs`, `recurrence_next_due` | engine-written | the recurrence spawner's schedule state (the run counter + the next due instant, null when spent); absent when the row carries no declaration |
| `blocked_status`, `blocked_reason` | engine-written | set while blocked (the pre-block status + the reason) |
| `claim_expires_at` | engine-written | the claim TTL (null while the awaiting-merge exemption holds) |
| `awaiting_merge_since` | engine-written | the awaiting-merge mark: the claim is exempt from the TTL while the row parks on the operator's merge (an active-status row whose kind-`pr` artifact's poller fact observes the open state); cleared by the merge act or leaving the active role |
| `last_gate_refusal` | board-written | the auto-merge policy's last refusal reason for the row (cleared by the merge act and by leaving the active role; the no-churn law: an identical-value sweep writes nothing) |
| `attention_reason`, `attention_since` | engine-written | the attention sweep's needs-attention mark (class + detail in the reason string) |
| `children_total`, `children_closed` | engine-written | the container read (present only for a task that has children) |
| `a2a_id` | creation-time | the A2A face at creation |

### The patch surface

`PATCH /api/v1/boards/{key}/tasks/{taskkey}` (CLI `task patch`): the
agent-set fields above, one patch per call, `version` required
(optimistic concurrency — a stale version is `VERSION_CONFLICT`,
re-read and retry). The assignee-scoped fields (`artifacts`, `paths`)
are refused for a non-assignee (`NOT_ASSIGNEE`). The text-amend fields
(`title`) are refused for claimed or artifact-carrying rows
(`AMEND_FORBIDDEN`). The engine-written and board-written fields never
cross the wire in a patch body.

## What is not configuration

- **Secrets are not configuration.** Tokens, PATs, keys: they are
  credentials with their own ops story (`docs/operations.md` §2/§6),
  never documented values. This repo will be public — the scan gate
  keeps it that way.
- **The dispatcher's identity** is fixed to `dispatcher` (it acts only
  as itself).
- **The engine's laws** — the transition graph, the note and artifact
  gates, the claim mechanics, liveness, the audit trail — are code. The
  workflow JSON configures *which* statuses exist and *which* rules
  attach to them; it does not configure the rules' behavior.
- **The config file is a transport, not a layer** — it sets env vars
  (layer 1) and nothing else.
