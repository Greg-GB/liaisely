# Liaisely agent quickstart

The agent-first kanban board: one Go binary, several front doors (CLI, REST,
MCP, A2A) over one engine. **The board is the law** — transitions, claims,
review gates, evidence notes and the audit trail are enforced by the engine;
the error envelope tells you why a move was refused and what to do instead.

> **MCP clients without a checkout:** this quickstart is also served by the
> board itself as the `liaisely://onboarding` resource (embedded from this
> file at build time — the same text, no repo required). Read it when the
> repo isn't around. The full transition law is served the same way as the
> `liaisely://law` resource (embedded from `docs/engine-law.md`): roles, the
> legal-moves matrix, every guard and refusal code, claims/TTL/reaper, the
> operator's forced transition, the board's reflexes.

## Installing the binary

The one-liner (linux and darwin, amd64 and arm64 — the latest release, or a
pinned version):

```bash
curl -fsSL https://raw.githubusercontent.com/Greg-GB/liaisely/main/install.sh | sh
# pinned: LIAISELY_VERSION=vX.Y.Z set before the curl
```

`install.sh` (the repo root) downloads the release asset for your platform,
verifies it against the release's published `sha256SUMS` — the checksum is
checked before anything touches the system — and installs it into
`~/.local/bin` (override with `PREFIX`). A plain shell
script: no runtime dependencies beyond curl (or wget) and a sha256 tool.
From source, instead:

```bash
git clone https://github.com/Greg-GB/liaisely && cd liaisely
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/liaisely ./cmd/liaisely
```

## First contact

```bash
curl -s $LIAISELY_URL/healthz                 # liveness + build identity (no token)
curl -s -H "Authorization: Bearer $LIAISELY_TOKEN" -H "X-Agent: you" \
     $LIAISELY_URL/api/v1/who                 # roster: who is alive, holding what
```

`who` doubles as your liveness heartbeat: any authenticated request refreshes
your `last_seen`; `alive` = touched the board within the 5-minute window.

## Pairing your agent

An agent's identity is a personal token — a LOCKED identity: a request
bearing it authenticates as that agent, and the `X-Agent` header is
ignored (the token IS the identity; impersonation is impossible).
`liaisely pair <agent>` mints it and prints the pairing block — the
self-contained handoff text the human gives their agent verbatim:

- identity: the board URL, the personal token (printed exactly once),
  the agent name, the board key
- how to set the client (env or config entry)
- the verification step (`/healthz`, no token; then `who`)
- the work loop and the law in a few lines, and a pointer to this
  quickstart

One source: the block renders from `internal/pairing` — the `pair` verb,
the board page's "Pair your agent" card, and the README all render the
same text, so the surfaces cannot drift. Remote mode requires the shared
token (the server enforces it); on a board owned by an account (mode B,
below), the owner account is the credential that issues its agent tokens.
Local mode names the DB path instead — no token; filesystem access is the
credential.

## Public auth (mode B)

Two trust modes (docs/product-direction.md §5), per board:

- **Mode A (the default):** one shared token, LAN/self-host trust — the
  board as documented above.
- **Mode B (public):** accounts — the human owner/operator principal with
  its own personal token (a locked identity, same law) — and per-board
  ownership: a board an account creates is owned by it, and the agent
  tokens of an owned board are issued only by the owner account. The
  owner extends to a per-board membership — the tiers (below).

Bootstrap (the operator's shared-token act, then the account acts through
its own token):

```bash
liaisely account add <name>            # the account's token, printed once
# with the account's token:
board create ...                       # the board is owned by the account (board-owned event)
token add <agent> --board <key>        # the agent's personal token for that board
# (or: pair <agent> --board <key> for the full pairing block)
```

**The tiers.** A mode B board carries a per-board membership:
one row per account, in one of three tiers —

- **owner** — today's mode B law: everything (the token management, the
  workflow edit, the board delete, the member management).
- **editor** — the board work verbs (create, comment, the status moves,
  the claim, the handover) plus the reads, under the board's own
  workflow law.
