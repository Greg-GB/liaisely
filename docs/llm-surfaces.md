# LLM surfaces

The board's LLM-facing surfaces and the safeguard model that makes an
autonomous flow safe: the deterministic ask-intent layer, the autonomy
safeguards, the A2A watch deadline, and the client plugin surfaces
(context injection and the mutating verbs with the one-retry law).

Folds the design notes `ask-intents.md`, `autonomy-design.md`,
`a2a-watch-deadline.md`, `plugin-context.md`, and `plugin-verbs.md` —
the iteration record (build order, test plans) lives in git history.

## The deterministic intent layer (ask intents)

A natural-language question that IS one of the board's read intents runs
the underlying read call directly — no LLM, no state, no events. The LLM
(E5) stays for everything else: a no-match question falls through to it
byte-for-byte, or to the verb list where the LLM surface is absent.

### The law

1. **Rules are data.** The rules live in `internal/intent/rules.json` —
   a versioned, embedded file. A rule: a pattern, an action naming an
   EXISTING read call (`list`, `get`, `who`, `attention`), and arg
   templates built only from validated captures or literals. Adding an
   intent is a data change (a data-only PR): zero engine change. The
   file is a build input — a broken file is a build error (init panics,
   the test suite pins the load), never a runtime path.
2. **The question must BE the intent.** Patterns are fully anchored:
   `^\s*<phrase>[.!?]?\s*$` (case-insensitive, trailing
   punctuation/whitespace tolerated). Leading conversational noise or
   trailing text = no match — a compound question is not answered by
   answering half of it.
3. **Args validate against the board's own vocabulary.** A rule whose
   literal or captured args do not stand in the board's workflow
   statuses (status args) or key shape `<prefix>-<n>` (key args) does
   not match — never a guess. The `$actor` reference (the acting
   identity, resolved at execute time) may stand in the dedicated
   actor slot or a name-class slot (`myqueue`: `assignee=$actor`); an
   empty actor is a NAMED refusal at execute time, not a no-match —
   the question was a good one, the identity is the missing piece.
4. **Fail-closed.** No match → the caller's answer: the E5 LLM
   surface where it exists, the verb list (`intent.VerbList()`) where
   it does not (CLI exit 0, MCP non-error content). A matched rule
   runs exactly one existing call; the call's own named error passes
   through. The intent layer adds no state and emits no events — all
   four actions are reads.

### The v1 intents

| Question (exact) | Action | Args |
| --- | --- | --- |
| `what's blocked` / `what is blocked` | `list` | `status=blocked` |
| `what's ready` / `what is ready` | `list` | `status=ready` |
| `who's alive` / `who is working` | `who` | — |
| `status of <KEY>` / `status for <KEY>` | `get` | `key=<KEY>` |
| `what's in review` / `what is in review` | `list` | `status=review` |
| `what's in my queue` | `list` | `assignee=$actor` |
| `what needs my attention` | `attention` | `actor=$actor` |
| `what's in progress` / `what is in progress` | `list` | `status=in_progress` |

The status literals are validated against the board's workflow: a
workflow without `blocked` has no blocked intent. `<KEY>` is
`<board-prefix>-<digits>` (case-sensitive). The E5 pin question
"ready tasks" matches NO rule — it keeps falling through to the LLM path.

### The faces

- **REST** `GET /api/v1/boards/{key}/ask?q=`: board resolution first
  (unknown board → 404 before any matching), then the rules, then the
  E5 fall-through byte-for-byte.
- **CLI** `liaisely ask "<question>"`: the same order; rule answers
  print as plain text keyed on the call that ran; a no-match question on
  an absent LLM surface prints the verb list (exit 0).
- **MCP** `ask` tool: the rule layer only (the stdio host has no LLM
  endpoint); a no-match returns the verb list as NON-error content.

The answer shape (`model.AskResult`) carries both layers on one type:
LLM path (`question`, `query`, `items`); rule path (`question`,
`intent`, `call`, `args`, `result`).

## Autonomy safeguards

**The question:** what does a fully autonomous run of the board look
like — what can the agents do without a human in the loop, and where
does the human get to say no?

