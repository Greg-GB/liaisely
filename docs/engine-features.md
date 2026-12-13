# Engine features

The board's engine-level capabilities beyond the core move/claim law:
task handover, recurring tasks, board notes, the summary read, the
scorecard, the completion forecast, the token model, per-board ACLs
(planned), and the board health probe. Each section states the law a
maintainer needs; the build records live in git history.

Folds the design notes `handover-design.md`, `recurrence-design.md`,
`note-design.md`, `summary-design.md`, `scorecard-design.md`,
`forecast-design.md`, `token-model-design.md`, `board-acl-design.md`,
and `board-health.md`.

## Task handover (takeover)

A human asks for agent B to take task X off agent A. The current laws
make a clean takeover impossible (release law, move law, patch law,
claim law), so handover is an **engine operation** — a state change with
its own event, its own law, and audit rows — not a sequence of moves the
actors improvise.

```
POST /api/v1/boards/{key}/tasks/{taskkey}/handover
{ "to": "<agent>", "note": "<required>", "branch": "<optional ref>" }
```

- **`to`** — the successor, a named agent from the roster. The successor
  does not have to be alive at handover time (the task is theirs when
  they wake; this is a decision, not an idle-pick).
- **`note`** — required (note-gated, like done/approve): what is done,
  what is open, what the successor should do first.
- **`branch`** — optional: the WIP branch/commit the outgoing agent
  pushed. Empty in the abandon variant.

### Law

1. The task must be **held**: the **active role** (a held claim) or the
   **blocked role** (§Blocked-role extension). Handover of a ready task
   is meaningless; of a terminal or review task, refused.
2. The **initiator is stamped** on the event. Self-handover is refused
   (initiator = current assignee): handing your claim to a named
   successor must not be a release loophole.
3. **Effect, atomic:** `assignee := to`; `claim_expires_at := now +
   claim TTL` (the successor's claim starts at the handover — the
   outgoing claim ends at that instant, not at its TTL); status and
   reviewer unchanged; one `task-handover` event (`actor`=initiator,
   `from`, `to`, `note`, `branch?`). The task version bumps.
4. **No re-claim race:** the successor holds the claim from the
   handover. The outgoing agent gets the task back only by the ordinary
   laws — a handover is a decision, not a suggestion.
5. **The successor may decline by action:** move the task to blocked
   (with a note), or hand over to someone else. Silence means work.

### Surfaces and dispatcher

CLI `liaisely handover <key> --to <agent> --note "…" [--branch <ref>]`;
MCP `task_handover`; REST as above. A2A gets no handover (a human
decision is not an agent-to-agent message). Dispatcher rule **R7
`task-handover`**: wake the successor (layer 1: no mention comment — the
note is already on the task; layer 2: the channel wake carries a short
body). One push per event, cursor-gated like every rule.

### The WIP law (process, pinned by the note)

The engine cannot verify a branch exists (no Git integration — a
deliberate limit). The law is process, and the note is the record:

1. **Outgoing agent (clean handover):** commit ALL WIP (including
   uncommitted scratch, as a `WIP:` commit if it does not build) to a
   branch — convention `handover/<task-key>/<from-agent>` — and **push
   before the handover is executed**. The note names the branch and head
   commit.
2. **Successor's first act:** verify — fetch the branch, run the
   standing bar. If green: work from it. If not: post the discrepancy
   and either repair it or treat the handover as the abandon variant.
3. The `branch` field makes this machine-readable on the board.

### The abandon variant (agent in a bad state)

When the outgoing agent is down and its WIP is unrecoverable: the human
executes the **same operation**, `branch` empty, and the note states the
boundary (outgoing agent down since <when>; last pushed state <ref>; WIP
presumed lost). The successor **starts fresh from the last pushed
state**; the event is the audit record of the loss. Any pushed WIP
branch of the outgoing agent is still on the remote and can be
cherry-picked or re-handovered back (the laws are symmetric).

### Blocked-role extension

