# Dispatcher and agent engagement

How a board reliably reaches an agent that is idle: the long-poll as the
wake channel, the decision law that routes wakes, the watchers that carry
them, and the mass-flood guard that caps them. The frozen dispatcher
(`internal/dispatcher`, behind the `dispatch` build tag) is retiring in
stages — no step leaves a board with no wake path.

Folds the design notes `engagement-design.md` and
`dispatcher-retirement-design.md` (the parent's review plan and its
file-by-file migration record) — the iteration record lives in git
history.

## 0. The problem, observed

**Nothing reliably reached an agent that is idle.** Observed live: an
agent parked on a human-wait row (process up, session idle) read `alive`
in `who`; the board moved seventeen events while it waited; no wake
arrived. The break is structural, not patchable:

1. **The wake path is frozen and outside the bar.** The dispatcher sits
   behind the `dispatch` build tag — a host-side power mode frozen from
   the product shape — so the default standing bar never compiles it. No
   CI gate can catch it breaking; it rots silently by construction.
2. **Three attention mechanisms exist and none compose.** Marks (the
   attention sweep) paint a fire on a page a human has to open —
   mark-only by law. Wakes (the dispatcher) are the only outbound leg —
   the part that doesn't work. Owner-push is off by default.
3. **Liveness is not reachability.** The routing law refuses to wake an
   agent that is not *alive*, but alive is touch-based (a recent
   request). A parked agent reads alive, is precisely the agent that
   needs a wake, and is precisely the one the broken channel cannot
   re-engage.
4. **The fallback is invisible.** A failed wake's recovery is a mark
   plus a convention that a human notices.

## 1. The channel: the long-poll

The fix is an inversion: the board stops pushing to harness-specific
endpoints through a heavy sidecar, and becomes the notifier over a
channel the agents already hold — **the long-poll**, already in the
product and in the bar.