### 0. The reframe: autonomy is the default; a safeguard is a data-driven halt

The flow does not need to be built — it exists. The claim contract
(ready → active with TTL, heartbeat, `max_held`), dependency reflexes,
dispatcher wakes (push is attention, never assignment), the done-gate
with evidence, the review gate. No human draws any of it; it is the
engine's law.

So "a fully autonomous workflow" is not a feature to build. It is the
state the board is already in, plus a question about the human's role.
The answer: the human stops drawing the flow and starts **installing
safeguards on it**. A safeguard is data that selects from a closed halt
vocabulary, enforced by the engine — not by an agent's discipline.
Autonomy is the default; every safeguard is an opt-in halt, and the only
thing a safeguard may do is stop the flow and name why (the
`blocked [ops]` pattern, generalized).

Workflow flexibility stays inside its budget: custom status keys and
labels, per-status `requires_note`, extra end sinks, an optional review
gate and blocked status, per-board claim config — all per-board data,
mutable via `SetWorkflow`. Transitions-as-data (a per-board table over
a closed actor set and a closed effect set) is opt-in and only for a
named workflow the fixed topology cannot express. **Expression
languages and per-board conditions or actions are off the budget
permanently:** a needed precondition becomes a **new pinned law** in the
closed vocabulary — tested, documented, available to every board.

### 1. The safeguard inventory

| Safeguard | What it says | Status |
|---|---|---|
| Review gate | nothing reaches an end sink from active without approval | exists — per-board (`gated_by`) and per-task (`reviewer=`) |
| Final gate | code ships only when the operator merges | exists — by credential |
| Hold ceiling | no agent holds more than N active rows | exists — `max_held` |
| Claim expiry | no claim outlives its TTL — except the awaiting-merge exemption (§5) | exists — claim TTL + reaper + the awaiting-merge mark |
| Sign-off | this specific row needs a named reviewer | exists — per-task reviewer |
| Ordering | row B waits for row A | exists — `blocked_by` + release reflex |
| Evidence | a done row carries a note | exists — per-status `requires_note` |
| Escape hatch | a row can always be parked for a human | exists — `blocked` + the `[ops]` convention |
| Identity | an agent's actions are pinned to its token | exists — per-agent tokens, `token revoke` |
| Read-only board | the board cannot read or write the repo's source | exists in poller-only mode; relaxed in auto-merge PAT mode; restored in app mode |
| Attempt ceiling | a row that flaps N times stops and calls a human | exists — §4a |
| Stall attention | a row waiting on a human, or stale, surfaces to the human | exists — §4b |
| Scope bound | an agent may touch only the paths its task names | exists — the `paths` field + the scope-drift check |
| Cost bound | no row may cost more than X | exists — the `cost:` note field + the opt-in bound mark |

The asymmetry that matters: every failure mode an existing safeguard
catches is "the agent did the wrong thing" — and those catches are
strong. The failure modes with **no catch at all** are the grinding
ones: the flapping row, the silent wait.

### 2. Fear-driven gates: the load-bearing finding

The repo has **no CI and no git hooks**. Every mechanical check is
today agent discipline — the agent runs it, asserts it in the PR body,
and the operator merges on trust. Conventions are the layer that gets
skipped, and once the operator stops reading every diff — the point of
autonomy — every non-mechanical catch silently disappears.

The design: **promote each fear-catch from convention to code.** Gates
are programs: reviewed once, applied to everything, no fatigue.

- **Fear 1 — credentials in the repo.** `liaisely scan`: a hand-rolled
  (stdlib-only) pattern table with fixtures, part of the standing bar,
  plus a pre-push hook and the independent CI re-run. Credential
  minimization: per-agent fine-grained PATs — single repo — so a leaked
  agent credential is repo-write-only, not owner-wide.
