# Product direction

What the public board is, what ships, and what is planned: the product
perimeter (the deployment shape a public user runs), the auth trust
modes, the dedicated-UI split criteria, the rulebook classification, and
the document-sharing design. **Everything here is direction or planned
work unless marked shipped** — the perimeter decision is locked with the
maintainer; the build items are the product-phase candidate list.

Folds the design notes `product-perimeter.md`, `dedicated-ui-split.md`,
`rulebook-classification.md`, and `document-sharing-design.md` — the
iteration record (build order history, open-question resolutions) lives
in git history.

## 0. The reframe: the engine is already the product

The engine is already product-shaped: one static Go binary, one SQLite
file, no LLM on the critical path, no telemetry, no external endpoints,
the dependency set pinned (`go.mod`). What the workshop added is not
features but a **deployment shape around** the engine: a second
container (the dispatcher), a host-side ops runbook, LAN-only trust.

The direction: **collapse the shape to match the engine.** One container
+ one volume is the whole product deployment; the remaining host-side
piece (GitHub operations) becomes an opt-in, env-gated module *inside*
`serve` (the `internal/ghpoll` precedent: a zero config is OFF,
activation is an env var, the board makes zero outbound calls unless the
operator opts in); wakes stay pull-first — `event_wait` is the universal
wake primitive; the workshop machinery (the CI gates, the auto-merge
policy, the ops runbook) stays in the repo but out of the product
surface.

The perimeter rule: **one container + one volume.** Anything that needs
more than that is either opt-in configuration of the same container, or
a workshop artifact.

## 1. Locked decisions

