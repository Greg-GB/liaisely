# Operations runbook — the live board

How to bring the live environment back after anything dies, what survives
what, and how to back the board up so "lost" is recoverable.

**What can be set, where, and when:** `docs/configuration.md` is the
canonical reference for every configuration surface (the deployment
env vars and flags used throughout this runbook, the board workflow
JSON, the task fields, and the token classes). This runbook is the ops
story; the configuration doc is the surface inventory.

## 1. What survives, what dies

| to: | survives container restart? | where |
|---|---|---|
| repo (code, docs, openapi, plugin, skill) | yes (on the workspace volume) + pushed to GitHub | `git clone` |
| board data (DB, archives, shared token) | yes, on the workspace volume — **not** in git by design | `data/` |
| serve / dispatcher / MCP processes | **no** — they are processes | restart per §2 |
| `/usr/local/bin/liaisely` binary | maybe stale — rebuild from the repo | §2.1 |
| pre-push hook (`.git/hooks/pre-push`) | **no** — it lives in `.git/`, not the repo | reinstall per §9 |
| `/tmp/*` (serve log, run artifacts) | **no** | regenerate |
| dispatcher state — compose opt-in (`/data/dispatch.db`) | **yes** — on the `liaisely-data` volume; the cursor is not re-seeded on restart, so a restarted dispatcher never double-wakes | the named volume |
| dispatcher state — local recipe (`--state /tmp/…`) | **no** — deleting it is safe: the cursor re-seeds from the current LastSeq at start (pushes get late, nothing is lost) | regenerate |
| per-agent board tokens | **yes — they live in the DB** (schema v3) | `data/liaisely.db` |

Failure ladder: a process death loses nothing. A container restart loses
processes + /tmp only. A fresh workspace loses `data/` — restore per §5.
A fresh clone loses everything except what is in git — which is why §4
(backup) matters.

## 2. Bring-up (after a restart)

**The live deployment (docker/)** — one image, and the live shape runs
one container: the `liaisely` (serve) service, strict tokens on by
default. The compose files also ship a `dispatcher` service
(the attention dispatcher — the push side of the agent loop), but it is
OPT-IN: the dispatcher track was cancelled, so the live deployment runs
serve only. The dispatcher code is a tagged build (`//go:build
dispatch`) — a host-side power mode frozen from the product shape:
the default `go build ./...` never compiles it, and the image is built
with `-tags dispatch` so the opt-in compose service (and a host's
`go build -tags dispatch`) still carries the verb; an untagged binary
refuses `dispatch` with the build instruction. Its suite runs in the
dedicated `dispatcher` CI job (triggered by changes under
`internal/dispatcher/`), not in the standing bar.

**Config in the container** — the `serve` container reads its
configuration from the compose `environment:` block, not from a host-side
`config.json` (its filesystem is its own; a file next to the `compose.yml` is
invisible to it). To carry config in a file inside the container, mount it
read-only and set `LIAISELY_CONFIG` to the in-container path (README
"Config file" for the full lookup law). A host-side (non-container) `serve`
uses the normal `~/.config/liaisely/config.json`.

```bash
# fresh host: build + start the serve service (the live shape)
export LIAISELY_TOKEN=<generated token>
docker compose -f docker/compose.yml up -d liaisely

# opt-in only: the attention dispatcher (NOT part of the live
# deployment — the dispatcher track was cancelled; this starts the
# compose service, the container form of the host-side power mode)
docker compose -f docker/compose.yml up -d dispatcher
```

**Deploy from green main (the one-command path, LIA-658).** The live
serve is a MANUAL deploy: build whatever commit, restart — so a serve
can sit behind main with nothing detecting it (the incident: a serve
two commits behind main served the old event-wait semantics until a
read noticed). The deploy recipe closes that: one block, from a clean
checkout of main — it stamps the binary's build identity AND the
deploy marker from the SAME SHA (the `COMMIT` build-arg stamps what the
binary reports; `LIAISELY_MAIN_REF` is what the board-health probe's
version-lag check compares it against — §18), restarts, and verifies:

```bash
# in a clean checkout of the repo (the board's host or a build host)
git fetch origin main && git checkout origin/main
export SHA=$(git rev-parse --short=12 HEAD)   # the green-main SHA
export LIAISELY_COMMIT=$SHA                  # stamps the binary's identity
export LIAISELY_MAIN_REF=$SHA                # stamps the deploy marker
docker compose -f docker/compose.yml build liaisely
docker compose -f docker/compose.yml up -d liaisely
curl -s http://localhost:8790/healthz        # "version" must == $SHA
```

The verify line is the pass condition: `/healthz`'s `version` equals
the SHA the deploy recorded. A mismatch means the build did not pick
up the stamp (stale image, a dirty checkout) — the board-health
probe now says so on its own (`version-lag` degraded, §18), so a
deploy that skips the verify step is no longer silent.

**First start (opt-in dispatcher)**: when the dispatcher service is
started, it seeds its event cursor against the serve — the first lines
of `docker logs liaisely-dispatcher` are
`dispatch starting …` and `cursor seeded scope=… seq=…`.
If it starts before serve accepts connections, it exits and
`restart: unless-stopped` retries — expected on a cold start
(`depends_on` orders startup only, not readiness). Once seeded, the cursor
lives in `/data/dispatch.db` on the `liaisely-data` volume, so every later
restart picks up where it left off — no re-seed, no double-wake.

**Wake channels** — optional env vars on the `dispatcher` service. The
values are host-specific: keep them in a `.env` file next to the compose
file, never in the repo.

| env var | channel |
|---|---|
| `LIAISELY_WAKE_OPENCODE` | OpenCode service URL (serves agent `opencode`) |
| `LIAISELY_WAKE_OPENCODE_DIR` | project dir the wake session is pinned to |
| `LIAISELY_WAKE_OPENCODE_AUTH` | `user:pass` for the OpenCode service (Basic auth) |
| `LIAISELY_WAKE_HERMES` | Hermes API server URL (serves agent `hermes`) |
| `LIAISELY_WAKE_HERMES_SESSION_ID` | `X-Hermes-Session-Id` header value |
| `LIAISELY_WAKE_HERMES_SESSION_KEY` | `X-Hermes-Session-Key` header value |

Each unset URL = that agent gets **layer 1 only**: the dispatcher still
records the wake and posts its comment on the row, but no push lands
(`no_channel` in the delivery log). The stdio channel (`--tuiws`)
cannot run in the scratch image — it has no shell to spawn
children; a tuiws wake needs a host-process dispatcher on the agent host
(`docs/agent-quickstart.md`). The two HTTP channels above are the
container path.

**Frozen surface.** The wake-channel surface is frozen:
fixes only, no new channels. The dispatcher is host-side power mode
for driving harnesses — outside the product shape
(product-perimeter §3/§4: pull-first; `event_wait` is the universal
wake primitive) — and a new channel is surface where maintenance
concentrates without buying product value. Channel inventory (the
live deployment does NOT run the dispatcher — the track is cancelled;
the compose `dispatcher` service is opt-in; the local recipe is the
host-side form):

| channel | transport | wired | status |
|---|---|---|---|
| `opencode` | HTTP (`--opencode`, `LIAISELY_WAKE_OPENCODE*`) | compose service + local recipe | live (the container path) |
| `hermes` | HTTP (`--hermes`, `LIAISELY_WAKE_HERMES*`) | compose service + local recipe | live (the container path) |
| `tuiws` | stdio child (`--tuiws`, `LIAISELY_WAKE_TUIWS`) | local recipe only (no shell in the scratch image) | documented uses: the operator's live gate |
| `acp` | removed (it was the stdio child, `--acp` / `LIAISELY_WAKE_ACP`) | — | experimental, no live deployment, no documented use: removed under the wake-channel freeze; the freeze rows stay |

**Tunables** (compose defaults in parens): `LIAISELY_DISPATCH_BOARD`
(`liaisely` — one dispatcher per board; multi-board routing
is a separate board row), `LIAISELY_DISPATCH_ROUTING` (`capability`),
`LIAISELY_DISPATCH_TRIAGE` (`off` for the first deployment — the advisory
assignee comment stays off until the loop is proven live; flip on
deliberately).

**Strict tokens + token rotation.** Strict
tokens are ON by default: the shared `LIAISELY_TOKEN`
authenticates only the admin surface (agent/token management, delete
routes); every work route needs a per-agent token. The dispatcher — if
started (opt-in) — must hold its own personal token, and so does every
agent (README, "Pairing an agent").

- **Minting a personal token** (admin surface, shared or operator
  token):
  `liaisely token add <agent>` (or `POST /api/v1/agents/<agent>/token`).
  The token prints exactly once; only its hash is stored in the DB
  (schema v3). A personal token locks its owner's identity — `X-Agent`
  is ignored, and the MCP face's `agent` tool parameter cannot override
  it either.