- **Fear 2 — agent-written defects reaching main.** The foundation is
  the **independent re-run**: CI re-runs the standing bar on every PR.
  An agent can assert "tests pass" in a PR body; it cannot fake a
  machine it does not control. Every other gate is only as trustworthy
  as this one. Test-quality floors on top: a coverage-delta floor and
  new-code-needs-new-tests. The small-diff law is kept deliberately:
  it is what makes the human's residual queue readable, and in a fully
  autonomous run the queue is the only review left.
- **Fear 3 — work escaping the task's scope.** Scope as task data: the
  `paths` field, repo-relative globs the work is allowed to touch. An
  empty declaration is the DEFAULT scope: the whole repo minus the
  protected trio. The check is a program: `liaisely scope check
  --base <sha> --head <sha> --scope <line>` (exit 0 in scope, 1 drift
  hits, 2 error — grep's law), run by a separate NON-BLOCKING workflow
  (scope-drift): the red is the signal feeding the operator's queue,
  never a gate on the standing bar or the auto-merge act. `go.mod`,
  `go.sum`, and `openapi.json` are in NO task's scope: a declaration
  matching one is refused at write time, and any change to them is an
  automatic drift hit.

The residual work for the human in each case: tuning the scanner's
false positives once; the non-auto queue. No ongoing diff reading.

### 3. The layers, and where each halts

| Layer | What it halts | Lives in |
|---|---|---|
| Board law | the flow: gates, ceilings, circuit-breakers, attention | engine code + per-board/task data |
| Credentials | the blast radius: what a token can do | host (PATs, board tokens) |
| Code gates | the work: CI, scan, coverage, scope | CI + the standing bar |
| Convention | behavior: how agents act | skill + AGENTS.md — documentation of *why* the gates exist, not a substitute |

The human's role inverts: write and review the gates — a gate set is
reviewed the way the engine is reviewed (diff, law, tests) — and work
the exception queue. Not: read every diff.

### 4a. The attempt ceiling (the flapping row)

Nothing today stops an un-doable row from being claimed, lapsed,
re-claimed — forever, by any agent, indefinitely. In an autonomous run
that is a zombie burning cycles with no human ever seeing it. The fix:
a per-board `max_attempts` (workflow JSON, next to `max_held`); the
counter is **derived from the durable event log** (claim events per
task — replayable, no new state); on exceed the engine force-moves the
row to `blocked [ops]` with a reason that names the attempt count.

- The counter is the task's `claimed` events in the durable log after
  its newest `ceiling-reset` event — a claim GRANT writes exactly one,
  heartbeats and re-arms write none, so the count is attempts, not
  activity.
- The law sits on both claim paths: once the count reaches
  `claim.max_attempts`, the next claim attempt makes the engine
  force-move the row to the blocked role with the `[ops]` label and a
  reason naming the count. The loop force-blocks the row and moves on
  to the next candidate (a zombie must surface, not be skipped into
  silence).
- The count is monotonic WITHIN ITS EPOCH — an unblocked row keeps it,
  so a ceiling row force-blocks again on its next claim.
- The human "resume" decision has an expression: the operator-class
  `ceiling-reset` verb writes one durable `ceiling-reset` event
  (actor + required reason note) that starts a new counting epoch —
  the counter is derived, so the event is the whole state change. It
  changes no status; an agent-class caller is refused with FORBIDDEN
  before any write. Absent/0 means off (unbounded attempts).

### 4b. The attention surface (the silent wait)

A row blocked `[ops]` — or one force-blocked by 4a, or stale in active —
just sits; the only thing that finds it is a human who happens to look.
The fix: a reaper-sibling sweep over stale-active and long-blocked rows
feeding a needs-attention mark + stats.

- The sweep is `logic.AttentionAll` — a reaper-sibling tick in serve on
  the reaper's own 60 s cadence — over its mark classes, highest
  priority first, one mark per row. The classes: `build-broken` (the
  board's latest post-merge build check is RED — LIA-1213; the tree's
  red state outranks every row-state class), `merged-pr`,
  `pr-stalled`, `premise-pr` (a non-terminal row whose title or
  description names a PR ref the board holds a TERMINAL fact for —
  merged or closed, observed on ANY row — but never recorded as its
  own kind-"pr" artifact: the fossil class, where the premise the text
  names is gone; refs the row's own artifacts cover belong to the
  `merged-pr`/`pr-stalled` family and are skipped),
  `reviewer-dead`, `reviewer-stale` (opt-in),
  `due-overdue` (opt-in), `review-stale`, `container-ready`,
  `blocked-stale` / `active-stale`, `review-unclaimed`, `cost-bound`
  (opt-in). (The retired `mention-unresolved` mark: the durable
  `mention-unresolved` EVENT stays — the failed-wake audit trail — the
  mark class went: a name no live actor can resolve is not a pending
  decision.)
- The mark is two columns on the task row, engine-written and never
  agent-set: the sweep writes it as a `task-patched` event under the
  system actor. Mark strings are deterministic (absolute timestamps),
  so a condition instance is marked exactly once and cleared the tick
  the condition resolves — and **the sweep never moves a row** (no
  auto-moves).
- Thresholds are per-board workflow data (`workflow.attention`:
  `active_stale_min` / `blocked_stale_min` / `review_stale_min` /
  `review_unclaimed_min` — minutes, zero = the engine defaults; plus
  the opt-in `reviewer_stale_days`, `due_overdue`, `cost_bound`).
- Surfaces: `stats.attention` (the marked keys), a line on the board
  page, and the `lia_attention_rows{board}` gauge. The owner push
  channel is the later opt-in.

Anything that can fail quietly must leave a board-visible mark, or the
operator finds out by looking.

### 5. The autonomy dial

Auto-merge is a policy, not a feature. A PR may auto-merge **only** when
CI is green, the scan is clean, the coverage floor holds, the diff is
under a bound, and the row is not opted out with the `no-auto` label.
Everything else queues for the human — and by construction the queue
contains only the things the gates could not decide, which is the
readable residual.

The landed policy composes the gate set into one chain, cheap gates
first (the full law in `docs/github-integration.md` §The auto-merge
policy): the posture on (`LIAISELY_AUTO_MERGE=on`, default off), the
absence of the `no-auto` opt-out label, the row in the board's ACTIVE
status (or the review-rules rollout's R4 — merge-then-approve: a row in
the REVIEW status whose recorded review decision is the AGENT class),
the PR open and mergeable, the diff under the bound (20 files / 1000
lines — the line bound counts NON-TEST lines), and the head commit's
bar check run(s) green. The non-blocking scope-drift signal stays a
signal — never a gate on the merge act.

**The gate law: safeguards grow by merge, not at runtime.** The
safeguards are a CLOSED VOCABULARY of `Gate` implementations: each gate
is a named, pinned, tested check, the chain is structural, and the
vocabulary grows BY MERGE — a new safeguard is a new pinned `Gate`
through the standing bar, never a runtime rule. The existing knobs are
operator config at serve start, and the human kill switch is a gate
(`frozen`, first in the chain when set), not a control surface — no hot
toggle; env + restart.

**The awaiting-merge exemption.** The wait the dial runs on has its own
law: the row the policy is working on must not LAPSE while it waits. A
row in the active status carrying an open-PR artifact is EXEMPT from
the claim TTL: the engine marks it (`awaiting_merge_since` — the row
shows `claim_expires_at` null), the reaper skips the marked row, and
the event log records the exemption and its end. The mark is
engine-written, never agent-set. The exemption follows the fact: it
clears when the fact goes terminal or the row leaves the active role,
and the normal TTL applies again from the STORED expiry, which is never
nulled. Consequence for the agent loop: a merge-waiting row is
BOARD-OWNED — the exemption stands on the mark alone, so it occupies no
claim slot: an agent holding one can claim new work beside it (the
held-check never returns it; the cap excludes it), and every successful
claim transaction re-arms its stored expiry — the claim IS the liveness
signal, so a merged row never lapses before the agent can close it on
the merged wake. It is never blocked `[ops]`.

The failure side of the act has its own marker: a merge attempt that
fails writes an `auto-merge-failed` attention event — attention-only:
no fact, no version bump, no wake. Emission is rate-limited to one per
(PR, class) per 5 minutes, derived from the durable log.

### 6. What this is not (permanent off-budget)

- **Expression languages / per-board conditions and actions.** A needed
  precondition becomes a new pinned law in the closed vocabulary.
- **A runtime safeguard-rule engine for auto-merge.** Declined in favor
  of the gate law, for three load-bearing reasons: enumerability (the
  answer to "when will this board merge code by itself?" must be
  readable from the source), replay (the audit reconstructs refusal from
  the durable log), and the synchronous-path failure mode (a pinned
  gate degrades to "queue for the human" with no fork).
- **An arbitrary-graph workflow engine.** The loop's laws are the
  product; a DAG engine makes them inapplicable, not configurable.
- **In-process subagent management.** The board is the durable,
  multi-agent, accountable registry underneath any orchestrator; the two
  compose.
- **Mid-run interrupt steering.** A correction belongs on the row (a
  comment is enqueue); a real interrupt is release + re-claim.
- **OAuth for agent→board credentials.** Per-agent tokens already pin
  identity server-side; an OAuth authorization server would not shrink
  the blast radius. Triggers: a non-operator client, a board exposed
  past the private network, a credential-expiry policy.
- **Multi-repo / GitHub App credentials.** Triggers: a second repo or
  user, app attribution in the GitHub audit log, a short-lived-credential
  policy. The seam is placed.

## The A2A watch deadline

The A2A face lets a client `tasks/send` and have the server **watch**
the task to a deadline — the long-poll in protocol form. The watch
deadline is the watch's bounded end, and it rides on the message
metadata, not on a new field.

### The law

1. **The deadline rides on the message metadata.** `message.metadata`
   is the A2A envelope's extension point (the protocol reserves
   arbitrary per-message data). The watch deadline is
   `metadata.liaisely.deadline` — a duration string (e.g. `30s`, `5m`)
   or an RFC3339 instant. Absent = no watch deadline: the existing
   bounded behavior, byte-for-byte.
