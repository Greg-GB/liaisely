# Architecture

One Go binary, several faces, one engine. The core is a deterministic
referee: no LLM in the critical path, no model in the loop. Every LLM feature
is config-gated, off by default, and fail-closed — the deterministic path
never calls an LLM.

## Faces

All faces (CLI, REST, MCP, A2A) drive the same transport-neutral engine
contract (`service.Service`), so no two faces can disagree about what a move
means. They all return the same canonical error envelope.

| Face | What it is | Where |
|---|---|---|
| `serve` | Board server: REST API + MCP streamable-HTTP (mounted at `/mcp`) + A2A agent server, one port. | `internal/api`, `internal/mcp`, `internal/a2aserver` |
| `mcp` | stdio MCP host — the same engine over stdio, against a local DB or a remote board. | `internal/mcp` |
| CLI | Substrate: one subcommand per MCP tool, read-only extras (`board create/list/stats/get/set/workflow/export/automerge`, `log`, `watch`, `wait`, `who`, `attention`, `summary`, `health`, `metrics`, `digest`, `report`, `export`, `backup`, `doctor`, `board-health`, `scan`, `scope`, `trailer`, `skill`, `config`), and a local (offline) mode. | `internal/cli` |
| `dispatch` | Event-driven dispatcher: a disciplined consumer of the board event log that turns board state into agent attention (wakes by capability). Push is attention, never assignment — the dispatcher wakes, the engine decides. | `internal/dispatcher`, `internal/dispatcher/channels` |
| `pi` extension | The pi coding-agent face (TypeScript, not Go): the work loop as first-class pi tools over the REST face — env-only config, no hardcoded values. Not a process of the server; it lives in the agent's extension dir. | `pi/` |

Front doors live in `cmd/liaisely`: `serve`, `mcp`, `dispatch`.

## Engine data model

- **Workflows are data, not code.** Statuses, transitions, and roles are
  declarative (`model.Workflow`). The two built-ins share seven statuses —
  `backlog → ready → in_progress → done`, plus `review`, `blocked`,
  `cancelled` — and differ only in `review.gated_by`:
  - `w1` (`W1Default`): `gated_by = "none"`. `done` requires a note.
  - `w2` (`W2ReviewGated`): `gated_by = "reviewer"`. A direct active→done is
    refused when the task carries a reviewer; the path is
    active→review→approve→done.

  A new workflow is a JSON file or a `model.Workflow` literal, not a code
  change. The whole transition law — roles, the legal-moves matrix, every
  guard and its refusal code — is stated in [`engine-law.md`](engine-law.md);
  authoring a custom workflow (the schema, the validation law, the
  change-safety law) is [`workflow-authoring.md`](workflow-authoring.md).
- **Claims + TTL.** Claiming moves a task `ready → in_progress` (the built-in
  `ClaimConf`: `TTLMin 30`, `MaxHeld 1`). Claims expire and re-claim is
  idempotent. A blocked row's claim is not heartbeatable and the reaper never
  touches a blocked row.
- **Optimistic concurrency.** Every task carries a `version`; every mutating
  PATCH must send it or it is rejected.
- **Mentions.** `@agent` in a task comment is a structured event (the comment
  `at` field), not parsed prose — it drives the dispatcher's wakes.
- **Gapless activity log.** Every change appends to a monotonic `seq` event
  log; replay verifies the log is gapless; retention compacts (a move, never
  a drop) so the audit log stays reconstructable.
- **Identity.** A shared bearer token for the board, per-agent tokens, and a
  capability registry (free-form operator-registered tokens such as `go`,
  `review`) that the dispatcher routes wakes against.
- **The roster is two scopes (multi-board).** The `agents` table is
  server-wide configuration (capabilities, personal tokens, global
  first/last seen); `board_agents` is the per-board fact — one row per
  (board, agent), stamped by every request the agent makes to that board
  (the per-board touch). The board-scoped roster (`who?board=`,
  `Core.WhoBoard`) derives liveness from the per-board touch: an agent
  alive elsewhere that has not touched the board in the window is dead on
  it. The dispatcher's R4 wake reads the board's own roster — a wake on
  board A never routes to an agent that is not alive on A (the
  cross-board refusal); the aging tick keeps the global roster because it
  re-pings a NAMED agent (delivery to a known channel, not routing).