- **Minting an operator token** (admin surface, shared or operator
  token):
  `liaisely token add --kind operator <name>` (or `POST
  /api/v1/agents/<name>/token?kind=operator`). The human authority token:
  valid on work routes, identity locked (the audit trail carries the
  operator's name, not `X-Agent`), forced moves on any row, never claims,
  in no roster. Rotation and revocation work exactly as for a personal
  token (re-mint replaces, `token revoke <name>` clears).
- **Rotating the shared token**: the shared value lives in `data/token`
  (the `LIAISELY_TOKEN` the serve started with) — it is NOT in the DB.
  Generate a fresh value (`liaisely token new`), replace `data/token`,
  restart the container (`docker compose -f docker/compose.yml up -d
  liaisely`), and point every shared-token client (CLI/MCP, the admin
  surfaces) at the new value. Personal agent tokens are UNCHANGED by a
  rotation — they live in the DB, so paired agents keep working; only
  the operator's shared-token credentials move.
- **Revoking a single agent**: `liaisely token revoke <agent>` (the
  DELETE route) — the agent's token stops working at once; re-mint to
  repair.
- **Legacy mode** (only while unpaired clients still need to work):
  `--strict-tokens=false` restores shared-token-everything, where
  `X-Agent` names the identity per call.

**Verify**:

```bash
# startup line + cursor seed
docker logs liaisely-dispatcher 2>&1 | head -3

# cursor + delivery log — a local read of the state file. The image is
# scratch (no shell), so exec the binary by path:
docker compose -f docker/compose.yml exec -T liaisely-dispatcher \
  /usr/bin/liaisely dispatch status --state /data/dispatch.db
```

The acceptance shape for a live wake: a mention or a PR-fact event lands,
and the delivery log shows it delivered to a live agent.

**Local bring-up (this container)** — the offline recipe; serve listens on
loopback only, and the board reachable from a LAN host is the docker/
deployment (§7):

```bash
cd <repo-checkout>

# 2.1 fresh binary from the pushed code (the installed one may be stale)
go build -o /usr/local/bin/liaisely ./cmd/liaisely

# 2.2 the board server (shared token lives in data/token)
nohup /usr/local/bin/liaisely serve \
  --db data/liaisely.db --listen 127.0.0.1:8790 \
  --token "$(cat data/token)" \
  > /tmp/opencode/liaisely-serve.log 2>&1 &
# TLS (HTTPS-only port): add --tls-cert/--tls-key (or the
# LIAISELY_TLS_* envs) — the deployment recipe is docs/tls-recipe.md

# 2.3 verify (there is no curl in this container — python3 urllib)
python3 -c "import urllib.request; print(urllib.request.urlopen('http://127.0.0.1:8790/healthz').read().decode())"

# 2.4 agent-facing MCP (how the running harness invokes it)
liaisely mcp --url http://127.0.0.1:8790
```

**After an upgrade, running sessions hold a stale catalog snapshot.** An
MCP session caches its tool catalog at handshake; if you replace the
`liaisely` binary under a running session (§2.1 above), that session keeps
using the catalog it fetched at handshake time. `who` now returns
`server` — the server's build identity, the same value as the `version`
in `/healthz`. A running session compares that against the version from
its own handshake (the initialize response, `serverInfo.version`); on a
mismatch the catalog is stale — re-handshake (restart the session) before
acting on any tool schema.

**The dispatcher, local recipe** (host-side power mode — the live
deployment does NOT run the dispatcher (the track is cancelled);
the compose `dispatcher` service above is its container form; remote-only,
own state file — deleting the state file is safe, the cursor re-seeds from
the current LastSeq at start):

```bash
liaisely dispatch --url http://127.0.0.1:8790 --token "$(cat data/token)" \
  --board <board-key> --state /tmp/dispatch.db \
  --routing capability --triage on --tick 30s --log-level info
  # + wake channels: --tuiws "<argv>" --tuiws-agent hermes / --opencode <URL>
```

Flag reference: `liaisely dispatch --help`; the channel
contracts are in `docs/agent-quickstart.md`.

**Observability (opt-in):** `LIAISELY_OTEL=true` +
`LIAISELY_OTEL_ENDPOINT=http://<otlp-host>:4318` (env vars only) pushes the
board's logs + metrics to the LGTM stack
— no sidecar, no new dependency. Off by default: no telemetry and no
external endpoints until the operator opts in.
Push failures never block the board (batches drop and are counted).
Read-back, the ingested metric names, and the dashboard import are in
`docs/observability.md`.

## 3. GitHub poller (opt-in)

The board can watch referenced PRs on its own — the poller
(`docs/github-integration.md` §2): a 60s safety-net sweep over
every task carrying a `kind="pr"` artifact, plus immediate re-checks
when board events land on PR-carrying tasks. Each check reports into the
pr-fact store as `board-poller` (the same law as an agent report: one
event per state transition, error classes row-only), so the R8/R9 wakes
fire exactly as for an agent-reported fact.

**Off by default: unset `LIAISELY_GITHUB_TOKEN` → no goroutine, no
outbound calls.**
When enabled, the poller also REQUIRES `LIAISELY_GITHUB_REPO`
(`owner/repo`): a credential without a named repo is a startup refusal
— there is no default. The named repo is the DEFAULT: an artifact
without a URL is observed against it, while an artifact whose URL names
a github.com PR is observed (and auto-merged) against the URL's repo —
the credential's reach is the boundary (`docs/github-integration.md`
§6).
The board's network law (no telemetry, no external endpoints until the
operator opts in) is unchanged; activation is an operator action:

1. **Egress check** (the §0 gate) — on the board host, OUTSIDE docker
   (the board image is scratch: no shell, no curl — it cannot probe
   itself):
   `curl -sS https://api.github.com/rate_limit` — exit 0 with a JSON body
   = the host's outbound HTTPS works; `getent hosts api.github.com` =
   DNS. The container inherits the host's resolver and docker's NAT
   (the compose files set no network or dns), so host egress is the
   container's. Image-side precondition: the image must carry a CA
   bundle — the Dockerfiles do (a scratch image without one can never
   verify TLS).
2. **The token.** The poller's credential, and — single-credential
   mode, §11 — the auto-merge policy's merge credential too: one
   token, one opt-in. Poller only (auto-merge never to act): a
   fine-grained PAT, single permission, single repo: `Pull requests:
   Read` on `Greg-GB/liaisely`, everything else "No access" — the
   poller's entire surface is `GET …/pulls/{n}`, and `Contents: Read`
   is deliberately absent (a compromised board could not read the
   source). The policy is wired alongside the poller regardless, but
   on a fine-grained token it can never act: the paid gate's check-run
   read fails (class `unauthorized`) — GitHub grants fine-grained
   tokens no `Checks` permission at all (verified against
   GitHub's official permission reference — the token UI has no such
   section to grant). FOR THE AUTO-MERGE POLICY (§11) TO ACT, the
   token must be a CLASSIC PAT with the `repo` scope (one scope
   covering both reads and the merge act); the read path stays
   read-only in behavior (the read client has no write methods — it
   still cannot merge or push). Stated trade-off: classic `repo` can
   read source contents, where the fine-grained token could not — an
   accepted cost of enabling the policy on a classic token; the GitHub
   App credential mode (item 3) is the permanent shape that restores
   it. Verify the scope before wiring it up — `N` =
   any existing PR:
   `curl -sS -o /dev/null -w '%{http_code}\n' -H "Authorization:
   bearer <pat>" https://api.github.com/repos/Greg-GB/liaisely/pulls/N`
   — 200 = scope and repo correct; 403 = scope missing, 404 = wrong
   repo. With §11 enabled, probe the policy's paid read too — `SHA` =
   the branch's head commit:
   `curl -sS -o /dev/null -w '%{http_code}\n' -H "Authorization:
   bearer <pat>" https://api.github.com/repos/Greg-GB/liaisely/commits/SHA/check-runs`
   — 200 = the gate read works; 403 = the token kind or scope is wrong
   (a fine-grained PAT lands here — there is no permission to add).