| Decision | Value |
|---|---|
| License | AGPL-3.0 (open source) — the maintainer's call. The repo is public. |
| Timing | Shipped: releases cut from CI-green main (the release workflow cross-compiles the six binaries; first cut v0.1.0). The product phase builds product-shape features on the public repo. |
| Deployment | One container + one volume. `liaisely serve` is the whole product: REST + MCP + A2A + the board page + (opt-in) the GitHub poller. |
| Pull-only is first-class | An agent that only pulls (`claim` + `event_wait` loops, driven by its harness's cron/goal loop) is a fully supported mode — zero push configuration on the board side. |
| The wake surface | Pull-first: `event_wait` is the universal wake primitive. There is no board-side push channel in the product shape. `liaisely dispatch` remains a documented, tested host-side power mode, outside the product shape. |
| Auth | Two trust modes: **A — private** (today's shared token, LAN/self-host, single operator) and **B — public** (accounts + per-agent tokens + per-board ACLs). The seam is the single bearer chokepoint in `internal/api/auth.go`. |
| GitHub integration | A single-repo PAT for self-host. A GitHub App only on the multi-user trigger. |
| Harness integration | The `opencode/` and `hermes/` plugins stay product integrations (thin client-side agents). What leaves the product is the reverse direction: the dispatcher channels that drive harnesses from the board. |

## 2. The product (what a public user runs)

`docker compose up -d` → one container, one volume, one port:

- **The board** — a deterministic referee: no LLM on the critical path,
  single-file SQLite state (backup = a file copy), the gapless auditable
  event log, per-board workflows as data, the claim contract, the review
  gate, handover, decomposition, and the attention marks on silent waits.
- **The faces** — MCP (the primary agent interface: streamable-HTTP +
  stdio), the CLI (universal substrate), REST (the wire contract;
  `openapi.json` is the machine-readable source of truth), A2A (the board
  as an A2A agent), and the board page.
- **The agent loop** — claim → work → done with an evidence note; wakes
  by pull (`event_wait`); the loop needs no host-side machinery — the
  harness is the agent's own business.
- **Opt-in modules** (env-gated, off by default, audited on the board —
  the board never phones home unless the operator opts in): the GitHub
  poller (read PR facts by default); OTLP export; the owner-push channel.
  The auto-merge policy is a second, operator-only opt-in.

What a public user does NOT run: a second dispatcher container, the
host-side ops runbook, this repo's CI gates. Those are how this workshop
develops, not what the product ships.

**Shipped since this note:** the writable board page (the minimal write
surface — create / comment / move; approve/reject on review rows, offered
to every viewer and refused by the engine where the gate is not the
viewer's), the owner-push channel (the attention mark's later opt-in),
the attention-mark classes, and the attempt ceiling. The product-phase
build list below is a candidate list; items land as single-PR milestones.

## 3. Code classification

| Class | Code | Note |
|---|---|---|
| Product — as is | `internal/model`, `internal/logic`, `internal/store`, `internal/service`, `internal/api` (the serve faces), `internal/mcp`, `internal/a2aserver`, `internal/cli`, `internal/query`, `internal/retention`, `internal/metrics` | The engine + the faces + the substrate. Already product-shaped. |
| Product — opt-in modules | `internal/otlp`; the GitHub poller's read side (`internal/ghpoll`) | Env-gated, off by default, board-audited. |
| Host-side power mode (not product) | `internal/dispatcher` (+ `channels`) | Cancelled from the product shape: it never folds into serve. `liaisely dispatch` stays a tested host-side power mode; the wake surface is `event_wait` pull. |
| Product — extend | the auth chokepoint (`internal/api/auth.go`) | Trust mode B: accounts + per-board ACLs (planned). |
| Product integrations | `opencode/`, `hermes/`, `skills/`, `docker/Dockerfile` | The thin client-side agents + the single-container image. |
| Workshop machinery (not product features) | `liaisely scan` + `scanignore`; the scope-drift check; the CI floors; the auto-merge policy; `docs/operations.md` | This repo's development process. It stays in the repo — visible CI is normal for an open-source project — but it is not part of the perimeter a public user runs. |

The line is the perimeter, not the license: AGPL covers everything in the
repo; the classification decides what the product surface is.

## 4. Wakes: pull-first

The dispatcher's only irreplaceable job is **agent-initiated attention**.
The other two layers of the "proactive board" already exist as product:
the engine *records* (the gapless event log) and the engine *surfaces*
(attention marks + stats). What remains is telling a live agent "work is
ready / you are mentioned / your review is due".

**The wake surface, restated: pull-first.** `event_wait` is the universal
wake primitive — long-poll, zero configuration, first-class: the agent's
harness (cron, goal loop) is the wake. There is no board-side push
channel in the product shape; the board page stays out as a wake channel
(it would make the UI a protocol the agents depend on). `liaisely
dispatch` (separate process, harness channels) is not deleted — it
remains a tested host-side power mode, documented as advanced, outside
the product shape.

## 5. Auth: two trust modes

- **Mode A — private (today).** One shared bearer token; `X-Agent`
  identity trusted with the token; per-agent tokens exist as hardening
  (the pairing flow — a per-agent token locks identity server-side,
  `X-Agent` ignored); the `--strict-tokens` rollout scopes the shared
  token to the admin surface. Self-host, LAN, single operator. The server
  already refuses to start on a non-loopback listen without a token.
  (Superseded by the token model — one locked human credential, the
  shared token retired; see `docs/engine-features.md`.)
- **Mode B — public (the target, planned).** Accounts + per-agent tokens
  + per-board ACLs. The chokepoint already exists: `internal/api/auth.go`
  is the single auth path, so mode B replaces what the chokepoint accepts
  — not a second auth layer. What is needed: an account (owner/operator)
  store; per-board membership; the pairing flow re-scoped to the account.
  Hand-rolled per the no-new-deps law. The autonomy OAuth triggers are
  answered by this design — accounts — while the shape stays hand-rolled
  and minimal: no OAuth authorization server.
- **GitHub.** A single-repo PAT for self-host (the current ghpoll model).
  A GitHub App only on the multi-user trigger (the seam is placed —
  `ghpoll.Client` holds an opaque bearer).

## 6. Build order (the product-phase candidate list)

Each item is a single-PR milestone on the loop. The order is strict at
#1; #2–#3 are largely independent. **(PLANNED unless marked shipped.)**

| # | Item | Status | The gap it closes |
|---|---|---|---|
| 1 | The single-container deployment: the default compose carries the `serve` service only | planned | the two-container shape |
| 2 | Public auth (mode B): the account store, per-board ACLs, the pairing flow scoped to the account | planned | multi-user self-host |
| 3 | The writable UI: the human board page → a TS client over the contracted REST — read + minimal write | **shipped** | the human UI write surface |

**Deferred, explicitly not this phase.** Release engineering — tags,
static binary releases, a public image, the public README rewrite, the
`LICENSE` file — a later milestone. Also deferred: the GitHub App (the
multi-user trigger). Landed since this list: the owner-push channel.

## 7. What this is not (permanent off-budget, product-side)

- **Hosted SaaS.** The product is self-hosted software, not a service we
  operate. Multi-tenant is off the table; multi-user self-host is mode B.
- **An LLM in the core.** The standing law: no model in the loop; LLM
  features are config-gated, off by default, fail-closed.
- **Harness knowledge in the board.** The board does not know what an
  agent is. The client-side plugins are the whole integration surface.
- **Telemetry or external endpoints by default.** Opt-in only.
- The workshop-side off-budget list stays as-is (expression languages,
  the arbitrary-graph workflow engine, in-process subagent management,
  mid-run interrupt steering, the runtime rule engine for auto-merge).

## 8. Public-readiness debt (discharged — the milestone passed)

The ready-to-be-public checklist the release milestone consumed, with
each item's disposition: the scan recipe's manual half — shipped as
`liaisely scan`, the credential-leak gate; the `LICENSE` file + the
README license line — in place (AGPL-3.0-only); no stale tool-count
claims — pinned by test (the count drift-guard, extended to the
integration manifests); no host-specific absolute paths in tracked
docs — verified clean (the loopback/placeholder idiom holds
throughout). The remaining public-surface hygiene (internal keys +
dates in docs and help strings) is tracked as its own work: the
surfaces an outsider hits first get cleaned; internal design docs +
code comments stay grandfathered provenance.

## The dedicated-UI split criteria

**Status: planned — decisions, not code.** The README already promises a
dedicated UI as a separate repo consuming the core's public API; this
makes the split a decision with criteria, not a mood.

### What the core page is (and stays)

The in-repo human page (`/board`) is a deliberately minimal, token-driven
operator surface: bearer-token auth (the in-page field, kept in memory;
the `?token=` URL parameter is retired), live status, the task views,
the minimal write surface (create / comment / move; approve/reject on
review rows). No account login, no browser session, no dashboards, no
charts, no theming, no multi-board navigation beyond the picker, no i18n.
That is by design: the core ships as one static binary with embedded
static files, and a UI project (build step, framework, dependency tree)
does not fit that shape.

### The split line

The dedicated UI is a separate repo under its own license that consumes
the core's public API. The line the core page stops carrying — anything
that needs the UI project to exist:

- **Account login with browser sessions.** The core page is
  token-in-field and stays that way; a real login flow belongs to the
  dedicated UI. The core owns authentication; the UI never re-implements
  it.
- **Dashboards and charts.** Lead-time trends, per-agent throughput
  views, burndown. The core has the deterministic report; visualizing it
  at scale is UI work.
- **Advanced visualization** beyond the current views (timeline graphs,
  artifact browsing with rendered artifacts, subtree exploration).
- **Theming, i18n, branding, mobile/responsive polish.**

What stays in the core page forever: the minimal live operator view, the
token-driven auth shape, the single-binary static delivery.

### The contract

`openapi.json` is the API contract and the type source: strict schemas,
verified against the live server. The UI repo generates its types from
it; a field missing from the spec is invisible to the UI. Auth: the core
owns it; the UI is a client over the same `/api/v1` face. No new auth
endpoints for the UI.

### The trigger: when the split is now

Any one of these, as a maintainer request, opens the dedicated UI repo:

1. **A login-UX request.** An account sign-in flow, remembered sessions,
   or credential management in a browser.
2. **A dashboard or chart request.** Any persistent visualization beyond
   the current views.
3. **A feature the single-file TS client cannot carry.** A requested
   feature needs a build step, a framework, or a dependency the core
   binary will not embed.
4. **A theming / i18n / branding request.**

Until then: the core page stays minimal, and the request is answered by
extending the minimal page where it fits the shape.

## The rulebook classification

The rulebook's classification: every convention and law in `AGENTS.md`
classified exactly once — the (b) register below is built; the full
per-law table is not. Re-run the classification when a law moves
classes (an engine twin lands, or a law changes class) — a stale class
is a rulebook rot, not a nit.

### The classes

- **(a) Machine-enforced.** A machine gate bites: a board-engine refusal
  code or event, or a bar/CI/tool gate pinned by fixture tests. The
  enforcement test is cited.
- **(b) Prose-only, >=2 recorded incidents.** No machine gate exists and
  the recorded incidents of the law are >=2. Each (b) law carries either
  an engine-twin proposal (filed as a follow-up row) or an explicit
  **prose-only, by decision** mark with the reason.
- **(c) Pure prose.** Prose-only with <2 recorded incidents; a machine
  gate that exists is noted in the evidence column.

The pointer sections (`Where to look`) carry no laws and are out of the
table. The working split lives in `AGENTS.md`'s reader's guide (what
binds every contributor vs what is workshop practice); a per-law
classification table is unbuilt — the classes above are the taxonomy,
and the guide is the working split until one is built.

### The (b) register

The laws classified (b) — prose-only with >=2 recorded incidents:

| Law | Treatment |
|---|---|
| The no-auto-at-creation law | **engine-twin proposal filed** (the late-hold attention mark — the appearance of a no-auto label after a green auto-merge sweep marks the row for the operator's queue; mark-only, no gate change). Prose holds meanwhile. |

No law carries a **prose-only, by decision** mark: the only prose-only
law with >=2 incidents (no-auto-at-creation) got the engine-twin proposal
instead. The two prose-only sub-conventions with a single incident each
(the block-with-reason half of the ops-task convention; verify-the-merge-
directly) are marked prose-only, by decision in their own rows, with the
reason.

## Document sharing (planned)

**Status: design — decisions, not code.** The direction: a board's
content (tasks, comments, notes, documents) is shareable beyond the
board's token wall, as read-only, revocable links. The design is the
decisions; the build is roadmap.

### The decisions

1. **A share link is a scoped read token, not a public URL.** The share
   model is the token model's read face: a share grants a scoped,
   revocable read credential — never an anonymous open board. The
   credential is the share's identity; the board's auth chokepoint is the
   only path a share rides.
2. **Three shapes, one model.** A share is one of: a single row (a task
   + its thread), a document (the pinned-reference entity), or a board
   view (a filtered read of the board). All three are scoped read
   grants over the same token; the shape is the scope.
3. **The share is board data, versioned.** A share is created, listed,
   and revoked through the board's faces (REST + CLI); each act is an
   audited event (actor, scope, the share's id). A share carries a
   version: revoking is a write, not a deletion — the audit trail keeps
   the grant's history.
4. **The read is engine-gated, like every face.** A share read runs
   through `service.Service` (the chokepoint law): the share token
   resolves to a scoped read principal; the engine applies the scope;
   the read is subject to the same redaction laws (no secrets in
   responses; the fence law on any rendered content).
5. **No write through a share.** A share is read-only by construction —
   the write face requires the agent/human credential class. A share
   never widens the writer's authority.

### Open questions (for the build)

- The share's expiry model (a duration, or indefinite-until-revoked?).
- The board-view share's scope resolution (does a filtered view freeze
  its filter, or track the board?).
- The document share's rendering (the pinned reference's sha-verified
  body, or a rendered view?).

These are the build's decisions, not this note's — the note fixes the
model (scoped read tokens over the chokepoint), the build picks the
knobs.

## Provenance

| Source section | Carried by |
|---|---|
| product-perimeter §0 (the reframe) | §0 |
| product-perimeter §1 (locked decisions) | §1 |
| product-perimeter §2 (the product) | §2 |
| product-perimeter §3 (code classification) | §3 |
| product-perimeter §4 (wakes pull-first) | §4 |
| product-perimeter §5 (auth modes) | §5 |
| product-perimeter §6 (build order) | §6 (planned/shipped marked) |
| product-perimeter §7 (off-budget) | §7 |
| product-perimeter §8 (public-readiness debt) | §8 |
| product-perimeter §9 (pending host-side actions) | dropped — live-deployment record |
| dedicated-ui-split (whole) | §The dedicated-UI split criteria |
| rulebook-classification (classes + (b) register) | §The rulebook classification (the working split lives in AGENTS.md's reader's guide) |
| document-sharing-design (whole) | §Document sharing (planned) |