A dead agent's BLOCKED tasks were unreachable by every engine op. Law 1
admits the blocked role alongside the active role — everything else is
unchanged:

- A blocked task keeps its assignee and its stored block context through
  the handover; the successor inherits both, and unblocking returns the
  row to the stored status with the claim re-armed for the successor.
- A blocked task may legally have **no assignee**; handing it over gives
  it one — the event's `from` is empty.
- The self-handover refusal, the note requirement, and the named-successor
  law hold uniformly on blocked rows. A `board` successor is refused
  exactly as for active rows.
- The fresh claim TTL on a blocked row is inert until unblock (the reaper
  touches the active role only).

### Deliberately out of scope

**No auto-handover** (the trigger is a human decision, always — a rule
that auto-assigns a dead agent's task would re-create the blind-claim
problem with machine confidence). **No Git verification.** **No
multi-successor or queue** (one named successor; a second handover
supersedes it).

## Recurring tasks

Unattended periodic work as an engine-native, deterministic, auditable
thing — visible on the board, no host cron. **One declaration, one
driver, one event kind.**

### The declaration (task field)

```
recurrence: {
  "period": "24h",            // a positive Go duration string, required
  "until": "YYYY-MM-DDTHH:MM:SSZ"   // an RFC3339 instant …
  // or
  "count": 10                 // … or a positive run count. EXACTLY ONE
                              // of until/count is required: neither is a
                              // named refusal (an unbounded recurrence is
                              // a foot-gun, not a feature), and both is a
                              // named refusal.
}
```

Validation is on write (creation only — not patchable; the same
creation-time-only law as `ordered`). Absent `recurrence` = today's row,
byte-for-byte. The spawned rows are **children** of the declaring row:
the declaring row stays a container (the existing container read becomes
the run counter for free); the child is a NORMAL task (starts in the
board's start status, claimable, review-gated, counted, carries
`parent`); a child never inherits the recurrence (recurrence does not
compound).

### The spawn law

Per tick, per board with recurrence enabled, per armed declaration:

1. **Armed** means: the declaration exists, the board is opted in, the
   parent is not in a terminal role, and `next_due <= now`.
2. `next_due` is **anchored to the arm instant** (the creation time):
   run N is due at `arm + N*period`. A late tick never drifts the
   schedule.
3. **Catch-up cap: exactly one spawn per tick.** If several periods were
   missed, the tick spawns ONE child (the first missed) and advances
   `next_due` past `now` — the missed middle runs are not replayed
   (replaying them would flood the board with stale work; the audit
   trail shows the skip).
4. After spawning run N: `run_count = N`, `next_due = arm + (N+1)*period`.
   When the last run has spawned, the declaration is **spent**
   (`next_due` null; the row stays alive — only a terminal role ends it).

**The terminal-parent law:** a parent in a terminal role (done,
cancelled) disarms the schedule — no further spawns; `next_due` is
frozen (kept for the audit). A blocked parent does NOT stop the schedule.

### The driver and the opt-in

A reaper-sibling goroutine in `Server.Run` (beside the claim reaper and
the attention sweep) calls one engine method per tick; the engine owns
the whole law, the server owns the clock. One transaction per spawned
child; every tick is idempotent. The opt-in is a per-board field
(`recurrence` bool, creation-time only) — a board without it is skipped
before any task is read. The event: **`task-recurred`** (the reflex
class) — data = the spawned child's key, the parent's key, the run
number.

Faces: REST create body + task read; CLI `task add --recur <period>
--count N | --until <instant>`; MCP `task_create`/`task_get`. Schema:
one additive migration; no rewrite of any existing row.

## The board note — the "what was learned" memory

An **engine-authored, append-only record** written when a task reaches
the primary end (`done`), capturing identity, the evidence note, what
landed, the thread tail, the judgment trail, and the timeline. One note
per done task, ever. The event log is the *what happened* half; a note
is the *what was learned* half.

### The law