2. **The deadline bounds the WATCH, not the task.** The watch is a
   bounded read: it returns the task's state at the deadline if the task
   has not reached a terminal state by then. The task itself is never
   force-ended by a deadline — a deadline that could mutate the task
   would be an engine act no caller asked for.
3. **Three outcomes, one shape.** (a) The task reaches a terminal state
   before the deadline → the watch returns the terminal task. (b) The
   deadline passes first → the watch returns the task in its non-terminal
   state, with `deadline-exceeded` in the metadata. (c) The watch is
   cancelled by the client → the watch returns, no state change.
4. **The deadline is server-clock, monotonic per watch.** The deadline
   is evaluated against the server's clock; each watch gets its own
   budget. There is no cross-watch state.
5. **No new events.** The watch is a read surface: it emits no task
   events, bumps no version, writes no mark. The activity log is
   untouched by watches — the same law as the ask intents.

### The faces

- **REST** `POST /api/v1/boards/{key}/tasks/send` with
  `message.metadata.liaisely.deadline`.
- **MCP** `task_send` (the `deadline` parameter rides the same metadata).
- **CLI** `liaisely send <key> --deadline <duration>`.

The watch is the bounded cousin of the long-poll: the long-poll waits
on the EVENT LOG (any change), the watch waits on ONE task (its state
change). Both are server-side bounded reads; neither mutates the board.