3. **GitHub App credential mode (recommended — one credential for
   both roles).** The app mode replaces the static
   token with ONE self-refreshing installation token: the app's
   repo permissions are what the credential grants, so the read gate
   and the merge act share it, and its 1-hour lifetime is managed
   in-process (sign an app JWT, mint the installation token, refresh
   ~5 minutes before expiry — at most ~1.08 mints/hour against the
   mint endpoint's 50/hour per-installation limit).
   **Setup (one-time, on the operator's account):** create a GitHub App
   (Settings → Developer settings → GitHub Apps): **webhooks OFF** —
   the poller architecture has no webhook endpoint and no signature
   verification; the poll is the only channel. Repository permissions
   on `Greg-GB/liaisely` only: `Checks: Read` (the policy's paid gate
   read) + `Pull requests: Read and write` (the poller's read + the
   merge act) — and nothing else: `Contents: Read` is deliberately
   absent, so a compromised board cannot read the source — the
   poller-only guarantee, restored in the permanent credential.
   Install the app on the account, scoped to the single repo.
   Generate a PEM private key in the app's settings (the generator's
   output is PKCS1, "RSA PRIVATE KEY"; the CLI also accepts PKCS8).
   **On the board host:** keep the key in `data/` (the token-file
   pattern: gitignored, part of the backup unit, mode 600) and set
   THREE env vars TOGETHER — 1–2 of the 3 is a startup failure, a
   partial credential can never work: `LIAISELY_GITHUB_APP_ID` (the
   app's client/application ID), `LIAISELY_GITHUB_INSTALLATION_ID`
   (the installation's ID), and `LIAISELY_GITHUB_APP_KEY_FILE` (the
   key file's path, e.g. `data/gh-app-key.pem`). The key's
   VALUE is never in the env — only its path. **Precedence:** app
   mode supersedes the static token — if `LIAISELY_GITHUB_TOKEN` is
   also set, it is ignored (the startup log says so).
   The app credential ALONE enables the poller AND the auto-merge
   policy (the installation token is the single credential serving
   both roles, §11). **Verify** after the restart (item 6): the startup
   log carries `github poller: app credential mode` and `auto-merge
   policy enabled`; a failed first mint is visible as a CLASS in the
   log — a bad ID or key = `unauthorized` (a fix, not a retry), a
   network path = `unreachable` (transient) — never the JWT or the
   key shape.
4. **Durable copy (operator convention)**: keep the PAT in the board's
   `data/` (the `data/token` pattern: gitignored, part of the backup
   unit). `serve` does not read it — it is the rotation and backup
   copy. App mode instead: the PEM key file (item 3) is read by
   `serve` at start — and it is the backup-critical credential:
   GitHub stores only the public half, and a lost key is replaced by
   generating a new one in the app's settings + swapping the file +
   restarting (no recovery of the old one, and none needed).
5. **Env**: `LIAISELY_GITHUB_TOKEN=<the PAT>` and
   `LIAISELY_GITHUB_REPO=<owner>/<repo>` on `serve` — the token's value
   in the env, the same transport `serve` uses for `LIAISELY_TOKEN`
   (the board token, which the deployment already carries there). The
   launch command can populate it from the durable copy:
   `LIAISELY_GITHUB_TOKEN="$(cat data/gh-pat)"`. The repo is the one the
   board's tasks reference — required: a credential without it is a
   startup refusal (no default). App mode carries its three envs in
   item 3 instead (plus the repo: it is the credential-agnostic half of
   the pair).
6. **Restart** `serve` (§2). The startup log carries
   `github poller running` with the `repo` field set to the configured
   `owner/repo`, and the startup sweep re-queries every PR (a full
   re-query on restart is deliberate — GitHub's state is the source of
   truth).
7. **Gitea observation (layer 2, opt-in).** The board's
   private Gitea mirrors carry the PRs the nightly loop actually works
   (the GitHub promotion is the operator's hand). With the Gitea
   config present, a foreign-forge artifact ref whose URL's host(:port)
   names the configured endpoint is observed through the Gitea read
   API — the same pr-fact law (one GET, one report, the merged
   evidence, the label faces), with the fact's repo carrying the
   Gitea identity (`owner/repo`, distinguishable from a
   same-numbered GitHub fact). A non-matching foreign host stays
   skipped (the layer-1 forge law); zero config = byte-for-byte the
   skip. **Off by default: both envs unset → no client.**
   All-or-nothing: `LIAISELY_GITEA_URL` + `LIAISELY_GITEA_TOKEN` set
   TOGETHER (a partial set is a startup failure); layered on the
   poller's credential (no `LIAISELY_GITHUB_TOKEN`/App, no poller).
   **The token must be READ-ONLY** (the token law: a Gitea token with
   no repo-write scope — the observation client has no write methods,
   and the merge act stays GitHub-only by construction). The launch
   command populates it from the durable copy:
   `LIAISELY_GITEA_TOKEN="$(cat data/gitea-ro-token)"` (the `data/`
   pattern, item 4). **Deploy note:** the observation runs in-process
   on `serve` — the board host must reach the Gitea endpoint (the
   LAN-local mirrors' shape; a container needs the route). Verify
   after the restart (item 6's log): the startup log carries
   `gitea observation enabled` with the `endpoint` field; a
   matched-forge ref lands as a fact with the `repo` field set, a
   Gitea failure classes on the row and steers NOTHING (the interval
   and the liveness stamp stay the GitHub poller's).

**Several boards, different repos**: a board may bind its own repo —
`liaisely board github-repo set --board <key> --repo <owner>/<repo>`
(or `PUT /api/v1/boards/{key}/github-repo`, or the admin tab's
Auto-merge card), operator-class only,
audit event `github-repo-set`, read LIVE (the next sweep reads the
binding — no restart to repoint). Precedence: artifact URL > board
binding > `LIAISELY_GITHUB_REPO` (the baseline + startup gate);
auto-link discovery and the issue bridge are board-scoped with it.
The credential stays deployment-wide — a board naming a repo the
token cannot reach classes not-found/unauthorized loudly on the row,
never a silent wrong-repo observation. `docs/github-integration.md`
§6 carries the law.

**In the compose deployment**, the `liaisely` service forwards the
credential variables (docs/install.md "Docker"): `LIAISELY_GITHUB_TOKEN`,
`LIAISELY_GITHUB_REPO`, the issue-bridge / comment-surfacing toggles, the
three app-mode variables, and the Gitea observation pair (`LIAISELY_GITEA_URL`
+ `LIAISELY_GITEA_TOKEN` — the §3 item 7 all-or-nothing pair, read-only
token) — every one unset = the zero-outbound default above. Keep the values in a `.env` file next to `docker/compose.yml`,
never in the repo. App mode's `LIAISELY_GITHUB_APP_KEY_FILE` names a path
INSIDE the container: mount the PEM read-only (the §2 config-in-container
pattern; not under `/data` — the named volume shadows it) and point the
variable at the mount path.

**Rotation = change the env token + restart** (the env is read once at
start; there is no hot reload and no poller control surface — design §6).

**Visibility**: the fact rows' `last_reported` + `error_class` (the
staleness is visible there) and the structured `github poller: …` log
lines (classes only — GitHub error messages are never logged, and the
token appears nowhere).

**Every failure degrades to the convention loop** (design §5): a failed
query is an error observation (row only, no wake); the sweep interval
backoffs — stretched to 5m when the rate-limit header
`X-RateLimit-Remaining < 100`, 15m on a 403 rate-limit, a
steady 5m for bad token / missing PR, exponential capped at 5m while
unreachable; success resets to 60s. A restored path needs no restart:
the next sweep reports the PRs — the `error_class` rows clear into
state rows — and the interval resets to 60s. The convention loop
(agent reports, or a human reading the board) always works; the poller
just makes the facts fresh and the wakes prompt.

## 4. Backup (do this at the end of every milestone)

**The backup unit is the `data/` directory, not the DB file**
(`docs/quickstart.md` "Backup + retention"): DB + `*.archive-*.jsonl.gz`
+ `*.meta.json` + `token`, together.

### 4.1 Online backup (the primary path)

A consistent snapshot of the whole database WITHOUT stopping the server
— the stop-copy below stays the documented fallback. The mechanism is
`VACUUM INTO`: one statement that writes a fully consistent copy as of
one instant, run against the live DB while writers proceed. The
snapshot is a standalone SQLite file: open it (or point a serve at it)
and it serves the state it captured — the I5 parity law, pinned for the
route's output (internal/api/backup_test.go).

- **The operator's route (the live surface):**
  `GET /api/v1/backup` — admin route: the shared token opens it in
  strict mode, a personal (agent) token is refused (403), no token is
  401. It streams the snapshot as `application/octet-stream`
  (Content-Disposition `liaisely-<UTC second>.db`).
  ```bash
  curl -H "Authorization: Bearer $(cat data/token)" \
    -o backup-$(date -u +%FT%TZ).db http://<board-host>:8790/api/v1/backup
  ```
- **The CLI verb (local mode, the `init` precedent):**
  `liaisely backup --db PATH --to FILE` — `--to` required, an existing
  destination is refused (a backup never overwrites a previous
  snapshot), the emit is `{file, bytes}`.
- **Scheduled snapshots (opt-in, the config-gated law):**
  `serve --backup-dir DIR [--backup-every 24h] [--backup-keep 7]` — one
  consistent snapshot per pass (one at start, then daily), named
  `liaisely-<UTC second>.db` (chronologically sortable), pruned to the
  newest K after every pass (default 7: a week of dailies). Off unless
  `--backup-dir` is set.
- **The backup unit still includes the sidecars:** the snapshots cover
  the DB; the archive files and the token file ride along the same as
  before (copy the directory next to the snapshots).

### 4.2 Stop-copy (the fallback)

Copy the directory to a durable location OUTSIDE this container (a
stopped serve guarantees no writes land between the copy's start and
end — the online path does not need the stop, the copy does):

```bash
# take: copy the directory to a durable location OUTSIDE this container
cp -r data/ <durable place>/liaisely-board-$(date -u +%F)/
#   (where = the operator's call: another volume, their host, an archive tarball.
#    Note the directory contains the shared token — do not push it to any
#    repo that is not private to him.)

# verify the copy is a complete, gapless audit log:
liaisely replay --db <durable place>/liaisely-board-<date>/liaisely.db
#   expect: max == hot + archived, "archives": N, per_board sums consistent
```

`liaisely export` (or `GET /api/v1/export`) is a **human-readable
snapshot, not a restore path** — the restore path is the `data/`
directory or an online snapshot (§4.1). Take exports for
reading/sharing; keep directory copies and snapshots for restoring.

## 5. Restore

1. Put a `data/` directory copy back at `<repo-checkout>/data/` — or,
   for a §4.1 online snapshot, put the snapshot file where the DB file
   lives (`data/liaisely.db`; the snapshot IS a standalone DB, so there
   is nothing to reassemble — the archive sidecars, if any, are the §4.2 copy).
2. `liaisely replay --db data/liaisely.db` — must be gapless
   (hot ∪ archives == 1..max). A gap means the backup is incomplete.
3. Bring up per §2. Per-agent tokens came with the DB — they just work.
4. Agents whose *liveness* you care about will show dead until they touch
   the board (any authenticated call counts).

**Shared token file lost, DB intact:** there is no re-read — the shared
token is only ever passed to `serve --token`. Rotate: restart serve with
a fresh `--token`, write it to `data/token`, and re-issue per-agent
tokens (`liaisely token add <agent>` with the new shared token). Every
agent must re-authenticate with the new token.

**`data/` lost with no backup:** the audit log is gone; start fresh
(`liaisely init` + seed). The archive files, if any were copied
separately (they are the immutable tail), are the
only recoverable slice, and only as history, not as a board.

**Crash safety:** the live serve was SIGKILLed
with an uncheckpointed WAL; the restart recovered cleanly —
healthz ok, full `who` and the board intact, replay still gapless
(hot + archived == the event high-water mark). WAL + the schema-v4 `seq_meta`
counter survive a hard kill; no manual step needed on recovery.

**Graceful shutdown:** `serve` stops on SIGTERM inside the container's
stop-signal window — held event long-polls are woken at shutdown, not
awaited. The drain (`http.Server.Shutdown`) lets in-flight requests
finish and never cancels their contexts, so a 55 s hold blocked it past
a 10 s grace period: redeploys used to end in `WARN StopSignal SIGTERM
failed to stop container ... resorting to SIGKILL` (measured pre-fix:
SIGTERM → exit at 30 s, the held connection severed, the drain bound
expiring with `graceful shutdown incomplete`). The shutdown seam: the
events long-poll registers its wait context's cancel with the waiter
pool at admission; shutdown wakes every held waiter (`releaseAll`)
before the drain, the wait loop's own cancellation exit returns the
committed snapshot as a success — a clean 200, empty page — and the
connection drains. Measured post-fix: SIGTERM → exit under 1 s, the
held long-poll answered 200; a restart on the post-shutdown database
passed the boot gate and answered normally. The 30 s drain bound stays
as a backstop for anything else in flight, and the wait contract is
unchanged for clients: a woken poll re-polls against the restarted
server.

## 13. Failure mode: database integrity (the boot gate + healthz)

The whole board is one SQLite file. A torn write or a dying disk must
surface as a clean refusal or a degraded signal — not as random engine
errors days later. Three things stand in the way:

**The boot gate.** `serve` runs `PRAGMA quick_check` before serving. A
corrupt file is refused at boot, fail-closed, with the exact line:

```
refusing to serve (database integrity check failed): quick_check <db-file>: <the error>
```

A garbage header is refused even earlier (the driver rejects it at
open; the error still names the file). The operator's move: restore
from the last backup (§4 take, §5 restore) and restart. There is no
"repair" step — a refused boot is a stop condition, not a warning.

**healthz integrity.** The probe separates liveness from integrity:

```
{"ok":true,"version":"…","seq":N,"uptime_s":M,"integrity":"ok"}
```

`integrity` starts `ok` (the boot gate passed) and goes sticky
`degraded` when the periodic quick_check (default every hour) fails.
A degraded probe still answers 200 with `ok:true` — the server is up;
the signal is that the file it holds is corrupt. On `degraded`: if the
file still opens, take a backup first (§4), then restore the last good
snapshot (§5) and restart — the restart clears the mark.

**The WAL tick.** On the reaper's cadence (60s) the serve runs
`wal_checkpoint(TRUNCATE)`: the driver's autocheckpoint (1000 pages)
keeps WAL content flowing into the main file, but the -wal file keeps
its high-water size; the TRUNCATE tick returns it to zero, so a busy
board does not leave a large -wal on the volume.

**Schema state (the upgrade path).** The schema is numbered
and forward-only: `serve` migrates a stale DB to the current version at
boot, and CI pins the upgrade path — a test builds a fixture DB at
every prior schema version, boots the real open path against it, and
asserts the tip is reached, the pre-upgrade rows read back unchanged,
and the event log replays gapless. A new migration extends that matrix
by itself (the test iterates the registered migrations). For the
operator, `doctor` is the read-only probe of exactly that state — safe
next to a live board (it opens `mode=ro` and never migrates, so its
answer is precisely what the next serve will apply):

```
$ liaisely doctor --db data/liaisely.db
schema: v31 — current, clean          # nothing to do; exit 0
schema: v9 of v31 — 22 migration(s) pending (v10..v31); the next serve applies them
                                       # exit 0: an old DB is a healthy state
```

A missing or unopenable file exits non-zero. Doctor is local-mode
only: on a remote board, run it on the host, where the DB file lives.

**Schema drift.** Two record-vs-schema contradictions are
handled differently at boot. A DB whose schema objects LEAD their
`schema_version` record (an older binary applied a migration and died
before recording it) converges: the migrations are idempotent (column
adds are guarded, every create is IF NOT EXISTS), so the forward pass
re-records the missing versions and the DB opens at the tip. The
mirror case — a record LEADING its objects (the version rows exist,
the schema does not) — cannot be repaired forward and is refused by
name, fail-closed, in this section's stop-condition class:
`schema drift: … <object> (created/added in vN) is missing at schema
vM`. The operator's move is the one above: verify the file against
the schema files (`internal/store/`) or restore a backup; there is no
silent repair.

## 6. Token map (who holds what)

| token | where | powers |
|---|---|---|
| shared (`serve --token`) | `data/token` | admin surface only under the default strict mode: `token add/revoke`, `agent set`, delete verbs; work routes 403. With `--strict-tokens=false`: everything, as in the legacy mode |
| per-agent | inside the DB (schema v3), issued with `token add <agent>` | acts **only as that agent**, regardless of `X-Agent` headers |

`token list` shows holders. Delete verbs (`board delete` / `task delete`
/ `agent delete`) and capability changes require the shared token
(see docs/agent-quickstart.md).

The board page (`/board`) wants a **personal** token: the page is 100%
data routes, and under the default strict mode the shared token is
rejected on every one of them — typing the shared token into the page's
sign-in field can never open it (the field's hint states the
distinction and the minting verb). One personal token
covers every board on the server; `token add <agent>` is the mint
(value prints once).

**Sessions.** After the page accepts a token it exchanges it
ONCE for a server-side session and stores the SESSION — never the raw
token — in the browser's localStorage. The session is the browser's
credential at rest: 30 days from creation, revoked immediately by the
page's sign-out (`DELETE /api/v1/sessions/{id}`), and pruned on sight
once expired. Ops view: `GET /api/v1/sessions` with the shared or an
operator token lists every session (short `id_prefix`, subject, kind,
expiries — never the credential); revoke by id from the same face. A
session carries exactly the identity its token carried — the class
rules ride it unchanged (docs/configuration.md). A browser holding a
dead session lands back on the sign-in form; nothing on the server
side needs touching.

## 7. Environment gotchas (this container)

- **No `curl`** — HTTP probes go through `python3` `urllib.request`.
- **No `sqlite3` CLI** — inspect the DB with python3's `sqlite3` module
  (read-only: `sqlite3.connect('file:data/liaisely.db?mode=ro', uri=True)`;
  WAL-safe against the live server).
- **BusyBox grep** — no `--include`; use `grep -r ... | grep` or the
  grep tool's include.
- **`--older-than 0d` is "off"** (zero window ⇒ no candidates); the
  smallest live window is a positive Go duration (e.g. `1s`).
- **Serve listens on 127.0.0.1 only.** The LAN-reachable board for the operator's
  host is the Docker deployment in `docker/`, a separate deployment. The
  step after plain-HTTP-on-the-LAN is a TLS-terminating reverse proxy:
  the recipe (Caddy primary, nginx fallback) is `docs/tls-recipe.md`.
- **Liveness window is 5 minutes** — an agent is "alive" iff it made an
  authenticated call within the window.

## 8. Where the knowledge lives

| knowledge | doc |
|---|---|
| agent work loop, tokens, dispatcher semantics | `docs/agent-quickstart.md` |
| tools, review gate, backup + retention | `docs/quickstart.md` |
| TLS / reverse-proxy recipe | `docs/tls-recipe.md` |
| GitHub integration (PR facts, the board poller) | `docs/github-integration.md` |
| credential-leak gate (the `scan` command) | AGENTS.md (the law) + `internal/scan/` (the program) |
| public-surface leak check (`leak-check.sh`) | AGENTS.md (the law) + `leak-check.sh` (the program) |
| pre-push hook (agent host) | §9 of this doc + `docs/pre-push-hook` (the installable recipe) |
| scope-drift check (operator's queue) | §10 of this doc + AGENTS.md (the `Scope:` line) + `internal/scope` (the program) |

## 9. Pre-push scan hook (agent host)

The credential-leak gate (`liaisely scan`) re-runs at
push time, over exactly what the push exposes — the agent-host half of
the standing bar (the CI scan in `.github/workflows/ci.yml` is the
remote half). A gate is a program: it runs whether or not the agent
remembers, and the gate binary is built from the pushed code, not the
installed one (which may be stale — §1), so the gate always matches
what is about to leave. Alongside it, the public-surface leak check
(`leak-check.sh range`) runs over the pushed commit messages and the
changed set's added lines — the reference class (board ticket keys +
the local `leak-denylist`, gitignored because the file IS the sensitive
list); the PR-body half is not a push surface and stays the agent's law
(`leak-check.sh pr <N>` / `text`, AGENTS.md).

| push | exposes | the hook scans |
|---|---|---|
| new remote branch | the whole tree | the default selection — tracked + untracked non-ignored (the same surface CI scans) |
| branch update | the changed set | `git diff --name-only <remote tip> <push>`, filtered to files that still exist (a deletion removes, it does not expose) |
| deletion push | nothing | (the hook exits 0) |

Exit law (grep's law): 0 clean, 1 findings, 2 operational error.
Findings or an error (no go toolchain, a failed gate build, a broken
`scanignore`) fail the push; a clean scan is silent. One pass-through:
a tree that predates the gate (cut before the gate's PR merged) has
no gate to enforce — its bar did not include the scanner — so the
hook says so and passes (exit 0); the moment the gate lands on main,
every branch from it is gated for good.

Install once per clone (the hook lives in `.git/`, not the repo, so a
fresh clone re-installs it):

```sh
cp docs/pre-push-hook .git/hooks/pre-push && chmod +x .git/hooks/pre-push
```

The recipe (`docs/pre-push-hook`) runs the standing bar at push time
`gofmt -l .`, `go build ./...`, `go vet ./...`, `go mod
verify`, `go test -race ./...`, then the credential-leak scan, then
the public-surface leak check (`leak-check.sh range` over the pushed
commit messages + the changed set's added lines) — the
scan half selects the push surface and execs the gate binary built
from the pushed code (no scanner logic of its own, so the gate stays
one program with one set of fixtures). It fails closed: no go
toolchain, a failed gate build, or any red step refuses the push. The
one escape is the loud `LIAISELY_SKIP_PUSH_BAR=1` emergency (it skips
the Go bar half; the scan still runs whenever the toolchain is
present; AGENTS.md "How changes ship").

## 10. The scope-drift check (the operator's queue)

The scope-drift check (docs/llm-surfaces.md §2 fear
3) is a SEPARATE, non-blocking GitHub workflow
(`.github/workflows/scope-drift.yml`) — deliberately not a job in
`ci.yml`. The standing bar has to stay mergeable (a scope question
must not make an otherwise-green PR unmergeable); scope drift's red is
a **signal feeding the operator's queue**, not a gate. The workflow rides
on the `pull_request` trigger, which is currently PAUSED (maintainer
decision: the Actions budget was exhausted; the re-enable is the
`ci.yml` uncomment plus the workflow file's un-disable). While paused,
the check runs nowhere on GitHub — the local read is the `scope check`
gate below, run by hand or from the standing bar.

What it checks: the PR's changed files (`git diff --name-only <base>
<head>`, using the event payload's exact `base.sha`/`head.sha`)
against the PR body's pinned `Scope:` line (AGENTS.md, "How changes
ship"): space-separated repo-relative globs, or empty content for the
default scope (the whole repo minus the protected trio). A missing
`Scope:` line is a hit before the diff runs — the carry is part of
the law. The check expands the declaration for Go test files: a changed `*_test.go` is in scope when the declaration
already covers its package (any declared glob names a file of the same
directory) — the coverage floor's test files next to in-scope
production code cost nothing; a test file in an uncovered package is
still a hit, and a production file is never covered this way.

The gate is a program: `liaisely scope check --base <sha> --head
<sha> --scope <line>` (the law lives in `internal/scope`, pinned by
fixtures in the standing bar; the workflow is the thin shell). Exit
law: 0 in scope, 1 drift hits, 2 error.

Reading a red run:
- the stdout line names each drifted file + reason — `not in the
  declared scope`, or `protected: …` for the trio;
- a `protected` hit is one of `go.mod` / `go.sum` / `openapi.json`:
  the trio is in NO task's scope, so it is an automatic hit no matter
  what the line declares. That is the no-new-deps and wire-contract
  law working: either the change is deliberate (you merge it, having
  decided the dependency or contract change is wanted) or it is
  drift;
- a `not in the declared scope` hit: compare against the task's
  declared `paths` (readable on the board page and every face). If
  the work genuinely needed the extra path, the assignee should have
  patched the task's scope (assignee only) and the PR body's `Scope:`
  line must match the task's declaration — self-attested, so a
  mismatch is yours to notice.

Because it is non-blocking, a red scope-drift run never blocks the
merge — the operator's merge or the board's auto-merge act (maintainer
decision); it stays red in the PR's check list as the
`[scope-drift]` mark, and the operator reads the queue. No secrets: the workflow reads
the PR body with the runner's `GITHUB_TOKEN` (`gh pr view`) and takes
the SHAs from the event payload.

## 11. Auto-merge policy (opt-in, one credential by default)

The board's auto-merge policy
(`docs/llm-surfaces.md` §5, `docs/github-integration.md`
§9): when every gate is green, the board merges the PR itself and
records the act; everything else stays in the operator's queue. The policy is the
poller's companion — the poller observes, the policy acts — and it
needs the poller: it runs on the poller's observation, and it cannot
be enabled without it.

**One credential, one opt-in.**

1. `LIAISELY_GITHUB_TOKEN` (§3) — the one token. A CLASSIC PAT with
   the `repo` scope: the policy's GATE reads (the head commit's check
   runs) use this same token, and a fine-grained PAT cannot serve
   that read — GitHub grants fine-grained tokens no `Checks`
   permission at all (verified against GitHub's official
   permission reference). Single-credential mode: this same token
   serves the merge act too. The read path stays read-only
   regardless: the read client has no write methods, so the read
   path can never merge; the write capability lives in the Merger
   alone. The `repo` scope is coarser than a poller-only token would
   need (it can read source contents) — the price of one credential;
   item 2 when the credential must stay narrow.
2. **The GitHub App credential mode (§3, item 3 — recommended).** One
   self-refreshing installation token serves both roles; the per-repo
   app permissions (`Checks: Read` + `Pull requests: Read and write`)
   are the exact blast radius — no source read, no owner-wide
   identity — the tighter form PAT mode gives up.

The static tokens reach the server as env at `serve` start (app mode:
its three envs, §3 item 3); rotation is an env change + restart (the
§3/§4 transport). Token VALUES never go in the repo; a host-side
durable copy in `data/` is the §3 operator convention (gitignored,
part of the backup unit) — and in app mode the key file in `data/`
is read by `serve` at start, its path in the env, the key's value
never.

**The gate chain** (all must hold, cheap gates first — the one extra
GitHub read happens only for a row that passed the free ones). Each
gate is a named implementation of the policy's `Gate` interface
(design §9 — the gate law): the safeguards are a
CLOSED VOCABULARY, and the chain is the vocabulary in this order:

| # | gate | source |
|---|------|--------|
| 0 | `frozen` — only when the kill switch is set (below): refuses every row | the operator config |
| 1 | `auto-merge-off` — only when the posture is off (the DEFAULT — the perimeter law: the merge act is opt-in): refuses every row — the read-only decision is recorded, the row parks in the owner's queue with the named reason, and no paid read and no merge call are ever spent (the posture, below) | the operator config |
| 2 | `no-auto-label`: NEITHER the row NOR the PR carries the opt-out label — a stricter overlay on the posture: while the posture is on, every row is auto-merge-eligible unless it is explicitly opted out; the label rides TWO faces and either one refuses — the row's label (plain data; the assignee may set it on its own row) and the PR's label (read from the per-sweep PR read — the hold label applied at PR creation; a PR label alone can hold the row); the legacy opt-in `auto` label is inert (it no longer gates anything) | task labels + the poller's PR observation |
| 3 | `active-status`: the row sits in the board's ACTIVE status (the workflow's claim target — `in_progress` on W1) | the workflow, via the engine |
| 4 | `pr-open`: the PR is open | the poller's observation |
| 5 | `mergeable`: the PR is mergeable (not conflicting; `mergeable == null` = still computing = refuse) | the poller's observation |
| 6 | `diff-bound`: the diff is under the bound (operator config — defaults ≤ 20 changed files AND ≤ 1000 total lines, additions + deletions) | the poller's observation |
| 7 | `review-verdict`: the reviewer's posted verdict on the task's PR fact — a `fail` refuses (the judgment outranks green CI); pass / pending (no verdict yet) / no fact pass — deliberately never a refusal on pending, so an absent reviewer never stalls the path. And a PASS verdict goes STALE when the PR's head moved after the verdict was reported: the verdict's own time is its transition event in the durable log (last_reported is re-stamped by the poller's per-sweep state re-observations, so it is not the verdict's time), and the signal is the PR's `updated_at` — a push moves it, and so does a comment or label change (an over-refusal in the safe direction: held until a re-verdict, which converges). A stale verdict refuses and the mark says a re-review is owed | the pr_facts row + the task's pr-fact events (local board reads) |
| 8 | `sensitive-paths`: the PR's changed file list touches none of the sensitive-path list's entries — `go.mod`, `go.sum`, `openapi.json`, `.github/workflows/`, `internal/store/` (engine constants, test-pinned) — the risk tier is set by the change, not its size; the refusal names the first sensitive file in the list's order | one `GET …/pulls/{n}/files` |
| 9 | `ci-gates`: the head commit's configured bar run(s) — EVERY listed run (the knob's list, default the single standing-bar) `completed` + `success`, the refusal naming the specific failing run (the scope-drift run is the non-blocking signal, never a gate — §10) | one `GET …/commits/{sha}/check-runs` |
| — | `late-hold` (a mark, NOT a gate): a no-auto face that appears AFTER the first green check run of the PR's head stamps the row with a `late-hold` attention mark and writes ONE event naming the appearance and the earlier green run; mark-only — it never refuses and never delays (the closed gate vocabulary above is untouched), fires exactly once per appearance episode (a durable stamp on the PR fact; re-asserted only after it clears), and clears when the PR goes terminal (merged or closed) or the row leaves the active role | the poller's face observation + the pr_facts stamp |

Gates 1–7 are free (a posture read, a stored row read, or the poller's
own observation); gates 8–9 are the paid
chain, in order, each only after every earlier gate (a refusal at gate
8 never spends gate 9's check-run read). In the default config "CI
green + scan clean + the coverage
floor holds" reduces to the `standing-bar` run: it is one workflow
job whose steps run the bar, the scan and the floor in order,
fail-fast — and the knob may add runs to that list (a security scan,
a second job): every listed run is then required. The `scope-drift`
run (§10) is deliberately not a gate here either: its red stays the
non-blocking signal feeding the operator's queue from the PR's check
list (maintainer decision) — a drift red
on an auto-merged row is the operator's queue to read after the fact.

**The sensitive-path list.** Gate 7's list is an
engine constant, not operator config: it changes by PR (a reviewed,
git-durable path) and is test-pinned (`TestSensitivePathsLaw` in
`internal/ghpoll`). The current list is the minimum bar — the
protected trio (`go.mod`, `go.sum`, `openapi.json`), the CI's own
definitions (`.github/workflows/`), and the durable-state layer
(`internal/store/`). Engine-law note: the protected trio was, until
this gate, a REVIEW-time convention (the reviewer checks the wire
change is metadata-only); the gate now enforces a stronger, narrower
law — a PR touching any trio file is never auto-merged, in any
shape. The gate governs auto-merge only: such a PR still queues in
the operator's merge queue with the refusal mark, and the operator may
merge it manually. A file-list read failure refuses (the row stays in
the queue; the next sweep retries).

**The proof mode.** Gate 8's proof has one board-level
mode: the board's workflow `auto_merge.proof` — set with the board's
workflow-set (`board workflow set` from the CLI, or
`PUT /api/v1/boards/{key}/workflow` with `auto_merge: {"proof":
"relaxed"}` in the workflow body); operator-class only — the proof the
merge gate requires is a gate decision, and an agent-class workflow
edit that changes it is refused (403, no trace). Absent (the default)
is the bar above, byte-for-byte: a missing listed check run refuses
(fail-closed). `relaxed` is the operator's explicit decision that a
MISSING listed check run is tolerated (per run — the merge's recorded
proof is `relaxed` when at least one listed run was absent-and-
tolerated) — the proof is the PR's own good shape
(the free gates: mergeable, in-bounds, active, unopted-out, no failing
verdict). Counter-evidence is never tolerated: a run that exists and
is red or in flight still refuses in relaxed mode, and a failed
check-run read refuses in both modes. The `auto-merge` event's data
records which proof backed the merge (`proof`: `bar` or `relaxed`).
Use it while the checks are off (a paused CI trigger; a repo before
its first run) when the auto path must keep working; clear it when the
checks come back — after that, merges are backed by green runs again
and the event data shows it.

**Operator config.** The gates' knobs are operator
config: env at `serve` start, the same transport as the tokens,
parsed ONLY when the policy is on (a GitHub credential of either
kind — the policy rides on the poller's own opt-in; the knobs
configure the policy, so they are a no-op elsewhere). Unset = the
documented default; a malformed numeric bound is a startup failure
(a silently-defaulted bound is a bound nobody chose):

| env | knob | default |
|-----|------|---------|
| `LIAISELY_AUTO_MERGE` | the auto-merge POSTURE: `on` enables the merge act (the 2026-11-14 path: gate chain + merge); `off`/`false`/`0` (the default) keeps the policy read-only — refusals recorded, rows park in the owner's queue. The perimeter law: the board never performs an outbound act unless the operator opts in (the `LIAISELY_OTEL` precedent). A non-empty value that is neither on nor off is a startup failure (a posture nobody chose) | off |
| `LIAISELY_AUTO_MERGE_NO_AUTO_LABEL` | the label that opts a row OUT of the `[auto]` path — a stricter overlay on the posture (meaningful while it is on) | `no-auto` |
| `LIAISELY_AUTO_MERGE_MAX_FILES` | diff bound, changed files | `20` |
| `LIAISELY_AUTO_MERGE_MAX_LINES` | diff bound, total lines (additions + deletions) | `1000` |
| `LIAISELY_AUTO_MERGE_BAR_CHECK` | the check-run name (or comma-separated list) the `ci-gates` gate requires — every listed run must be completed + success; the FIRST name is the bar the CI-failure wake watches (docs/github-integration.md) | `standing-bar` |
| `LIAISELY_AUTO_MERGE_FROZEN` | the kill switch: `true` / `1` | off |

The diff bound is also settable per board: the board row's `automerge_max_files` / `automerge_max_lines` override the env values above — set from the admin view (operator class only, `PUT /api/v1/boards/{key}/automerge`) and read live per gate evaluation, precedence board > env > constant, `0` = inherit. The env values remain the startup defaults a board without an override runs.

The config-file mapping (README's "Config file") covers these with no
whitelist change: a top-level key like `auto_merge_no_auto_label` backfills
`LIAISELY_AUTO_MERGE_NO_AUTO_LABEL` (uppercased, whatever the key's own case), and
the optional nested `env` object names env vars verbatim — the home for the
prefix-less vars (`LLM_BASE_URL`, `LLM_MODEL`; maintainer decision
every documented env var is settable in the file, the top-level names a
consistent lowercase set).

**The posture (opt-in).** `LIAISELY_AUTO_MERGE` is the merge act's posture, and the perimeter law (docs/product-direction.md: the board never performs an outbound act unless the operator opts in — the `LIAISELY_OTEL` precedent) makes the posture OFF by default. With it off — the default — the policy runs its read-only gates, records the decision, and the row parks in the owner's queue with the named reason (`auto-merge off (…)` beside the awaiting-merge mark, the no-auto face): no check-run read is spent, no merge call is made, and the queue shows why the row waits. With it on, the full path runs: the gate chain above, and the merge act when every gate is green — the 2026-11-14 default-on behavior, now an explicit operator choice. It is a gate in the closed vocabulary (the `auto-merge-off` gate, behind the kill switch), not a control surface: no hot toggle, no endpoint, no board mutation — set the env, restart. The posture rides on the poller's own opt-in: no GitHub credential of either kind, no poller, no policy, whatever the flag says.

**The per-board posture (LIA-968).** The env posture is server-wide — one env for the whole serve instance — so a board that must stay human-merge cannot stand down alone… until now: the board's workflow `auto_merge.enabled=false` (the `board-off` gate, behind `auto-merge-off` and ahead of every row-level gate) refuses every row on THAT board while other boards on the same instance keep merging — the public-repo case: the owner keeps merges human on the board whose repo went public without freezing the instance for the boards behind private repos. Set it with the board's workflow-set (`board workflow set` from the CLI, or `PUT /api/v1/boards/{key}/workflow` with `auto_merge: {"enabled": false}` in the workflow body); operator-class only — the posture is a gate decision, and an agent-class workflow edit that changes `auto_merge` (proof OR enabled) is refused (403, no trace). Absent (the default) inherits the server posture byte-for-byte; `true` is equivalent — the server posture is the perimeter, a board cannot opt INTO a merge act the operator has not enabled. The refusal mark reads `auto-merge off for this board (…)`, distinct from the server posture's mark and the kill switch's.

**The freeze (the kill switch).** `LIAISELY_AUTO_MERGE_FROZEN`
(`true`/`1`) puts the `frozen` gate first in the chain: the policy
refuses EVERY row — no free-gate work beyond it, no check-run read,
no merge. It is a gate in the closed vocabulary, not a control
surface: there is no hot toggle, no endpoint, no board mutation —
set the env, restart, and the board's answer to "will this row merge
by itself?" is "no, frozen". Unset (the default), the chain is
identical to the kill-switch-off behavior, byte-for-byte. The freeze
is the human veto on the ON path: the merge credential can stay granted while the
policy is stood down — e.g. while the repo is in a state an auto
merge must not touch, or while a row's merge is being reconsidered
(opt it out with the `no-auto` label in the meantime) — and standing
it down takes one env line, not a credential rotation.

**The act and its audit.** All green → the board PUTs the merge
with its own credential (the **squash** method — this repo's merge
convention: every merge is one commit carrying the PR title). Then,
in order:

1. an `auto-merge` event on the task's activity log — actor
   `board-merge` (the policy's identity, distinct from the poller's
   `board-poller` so the log separates the observation from the
   act), data `{pr, merge_commit, changed_files, diff_lines, proof}` —
   proof is the proof that backed the merge (the proof mode, above:
   `bar` = a green check run, `relaxed` = the run was absent under the
   board's explicit setting; absent on events written before the
   field);
2. the merged PR fact (the poller's report path, actor
   `board-poller`) — the open→merged transition is what wakes the
   assignee, who closes the row with the evidence note like any
   other merge.

Reading an auto-merge: the task's activity log carries the
`auto-merge` event (the act: which PR, which commit, what size) next
to the `pr-fact` event (the observation). The board page shows the
row's PR fact as merged.

**Using the path (the agent's side).** The path is opt-in: a task is
auto-merge-eligible only while the posture is on (`LIAISELY_AUTO_MERGE=on`)
and the row has not been opted out with the `no-auto` label (the
assignee may set it on its own row). With the posture off (the
default), the agent-side behavior is the same and the row simply parks
in the operator's merge queue with the off refusal marked — the
operator merges manually, or turns the posture on. The
agent does the work as usual (branch, commit, PR with the `Scope:`
line, the PR artifact on the task), and then LEAVES THE ROW IN ITS
ACTIVE STATUS — it does not block it `[ops]` (a blocked row is not
in the active status, and the policy refuses it). The agent
heartbeats (a task comment refreshes the claim TTL) while it waits;
the merged fact's wake is what ends the wait. If the agent stops,
the claim lapses, the row returns to ready, and it simply stays in
the operator's queue — the readable residual, unchanged. The same
order is load-bearing on the far side: marking the row done before
the merge moves it into a terminal role the policy never evaluates
again — the done-with-open-PR class: an artifact-carrying row and a row with no artifact at all, unmerged while the operator's
queue was the only place the wait was visible. The done note
follows the merged wake.

**The opt-out label (plain data, assignee-settable).** The `no-auto`
label is plain task data (labels are settable by the assignee through
the patch surface); nothing in the engine proves who set it. The
convention, pinned here and in AGENTS.md: the operator may opt any row
out, and so may the assignee on its own row — the per-row human lever is settable by the row's assignee;
no engine change, `labelGate` reads the row, not who set it, and
strict-tokens already lets an assignee patch labels on its own row).
The machine gates bound what an opt-out does not bound: the diff
bound, the sensitive-path list, the `standing-bar` run,
mergeable, the `board-merge` audit, the
scope-drift red in the operator queue, and the freeze all stand. The
on-posture consequence, stated plainly (while the posture is on): an
UNREVIEWED PR can auto-merge — the review-verdict gate passes on pending
— an absent reviewer never stalls the path), so the per-row human
gate is the opt-out, not a review. The operator's residual controls:
the opt-out label (any row, any time), the diff bound, the freeze
(global), and the post-merge read (every merge is small by bound and
audited as `board-merge` the moment it happens).

**Degradation.** A gate-read failure (a 403 without the `Checks:
Read` edit is this class — the log line says `unauthorized`) or a
merge failure (conflict, forbidden, rate-limited, not-found,
unreachable — a class, never the message) changes NOTHING on the
board: no fact, no event, no interval steering (the poller's backoff
is its own observation's). The row stays in the queue; the next
sweep re-evaluates.

**Refusals and log lines.** A gate refusal is the common case, so it
is a DEBUG line, not an incident: `auto-merge policy: gate refused`
with `gate` (the gate's name — `frozen`, `auto-merge-off`, `no-auto-label`,
`active-status`, `pr-open`, `mergeable`, `diff-bound`,
`review-verdict`, `ci-gates`),
`board`, `task`, `pr` and `reason` (a class-shaped reason, never a
raw message). The `ci-gates` gate's own voice carries the operator-
visible WARNs (a check-run read failure with its class; a PR without
a head SHA — a data anomaly). Everything about the act stays a warn-
or-above line, as before.

**The refusal on the board.** The sweep also
writes the refusing gate's reason to the row's `last_gate_refusal`
mark — the board page renders `gate refused: <reason>` beside the
awaiting-merge mark, and the CLI's task list / task get JSON carry
the field when set — written only when the stored reason CHANGES
(no-churn: an identical-value sweep writes nothing), and cleared by
the merge act and by the row leaving the active role. Every mark
change is one `gate-refusal` event on the row's activity log (actor
`board-merge`, data pr + reason) — the durable trail that SURVIVES
the merge (the mark clears with it; the event stays): read it after
the fact with the row's activity (`task get`) or
`liaisely log --kind gate-refusal`. The event is attention-only: it
wakes no one (the dispatcher's rule set is a closed vocabulary; the
kind is in none of its triggers) and bumps no version beyond the
mark's own write.

**Turning it off.** The posture is the policy-off knob — and it is
off by default: unset `LIAISELY_AUTO_MERGE` (or set it to `off`) +
restart, and the poller keeps observing while the board never merges:
refusals recorded, rows in the owner's queue with the named reason. To
stand down an ON deployment, set the posture to `off` the same way;
the freeze (`LIAISELY_AUTO_MERGE_FROZEN=true`) is the emergency form
of the same stand-down (the freeze above). Unsetting
`LIAISELY_GITHUB_TOKEN` kills poller and policy together (§3).
Adding the `no-auto` label to a row takes that row off the
path without touching the credential (while the posture is on, opting
OUT is the per-row lever).

## 12. Pre-end command gate (operator surface)

The pre-end command gate (
`docs/engine-law.md`): an end-role status may carry a command
gate; a pass is a precondition of entering that status. The engine is
the only face that runs it — every face (CLI, REST, MCP, A2A) routes
through it, so every face enforces it. Fail-closed: a timeout, a
non-zero exit, or a command that cannot run refuses the move as
`GATE_FAILED` (REST 409, CLI exit 4); the move is never written, the
row stays in its status, and the refusal is not an attempt (the
claim-attempt counter is not touched).

**Setting a gate (operator class only).** The gate field of the
workflow is the one field an agent cannot touch: the shared token and
the local, token-less surfaces (the CLI at the server host, the stdio
MCP host) may set it; a personal (per-agent) token is refused with
403 FORBIDDEN when the body carries the gate field — and clearing an
existing gate is refused the same way (a clear is a set with the field
absent, so it is a gate edit too). A non-gate workflow edit by the
agent class is unaffected. On the live board (the local CLI at the
server host):

    # read the current workflow, then set it back with the gate:
    liaisely board workflow get --board liaisely
    # edit the JSON: add to the end-role status (e.g. "done"):
    #   "gate": { "cmd": "/opt/checks/gate.sh" }
    liaisely board workflow set --board liaisely --workflow workflow.json

The gate object (the validation law, `docs/engine-law.md`
§3): `cmd` is the executable as an ABSOLUTE path (no PATH lookup, no
whitespace — arguments go in `argv`, one element per argument, each
≤ 1024 chars); `env` is the allowlist of SERVER variable names passed
through (identifier names, unique, ≤ 20; the engine context variables
`LIAISELY_BOARD` / `LIAISELY_TASK_KEY` / `LIAISELY_TARGET_STATUS` /
`LIAISELY_ACTOR` / `LIAISELY_TASK_NOTE` ride along always); `timeout_s` is 1..600, absent =
60. Only end-role statuses may carry a gate; a gate on any other role
is refused at set time (`WORKFLOW_INVALID`).

**Reading the gate.** Every run writes a `gate-run` event on the
task's activity log — pass AND refusal (data: `status` — `pass` /
`fail` / `timeout` / `error`, `cmd`, `argv`, `exit_code` on a plain
failure, `duration_ms`, a ≤ 512-byte `stderr_excerpt` and
`stdout_excerpt`). A gate pass also leaves one `kind=gate` artifact
on the task (ref = the run's RFC3339 timestamp) — the latest passing
run is queryable on the row. The rollup is guarded by configuration,
not by run history: when all children are terminal and the parent's
end status carries a gate, the reflex does not move the parent — it
emits `rollup-ready` with reason `gated`, and the operator ends the
parent through the gated move path.

**The failure classes (fail-closed).** `timeout` — the wall-clock
bound killed the child (its stderr, captured up to the bound, is in
the event). `fail` — the command ran and exited non-zero
(`exit_code` in the event). `error` — the command could not be
started at all (the event carries the class, never the raw error). An
`error` on the live board is an operator problem (a missing
executable, a bad path), not an agent problem: the gate's command is
the operator's program.

**Changing / unsetting.** Same surface, same class law: the operator
re-sets the workflow without the gate field. The engine re-reads the
workflow from the store AFTER the gate run (the TOCTOU guard): a
set that lands between the gate's pass and the move's write is
refused — the move is rejected with CONFLICT (`workflow changed
during gate evaluation; retry the move`), and the retry re-runs the
gate under the new definition. Nothing from a stale read is ever
applied to the move.

**The agent's side.** Nothing to do: the gate runs on the engine's
move, and a refusal is the same state-based refusal as the other move
refusals (409 / exit 4, the row stays, no attempt counted). An agent
that cannot pass the gate sits where any other law refusal puts it —
the operator's queue, reading the `gate-run` event.

## 14. Rate limits (production defaults)

Two always-on limiters guard the REST face (both are security
defaults, not opt-ins; the limiter code is `internal/api/ratelimit.go`,
the knobs `Config.RateLimit` / `Config.WaiterCap`):

- **Per-IP** — a token bucket in front of the token
  compare, keyed by the transport peer address. Production defaults:
  a burst of **512** fast requests per IP before the first refusal,
  refilling **600** tokens a minute (10 a second). A sustained caller
  under that rate is never refused; a brute-force of a token is a burst
  from one address and is throttled to the refill. The ceiling is sized
  for the trusted side of the LAN boundary (plan §21): a single-host
  deployment — the board's agents, the UI, the owner's CLI, all one
  address, often one shared token — legitimately bursts in the hundreds,
  and the old 64-token burst collateral-throttled the operator's own
  traffic. The attacker's ceiling is the refill, and 10 guesses a second
  against a random token keyspace is infeasible exactly as 1.67 a second
  was. Refusals are `429
  RATE_LIMITED` (the canonical envelope) with a `Retry-After` header.
- **Per-token** — the same two-number bucket on
  authenticated routes, keyed by the PRESENTED bearer token, hashed.
  The unit is the token: a personal token is its own bucket, the
  shared token its own bucket too, and an invalid token value still
  spends one (a brute-force of per-agent tokens is a burst from one
  value). Production defaults mirror the per-IP ones: **512** burst,
  **600** tokens a minute (10 a second). The IP limiter alone leaves authenticated
  callers unbounded (the token compare passes, then the loop runs);
  this is the stuck-agent-loop guard — a loop pinning 55-second
  long-polls with one token is throttled like any other burst, while a
  slow caller (a dispatch poll every 55 s) is never touched.
- **Long-poll waiter cap** — per board scope (the events
  route's `?board=` value; the global scope is its own pool), at most
  **32** concurrent long-poll waiters hold a connection. Past the cap,
  a new waiter degrades to the immediate snapshot of what is already
  committed (the timeout is ignored, the caller re-polls with the same
  `since`): a waiter becomes a poller, never a queue, and non-waiters
  on the board are never blocked behind held connections. The waiters
  attached are the `lia_longpoll_waiters` gauge.

`Config.RateLimit` and `Config.WaiterCap` tune these for a deployment
or a test (zero fields fall back to the defaults above); the
integration/contract test suites set both capacities large because
their subject is the engine and the wire contract, not the limiters.

## 15. Activity log growth and the compaction cycle

The engine never truncates the activity log (by law — the audit trail
must stay reconstructable), so a long-running board's data grows
monotonically. The growth is expected and by design; this section is
the operator's answer to "does this matter, and what do I do about it".

**The growth model.** Two stores, two growth paths:

| store | grows by | bounded by |
|---|---|---|
| hot DB (`data/liaisely.db`) | every board event | the retention job: `serve --retention D` runs the compact pass nightly (the quickstart "Backup + retention"); default `--retention 0` starts no job, and an unretained hot DB grows unbounded |
| archive files (`*.archive-*.jsonl.gz` + manifests) | one append-only file per compact pass | `prune --window D` (local mode): the payload is deleted only after its stored bytes verify against the manifest (sha256 + row count); the manifest survives, marked `pruned_at` — `replay` reads a pruned range as a policy hole, never a gap |

**Where to watch it.**

- `lia_db_bytes` — the on-disk DB file size in bytes, fresh per scrape
  (`/metrics`; the OTLP push carries it too, `docs/observability.md`).
  The size signal.
- `/healthz` `seq` — the global event counter. The pace signal: a fast
  seq climb with a climbing `lia_db_bytes` is a busy board, not a leak.
- The archive directory — the count and total size of
  `*.archive-*.jsonl.gz`: a growing count means compact passes are
  running (retention on); a growing total means `prune` has not caught
  up.

**The compaction cycle (backup → verify → restore → confirm).** The DB
file itself accumulates SQLite slack — freelist pages left by
compaction's hot deletes, re-used internally but never returned to the
disk. A restore of a fresh snapshot rewrites the file with none of it
(`VACUUM INTO` emits the database compactly), so the file returns to
the size of its live data:

1. **Backup.** `GET /api/v1/backup` (the shared token; a consistent
   snapshot without stopping the server, §4.1) or, local mode,
   `liaisely backup --db data/liaisely.db --to <snapshot.db>`.
2. **Verify the snapshot.** `liaisely replay --db <snapshot.db>` must be
   gapless (hot ∪ archives == 1..max). A gap means the snapshot is
   incomplete — do not restore it.
3. **Restore.** Put the snapshot where the DB lives (`data/liaisely.db`; §5) and
   restart serve. Per-agent tokens came with the DB; they work
   unchanged. A restore rolls the board back to the snapshot instant —
   events after it are not in the file, so take the snapshot and restore
   promptly (or during a quiet window).
4. **Confirm seq.** `/healthz` must report the snapshot's `seq` — the
   counter is a global PK and is never re-issued; a lower seq means the
   wrong file was restored.

**When to act.** The trigger is the operator's own size threshold —
there is no hard-coded number in the engine. A steady `lia_db_bytes`
climb past the space the deployment can hold for the board (plus headroom
for the WAL) is the case: run the cycle above. The content-side question
(the log's own size over years) is the retention job and `prune`
(quickstart "Backup + retention"); this cycle compacts the file, not
the log.

**What this is not.** No retention or truncation feature runs by
default (`--retention 0`), and the log is only ever archived, never
deleted, except the operator's explicit `prune` pass over old archive
payloads — the same law that keeps the trail reconstructable.

## 16. Owner push channel (opt-in)

The attention surfaces (the mark classes, `stats.attention`, the report)
are only visible if a human happens to look (llm-surfaces.md §4b:
"Autonomy that cannot be inspected is hope."). The owner push channel
is the deferred opt-in (product-direction.md §6): it delivers the
board's wake conditions to the operator's webhook, so the mark does not
need a human to find it.

**Off by default: unset `LIAISELY_OWNER_PUSH_URL` → no goroutine, no
outbound calls.** The board's network law is unchanged (the
`LIAISELY_OTEL` precedent: the board never phones home unless the
operator opts in). Activation is an operator action:

1. **The target.** An `http(s)` URL on `serve`:
   `LIAISELY_OWNER_PUSH_URL=https://…/webhook`. A non-http(s) value is a
   startup refusal (a push channel that cannot work must say so at
   boot). The target is operator-configured — a webhook POST with a
   small JSON envelope (or a CLI relay in front of the URL: the board
   does not know, and does not care, what answers).
2. **The envelope.** One POST per wake, deterministic (no LLM on the
   delivery path):

   ```json
   {"board": "liaisely", "task": "TASK-1", "condition": "attention-mark",
    "seq": 4527, "mark": "merged-pr: PR N merged <RFC3339-instant>, row still in in_progress",
    "at": "<RFC3339-instant>"}
   ```

   The identity fields are the task key, the board, the wake condition,
   and the trigger event's seq; `mark` rides along only when the
   condition is an attention mark (the mark's text is the payload).
3. **The wake conditions.** Three, read from the durable event log
   (a 5s tail — the same log every face reads):
   - `attention-mark` — a new or CHANGED attention mark (a
     `task-patched` whose fields carry a non-null `attention_reason`;
     the clear event pushes nothing);
   - `terminal` — a move into a terminal-role status (the workflow's
     end-role keys, workflow-agnostic — never the literal names);
   - `awaiting-merge` — a `pr-fact` entering the open state while the
     row sits in the active role (the row has entered the operator's merge
     queue).

**Board-audited, by the §4b law.** Every delivery leaves a board-visible
record in the activity log: an `owner-push` event (actor `board-push`)
with the condition, the trigger's seq, and the mark. A FAILING delivery
leaves its mark too: an `owner-push-failed` event with the failure
class (`refused` = the target answered 4xx; `unreachable` = transport
failure, timeout, or 5xx) — rate-limited to one per trigger per 5
minutes (the mark is visible, not noisy), so a dead target is found in
the log, not by looking. A delivery is never retried silently: the
failed trigger HOLDS the queue and retries on the next tick until the
target answers 2xx (one dead target stalls the queue behind it — the
documented ceiling; the upgrade path is a per-trigger skip).

**Restart-safe.** The channel's cursor is derived from its own
delivery records at startup (no new state): a trigger already delivered
is not redelivered; a trigger pending at restart (its delivery had
failed) is retried.

**What this is not.** No LLM, no templating, no retry policy knobs
(beyond the fixed 5s tick and 10s per-POST timeout), no per-board
targets (one URL, every board — the envelope carries the board key).
The push is a delivery of the board's existing deterministic facts —
the mark text is the attention sweep's own string, unmodified.

## 17. Process liveness (opt-in)

The touch-based roster (last_seen within the window, or a held
unexpired claim) cannot see a process that died mid-step: the claim
only lapses on its TTL (30 minutes by default). The agent's long-lived
board client fixes that by registering its own process.

**How it registers.** The agent's long-lived board client — the mcp
host (`liaisely mcp`), which lives for the session — sends two headers
with its requests: `X-Liaisely-Host` (its own host name) and
`X-Liaisely-PID` (its PID). The board stores them on the agent row (the
`agents` table's `host` / `pid` columns) with the same traffic that
moves last_seen. One-shot CLI commands (`task claim`, `task get`, …)
are short-lived — one process per invocation — and NEVER register: a
one-shot's own PID dies the moment the command returns, and probing it
would reap the claim on the next tick. A client that sends neither
header is unregistered (`''` / `0`) and sees no change at all — the law
is byte-for-byte today's.

**When the board probes.** Only when the registered host is the
board's own host (a single-container deployment: the board and the
agent process on the same machine). POSIX: signal 0 (the existence
check, no signal sent). Windows: OpenProcess + GetExitCodeProcess.
Another host, a missing registration, or an unknown probe answer is
fail-closed: the touch-based reading stands.

**What the probe does.** It may ADVANCE a lapse, never extend one:

- a dead PID → the claim reaper reaps the claim on the next reaper
  tick (60s by default), instead of waiting the TTL. The row's
  `claim-expired` event carries `reason: liveness`.
- an alive PID → nothing. The TTL is the arbiter; a live process with
  a stale touch (a long silent step: a test run, a build) does not
  read dead in `who`.
- the merge-wait exemption stands: a row parked on the operator's merge
  is not reaped by a dead agent's PID (that merge is the operator's
  queue, not the agent's process).

**What to look for.** `who` shows each agent's `host` / `pid` when
registered, and the reading: a dead PID reads `dead` even while it
holds a live claim (a zombie claim the reaper frees within a tick); a
live PID on, the touch-based reading's states stand (`active`
holds an unexpired claim, `parked` sits on a blocked row, `idle` is
alive and free, `dead` is the window passed with nothing held).

**Restart note.** The registration is the LAST known process: when the
mcp host restarts it re-registers (new PID) on its first request.
Between the old host dying and the restart landing, the board reads
dead and reaps the claim — that is the point.

## 18. Board health probe

`board-health` answers "is the board healthy right now?" with one read
and a verdict (docs/engine-features.md). The six checks:

1. **db-integrity** — PRAGMA quick_check over the whole file (the
   startup gate, available at runtime). A torn page degrades
   the board here first.
2. **event-log** — `retention.Verify` (the gapless law across
   the hot/archive boundary): every seq 1..max exactly once, every
   non-pruned manifest verified from disk, the high-water counter
   matching the tail (a lost newest event). Gaps are legal
   (compaction deletes; pruned manifests are range-justified).
3. **reaper** — the last successful reaper tick within 2x its cadence
   (60s). A process without a serve goroutine (local CLI) reports
   "no tick yet" as ok: the lazy reap still runs inside write txs.
4. **retention** — the effective window (board-level in seconds; 0
   inherits the server's `--retention`) vs the oldest hot event. 0
   effective = compaction off = ok. A window with an oldest event
   older than it = the compaction pass is behind.
5. **liveness** — the roster summary (counts per state). Degraded is
   the one state that is bad now: a dead agent holding a claim (a
   zombie claim; the reaper frees it within a tick, the probe says so
   now). A plain stale touch is the roster's narrative, not
   degradation.
6. **version-lag** — the deployment check (LIA-658): the binary's
   build commit (the identity `/healthz` reports) compared against the
   deploy marker (`LIAISELY_MAIN_REF`, the main SHA the deploy step
   recorded — §2; the server never learns main itself). No marker →
   ok ("no marker"); a malformed marker, an unverifiable build (a
   "dev"/unstamped binary beside a marker), or a build whose commit
   lags the marker → degraded. The incident it exists for: a serve
   built from a stale main reads degraded on its own health surface
   instead of silently serving old behavior.

**The surfaces.** `GET /api/v1/boards/{key}/health` (authenticated,
read-only; /healthz stays the cheap unauthenticated liveness probe) and
the CLI `board-health [--board B] [--db PATH]` (dual-mode like doctor:
local file or LIAISELY_URL). Exit codes: 0 = healthy, 1 = degraded,
transport/server errors ride the canonical failure.

**The verdict law.** All checks ok → `healthy`. Any check degraded →
`degraded`, naming the check(s) with a fixed-shape detail (a count, an
age, or the offending value) — a check never returns a message. The
probe writes no board state (no task, event, agent, or fact row).

**Reading a degraded verdict.** The detail names the failure class;
the fix is the operator's act (the probe never auto-repairs): a
db-integrity degradation → restore from the newest backup (the backup
surface, §4/§5 of this runbook) and restart serve; an
event-log degradation → the log is not reconstructable — restore the
backup; a stale reaper → restart serve (the tick is a process job);
retention behind → run the compact pass; a zombie claim → wait a tick
or restart; a version-lag degradation → the deployment is stale —
re-run the §2 deploy recipe from green main (or, if the deploy WAS
fresh, the marker is wrong: fix `LIAISELY_MAIN_REF` to the SHA the
binary reports).

## 19. Roster hygiene (the name-shape law and the stale reading)

The roster is the board's face for "who is here" — and a face degrades
quietly when it carries a row that is a typo, not an agent. Two laws
keep it clean. Both live in the engine (the store and the read
derivations), so no face can bypass them.

### The name-shape law (at registration)

An agent name is refused — **BAD_REQUEST naming the offending name** —
when it has leading or trailing whitespace, or a quote character
(single or double) anywhere in it. The check sits at the single choke
point every agent row passes through (the roster upsert), so every
registration path obeys it: the request touch (every authenticated
request), the mutation touch (every move, claim, and done), and the
first real request of a paired token. A refusal writes no row — the
transaction rolls back — and the engine never registers a name it would
have to mangle in a token header, a log line, or a hand-written query.

The incident it exists for: a stray shell quote landed in a name
(`'owner`), the row registered, read dead forever (its owner was
typing to a name the roster displayed twice), and the only fix was a
hand delete. A name with a quote in it is the classic
stray-delimiter artifact; the law turns the artifact into a named
client error at the door.

**The shape is precise.** Interior spaces are legal (`my agent` is a
fine name); only the padding and the quote are refused. The refusal
message names the name and the shape ("has leading or trailing
whitespace" / "contains a quote character"), so the client's author
sees the fix without a round trip.

### The stale reading (in who/roster)

Liveness already distinguishes **alive** (a touch within the 5-minute
window, or a held unexpired claim) from **dead** (the window passed).
The stale reading adds the aging axis: a roster row with **no touch in
the stale window reads `stale`** — old, not merely quiet. The window:

- **default 30 days** (the engine constant) — the global `who` reads
  it (a server-wide roster has no board to read one from);
- **the board's own window** (`boards.stale_window`, seconds) when set
  — the per-board override pattern (input cap, retention, the
  automerge bounds): `0` clears a board back to the default. Set from
  `PUT /api/v1/boards/{key}/stale-window` (operator class only — the
  window is a reading law, not a work act) or `liaisely board stale
  set --board B --seconds N`; read live on the next who/roster read,
  no restart.

**The derivations.** In `who`/`who?board=` the stale check runs FIRST
in the state derivation (stale > held > blocked > liveness): a row
past the window is stale no matter what the finer readings say (a
30-day-silent row cannot hold an unexpired claim — the claim TTL is 30
minutes — so the precedence costs no live work). The page's roster
view carries the same flag (`stale` beside `alive`), so the page's two
views never disagree.

**Stale is a reading, not a deletion.** The engine never prunes: a
stale row stays in the roster indefinitely (no auto-delete, no
grace-period delete — the operator decides). The operator's act is the
existing delete surface (`DELETE /api/v1/agents/{name}` — the
delete-refusal law stands: an alive agent or a held task is refused);
the stale flag is what makes the candidate list obvious in `who`.

**What to look for.** `who` (and the page's roster) shows `stale` on a
row that has not touched its window; a dead row next to a stale row is
the law at work (recently silent vs. long silent). A board whose roster
accumulates stale rows is the hygiene signal: the agents are gone, the
rows are not — delete them, and set the board's window shorter if 30
days is too patient for that board.