- **Process liveness.** The touch-based reading cannot see a
  process that died mid-step, so the agent's LONG-LIVED board client —
  the mcp host, which lives for the session — registers its own
  `host:pid` with the liveness traffic (the
  `X-Liaisely-Host` / `X-Liaisely-PID` headers). One-shot CLI commands
  are short-lived (one process per invocation): their own PID would
  read dead the moment the request returns, so they never register — a
  client that does not register is byte-for-byte untouched. The board
  probes the PID only when the registered host is the board's own host
  (a single-container deployment): POSIX signal 0, Windows
  OpenProcess. The probe may ADVANCE a lapse, never extend one — a dead
  PID lets the claim reaper reap the claim on the next tick instead of
  the TTL; an alive PID changes nothing the TTL does not already do,
  and the TTL remains the arbiter. Fail-closed everywhere: unregistered,
  a different host, or an unknown probe state leaves the touch-based
  reading intact. The `who` readout gains the distinction: a dead PID
  reads dead even while it holds a live claim (a zombie claim the
  reaper frees within a tick); a live PID keeps a stale touch from
  reading dead (a long silent step is not a death).

## Package map

| Package | Owns |
|---|---|
| `cmd/liaisely` | The static binary and its front doors: `serve`, `mcp`, `dispatch`. |
| `internal/api` | Serving-face HTTP handlers: REST routes, board listing, agent config + token routes, events stream, `/health`, `/metrics`, `/otlp`. |
| `internal/mcp` | The MCP face: the two transports — stdio (`liaisely mcp`) and streamable-HTTP (mounted at `/mcp`). |
| `internal/a2aserver` | The A2A face: the board exposed as an A2A agent — agent card + JSON-RPC (`message/send`, `message/stream`, `tasks/get`, `tasks/list`, `tasks/cancel`). |
| `internal/cli` | The CLI substrate: one subcommand per MCP tool, read-only extras, and local (offline) mode. |
| `internal/service` | The transport-neutral engine contract (`service.Service`); `Core` is the in-process engine behind local CLI mode, the stdio MCP host, and `serve`. |
| `internal/logic` | The engine's rules: transition validation and artifact-reference validation (kind + ref shape checked on write), the attempt ceiling on the claim paths (a flapping row force-blocks [ops] at its board's `claim.max_attempts`, autonomy §4a), the long-poll event wait (the bus wakes on any seq advance, the durable log is re-snapshotted — the filtered wait reuses the loop with a filter-aware load, so non-matching events are skipped without resetting the cursor), plus the serve-driven ticks — the claim reaper and the attention sweep (the needs-attention mark on silent waits, autonomy §4b; no auto-moves). |
| `internal/model` | Core domain types (`Workflow`, `Status`, `Task`, `TaskState`, capabilities, pages) and capability-set normalization. |
| `internal/store` | Persistence: the tasks table (single source of truth), the gapless `seq` event log, the A2A join table (its own id + state space), identity — the global `agents` table and the per-board `board_agents` liveness rows. |
| `internal/dispatcher` | The event-log consumer that turns board state into agent attention; runs as `liaisely dispatch`, degrades gracefully. Tagged: `//go:build dispatch` — a host-side power mode outside the default build (the standing bar never compiles it; the tagged CI job runs its suite). |
| `internal/dispatcher/channels` | Wake-channel implementations: `opencode` + `hermes` (HTTP), `tuiws` (stdio child). Tagged like the parent package. The surface is frozen: fixes only, no new channels — the dispatcher is host-side power mode, outside the product shape (docs/operations.md, the wake-channel inventory). |
| `internal/ghpoll` | The GitHub integration: the pull-only PR-fact poller (the read gate), the auto-merge policy (the write act, green-gates-only), and the GitHub App credential mode (a self-refreshing installation token serving both). |
| `pi` | The pi extension (TypeScript): `config.ts` (env-only config resolution — no defaults, fail-closed) and `liaisely.ts` (the 13 work-loop tools over the REST face); the test suite (`test/`) runs a real scratch board — temp DB, loopback serve, throwaway token. |
| `internal/query` | Read/query helpers over the store. |
| `internal/llm` | The config-gated LLM substrate (today the optional triage rationale); the deterministic path never calls it. |
| `internal/digest` | The digest writer: a deterministic rollup plus an optional prose layer. |
| `internal/report` | The deterministic time-series rollup: lead/cycle per done task, p50/p90 per agent and board, throughput by UTC day, the oldest waiting row — a pure one-pass replay over the event log, no LLM. |
| `internal/resume` | Resume summaries: rebuild a successor session from a task's activity + comments. |
| `internal/retention` | Log retention + archive compaction (a move, never a drop) so the hot DB stays bounded over months. |
| `internal/metrics` | Hand-rolled Prometheus-text metrics registry (no external dependency). |
| `internal/otlp` | Hand-rolled OTLP/JSON export, opt-in via `LIAISELY_OTEL` (off by default). |
| `internal/scan` | The credential-leak scanner: key shapes + high-entropy over what a push would expose — the `scan` gate of the standing bar (hand-rolled, stdlib only). |
| `internal/scope` | The scope-drift law: the task's declared path globs vs. the PR's changed files, the protected trio (go.mod, go.sum, openapi.json) in no task's scope — the `scope check` CI surface. |
| `internal/briefing` | The deterministic briefing pack: a task, its dependency summaries, its recent events, and the board's law, composed as the wake context — a pure function of the values the service read. |
| `internal/why` | The deterministic decision-trace composer (the review-rules rollout, R1): a row's current review decision beside the chronological chain of the events that explain it — the "why did this merge / wait / need review" surface, a pure function of the row and its event log (no new state). |
| `internal/exportview` | The board-export views (JSON, CSV, HTML) under the golden-export law: a byte-stable pure function of the board state, no wall-clock fields, self-contained HTML. |
| `internal/intent` | The deterministic intent layer of the ask surface: the versioned rules that map a natural-language question onto the underlying READ call (a matched question runs the read directly, no LLM). |
| `internal/markdown` | The hand-rolled markdown renderer for the artifact render route: a small documented subset, escape-first, so the output is safe by construction (no dependency). |
| `internal/ownerpush` | The opt-in owner push: deterministic delivery of a small trigger envelope to the operator's URL (off by default — the board never phones home unless the operator configures it; no LLM on the delivery path). |
| `internal/pairing` | The pairing block: one rendered source (the Prompt) that every surface — the `liaisely pair` verb, the board page's card, the docs — renders the personal-token handoff from. |
| `internal/summary` | The one-call board read: the actor's active rows, the pending-decision window, the roster, and the board's counts, composed deterministically from the existing reads. |
| `internal/template` | The task template: the JSON skeleton shape (ParseTemplate's validation law) and the fill semantics (flag > template). |
| `internal/trailer` | The no-`Co-authored-by`-trailer law as a check: a trailer in the PR's title+body or in any commit message between the PR's base and head is a hit. |

## Repository layout

Beyond the `internal/*` packages the Package map above pins, the
repository carries the faces that are not Go packages of the server —
plugins, skills, dashboards, and docs:

```
cmd/liaisely/          main: version stamp + cli dispatch
internal/model/        domain types, workflow definitions (W1/W2)
internal/store/        SQLite (modernc, pure Go) + schema migrations v1..v31
internal/logic/        the engine: claim contract, workflow law, reflexes, reap
internal/service/      Service interface (one engine, every face)
internal/api/          REST + MCP + A2A faces, auth, human board page
internal/mcp/          stdio MCP host
internal/a2aserver/    A2A JSON-RPC + agent card
internal/cli/          the CLI substrate: one subcommand per MCP tool, read-only extras, local (offline) mode
internal/dispatcher/   event consumer + aging tick (R1..R6), routing, triage
internal/dispatcher/channels/  wake adapters: opencode, hermes, tuiws, noop
internal/ghpoll/       GitHub poller (pull-only) + auto-merge policy; GitHub App credential mode
internal/query/        read/query helpers over the store
internal/llm/          LLM client + T1 triage (off by default)
internal/digest/       the digest writer: deterministic rollup + optional prose layer
internal/report/       the time-series rollup: ready waits, in_progress clear speed, throughput trend
internal/resume/       resume summaries: rebuild a successor session from activity + comments
internal/retention/    log compaction to immutable .jsonl.gz archives
internal/metrics/      per-agent flow metrics (hand-rolled registry)
internal/otlp/         OTLP/JSON push for LIAISELY_OTEL (hand-rolled, no dep)
internal/scan/         credential-leak scanner: the `scan` gate (hand-rolled, no dep)
internal/scope/        the scope-drift law: task globs vs. a diff, the protected trio (`scope check`)
internal/briefing/     the deterministic briefing pack: task + dependencies + recent events + the board's law
internal/exportview/   board export views (JSON/CSV/HTML): byte-stable, no wall-clock fields
internal/intent/       the ask surface's deterministic intent rules (matched question → the READ call)
internal/markdown/     hand-rolled markdown renderer for artifact rendering (escape-first, no dep)
internal/ownerpush/    opt-in owner push: trigger envelopes to the operator's URL (off by default)
internal/pairing/      the pairing block: one rendered source for the personal-token handoff
internal/summary/      the one-call board read: active rows, attention window, roster, counts
internal/template/     task templates: the JSON skeleton law + fill semantics (flag > template)
internal/trailer/      the no-Co-authored-by-trailer check (PR title+body + base..head commits)
grafana/               LGTM dashboard import
hermes/                Hermes Agent plugin (Python)
opencode-plugin/       OpenCode per-turn context plugin (TypeScript)
skills/                the liaisely-usage skill (agent onboarding)
docs/                  runbooks, design notes
```