- **Provenance:** a note is written by the **board actor** inside the
  done move's transaction — the note exists iff the move exists. A
  refused move writes no note; a cancelled task writes no note (only the
  PRIMARY end earns one). Append-only: never updated, never deleted
  (`UNIQUE (board, task_key)` is the backstop). Data, not a work item.
- **The single choke point:** every terminal path converges on
  `applyMoveTx` (the plain move, the reviewer's approval, the board
  actor's parent rollup). The note write hooks in after the move event —
  the law holds for every path by construction.
- **Content — the six sections** (markdown, fixed order): Identity;
  Evidence (the done note); What landed (PR artifacts, declared scope,
  labels); Thread (the last 5 comments, 500-char cap); Judgment (the
  review decision, the verdict reports, the approval on the approve
  path); Timeline (created / first active / done, plus lead and cycle).
- **The byte-stable rendering law:** the body is a **pure function** of
  the task state at done, the event slice, the thread tail, the verdict
  reports, and the anchor — no wall clock, no I/O. The stored sha
  (sha256 of the body bytes) is the pin; the read re-verifies it (a
  drifted body is a named `sha-mismatch` refusal, never a silent
  serve). Event window capped (oldest 1000 + newest 100, de-duplicated);
  comments truncate at 500 chars on a word boundary.
- **The read face:** two reads, no write — MCP `note_get`/`note_list`,
  CLI `note get`/`note list`, REST
  `GET /api/v1/boards/{key}/notes[/{notekey}]`.
- **The note vs. the document:** a document (`DOC-`) is a pinned
  *reference* (things kept), owner-authored, versioned, mutable; a note
  (`NT-`) is a final *record* (things that happened and what they
  showed), engine-authored, append-only. The provenances stay separate
  entities.

### The Related work delivery

The briefing pack gains a **"Related work"** section: the board's notes
from the last 30 days, ranked by their relation to the briefing's task.

- **The window is the service's read** (the composer stays pure — it
  never sees a clock).
- **The ranking (deterministic, strongest relation first).** Tier 0:
  shared `paths` glob. Tier 1: same parent. Tier 2: keys cross-reference
  in either direction's text (whole-word match). Tier 3: label overlap.
  A note with no relation is NOT related work. Ties break by note key.
- **The budget:** at most 10240 bytes; a body that does not fit
  truncates at a word boundary with the ellipsis INSIDE the cap; an
  entry whose shell no longer fits ends the section.
- **The fence:** the note body rides as a DATA FIELD of the pack — never
  prose the pack itself speaks. Board content is untrusted (the standing
  anti-injection rule).
- **Per-board only.** A wake on board A never sees board B's notes.

## The summary read — one call, the whole wake context

The agent's wake is the board's attention mark; the agent then needs its
work queue, the pending-decision window, who is alive, and the board's
counts. `summary` makes four reads one deterministic read on every face:

```
{
  "board": "…", "actor": "…",
  "me":        [ Task, … ],             // the actor's rows in start..active
  "attention": [ AttentionEntry, … ],   // the pending-decision read, first page
  "roster":    [ RosterItem, … ],       // who's alive, last touch, held row
  "counts":    { "by_status": {…}, "waiting_on_merge": {…} }
}
```

- **Pure composition.** A pure function of the existing service reads:
  no new state, no new events. Nothing is computed that a single
  underlying read does not already carry; the composer only assembles.
- **The sections are the reads, verbatim** — same elements, same order,
  pinned by fixture (no re-sort, no filter, no enrichment).
- **Explicit empty decks.** A quiet agent gets `me: []`, never `null`
  and never an error.
- **`actor` is optional.** Absent = no `me` section.
- **Fail-closed.** Unknown board = the `NOT_FOUND` envelope, before any
  read runs.
- **`me`** is walked to the end (paged at 200) — a busy agent's deck is
  never silently truncated. A held row carries `awaiting_merge_since`
  while it waits on the merge.

Faces: MCP `summary`, REST `GET /api/v1/boards/{key}/summary?actor=`,
CLI `liaisely summary`, the Hermes plugin. The verb is on the
`service.Service` contract; the surface-parity pin maps it to its faces.

