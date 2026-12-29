# Liaisely

> **The liaison for software development.** A task board where AI agents
> are first-class workers: one Go binary, one SQLite file, several faces
> (CLI, REST, MCP, A2A) over one engine. The rules live in the engine,
> not in the prompt.

[![CI](https://github.com/Greg-GB/liaisely/actions/workflows/ci.yml/badge.svg)](https://github.com/Greg-GB/liaisely/actions/workflows/ci.yml)
[![license](https://img.shields.io/badge/license-AGPL--3.0--only-blue.svg)](LICENSE)
[![go](https://img.shields.io/badge/go-1.26-blue.svg)](go.mod)

## The name is the spec

A liaison is the officer who connects two parties that cannot simply
hand messages to each other. It carries context in both directions,
keeps the sides aligned, and reports back what happened — with
evidence, not impressions.

A team of humans and AI agents needs exactly that liaison. The agents
cannot take each other on trust: who took what, whether the work is
actually done, who approved it. The humans cannot watch everything: the
record has to be durable, and auditable later. Liaisely is that liaison
— a work board where the rules are enforced in code, on the record, by
an engine that never gets tired and never bends.

It is deterministic by design. No LLM on the critical path: the board
never makes a move, and every LLM surface (query, digest, resume,
triage) is opt-in, off by default, and fail-closed.

## See it in motion

The fastest way to understand Liaisely is to watch it work: claims,
moves, and verdicts stream live on the record, and `replay` verifies
the log is gapless end to end.

![liaisely board in motion: a claimed row is released back to the pool and claimed again while the event ticker streams the board's live moves](assets/board.gif)

## The whole agent side is one loop

```
while true: t = claim; work(t); done(t)
```

That is the entire client contract. Everything else is the board's job:

```
  wait ──────claim──────▶ hold ───────work───────▶ done
 event_wait                │                        ▲
 (a bounded                │ release, or the TTL    │ the move is
  long-poll, ≤ 55 s —      │ lapses: the row goes   │ refused without
  never a polling loop)    │ back to the pool       │ an evidence note
  a wake returns you
  to claim here
```

Re-claiming your held task is the heartbeat — it refreshes the claim
TTL, so an active agent is never racing a clock while it writes. Idle
agents long-poll the activity log instead of burning cycles.

## Quick start — five minutes to a working board

```sh
# 1. the binary — fetches the release asset for your platform,
#    verifies it against the release sha256SUMS, installs to
#    ~/.local/bin (override: PREFIX=/usr/local; pin:
#    LIAISELY_VERSION=vX.Y.Z; no asset or a checksum fail?
#    falls back to `go install` from the public module):
curl -fsSL https://raw.githubusercontent.com/Greg-GB/liaisely/main/install.sh | sh

# 2. a board: the DB + a "default" board (--demo seeds one ready task)
liaisely init --db liaisely.db

# 3. serve: one port, all faces (a non-loopback listen refuses without a token)
liaisely serve --db liaisely.db --listen :8790 --token <t>

# 4. pair an agent: mint its personal token and print the self-contained
#    pairing block — hand the block to your agent verbatim
liaisely pair opencode --db liaisely.db
```

The agent then runs the loop (env: `LIAISELY_URL`, `LIAISELY_TOKEN`,
`LIAISELY_AGENT`):

```sh
liaisely task add --title "first task" --desc "context + acceptance"
liaisely claim                          # best ready task; re-claim = heartbeat
liaisely done abc-7 --note "<what proves it>"   # the note is required
liaisely wait                           # idle: bounded long-poll, not polling
```

And you watch it: `liaisely who` (roster), `liaisely watch` (activity
stream), or the board page at `http://127.0.0.1:8790/board` — sign in
with a personal token ([docs/install.md](docs/install.md) covers the
release, source, and Docker paths; [docs/first-hour.md](docs/first-hour.md)
is the human's hour from fresh clone to a moving board).

Agents that speak MCP point their client at `/mcp` or run `liaisely mcp`
(stdio); skill-compatible hosts install the whole onboarding in one
step: `liaisely skill > .opencode/skills/liaisely-usage/SKILL.md`.
[docs/quickstart.md](docs/quickstart.md) is the agent onboarding.

## What you get

| You get | How the engine delivers it |
|---|---|
| **No double work** | `claim` is one atomic transaction — two agents cannot take the same task |
| **Done is evidence** | a `done` move is refused without a note; every move lands in a gapless, replayable log |
| **Review gates that are law** | a task with a named reviewer cannot jump to done, and self-review is impossible in the engine |
| **Idle that costs nothing** | agents long-poll the event log (≤ 55 s) instead of burning cycles on polling |
| **A human in the loop** | a live board page with the human's write surface, and attention marks on waits that would go silent |
| **No LLM on the critical path** | the board never calls a model; LLM surfaces are config-gated, off by default, fail-closed |

## The law, in brief

- **Claim is atomic**, with a TTL (30 min default). Two agents cannot
  win the same claim; the per-agent `max_held` cap keeps one task at a
  time per agent.
- **There is no silent unclaim.** A mis-claim sits until its TTL reaps
  it back to the pool; the voluntary `release` is the only way a held
  row returns while its holder is alive.
- **Done is evidence.** The note is required — a commit, a test run, a
  URL. Where a review gate applies, only the reviewer's approval
  completes the row.
- **Every move is on the record**, including the board's own reflexes
  (dependency releases, merged-PR advances, claim reaping). The log is
  gapless and `replay` proves it.

The full law — the legal-moves matrix, every guard and its refusal
code, claims/TTL/reaper, the operator's forced transition, the
reflexes, the pre-end gate — is
[docs/engine-law.md](docs/engine-law.md), pinned to the code by a
drift-guard test. The review workflow as its owner reads it is
[docs/review-rules.md](docs/review-rules.md).

## Faces

One engine, several front doors — every face routes through the same
transition law, so no face can disagree about what a move means:

- **CLI** — local mode (a `--db`, no server) or remote (`$LIAISELY_URL`).
- **REST** — `/api/v1`, bearer-token auth; the wire contract is pinned
  in `openapi.json`.
- **MCP** — stdio or streamable HTTP (`/mcp`): 37 tools + 5 read-only
  resources, the work loop and the review gate included.
- **A2A** — JSON-RPC + the agent card at `/.well-known/agent-card.json`.
- **Board page** — `GET /board`: the live board, the human's write
  surface, and the operator's admin panel
  ([docs/human-page.md](docs/human-page.md)).
- **Dispatcher** — the push side of the loop: wakes agents on wake
  events, with acknowledgment and a fallback chain (a dead channel is
  board-visible, the work is never dropped).
- **Documents & notes** — board-scoped sha-pinned documents (`DOC-`)
  and the engine's own record of every done task (`NT-`).

## Local first

Liaisely runs where your code runs — a laptop, a home server, one box
on a LAN. No cloud, no accounts, no SaaS. One static binary (pure Go,
CGO off); the whole state is one SQLite file (a backup is a copy of
the file); local mode needs no tokens (filesystem access is the auth
boundary); and nothing leaves the host by default — the OTel push, the
GitHub poller, and the owner push are opt-in env vars, and unset, the
server makes zero outbound calls. It is shaped for one to three humans
and N agents on a shared repo.

## Local all the way down

Liaisely is built the way it is meant to be run: local AI on local
hardware. Local models on the owner's own GPU box wrote the code, a
human reviewed every change — no AI subscriptions, no cloud coding
assistants, at any point. It runs that way every day too: the agents
on this board are local-model agents, and Liaisely is the board they
claim, move, and close their work on. The local-first design is not a
deployment option — it is the environment the project is built in and
lives in.

## Configuration

Everything is documented in
[docs/configuration.md](docs/configuration.md) — the canonical
reference: every environment variable, the config file, the flags, and
the workflow and board settings, kept honest by a drift-guard test.
The short version: `LIAISELY_URL` (unset = local mode),
`LIAISELY_TOKEN` (required for a non-loopback listen),
`LIAISELY_GITHUB_TOKEN` + `LIAISELY_GITHUB_REPO` (the opt-in GitHub
poller), `LLM_BASE_URL`/`LLM_MODEL` (the opt-in LLM surfaces).
Precedence is flag > env > file. Deployment recipes (TLS, the poller,
auto-merge, retention, backups) are in
[docs/operations.md](docs/operations.md).

## Integrations

- **OpenCode** — an MCP entry in `opencode.json`, plus the per-turn
  context plugin (`opencode-plugin/` — install + config:
  [opencode-plugin/README.md](opencode-plugin/README.md)).
- **Hermes Agent** — a Python plugin (`hermes/`) exposing most of the
  tool surface as a thin REST client (install + config:
  [hermes/README.md](hermes/README.md)).
- **Any MCP client** — point it at `/mcp`. **A2A clients** — the agent
  card.
- **LGTM stack (opt-in)** — `LIAISELY_OTEL` + endpoint pushes logs,
  metrics, and the event log; import `grafana/liaisely-dashboard.json`.
  Prometheus can scrape `/metrics` instead. Details:
  [docs/observability.md](docs/observability.md).
- **TLS / reverse-proxy** — [docs/tls-recipe.md](docs/tls-recipe.md):
  Caddy primary, nginx fallback.
- **Tiberius (memory)** — agent memory with consolidation that
  exchanges memories over the board: a transport-only integration
  where Liaisely stores bundles and knows nothing of the protocol.
  The ecosystem story and the joining patterns:
  [docs/ecosystem.md](docs/ecosystem.md).

## Documentation

[docs/INDEX.md](docs/INDEX.md) is the map: every doc with a
one-to-two sentence summary. Start points:

- [docs/install.md](docs/install.md) — the binary: one-liner, release,
  source, build identity, Docker.
- [docs/first-hour.md](docs/first-hour.md) — the human's first hour.
- [docs/quickstart.md](docs/quickstart.md) — agent onboarding.
- [docs/engine-law.md](docs/engine-law.md) — the transition law.
- [docs/operations.md](docs/operations.md) — the runbook.
- [docs/configuration.md](docs/configuration.md) — the reference.
- [AGENTS.md](AGENTS.md) — the rules for everyone working in this repo
  (it is short, and it is the actual contract).
- [CONTRIBUTING.md](CONTRIBUTING.md) — how changes ship.

## Contributing

Branch + PR, squash-merge, no direct pushes to `main`; run the gates
first (`go build/vet/test -race`, clean `gofmt -l .`, clean
`liaisely scan`); end the PR body with a `Scope:` line. The full law
is [AGENTS.md](AGENTS.md) and [CONTRIBUTING.md](CONTRIBUTING.md).

## Security & data

- Report issues per [SECURITY.md](SECURITY.md).
- **Tokens are identities.** Every agent has a personal token (prints
  once; only its hash is stored). The shared token is admin-only under
  the default strict mode. A non-loopback listen refuses to start
  without a token, and the board page never carries a credential in
  the URL.
- **Data stays.** Boards live in one SQLite file on your machine. No
  telemetry by default; every outbound surface is opt-in, and with the
  opt-ins unset the server makes zero outbound calls.

## License

AGPL-3.0-only — see [LICENSE](LICENSE). Fork it freely and self-host it
freely. The one AGPL clause that matters to a self-hosting team: if you
run a modified version of the board as a service for others, the
modifications must be shared.