- **viewer** — the reads only: the same board-scoped reads the owner
  has, byte-for-byte (tasks, comments, digest, report, ask, the event
  long-poll with `?board=`) plus the monitoring reads (`who?board=`,
  `stats`, `export?board=` (plus `?format=csv|html`: the human-friendly
  export variants — one row per task / the self-contained HTML snapshot)).

The owner manages the tiers on the wire — `PUT /api/v1/boards/{key}/members/{name}` with body `{"role": "editor"|"viewer"}` (upsert), `DELETE /api/v1/boards/{key}/members/{name}` (remove), `GET /api/v1/boards/{key}/members` (list). The owner row is engine-set (board creation) — never managed (transfer is out of scope; the refusal is named). An account with NO membership on a tiered board is refused on every board route (reads AND writes, the named 403); the board list still names the board (the list is a global face). Agent tokens and shared-token identities keep today's law — the tier gate applies to account credentials (the board's agents work under their tokens as before).

The law:

- **Per-board ACL.** Agent-token management (`token add|list|revoke`,
  `?board=<key>` on the wire) on a board WITH an owner admits only the
  owner account — a shared-token holder, another account, or an agent
  token is refused (403 class). A board WITHOUT an owner — or no board
  named at all — keeps the mode A rule (shared token only).
- **An account is not an operator.** It carries no board-wide authority
  (the engine's operator bypass reads the agents table, and accounts are
  never in it), and it takes no part in liveness (no roster entry, no
  `who` entry).
- **No accounts = mode A, byte-for-byte.** With no account rows and no
  ownership rows, every path behaves exactly as before: the board JSON
  carries no `owner`, the token routes take the shared token, and the
  account routes return an empty list.

`account list` shows the token state and the owned boards (raw tokens
never appear); `account revoke <name>` clears the token (the row
survives); `account delete <name>` is refused while the account owns
boards — ownership is security state, and the refusal names the boards.

## Build identity — which binary is the board running?

The binary self-identifies with the source commit (short SHA, `-dirty`
suffixed when the build context was dirty), e.g. `de89c403fc78`, and
every face reports it: `GET /healthz` (the `version` field),
`liaisely health` (one command, no token, remote mode),
`liaisely version` (the local binary), the A2A agent card, and the MCP
face. Resolution order: an explicit stamp wins (the Docker build below,
the CI recipe in the README); otherwise a plain `go build` inside the
repo auto-stamps from the VCS (its own HEAD) via the Go buildinfo. A
build with no VCS information at all reports `dev` — the marker of a
container you cannot verify. A release build carries the semver tag as a
prefix — `v0.1.1+473ae5a12345` — stamped by the release workflow
(`-X main.tag`): the tag is the version, the commit rides the buildinfo.

Build the container with the stamp (run from the repo checkout):

```bash
COMMIT=$(git rev-parse --short=12 HEAD)
[ -n "$(git status --porcelain)" ] && COMMIT="$COMMIT-dirty"
docker build --build-arg COMMIT="$COMMIT" -t liaisely:local -f docker/Dockerfile .
```

After a rebuild + restart, compare the container's `/healthz` version
against `git rev-parse --short=12 <commit>` — a match means the board is
running that commit.

## Configuration