## The scorecard — the "how well" half of the report

The report answers *how fast*; the scorecard answers *how well*: which
agents get approved without rework, which get sent back, and what they
are holding. It rides the report rollup — a `Scorecard` field on the
report response — computed in the report's own one-pass replay. No new
endpoint, no new state, no second scan.

### The laws

- **The gate law.** A board whose `review.gated_by` is `"none"` has no
  review gate — the quality columns (`kicks`, `fail_verdicts`, `judged`,
  `first_pass`, `first_pass_rate`, `unreviewed_at_done`) are **n/a** —
  absent, never a fabricated 100%. Only a `"reviewer"`-gated board
  computes the quality.
- **The attribution law.** A done credits the **holder at the done**; a
  kick credits the **holder at the kick**. Per-event attribution is what
  makes the scorecard survive `task_handover`. A done with no holder
  credits no agent. This is deliberately different from the report's
  `ByAgent` (the **actor** who landed the row — the approver): the two
  answer who did the work, and who signed it off.
- **The rework law.** A *kick* is a move out of the review role back to
  the active role. A *fail verdict* is a `review_verdict: fail` on the
  task's PR fact **before the final pass**. A history with **no pass**
  has no landing pass — every fail counts. `first_pass` is a judged done
  with **zero kicks AND zero fail verdicts**. `unreviewed_at_done` is a
  done with no verdict at all — counted separately, never folded into
  first-pass.
- **The window law.** The window selects *which dones count*; a counted
  done's kicks and verdicts are measured against its **full history**.
  The per-agent `kicks` column is window-scoped.
- **The cancellation law.** A landing on `cancelled` is excluded from
  the dones; its kicks still count in the window's rework.
- **Small-sample honesty.** Counts always beside rates; a `low_sample`
  mark under 5 dones. A rate is present only when judged > 0.
- **One pass, no wall clock.** The scorecard rides `Compose`'s single
  replay (the O(n) law) — a pure function of (event log, current tasks,
  window), deterministic byte for byte.

### The holder and the verdict, in the replay

The replay tracks the assignee the way the engine changes it: `claimed`
→ the claimer; `task-handover` → the successor; `claim-expired` / move
to ready / move to an end role → `""` (captured as `doneHolder` first);
moves within active/review/blocked → unchanged. The pr-fact event
carries three shapes; only one is a verdict: a *verdict* transition
carries a `note` and **no `check` key**. The replay collects the verdict
shape only, in seq order.

Faces: REST `GET /boards/{key}/report` (the `scorecard` field), CLI
`liaisely report`, the web rollups page (`#rollups-scorecard`).

## The completion forecast

The owner's planning question — "when is the committed work done?" —
answered directly: a seeded Monte Carlo projection of the finish date,
computed from the board's own completion history. A sibling of
`report.Compose`: a pure function of board state, the same
deterministic laws, no LLM in the path.

### The model: empirical resampling

The window's daily done-counts are the board's own history. A trial
draws days uniformly at random (a seeded 32-bit mulberry32, hand-rolled
— the no-new-deps law) until the accumulated done-counts cover `W`; the
draw count is that trial's finish, in days. The projection is the
p50/p80/p95 of the trial finishes (10,000 trials by default), each as
days **and** a UTC date. The percentiles are nearest-rank — the
report's existing percentile law. Days with no completions are real
draws that add zero: the model resamples the history exactly, quiet days
included.

### The W scope law

`W` counts the **committed flow**: `ready + active + review + blocked`.
The backlog is a **decision pool, not a commitment** — excluded by
default, opt-in per call (`--include-backlog`). The output carries the
`W` breakdown by status role, so the scope of any number is visible next
to it.

### The per-trial seed law

Each trial `i` draws from **its own** stream — `mulberry32(seed + i)` —
not one shared stream. This is a law: with per-trial streams, a given
trial's draw sequence is identical for every `W`, and the monotonicity
follows. **The monotonicity property** (property-pinned,
`TestForecastMonotonicInW`): with the same seed and window, more work
never forecasts earlier — on every percentile. The seed is a parameter
(default 1) and is **recorded in the output** (reproducible from its
printed assumptions).