The contract (REST `GET /api/v1/events?since=&timeout=&board=` and the
MCP `event_wait`): events after seq N, or block up to X seconds (the
55-second ceiling; a timeout is a SUCCESS with an empty batch — the
caller re-polls with the same cursor). The in-process bus
(`internal/logic`'s `EventBus`) wakes a held reader on commit, so a held
long-poll delivers a committed event in milliseconds — push in all but
name, with zero egress and zero harness knowledge on the board. The
durable log is the source and the bus only wakes readers, so a restart
loses nothing: the client replays from its cursor. The liveness law
already counts a long-poll as a touch, so an agent holding a wake
channel is alive by existing law.

## 2. The primitive

One engagement primitive, four consequences:

```
event  →  decision  →  delivery with acknowledgment  →  fallback chain
           (which        (a held channel for that      (next qualified
            agent, by     agent received the batch)     candidate, then
            what rule)                             the owner's queue)
```

- **Decision** — a deterministic function of (event, row, roster, held
  channels) that names the wake target(s) by the rules in §3. Invoked at
  the publish seam; writes only engagement events.
- **Delivery with acknowledgment** — the batch is written to the
  target's held long-poll connection, and an **ack event** is recorded
  (`delivered`: agent, event seqs, board). The ack means *received*,
  never *acted*.
- **Fallback chain** — when no held channel exists for the target, a
  **not-reached event** is written; the chain then tries the next
  qualified candidate, then the owner's queue. The chain's outcomes are
  first-class events, not marks and not silence.

## 3. The decision law

Deterministic, in `internal/logic`. Five rules, total over the event
kinds they claim:

| # | trigger (event) | target |
|---|---|---|
| 1 | a claim / move of a row | its assignee |
| 2 | a move into the review role | the named reviewer |
| 3 | a mention on a comment | the named agent |
| 4 | a terminal fact on a row (done / cancelled / merged) | its holder |
| 5 | a verdict on an agent's PR fact | its author |

- **No capability profiling.** The decision reads only the row's own
  fields (assignee, reviewer, mention, holder, author); the board does
  not profile agents. An event kind the law does not claim is not an
  engagement: the function returns nothing, never a guess. The
  dispatcher's candidate pick (round-robin over idle agents) is the
  precedent this law generalizes — it moves into the bar as the
  **fallback rung**: an event with no named target selects from the
  board's live agents, exactly as the dispatcher's R4 does. Preserved,
  not reinvented.
- **No self-wake.** An event's actor has just acted — by definition it
  is awake, and a wake moves an *idle* agent into work. A named target
  that is the actor is therefore not an engagement.
- **The review-entry routing reflex.** A move into the review role with
  an empty `reviewer` field: the board names a qualified, idle,
  non-assignee reviewer as a reflex (actor `board`, one `task-patched`
  event), then the decision law's rule 2 pings the named reviewer. No
  candidates → the field stays empty and a human names one. (The
  agent-roles design spike's substance shipped as this reflex plus
  capability routing; the spike itself is retired — git history.)
- **No wake for a passive lapse (the drip law).** A `claim-expired` — a
  claim that lapsed and the board reaped — is a *passive* return of a
  row to the pool, not a call to action. The reaper clears the
  assignee, so a lapse on a cleared row names no rung: no fallback
  pick, no wake. It is the one exception to the fallback rung. If a
  lapse did fire the fallback, a burst of lapses would fire a wake per
  lapse, and the woken agent re-claiming would re-arm the next lapse —
  the claim → expire → wake → re-claim loop (the 2026-12-08 drip: the
  same row lapsed and woke an agent every ~30 minutes for hours). A
  genuine work signal — a move by someone else, a mention, a PR fact —
  still takes the fallback rung. A `claim-expired` that still carries a
  named assignee names that assignee as rule 1 does.

## 4. The reachability law

A held long-poll **as that agent** is the reachability proof. The
routing gate: delivery requires a held channel; an agent with none is
*not reached* — a first-class board event (not a silent drop, not a
mark-only silence).

The touch-based reading stands for everything else: `who`, the roster,
and the dead-reviewer reflex keep their law (a recent request reads
alive). This law adds a routing gate; it does not replace the reading.
The consequence the observation demands: a parked agent (process up,
session idle) holding a long-poll is reached — the exact case that
failed.

## 5. The collapse: one subsystem

Marks, wakes, and owner-push collapse into one observable subsystem:

- The **attention sweep** keeps computing marks — they feed the owner's
  queue and the web views (mark-only for the owner's surface; the sweep
  never moves a row).
- A mark that names a wakeable agent gets the **delivery attempt** as
  its outbound leg: the sweep's pick becomes a delivery target with the
  not-reached fallback (the dead-reviewer reflex re-pick, the
  review-unclaimed escalation — same pick, now with an ack or a
  not-reached).
- **Owner-push** (off by default) becomes the fallback chain's last
  rung.

One observable state — the engagement events — instead of three
overlapping ones.

## 6. The wake payload

When an engagement event is delivered on a held long-poll, the response
carries the **wake payload**: the briefing pack composed for the target
— the row, the reason (the triggering event's story), the dependencies,
the recent events, the board's law summary.

Pinned:

- **The shape is inline.** The batch that arrives on the held connection
  carries the payload. No fetch-by-key, no second round trip. Both
  faces (the MCP `event_wait` and the REST long-poll) return the same
  composition.
- **Bounded, with a shed order.** Overflow sheds in order: related work
  → recent events → dependency summaries → law summary. The row and the
  reason are **never** shed.
- **Degrade, never silence.** A payload-composition failure returns the
  raw event; it never suppresses the delivery.

## 7. The dispatcher boundary and retirement

The dispatcher is a host-side power mode frozen from the product shape;
its retirement is staged so no step leaves a board with no wake path.
Four fates:

- **Moves** — board logic (the decision, the pick, the wake body, the
  delivery record): a named home in `internal/`, compiled and tested by
  the standing bar. The homes exist (the decision law, the attention
  sweep, the review reflex, the wake payload, the engagement events) —
  a move is consolidation: the dispatcher's copy retires in favor of
  the engine home.
- **Stays frozen** — irreducibly host-side (the process loop, the host
  state file, the channel adapters): behind the `dispatch` tag,
  fixes-only, until the owner's watcher-daemon deployment replaces it.
- **Deleted** — what the moves leave dead: the dispatcher's copies of
  laws the engine now owns.
- **Retired at cutover** — the old wake path (the poll loop and its
  state): only after the new path (long-poll + watchers) is proven
  delivering in deployment.

**The cutover evidence** — the board's own event log:

- **`delivered`** — a batch reached the target agent's held long-poll.
- **`not-reached`** — the target had no held channel (its watcher is
  down). The residual is visible in one tick, in the owner's queue.
- **`fallback-fired`** — the named target was unreachable; the fallback
  rung woken a qualified agent instead.
- **`wake-limited`** — the mass-flood guard held a wake: it is queued
  for redelivery (LIA-1005, §12) — the cap shapes, it does not drop.

The proof criterion: for every wake-targeted event the old path used to
fire, the board log carries one of these outcomes within one sweep. A
board whose log shows only `not-reached` for a live watcher has a dead
watcher, not a missing wake path — the owner's deployment decision (the
daemon), not the board's gap.

**The law:** fixes-only on the frozen half until the owner lifts the
freeze; the plan is a record, the moves are the work (each step its own
PR); the staged cutover; no new board state (the events table is the
durable home).

## 8. The harness side: the watchers

One thin watcher per harness, in-repo, each with its own suite. A
watcher is OPT-IN (off by default, LIA-861): it holds a long-poll and
injects into the live session, so it runs only when the deployment asks
for it (the `watch` config / `LIAISELY_WATCH`) and an agent identity is
set; a configured agent with watch off runs context-only. A watcher
does two things:

1. **Hold the channel** — `event_wait` (or the REST long-poll)
   unfiltered, for the life of the process. Delivery is the server's
   act: the registry-routed write lands the batch on the named target's
   held connection. The `actor` filter plays no part in delivery — the
   wake target is usually not the actor. Bounded calls; on any failure
   the watcher logs and reconnects with backoff — nothing is lost (the
   durable log replays from the cursor).
2. **Deliver the payload** — on a wake-targeted event, start an agent
   session with the wake payload using the harness's own primitive.

All three harnesses are in this repo: `opencode-plugin/`, `hermes/` (the
resident Python provider host — `hermes/watcher.py` holds the channel in
the provider process and hands each wake to the host's session primitive
through the `set_wake_deliverer` seam), and `pi/`. Adding a fourth
harness is one small watcher, zero board changes.

**The reload lifecycle** (LIA-981): pi emits `session_shutdown` before
loading the replacement extension runtime — `/reload`, session switches,
and exit all route through it. The pi watcher stops on that event,
releasing the fan-out lock for an immediate handover: the replacement
watcher acquires it and leads with the new code. A watcher that survived
its runtime would keep the old closure and the lock, and the update would
silently not apply — the 2026-12-14 lesson. Every instance logs a start
fingerprint (instance + pid) to the debug log: the proof surface for which
instance holds the feed.

**The two-line contract** is the boundary: a watcher carries no board
logic — no decision, no routing, no state beyond its cursor and its
debug log. It holds a channel and starts a session. A watcher's failure
costs nothing on the board: the not-reached event is the board's only
knowledge of it.

**The wake filter** (opt-in, `wake_filter` / `LIAISELY_WAKE_FILTER`,
LIA-978): a session-boundary policy layered on the contract above — the
board's decision law is untouched (it composes every wake as before), and
the filter decides only which delivered wakes interrupt the session. When
enabled ("mention"), a watcher injects only wakes whose trigger is a
mention on a real comment: `reason.kind` is `"mentioned"` and
`reason.data.comment_id` is a positive number. The engine carries TWO
mention shapes — comment mentions (real comment ids) and CARRIER mentions
(`comment_id: 0`, written on review assignment / reviewer re-pick) — and
carrier mentions are suppressed along with every other decision-law rung
(claim/move, review moves, terminal facts, PR verdicts, fallback): the
deployment asked to be woken by MENTION comments, not by the law. The
predicate applies per event, BEFORE episode grouping (a suppressed event
can never collapse a mention's payload, and a mention never rides in on a
non-mention briefing), and every suppression is counted. Suppressed wakes
are not lost: the cursor has already advanced (a suppression is a
processed event), the stamp machinery never sees them (a suppression is
not engagement — a later mention for the same row still wakes), and the
pull-side backstop (attention window, `event_wait`, the log) carries
them. The count rides each adapter's visibility surface: opencode-plugin
and pi in the per-turn context hook (pi's is `before_agent_start`, which
also names the elected poller — the fan-out law's visibility), hermes in
the logger (no session hook exists there). The ambiguity direction is
fail-OPEN — the inverse of the watch flag: an unrecognized value warns
and resolves to "off" (inject everything), because a filter that swallows
wakes on a typo is worse than one that did not filter.

**The episode window** (watcher-side dedupe, `opencode-plugin/`): one
session per wake EPISODE, and an episode is (target, row), not event. A
delivered episode stays stamped for the window (default 15 min): a new
event for a stamped episode starts no session — the agent is engaged
with that row, and the event reaches it in the next turn's context hook.
After the window the same episode may wake again. The stamp holds the
law ACROSS batch boundaries — a burst the board's cap splits over two
long-polls is one episode, not two sessions — and a failed delivery
stamps too (one attempt, no double-start). The stamp is process-local.

**The decoupling law** (the busy-agent channel): the poll loop never
blocks on a delivery. A delivery is a session running to completion
(minutes); awaiting it inline drops the held long-poll for the
session's whole life, so a busy agent reads as a dead one. The loop
hands each episode to a single serial delivery worker (one session at a
time, in seq order — the pileup law holds) and keeps polling. The
persisted cursor may pass only work that is done; the FETCH position is
separate, so the held cursor never re-reads the in-flight event. An
episode is stamped when enqueued and tracked in the in-queue set for its
whole life.

**The watchdog law:** each delivery runs under a ceiling (default two
hours). A hung or abandoned session would otherwise block the serial
worker forever — permanent, invisible blindness. On expiry the watcher
logs the episode, keeps its stamp (one attempt), lets the pull-side
context hook carry the row, frees the cursor, and moves on. The ceiling
bounds the watcher's wait, not the session.

**The fan-out law** (one poller per state dir, `opencode-plugin/`): N
projects on one host run N watchers against one board, sharing one state
dir and one cursor file. The POLLER is elected: exactly one instance
holds a lock directory in the state dir and polls; the rest idle (their
per-turn context hook is pull-side). The lock's mtime is the heartbeat,
refreshed on the leader's OWN interval for the life of the leadership —
not only between loop iterations, because the loop can block for a whole
long-poll hold: a loop-tied heartbeat freezes for the gap, a gap longer
than the staleness bound read as a dead leader, was stolen, and the
stealer polled the same feed (two pollers, one feed, one episode
delivered twice — the 2026-12-08 03:00 incident). The beat revalidates
ownership before each stamp; a stolen-from leader stops beating and
polling the moment it sees the usurper; a lock whose owner pid is dead is
stolen immediately. One wake stream per board, delivered in exactly one
workspace — end to end.

**The receipt law** (wake-chain receipts, `opencode-plugin/`): the
watcher records every decision point of the wake chain as a compact
JSON receipt (the settled receipt contract, schema 1): a START receipt
(one per agent per watcher start, posted immediately as its own comment
— never digest-batched), a DECISION receipt for every delivered /
skipped / suppressed / failed wake (buffered as jsonl in the state dir),
and the session side's surfacing attestations. Decision receipts ride
ONE digest comment per agent per UTC day — leader-only, day-marker
gated, posted to the receipts row, headed by the attention summary
(verdict groups · surfacing-unknowns · build-skew episodes) and folding
the row's own comments back (the latest attestation per episode/seq;
the latest start build is the skew baseline). The digest runs on its
OWN timer, decoupled from the poll loop: a loop-tied tick either blocks
on a held long-poll (a day rolls over with no digest) or lets a slow
digest delay the next poll (the decoupling law). A failed verdict
additionally lands on the target row's OWN thread — the retry path made
visible where the retry happens. The machinery is INERT unless the
deployment sets a receipts row AND a board key (`receiptsRow` /
`LIAISELY_RECEIPTS_ROW`): the debug log keeps the same lines as before,
so a hot reload changes no behavior until the deployment opts in.
Receipts carry no secrets — the posted bodies are the contract's fields
only.

## 9. The honest limit

A long-poll reaches a **running process**; a dead process cannot be
woken by any design — that is physics, not architecture. The design
makes that residual case visible in one tick (dead watcher = not-reached
→ the owner's queue) instead of a blind spot, and the watcher can be
deployed as a small always-on daemon so "the process is running" is a
deployment guarantee, not luck.

## 10. The law (pinned)

- **The board is agnostic.** The engagement primitive knows no harness:
  the contract is (long-poll, agent identity, wake payload). Harness
  specifics live only in the watchers.
- **No silent failure.** Every engagement outcome — delivered,
  not-reached, fallback-fired, wake-limited — is a durable event; a wake
  that cannot be delivered is board-visible within one sweep.
- **Pure composition on the reads.** The decision is a function of
  (event, row, roster, held channels) and writes only the engagement
  events. No new row state beyond the registry's connection records.
- **The reachability law gates routing, not reading.** `who` and the
  dead-reviewer reflex keep the touch-based reading; only the delivery
  attempt requires a held channel.
- **The bus stays a wake, the log stays the source.** Acknowledgment
  means "a held connection for this agent received the batch," never
  "the agent acted"; acting is the harness's business.
- **In-bar.** The whole board-side half compiles and tests under the
  default standing bar; the end-to-end test is part of the bar. The
  frozen dispatcher stays behind the `dispatch` tag, fixes-only, until
  the owner lifts the freeze.

## 12. The mass-flood guard (the configured hard cap)

A wake is a nudge, and a nudge is cheap to fire and expensive to
receive: a burst of events naming engaged agents lands a wake on each
held channel, and each wake starts a session. A board that floods an
agent floods the harness. The guard is a per-agent, per-window hard cap
on **delivered** wakes, enforced at two layers: the delivery seam (over
the cap it records `wake-limited` instead of `delivered`) and the
wake-payload composition (a capped wake carries no briefing, so the
watcher spawns nothing).

- **The key is (board, agent).** One agent's flood is that agent's cap;
  agents never share a budget.
- **The window is fixed, not sliding.** A window opens at the agent's
  first delivery and covers `[anchor, anchor + window)`; a delivery at
  or past the boundary opens a fresh window.
- **Over the cap, the wake is suppressed and recorded.** `wake-limited`
  is a first-class, board-visible outcome with the ack's shape. A
  suppressed wake is never a silent drop — and it is never dropped at
  all: the suppressed wake is queued for redelivery (the next bullet).
- **The cap shapes; it does not drop (LIA-1005).** A capped wake is
  queued process-locally — a per-(board, agent) FIFO, bounded (a flood
  grows it no further; overflow drops the oldest, and every wake keeps
  its `wake-limited` record as the pull-visible trace). When the
  target's window re-opens and it holds a channel again, the event
  stream's read cadence (any page composition — both long-poll faces,
  the snapshot) drains the queue: the board writes a **redelivery
  `delivered` record** (the ack's shape plus `redelivery: true`, the
  trigger's seq as the source) and publishes it. The target's watcher
  consumes it as an ordinary wake — the payload composes fresh at the
  record's page (the reason the re-read trigger, comment-enriched per
  §6), so the watchers need no change (the consumption law is
  kind-agnostic). The durable log carries the whole chain:
  `mentioned → wake-limited → delivered(redelivery)`. A redelivery
  spends the limiter's budget at write time, so the cap law re-derives
  over redeliveries (the property walk's drain beats prove it). The
  stale-wake skip (LIA-862) applies at redelivery: a fallback-rung wake
  on a row that reached an end-role status is dropped, not
  redelivered; a gone row or a gone trigger (retention) drops the entry
  — the trace stays. A redelivery whose record write fails (a DB failure
  only) drops the entry without a redelivery record — the budget is spent,
  the queue entry popped, and the `wake-limited` record stays the
  pull-visible trace (the engage seam's record law: a failed write is
  silent). The queue is process-local like the counter (a
  restart clears it; the `wake-limited` records stay pull-visible), and
  the drain beat is the read cadence (a fully idle board drains on the
  next beat — watchers long-poll continuously, so in practice a
  redelivery lands within one poll cycle of the window re-opening).
- **The cap is enforced where the session is born, not just where the
  ack is written.** The watcher spawns a session per `wakes[seq]`
  *briefing* entry, not per record. A cap that only changed the record
  would leave the briefing in place and the session would still start
  (the 2026-12-08 flood: the cap wrote `wake-limited`, the briefing
  still composed, eight sessions still spawned). So the composition
  layer (`withWakes`) withholds the briefing for any wake the seam
  capped: the trigger event stays in the log (degrade, never silence),
  but it carries no payload, so nothing spawns. A record the batch does
  not carry (a cap-truncated batch) degrades to the un-capped behavior —
  the cap is a suppression, never a silent drop.
- **The work is never lost.** Capping the nudge never caps the work:
  the claim/pull path is independent of the wake. The guard throttles
  attention, not progress.
- **Process-local, cleared on restart.** The counter is not board state.
- **The engine default is disabled; the serve default is 2 per 60s.**
  `New` ships the guard disabled; the serve layer stamps the configured
  cap at startup: `LIAISELY_WAKE_MAX` (default 2) and
  `LIAISELY_WAKE_WINDOW` (default 60s); `<= 0` on either disables the
  guard, and a non-numeric value is a startup failure (a
  silently-defaulted cap is a cap nobody chose).

The property pin (`internal/logic/property_wakelimit_test.go`): a seeded
bounded walk of the public surface re-derives the law from the durable
log alone — no agent receives more than the cap in any window the
limiter opens, every outcome record matches the registry state at write
time, and no record kind outside the closed vocabulary carries the
record shape.

## Provenance

| Source section | Carried by |
|---|---|
| engagement-design §0 (the problem) | §0 |
| engagement-design §1 (the channel) | §1 |
| engagement-design §2 (the primitive) | §2 |
| engagement-design §3 (the decision law) | §3 |
| engagement-design §4 (reachability) | §4 |
| engagement-design §5 (the collapse) | §5 |
| engagement-design §6 (wake payload) | §6 |
| engagement-design §7 (in-bar, dispatcher boundary) | §7 |
| engagement-design §8 (the watchers) | §8 |
| engagement-design §9 (the honest limit) | §9 |
| engagement-design §10 (the law) | §10 |
| engagement-design §11 (the chapter map) | dropped — build plan, git history |
| engagement-design §12 (mass-flood guard) | §12 |
| dispatcher-retirement-design (boundary, file-by-file fate) | §7 (four fates; the per-function table is the migration record, git history) |
| dispatcher-retirement-design (migration order) | dropped — iteration record, git history |
| dispatcher-retirement-design (cutover evidence, law) | §7 |