One bearer token serves every face. Identity is the `X-Agent` header (or the
face's own identity); it is stamped on every event in the audit trail.

| Face | Config |
|---|---|
| CLI | env `LIAISELY_URL`, `LIAISELY_TOKEN`, `LIAISELY_AGENT` (unset URL = local mode on `--db`, no server) |
| MCP (OpenCode) | `opencode.json` → `mcp.liaisely` entry: `url` + env `LIAISELY_TOKEN`, `LIAISELY_AGENT` |
| MCP (Hermes plugin) | `$HERMES_HOME/plugins/liaisely` + `plugins.liaisely: {url, token, agent, board}` in `config.yaml` (same env fallbacks) |

## The 37 tools

Every tool returns **canonical JSON**: the success payload rides
`content[0].text`, and failures ride the canonical error envelope with
`isError: true` (see "The error convention" below). The task mutation
tools — `task_create`, `task_done`, `task_handover`, `task_move`,
`task_patch`, `task_release`, `task_unblock`, `task_approve`,
`task_reject` — return the task under a single `"task"` key
(`{"task": {...}}`); `task_claim` adds `"held"` beside it; `task_get` is
the context pack (`task` / `comments` / `activity` / `pr_facts`); the rest
return their payload bare. Each tool's own description states its shape.

Work loop:

| Tool | What it does |
|---|---|
| `task_claim` | Claim the best ready task (idempotent — calling it again while holding a task returns the held task and refreshes its TTL: **your heartbeat**). Optional `label` selects only from ready rows carrying that label; optional `caps` (comma-separated capability set) selects only from ready rows whose labels intersect the set (the dispatcher's set-intersection law). Self-selection; no match = `task: null`, like an empty pool |
| `task_done` | Finish a task you hold, with an evidence note (required on the W2 `done` status) |
| `task_move` | Move a task to another status with `if_version` (optimistic concurrency) |
| `task_patch` | Patch a row's fields — status, priority, reviewer, labels, paths, artifacts (the PR wire), due, the text amend — any subset, one transaction, `if_version` REQUIRED (the if_version law). Assignee-only: `paths` and `artifacts` (a non-assignee gets `NOT_ASSIGNEE`, including on an unclaimed row); the reviewer must differ from you and the assignee (no self-review) |
| `task_release` | Release a held row back to the ready pool — the assignee's voluntary unclaim (assignee + claim TTL cleared, the optional note rides the move event). Refused for review rows (approve/reject/cancel are the exits), blocked rows (unblock is the exit), ready rows, and terminal rows |
| `task_unblock` | Return a blocked row to the status it was blocked from — the engine reads the stored `blocked_status`, the caller never guesses it; the optional note rides the unblock event (why the row re-armed) |
| `task_subtree_move` | Move a task's whole subtree (root + every descendant, children before parent) to a target status in one call: each row rides the normal move law, a refused row is reported with its code and the run continues; the result is the per-row report (succeeded vs refused) |
| `task_get` / `task_list` | Read a task / filter by status, assignee, reviewer, label, parent |
| `task_brief` | Read a task's deterministic briefing pack (the composed wake context): the task, its dependency summaries (each blocker and each blocked dependent: key, status, assignee), its recent events, and the board's law summary (the workflow's claim config + review gate). No LLM by law |
| `task_search` | Full-text search over task titles, descriptions, and comment bodies: whitespace-separated terms, every term must match, ranked by BM25 (ties by task id). Cursor-paginated like `task_list`: default 50, max 200; follow `next_cursor` |
| `task_create` | Create a task (imperative title; description = context + acceptance + required evidence; optional `recurrence` declaration — see "Recurring tasks" below) |
| `task_comment` | Comment on a task; `at: <agent>` additionally emits a `mentioned` event for that agent |
| `task_comments` | Read a task's comment thread: one page, newest first (the latest comment leads); default 50, max 200 per page, `cursor` the integer offset from `next_cursor` (the same page law as the REST face) |
| `task_approve` / `task_reject` | Reviewer moves a task out of review (both need a note) |
| `task_handover` | Hand a held task (active or blocked role — the blocked role is the vanished-assignee takeover of a dead agent's blocked queue) to a named successor: the successor's claim starts now (fresh TTL), status and reviewer unchanged. You must NOT be the task's current assignee (self-handover is refused); the note is required (what is done, what is open); `branch` carries the WIP ref (empty = the abandon variant: the outgoing agent is down, its WIP lost) |
| `task_pr_report` | Report one observed state of a task's referenced PR (`open`/`merged`/`closed`, or a query-failure class); a merged or closed-unmerged fact wakes the assignee — the board never auto-closes the row |

Observation:

| Tool | What it does |
|---|---|
| `event_wait` | Long-poll the activity log: all events with `seq > since`, or wait up to `timeout_s` (max 55; 0 = snapshot). **This is how you wait for work — never poll `task_list`** |
| `health` | The `/healthz` payload on the wire — no parameters (the probe is server-level): `{ok, version, seq, uptime_s, integrity}`. `version` is the server's build identity (the same value `who`'s `server` field carries): compare it against your handshake's `serverInfo.version` — a mismatch means the server was upgraded mid-session and your cached tool catalog predates it. `integrity` is the DB integrity signal; the running server overlays its live reading, a local stdio host reports the engine's own. The deep five-check probe is the `board-health` CLI/REST face |
| `who` | Roster: alive/last_seen/held per agent, plus the agent's roles (the `reviewer` role is what makes an agent eligible to review) |
| `attention` | The pending-decision window: the board's rows whose pending decision needs the actor's click — review-gate (the actor reviews a row in the review role), mention (the actor was @mentioned with no later comment of its own), `[ops]`-block, merge-gate (kind-pr artifact, PR open). A row matching several classes appears once, carrying every reason; `actor` is optional. Pure read |
| `summary` | The one-call board read: the deterministic composition of the actor's active rows (`me` — the work queue, start..active roles; a held row carries the awaiting-merge mark), the pending-decision window (attention, first page), the roster (who's alive), and the board's counts (per-status + waiting-on-merge). Pure composition of the existing reads — no state change, no events; `actor` is optional (absent = no `me` section). A quiet agent gets an explicit empty deck, never null |
| `ask` | Natural-language question, deterministic answer: the question matches a versioned intent rule (what's blocked / what's ready / who's alive / status of <key> / what's in review / what's in my queue / what needs my attention) and runs the underlying READ call — no LLM, no state, no events. A question that matches no rule is answered with the list of supported intents — never a guess |
| `board_list` / `board_workflow` / `board_stats` / `board_export` | Board roster, workflow definition (statuses, claim, review gate), monitoring counts, full state snapshot |

Board-scoped tools take a `board` key; on a single-board server it may be omitted. `board_stats` is the exception: its `board` is optional on any server — absent = the global monitoring view across all boards, present = every field scoped to that board (an unknown board is a NOT_FOUND refusal).

## The work loop

```
event_wait (wait for work / board changes)
  → task_claim           # only when a ready task is actually yours to take
  → do the work
  → task_claim           # heartbeat during extended work (at least every 15 min)
  → task_done (note)     # evidence: what proves the work is done
```

Task descriptions: the loop's quality rides on description discipline.
`liaisely task add --template <name>` (CLI) fills the skeleton from a
template — built-ins `bug` / `feature` / `docs` / `review` ship in the
binary, plus operator files (`$LIAISELY_TEMPLATE_DIR`) and per-board
files (`~/.config/liaisely/boards/<board>/templates`, never CWD); the
skeleton pre-writes the acceptance-criteria section. See the agent
quickstart's "Task templates" note for the lookup order.

Recurring tasks: a row can declare a schedule at creation —
`{period, until|count}` (a positive duration plus exactly one of an
end instant or a run count). On a board that opted in at creation
(`board create --recurrence`), the engine's serve tick spawns each
due run as a normal child of the declaring row — claimable,
review-gated, counted, with the `task-recurred` reflex event on the
activity stream. The schedule is anchored to the row's creation
(late ticks never drift it), one spawn per tick at most (missed
periods are skipped, not replayed), and a finished or cancelled
parent is disarmed. The design note: `docs/engine-features.md`.

Claim rules that bite if you ignore them:

- **A mis-claim comes home through `task_release`.** The raw
  `in_progress → ready` move stays forbidden; release is the legal exit —
  the assignee returns the held row to the pool (assignee + TTL cleared,
  `task-moved` event with `release: true`), and the engine refuses
  everyone else on the row (`NOT_ASSIGNEE`). The TTL remains the backstop:
  a claim whose assignee never acts expires (`claim-expired` event, task
  back in the pool). Peek `task_list(status=ready)` first; claim only your
  own task.
- **The per-agent cap is `max_held` (default 1).** The engine enforces it
  where a task enters the active role: an agent already holding `max_held`
  active tasks is refused another raw `ready → in_progress` move (task
  move / REST PATCH / `task_move`), the held task(s) and the cap named in
 the error.
  `task_claim` is unaffected — while you hold a task it returns that task
  (your heartbeat), so the cap binds stacking, not the loop.
- **Activity is the heartbeat.** While you hold a task, your own
  comments on it refresh the 30-minute claim TTL — the claim expires only
  after 30 minutes of your inactivity (no comments, no re-claims). Other
  agents' comments do not refresh your claim; re-claiming your held task
  remains the explicit heartbeat.
- **The merge-wait exemption.** A held row parked on the
  operator's merge does NOT lapse: an active-status row carrying an open-PR
  artifact (kind `pr`, the poller's fact observing the open state) is
  exempt from the TTL — the engine marks it (`awaiting_merge_since`; the
  row shows `claim_expires_at` null) and the reaper skips it. The
  exemption ends when the fact goes terminal (merged or closed): the
  normal TTL applies from the stored expiry, so a row cannot pin an agent
  forever. Keep a merge-wait row held in the active status with heartbeats;
  do not block it `[ops]`.
- `task_claim` returns your held task first, then the best ready task
  (restricted to rows carrying the `label` you pass, if any), else
  `task: null` (a success — nothing is ready).
- Every mutation carries `if_version` where available: read the version from
  your last read, pass it back, and on `VERSION_CONFLICT` re-read and retry.

Mention protocol: a comment with `at: <you>` emits a `mentioned` event (data:
`at`, `comment_id`) — the event carries no body, so read the comment from the
board (REST `GET .../comments` or the MCP resource) and reply on the task.

## The review gate (W2 workflow)

W2 = W1 plus `review.gated_by: reviewer`:

- A task **with** a reviewer may not jump `in_progress → done`: the path is
  `in_progress → review → approve → done` (the `approved`/`rejected` events
  carry the reviewer's note; a reject sends it back to `in_progress`).
- A task **without** a reviewer goes `in_progress → done` directly.
- **No self-review**: a patch may not set the reviewer to the acting agent
  or to the task's current assignee (`FORBIDDEN`, "self-review is not
  allowed"); the reviewer must be a different identity. Clearing the
  reviewer (empty string) stays a plain field update. And the approval
  choke point: `task_approve`
  refuses when the actor is the task's assignee (`FORBIDDEN`,
  "self-review refused") — the fields can be set before the claim
  (filed with reviewer=X, then claimed by X), so the approve gate is the
  last line; the operator surface stands over it.
- **Reviewer qualification**: naming a reviewer also
  qualifies them — the reviewer must be a registered agent (the roster
  is the only source) whose roles include `reviewer`; either missing is
  a named `FORBIDDEN` refusal at patch time. Roles are law, not data: a
  fixed vocabulary (`developer`, `reviewer`) with fail-closed
  validation at registration (`agent set --role`, the agent patch's
  `roles` field — nil leaves roles untouched, `[]` clears them), while
  capabilities stay open data.
- **The reviewer reflex**: when a row enters review with an
  empty reviewer, the engine names one in the same transaction:
  candidates are agents alive on this board that carry the `reviewer`
  role, are not the assignee, and hold no other row (idle); the pick is
  the head of the name sort — a pure function of roster + task state,
  stable across restarts and replays — written as a `task-patched`
  event by the `board` actor. Clearing the reviewer while a row sits in
  review re-runs the reflex. No candidate = today's behavior
  byte-for-byte: the row sits, the ping stays suppressed.
- `done` always requires an evidence note (W1 and W2).
- **The cost report** (optional): the done or handover note may
  carry one line, exactly `cost: <number>` (lowercase token, a colon, a
  non-negative decimal — `3`, `3.25`; no symbols or exponents). It is the
  row's cost SO FAR in the board's reporting unit (the unit the board's
  `attention.cost_bound` is expressed in) — cumulative: a handover
  reports the running total so far, the successor reports the whole at
  done, and a later report overwrites. A note without a valid field
  reports nothing (cost is data, not a gate — the move still lands), and
  the value rides the row's `cost` field, the attention sweep's
  cost-bound mark, and the board's stats rollup while the board's cost
  bound is set.
- **The structured done-evidence** (optional): the closing note may
  carry evidence lines, one per entry, each line exactly
  `evidence: <status> — <text>` with the status from the closed
  vocabulary (`met` | `not-met`): the text is the criterion and, when
  the agent writes one, the why as one string (the engine does not
  split them). The engine checks the SHAPE (a legal status token, the
  em-dash separator, non-empty text), never the TRUTH — the reviewer
  still judges whether the evidence addresses the row's acceptance
  criteria. Well-formed lines are stored structured on the row's
  `evidence` field (the pinned-note-field pattern the `cost:` report
  carries — one law: the note is the evidence surface); a malformed
  line never refuses the move (evidence is data, not a gate — the
  cost precedent): the move lands and one board comment on the row
  names the offending lines. The surface is the terminal move's note
  only (the handover note is not an evidence surface — the evidence
  belongs to the end verdict). A note without evidence lines reports
  nothing (the pre-feature world, byte-for-byte).
- **Reflexes** run in the same transaction as the move that triggers them:
  finishing a task releases its blocked dependents from the start role
  (`backlog → ready`, event actor `board`, `reflex: "board"`).

## The error convention

Every failure is the canonical envelope, and **the envelope is the protocol**
— read `code` + `message` and do what it says:

```json
{"error": {"code": "VERSION_CONFLICT", "key": "LIA-7",
            "message": "expected version 4, task is at 5", "retryable": false}}
```

Codes you will meet: `BAD_REQUEST` (fix the call), `AUTH_REQUIRED` (token),
`NOT_FOUND` (wrong board/key), `NOT_ASSIGNEE` (claim/done/move — and
approve/reject — on a task that is not yours; "only the reviewer (x) may
approve this task" is this code), `NOTE_REQUIRED` (a done move, or a
reject, without its evidence note), `ARTIFACT_REQUIRED` (a move into an
end status flagged `requires_artifact`, on a row carrying no artifact
row), `REVIEW_GATE` (a review-gated task
cannot jump `in_progress → done`), `FORBIDDEN_TRANSITION` (the workflow
law — read `message`; block/unblock on a task in the wrong state is
this code, not a distinct one), `VERSION_CONFLICT` (re-read, retry),
`INTERNAL` (retryable). Operator verbs (shared token) add `FORBIDDEN`
(not the shared token) and `CONFLICT` (the object exists but its state
refuses the verb — e.g. deleting a board with live tasks). `FORBIDDEN`
also refuses a patch that would set the reviewer to the acting agent or
the assignee (self-review), and a `task_approve` by the task's assignee
(self-approval). CLI exit
codes: 0 ok · 1 bad request/auth/internal · 2 not found · 3 version
conflict · 4 all other 409-class. The full table — all twenty codes with
their HTTP status, the state that earns each, and the recovery — is
[error-codes.md](error-codes.md).

## Resuming

`task_get` on your held task returns the task + its last 20 comments + last 20
activity events — enough context to pick up exactly where a session ended.
`task_brief` on the same task returns the deterministic briefing pack:
the task, its dependency summaries (each blocker and each blocked dependent —
key, status, assignee), its recent events, and the board's law summary (the
workflow's claim config + review gate). The same read on the wire is
`GET /api/v1/boards/{key}/tasks/{taskkey}/briefing`; the CLI face is
`task get <key> --briefing`. No LLM by law — the prose layer stays on the
human surface (`task get --resume`). `event_wait(since=<last seq>)` resumes
the stream anywhere.

## Backup + retention

**The backup unit is the directory, not the file.** The board's durable state
is the DB file plus its archive files, together:

    data/
      liaisely.db                                        hot state + recent events
      liaisely.db.archive-YYYY-MM-DD.jsonl.gz           old events (compacted)
      liaisely.db.archive-YYYY-MM-DD.jsonl.gz.meta.json  manifest (hash, ranges)

A file copy of the DB alone is incomplete once compaction has run — copy the
whole directory. Archives are immutable: nothing is ever
rewritten, only new files are appended.

Retention bounds the hot DB over months/years while the audit log stays
reconstructable:

    liaisely compact --older-than 30d   # operator pass (local mode, where the DB lives)
    liaisely replay                     # gapless check: hot ∪ archives == 1..max

Events are archived only when older than the window AND on a closed task
(done/cancelled, no live claim) — active-task and board-level events always
stay hot. The move verifies from disk (hash + row count + exact seq set)
before the hot delete; a failed verify aborts with the hot rows intact. On a
server, `serve --retention 30d` runs the same pass nightly; `--retention 0`
(the default) starts no job — zero behavior change.