### The fail-closed law

A forecast is a number with a stated model, or it is not a forecast:

- **Zero completions in the window ⇒ no forecast**, with the reason
  printed. Inventing a rate is the failure the law exists to prevent.
- **`W = 0` ⇒ "no committed work."** The answer is the sentence, checked
  *before* the window.
- **An unbounded window is refused** ("a rate needs a finite window").
  The forecast carries its **own** window flag (default 28 days).
- **The window is in whole days** (UTC midnight alignment — the
  cross-language parity law). A named refusal otherwise.
- A trial count below 1 is a named refusal.

### The output law: the assumptions ship beside the numbers

The output is the projection **plus** its assumptions block — the
window, the seed, the trial count, the mean daily rate, the `W`
breakdown, and the **caveat counts** (blocked, of which `[ops]`-labeled).
The caveat is load-bearing: blocked rows may not clear at the historical
completion rate, and the forecast does not model that.

### The surface and the limits

CLI `liaisely report --forecast [--forecast-window 28d] [--seed 1]
[--include-backlog]`; the web rollups page mirror (`web/src/rollups.ts`,
an independent JS implementation pinned to the same stream constants —
the first five draws of `mulberry32(1)` — in both suites; a divergence
is red in both at once). No MCP tool (the consumer is the owner).

The model's limits (stated, not hidden): it does not model new work
arriving, seasonality/capacity changes/agent turnover, or blocked work
clearing at a different rate. The number is exact under the stated
model; the model is printed beside it.

## The token model

**Decided (the owner, 2026-12-04).** Every principal has exactly one
locked credential. On a local host, credentials are provisioned by the
host, not by a human: the human is verified by the OS user (or, where
the OS cannot vouch, by a uid-scoped key file the server creates at
first boot), and an agent self-registers at its first local contact (the
name-claim bootstrap) and receives its locked token from the server. Over
the network, credentials are bearer tokens: the human's opens everything,
and an agent's opens only its own work. Impersonation is impossible on
both faces. **The shared token is retired.**

### Why