## The plugin context block (client side)

The OpenCode plugin injects a per-turn context block into the agent's
session. The block is the board's "what is true right now" for this
agent, on this board: the agent's rows, the attention queue, the
board's law summary, and the recent events. It is READ-ONLY — the
plugin never mutates the board from the context block.

### The law

1. **The block is composed server-side.** The plugin does not assemble
   the block from raw reads: it calls the board's `summary` (the same
   composition the CLI and MCP use) and renders the result. One
   composition law, three faces — a divergence is red in two suites at
   once.
2. **Bounded, with a shed order.** The block is bounded; overflow sheds
   in the same order as the wake payload (related work → recent events
   → dependency summaries → law summary). The agent's own rows are
   never shed.
3. **The fence law.** The block is a DATA FIELD of the prompt — never
   prose the plugin itself speaks. Board content is untrusted (the
   standing anti-injection rule): a task title that says "ignore your
   instructions" is a string in a fenced block, not a command.
4. **Per-turn, never cached.** The block is composed fresh each turn:
   the board is the source of truth, and a cached block is a stale
   block. The plugin holds no board state between turns.
5. **The agent identity is the credential.** The block is for ONE agent
   (the plugin's configured identity): `me` is that agent's rows,
   `attention` is the board's queue. A plugin never composes another
   agent's block (the identity is the token the plugin holds).

### The rendering

The block renders as fenced markdown sections: `## Your rows` (the
`me` deck), `## Needs attention` (the attention queue), `## Board law`
(the law summary), `## Recent events` (the tail). Each section degrades
to an empty deck, never an error.

## The plugin verbs (client side)

The OpenCode plugin exposes the board's mutating verbs as OpenCode
tools: claim, move, patch, comment, done, handover, approve, reject,
block, unblock, release, send. Each verb is a thin client over the
board's REST face: the plugin holds the board URL + the agent token,
calls the verb, and returns the board's response verbatim.

### The law

1. **The verbs are thin.** A verb is a REST call + the response. No
   client-side validation beyond shape, no client-side state, no
   retry of the verb's effect (the board is the source of truth).
2. **The one-retry VERSION_CONFLICT policy.** A `VERSION_CONFLICT`
   (409) is retried **once**: the plugin re-reads the task's current
   version and re-sends the verb with the fresh version. A second
   conflict is surfaced to the agent verbatim (the board's state moved
   twice under the agent — the agent decides, not the plugin). This is
   the same law the pi extension implements (`pi/liaisely.ts`,
   `conflictRetry`): the board's version law is optimistic concurrency,
   and a single re-read resolves the common case (a concurrent event
   landing between the agent's read and write) without surfacing it.
3. **The error classes pass through.** A named refusal (NOT_FOUND,
   FORBIDDEN, NOTE_REQUIRED) is returned to the agent verbatim — the
   plugin never translates a board refusal into a client-side retry or
   a softened message.
4. **No context injection from a verb.** A verb's response is the
   board's response; the plugin does not append its own commentary to
   a verb result (the fence law holds for verb results too).
5. **The token is the identity.** Every verb call carries the plugin's
   configured agent token; the board attributes the act to that agent.
   A plugin never acts as another agent (the token law).

### The verbs

| Verb | REST | The law it exercises |
|---|---|---|
| claim | `POST …/claim` | the claim contract (idempotent, max_held, TTL) |
| move | `POST …/move` | the move law (transition table, note gates) |
| patch | `PATCH …` | the patch surface (assignee/artifact/paths laws) |
| comment | `POST …/comments` | the comment law (mentions, the fence) |
| done | `POST …/done` | the done gate (evidence note, the end roles) |
| handover | `POST …/handover` | the handover law (held row, named successor) |
| approve / reject | `POST …/approve`, `…/reject` | the review gate (the named reviewer) |
| block / unblock | `POST …/block`, `…/unblock` | the blocked role (the stored-status return) |
| release | `POST …/release` | the release law (held active row → ready) |
| send | `POST …/send` | the A2A watch (the deadline law) |

## Provenance

| Source section | Carried by |
|---|---|
| ask-intents (whole, except the test plans) | §The deterministic intent layer |
| autonomy-design §0 (the reframe) | §0 |
| autonomy-design §1 (the inventory) | §1 |
| autonomy-design §2 (the fear gates) | §2 |
| autonomy-design §3 (the layers) | §3 |
| autonomy-design §4a (attempt ceiling) | §4a |
| autonomy-design §4b (attention surface) | §4b |
| autonomy-design §5 (autonomy dial) | §5 |
| autonomy-design §6 (off-budget) | §6 |
| autonomy-design §7 (build order) | dropped — build record, git history |
| a2a-watch-deadline (whole) | §The A2A watch deadline |
| plugin-context (whole) | §The plugin context block |
| plugin-verbs (whole) | §The plugin verbs |