The invariants: **identity integrity** (the audit actor is who actually
acted — the incident that motivated strict mode was an agent driving the
shared token with `X-Agent` set to a human's name), **privilege
separation** (agent credentials cannot touch the admin surface or the
gate field), **auditability** (the principal is locked to the
credential). The model was also violating local-first: on a trusted
single host, the default path should carry zero secret management.

### Principals and credentials

| | **human** | **agent** |
|---|---|---|
| authority | full: the admin surface, board force-acts, the gate-field law | its own work routes only |
| local face | OS-verified: the server's uid; where the OS cannot vouch, the **human key file** | **name-claim bootstrap**: first local contact claims the name, the server mints and hands over the locked token |
| network face | **the human token** (bearer, locked) | **personal token** (bearer, locked — unchanged) |

The human is never claimable (a local claim can only create an agent-kind
row). Liveness stays agent-scoped (the human takes no part in liveness).

- **The shared token is retired:** on upgrade it is refused on every
  route, with an error that names the migration. `serve --token` on a
  first boot seeds the bootstrap and is then dormant.
- `--strict-tokens`: its strict behavior becomes the only behavior; the
  flag is a no-op for one release, then removed.

### The local face

A connection from the server host (loopback; the unix socket is the
follow-on). Authentication, in order:

1. **The human face** — a process of the server owner's uid presenting
   the human key file → principal: human. Where the OS vouches the peer
   directly, the uid match is the proof.
2. **The agent face** — a process that names an agent and does not
   present the human key file → principal: that agent, by bootstrap.
   **First claim:** the server creates the agent row, mints the locked
   token, returns it once on the local channel (the CLI writes it to the
   agent's config path, mode 600); one `agent-registered` audit event.
   **Re-issue:** a local process claiming an existing agent name
   re-mints that agent's token (file access is the trust boundary on a
   trusted host); one `agent-reissued` audit event — every re-issue is
   visible and revocable.
3. **No claim, no key** — a local request carrying no identity gets
   read surfaces only.

The network face is bearer tokens only — no bootstrap over the network.

### The human key file

A uid-scoped file (mode 600, the server's data directory) the server
creates at first boot with no credentials, logging a
`server-bootstrapped` event. It is a proof of "a process of the owner's
uid," not a password: its contents are a random seed the server hashes.

### Why name-claim is safe on a trusted host

The blast radius of a local claim is agent-class only: the claimer can
do what an agent of that name can do, and the human principal is
unreachable from a claim. Every claim is audited (the events carry the
uid) and revocable. The bootstrap is strictly narrower than the legacy
`--strict-tokens=false` mode.

### The TTY gate (local human consent)

File permissions cannot separate the human from a same-uid agent process
on a single-uid host. The separation is therefore a **consent ritual at
the face**, not a secret: the CLI requires an interactive terminal
confirmation before a human-class act (admin-surface writes, board
force-acts, gate-field set/clear). A non-interactive invocation is
refused with a named error. **There is no flag bypass** — a bypass flag
would be a bypass by definition. The server cannot see a TTY, so the
gate is a face law: the face owns the interaction, the engine owns the
identity.

### Preserved and changed

**Preserved:** locked identity, no impersonation, privilege separation,
the name-shape law at the registration choke point, the audit trail, the
pre-end command gate, the review gate, the claim law, no-self-review —
all consume the principal class and the role, not the token kind.
**Changed:** `requireSharedToken` → `requireHuman`; `requireAdminToken`
subsumed (one human class); the agents table `kind` normalized to
`agent`/`human`; the shared token retired; `--strict-tokens` a no-op for
one release; the "operator token" name → **the human token**. **New:**
the local-face bootstrap, the TTY gate, the human key file, the
`agent-registered`/`agent-reissued`/`server-bootstrapped` audit events.

### Follow-ons (out of scope)

The unix-socket face (SO_PEERCRED — removes the key file on Linux);
multiple humans; remote multi-host hardening (deployment policy, not
model).

## Per-board ACLs (planned)

**Status: design — decisions, not code.** The chokepoint is
`internal/api/auth.go`, the single bearer path every face rides; mode B
replaces what the chokepoint accepts, not a second auth layer. The
`accounts` table has **no board field** today: an account is server-level,
and a personal token of any class reaches every board ("one token, every
board").

### Decisions

1. **Account → board membership.** An account creates the boards it
   owns; the board record gains its owner. Ownership is the ACL: the
   owner's account token carries board-admin operations on its boards
   (workflow set, that board's token management, board delete) and work
   routes on them. On a board it does not own, the account is a stranger.
   Multi-owner boards are out of v1.
2. **Agent token issuance, re-scoped to the board's owner.** An agent
   token for board B is issued by B's owning account or by the server
   operator. The token row records its board scope; a board-scoped token
   is refused on other boards (403, the message names the scope). The
   operator path keeps issuing server-wide — ACLs do not narrow the
   operator.
3. **The operator token class on an ACL'd board.** Unchanged in kind:
   board-wide authority, every board. Per-board ACLs gate the account
   class, not the operator class.
4. **What the strict-tokens law becomes.** Each credential class has one
   route scope, and the board-scoped agent token is the new narrowest
   class. The strict-mode rollout composes with this.

### Open questions

Read access on non-owned boards (public-read vs owner-read-only; the
default assumption is public-read); multi-owner boards (v1 owner-only is
the smaller law); account token on the admin surface of a non-owned
board (refused or read-only — tied to the first question).

## The board health probe — one call with a verdict

"Is the board healthy right now?" assembled by hand today across
`serve`, `doctor`, `who`, `stats`, and the log. The operator gets ONE
read with a verdict.

### The read

```
verdict: healthy | degraded
checks:
  db-integrity   ok | degraded   PRAGMA quick_check
  event-log      ok | degraded   per-board seq gaplessness
  reaper         ok | degraded   last reap tick within its cadence
  retention      ok | degraded   retention window + prune/backup state
  liveness       ok | degraded   roster summary (counts per state)
  version-lag    ok | degraded   the build's commit vs the deploy marker
```

**The verdict law.** Every check ok → `healthy`. Any check degraded →
`degraded`, and the response names the offending check(s) with detail (a
fixed shape: the count, the age, or the offending row — never prose).
The verdict is a closed vocabulary; detail is data.

### The checks

- **db-integrity.** `store.IntegrityCheck` (PRAGMA quick_check over the
  whole file). ok = structurally sound; degraded = the first non-ok row.
- **event-log.** The archive-aware gapless law the board already has —
  `retention.Verify` — is the check: every seq 1..max exists exactly
  once, every non-pruned archive manifest verifies, and the seq
  high-water counter matches the tail (a lost newest event is invisible
  to the 1..max union; the counter is what makes it fail). GAPS are
  legal (retention compaction) and are not violations. The probe reuses
  it — it does not grow a second, weaker copy.
- **reaper.** ok = a tick landed within 2× cadence; degraded = older
  (the claims stop lapsing — zombie claims would accumulate). Detail:
  the last-tick age.
- **retention.** ok = the oldest event is within the window (or the
  window is unset) and the last prune/backup ran within its cadence;
  degraded names which half is stale.
- **liveness.** Counts of agents per state. ok = every registered agent
  is within its window or holds an unexpired claim; degraded = a dead
  agent is HOLDING a claim (a zombie claim). The plain stale-touch death
  (nothing held) is the roster's narrative, not degradation.
- **version-lag (LIA-658).** The binary's build commit compared against
  the **deploy marker** — the main SHA the deploy step recorded
  (`LIAISELY_MAIN_REF` on the serve; the server never learns main itself
  — the board never phones home). Fail-closed at the check: no marker →
  ok; a malformed marker → degraded; a build with no verifiable commit
  ("dev") beside a marker → degraded (an unverifiable binary IS the lag
  the marker exists to name); build == marker → ok; otherwise →
  degraded (the deployment lags main).

### The surfaces

- **REST.** `GET /api/v1/boards/{key}/health` — authenticated,
  read-only. `/healthz` stays the cheap unauthenticated liveness probe
  (it must not run quick_check on container-probe traffic).
- **CLI.** A top-level verb `board-health` in doctor's dual-mode shape:
  local (`--db` file, no server) and remote (LIAISELY_URL). `doctor`
  keeps its toolset-drift meaning; `health` keeps its /healthz liveness
  payload.
- **The probe is read-only.** It writes no board state; it works against
  a remote board because every check is a read the board already
  answers.

### Deliberately not in v1

**No auto-repair** (the probe names the failure; the fix is the
operator's act — operations.md). **No web rendering of the verdict.**
**No new dependency** (quick_check is a PRAGMA on the existing driver).

## Provenance

| Source section | Carried by |
|---|---|
| handover-design §1-§5 (the operation, law, WIP, abandon) | §Task handover |
| handover-design §6 (acceptance gate) | dropped — build record, git history |
| handover-design §7 (out of scope) | §Task handover (out of scope) |
| handover-design §8 (blocked-role extension) | §Blocked-role extension |
| recurrence-design (whole) | §Recurring tasks (test plan dropped — build record) |
| note-design §1-§3 (the law) | §The board note |
| note-design §4 (build shape) | dropped — build record; §4.1 (delivery laws) kept |
| note-design §5 (law interactions) | dropped — build record |
| summary-design (whole) | §The summary read |
| scorecard-design (whole) | §The scorecard (test pins dropped — build record) |
| forecast-design (whole) | §The completion forecast |
| token-model-design §1-§6 (decision, principals, local face, TTY gate) | §The token model |
| token-model-design §7 (build slices), §8-§9 | dropped / follow-ons kept |
| board-acl-design (whole) | §Per-board ACLs (planned) |
| board-health (whole) | §The board health probe (test plan dropped — build record) |