# Watcher conformance kit — the written contract (LIA-991)

**Status:** contract v1 — the laws below are settled by the three shipped
adapters (`opencode-plugin/watcher.ts`, `pi/watcher.ts`, `hermes/watcher.py`)
and the receipt vocabulary settled on DOC-3 (LIA-990). The fixture corpus
(`docs/watcher-conformance/fixtures/`) pins each law class; the per-adapter
runners assert the corpus against each implementation. This doc is the
contract the runners enforce; where an adapter diverges, the divergence is
recorded in §9 — the kit records drift, it does not paper over it.

Scope (from the row): docs + fixtures + runners under/alongside the adapters.
No engine code. Certification (the receipts-coupled phase — build
attestation, start receipts, surfacing verdicts) lands after the receipts
deploy gate (LIA-994, pi's side); the kit's surface that certification
layers onto is marked §8.

## 1. The two-line contract (canonical)

The watcher carries no board logic — no decision, no routing, no state
beyond its cursor and its log. It does exactly two things:

1. **Hold the channel.** A long-poll to `GET /api/v1/events` (board-scoped,
   `since` = the cursor) for the life of the host process — not the life of
   a turn. Bounded; on any failure it logs and reconnects with backoff. A
   board outage is invisible to the board, and nothing is lost: the durable
   log replays from the cursor.
2. **Deliver the payload.** On a wake addressed to this agent (a
   `wakes[seq]` briefing whose `target` is us), start an agent session with
   the payload as its first message, through the host's own session
   primitive (the injected deliverer).

Everything else in this doc is a law about HOW those two lines behave under
real feed conditions: bursts, restarts, outages, duplicate events, and
wakes addressed by the decision law that the session-boundary filter does
not want.

## 2. Episode law

- **The episode key** is `(target, row)`: `"<target>|<taskKey>"`. A burst is
  "one row, one target" — together they name the episode the payload refers
  to.
- **In-batch collapse:** a burst for one episode inside a single batch
  collapses to the NEWEST briefing — one session per episode per batch.
- **The window law (cross-batch dedupe), completion-aware** (the settled
  law — the old wall-clock stamp is dead; see F4's re-arm case):
  - A delivery START stamps the episode. When the deliverer RESOLVES
    (session complete), a completion stamp is recorded.
  - An episode is ACTIVE while: (a) it completed and the post-completion
    grace has not elapsed (`postCompletionGraceMs`, default 60s — the agent
    is engaged with the row; a new trigger reaches it via the pull-side
    backstop, no second session), or (b) it has not completed (queued, in
    flight, or failed) and the full window (`episodeWindowMs`, default 900s)
    has not elapsed — for a failure this is the RETRY throttle: one attempt,
    then the window, then the context hook.
  - A new event for an ACTIVE episode starts NO session (verdict
    `skipped-stamped`, or `skipped-same-turn` while the episode is still
    queued/in flight — §7). A skip is a PROCESSED event: the cursor advances
    past it.
  - Once the grace (or a failure's window) elapses the episode is RE-ARMED:
    a fresh trigger is a new episode and wakes again. This is the law that
    killed the 2026-12-14 15:29 stamp incident: "delivered 5 minutes ago"
    must NOT read as "still engaged" — a mention 5+ minutes after a
    completed delivery is a new wake, full stop.
  - The stamps are process-local (like the cursor's in-batch window): a
    restart wipes them. Cross-process duplication is prevented by the
    fan-out law (§6), not by shared stamps.
- **Filter-before-grouping ordering law:** the wake filter (§5) runs BEFORE
  episode grouping, per event. A suppressed event can never collapse a
  mention's payload away (groupEpisodes keeps the newest), and a mention
  never rides in on a non-mention briefing.

## 3. Cursor law

- **The math:** the cursor is the max of its current value, the feed head
  (`last_seq`), and every event seq seen in a batch. Grouping and delivery
  happen AFTER this math, so they can never lose or double an event.
- **What counts as processed:** every event — delivered, stamped-skipped,
  filter-suppressed — advances the cursor. A suppressed wake is processed:
  received, counted, passed. The pull-side backstop (attention /
  `event_wait`) carries what the watcher suppressed; the cursor law is the
  nothing-lost guarantee underneath it.
- **Commit timing (per adapter — recorded, not harmonized):**
  - opencode: the cursor is GATED below the oldest NOT-YET-STARTED episode
    (the queue head): an episode commits at session START (the cursor may
    pass it while the worker chews it — re-delivering a running episode is
    pure duplication, the 2026-12-14 spam incident); the queued remainder
    stays below the gate. Fetches ask from the processed head (`targetCursor`),
    not the persisted cursor, so the gate never triggers a re-fetch storm.
  - pi: the cursor commits after the batch's deliveries settle (the loop is
    inline — the batch is processed atomically or not at all). A mid-batch
    death leaves the cursor below the whole batch: the restart re-fetches the
    batch, and the (process-local, wiped) stamps do NOT suppress the
    re-delivery. Recorded divergence: see §9 (F2).
  - hermes: the cursor advances on RECEIPT, before delivery (no episode
    state at all). A reconnect can never re-inject (no duplicate) and an
    outage can never lose one (no loss).
- **Persistence:** the cursor persists to the state dir (`cursor` file) so a
  returning watcher resumes; a FRESH install (no persisted cursor) baselines
  to the feed head on its first successful poll and delivers nothing from
  that batch — history is not a wake (the cold-replay spawn storm).
- **Restart safety, the contract-level statement:** after an abrupt restart,
  the watcher re-fetches exactly the events below its committed point and
  never re-delivers an episode that committed at session start. The
  fixture F2 pins the opencode reading of this law and records the pi
  divergence beside it.

## 4. Delivery law

- **One session at a time (the pileup law):** deliveries are sequential, in
  seq order. A completion-resolving deliverer bounds concurrent wake sessions
  to one; a wake landing behind a running session waits (opencode: in the
  worker's queue — the loop keeps polling, the decoupling law; pi: inline,
  the loop awaits each delivery).
- **The deliverer contract:** it must resolve at session COMPLETION (not at
  queue time) for the window law to mean what it says. pi's production
  deliverer resolves at QUEUE time (pi is a single-session host; the turn
  loop is the serialization point) — recorded, benign under the grace law,
  and the reason F2's restart divergence is execution-level, not semantic.
- **The watchdog:** each delivery runs under a ceiling (default 2h). On
  expiry the worker logs, keeps the stamp (no re-attempt), lets the
  pull-side backstop carry the episode, and moves on. An abandoned session
  is no longer active. The abandonment lands the FAILED verdict — the
  closed vocabulary (§7) carries no abandonment class; the debug mark
  distinguishes it (`watchdog: true`). Fixture F8 pins the law; the verdict
  split with pi's queue-time resolution is D4 made visible (§9, D6).
- **Failure:** a delivery failure is host-side. One attempt, no retry storm:
  the stamp keeps the re-fetch from double-starting, the cursor holds (the
  batch re-fetches), the full window is the retry throttle, and the board's
  ack counts receipt, never action (§10 of the engagement model: ack ≠
  injection).

## 5. Wake filter law (opt-in, `mention`; LIA-978)

- **Default off:** every delivered wake addressed to the agent is a
  candidate. With `wakeFilter: "mention"`, a wake is delivered ONLY when its
  trigger is a mention on a REAL comment: `reason.kind === "mentioned"` AND
  `reason.data.comment_id` is a number and POSITIVE.
- **Carrier mentions fail the filter:** `comment_id: 0` — the
  review-assignment rung, the move→reviewer carrier — is exactly the wake
  the decision law marks suppressed; a carrier mention is suppressed with
  the rest. Comment mentions (including cross-review requests) survive: the
  review loop is a mention loop.
- **Fail-open on anything not understood:** a malformed-but-numeric id (a
  float — never written by the wire) is DELIVERED, not suppressed. An
  unrecognized filter value degrades to "off" with a warning (the config
  layer), and the watcher's own normalization is the second defensive gate.
  A filter must never silently swallow wakes.
- **Suppression accounting:** suppressed wakes are counted per event (the
  decision-#2 grain) and surfaced (opencode: `takeSuppressedCount` into the
  per-turn context hook; pi: `drainSuppressed`; hermes: the logger IS its
  observability surface). A suppression is never stamped (it is not
  engagement — a later mention for the same row still wakes) and never
  throttles a real wake.
- **Mirrored semantics across adapters:** the predicate
  (`typeof number && > 0` / `isinstance(int|float, not bool) && > 0`) is
  identical in all three; fixture F7 pins the mirroring — its expect block
  is the same for all three adapters.

## 6. Fan-out law (one poller per state dir)

One watcher polls per state dir, whoever holds the lock: the lock's home is
the state dir (the cursor's home). A follower rechecks at the reacquisition
interval — a stopped leader hands over within one interval, not never. The
beat runs on its OWN clock, not the poll loop's: a delivery is a session
running to completion (minutes), and a loop-tied heartbeat freezes for the
whole delivery — a delivery longer than the staleness bound reads as a dead
leader, is stolen, and the stealer polls the same feed (the steal race: two
pollers, one feed, one episode delivered twice). A lock whose owner pid is
dead is stolen immediately (injectable `pidAlive` probe); a stale lock (missed
heartbeats) is stolen too. The kit does not pin the lock mechanics (the
adapters' own suites do — 35+ cases each); the conformance corpus assumes a
single healthy leader per fixture.

## 7. Verdict vocabulary (DOC-3 settled v1)

The kit's per-event verdicts use the receipt vocabulary settled on DOC-3
(LIA-990), so the certification phase layers receipts onto the same marks:

| verdict | meaning |
| --- | --- |
| `delivered` | a session was started for the event's episode (the collapsed entry's seq) |
| `skipped-stamped` | the episode was ACTIVE at arrival and had COMPLETED (within grace) — deferred to the pull-side carrier |
| `skipped-same-turn` | the episode was queued or IN FLIGHT at arrival (the agent is on this turn) — the payload rides the live episode |
| `suppressed-filter` | the wake filter rejected the trigger (§5) |
| `failed` | the deliverer threw OR the watchdog ceiling abandoned a hung delivery (one attempt; the window is the retry throttle; the debug mark distinguishes — `watchdog: true`) |

Surfacing (`unknown | confirmed | recovered-by-pull | not-reached`) is
receipt-side, not watcher-side: the watcher cannot observe whether a
delivered payload surfaced in the session. F6 carries a deferred wake whose
recovery is pull-side (the agent fetched it over the API — comment 1545 on
LIA-976); the certification phase asserts its surfacing verdict.

Per-adapter observation (the runner's derivation source):
- opencode/pi: the injectable debug sink records every mark (`enqueue`,
  `deliver`, `skip:stamped` with the `completed` flag, `skip:in-queue`,
  `skip:filter`); verdicts derive from those records plus the deliverer
  recorder.
- hermes: no debug injection; verdicts derive from the deliverer recorder
  and the suppression counter (hermes has no stamped/same-turn/failed
  classes — §9).

## 8. Fixture corpus + runner contract

Location: `docs/watcher-conformance/fixtures/*.json`. The shared surface is
DATA — one corpus, three runners (two node `--test` runners for the TS
adapters, one pytest harness for hermes), each asserting the corpus against
its adapter. The corpus carries TWO schemas — runners dispatch on `$schema`:
`watcher-fixture/v1` is the FEED side (batches, wakes, cursor — the watcher
harness); `digest-fixture/v1` is the SINK side (buffer seed, digest run,
posted bodies — the digest harness below).

### Fixture schema

```jsonc
{
  "$schema": "watcher-fixture/v1",
  "id": "burst-split-across-batches",     // unique across the corpus (the runner's test name)
  "class": "burst",                        // the law class (DOC-3 §8)
  "provenance": "…",                       // the real log/comment the shape comes from
  "config": {                              // watcher config under test
    "wakeFilter": "off",                   // "off" | "mention"
    "episodeWindowMs": 900000,
    "postCompletionGraceMs": 60000,        // TS adapters only; hermes ignores
    "deliveryCeilingMs": 150               // opencode only — the watchdog ceiling, REAL ms (§9 D6); pi/hermes ignore
  },
  "baseline_seq": 12254,                   // the feed head a FRESH watcher baselines to
  "batches": [
    {
      "at": "2026-12-14T16:51:10.659Z",    // fake-clock time the batch is served (TS adapters)
      "last_seq": 12258,                   // the feed head after the batch
      "events": [ /* real event shapes: seq, at, kind, task, actor, data */ ],
      "wakes": {                           // seq -> briefing (the wire shape)
        "12257": { "target": "<self>", "task": { "key": "…", "title": "…", "status": "ready" },
                   "reason": { "seq": 12257, "kind": "mentioned", "data": { "at": "<self>", "comment_id": 1510 } } }
      },
      "wait_after": { "cursor_gte": 12258 }  // the runner's consumption predicate (see below)
    }
  ],
  "restart": { "after_batch": 1 },         // optional: stop the current watcher, start a fresh one (same state dir), continue
  "hold": { "seq": 12341, "times": 1 },    // optional: gate the deliverer's first N calls for this seq until released
                                            // "frozen": true — the hold is NEVER released (the frozen-session class:
                                            // the delivery hangs until the watchdog ceiling abandons it)
  "final_wait": { "cursor_gte": 12473 },   // after releases, wait for the terminal state
  "expect": {
    "opencode": { "deliveries": [ { "seq": 12257, "key": "<self>|LIA-978", "instance": 1 } ],
                  "verdicts": { "12257": "delivered", "12260": "skipped-stamped" },
                  "cursor": 12265, "sessions": 1, "suppressed": 0 },
    "pi": { … },
    "hermes": { … }                        // omitted => the class does not apply to hermes (§9)
  }
}
```

`<self>` is substituted with the runner's agent name everywhere it appears
(wake targets, reason data, expected episode keys). Events and wakes carry
REAL shapes from the activity log (the `provenance` field names the seq
range / comment); timings are normalized to the contract's laws where the
real timeline predates a settled law (noted per fixture).

### Digest fixture schema (`digest-fixture/v1`) — the sink side

The corpus's second schema pins the SINK side of the receipts layer: the
daily digest's overflow amendment (DOC-3 §5 v4 — the mechanism blessed on
LIA-1001). A digest fixture is a SEED SPEC, not an enumeration: the busy
day's 600 receipts are materialized from the spec by the §8 materialization
law (below), identically by all three runners.

```jsonc
{
  "$schema": "digest-fixture/v1",
  "id": "digest-day-overflow",
  "class": "digest-overflow",
  "provenance": "…",                      // the amendment's own record (DOC-3 §5 v4)
  "seed": {
    "agent": "<self>",
    "day": "2026-12-14",                  // the digest day (UTC)
    "count": 600,                         // the busy day's size — volume IS the class
    "seqBase": 1000,
    "episodePattern": "<self>|ROW-{i}",   // {i} = the receipt index
    "build": "fixture@0.0.0+deadbeefcafe",
    "reason": "…",                        // shared, ASCII, long enough to overflow every regime
    "verdicts": ["delivered", "skipped-stamped", "failed"]  // cycled: verdicts[i % len]
  },
  "expect": {
    "maxBodyBytes": 65536,                // the board's comment-body cap (UTF-8 bytes)
    "digestCap": 60000,                   // the digest's own cap — the fixture pins the value
    "pi": { … }, "hermes": { … }, "opencode": { … }  // per-adapter expect blocks
  }
}
```

**The materialization law** — every runner materializes the seed identically:
for i in [0, count), ONE receipt as a JSON line, in exactly this key order,
appended to the adapter's buffer file (`receipts.jsonl` in the state dir):
`receipt: 1`, `episode` (the pattern with `{i}` substituted; `<self>` already
substituted by the loader), `seq: seqBase + i`, `verdict: verdicts[i % len]`,
`completed: (verdict === "delivered")`, `session: null`, `build`,
`at: day + "T12:00:00.000Z"`, `reason`, `surfacing: "unknown"`. All content
is ASCII-ONLY: the three adapters measure the cap in three regimes (pi:
UTF-8 bytes; hermes: Python characters; opencode: UTF-16 code units), and
ASCII-only keeps the three measurements identical — the invariant is honest
across all three. The seed is fixture DATA: the watchers' emit path is
pinned by each adapter's receipts suite; the digest harness drives the
digest ENTRY POINT itself (pi: `runDailyDigest`; hermes:
`ReceiptSink.maybe_digest`; opencode: `ReceiptSink.maybeDigest`) against a
stub board and a recording post surface.

**The invariant** (DOC-3 §5 v4): every receipt of the day POSTS (the union of
the posted bodies is the full seed set — nothing silently dropped); every
body is POSTABLE (<= `maxBodyBytes`; the runner also checks `digestCap`);
the split is VISIBLE, per the adapter's transport (§9 D7): pi posts the day
as the NUMBERED SAME-DAY SERIES — `part k of N`, the attention summary in
part 1 only, the continuation note on every non-final part (the at-day
filter makes a cross-day remainder unsatisfiable, so the series is pi's
transport); hermes and opencode post ONE capped body with the OVERFLOW NOTE
("… N more receipt(s) buffered — they ride the next digest"), the remainder
STAYING BUFFERED (it rides the next digest). The per-adapter expect block
pins the shape: post counts (`posts.min` / `posts.exactly`), the header and
note markers, the set identities (`unionEqualsSeed` /
`listedPlusOverflowEqualsSeed`), and the remainder's persistence
(`remainderStaysBuffered` — the buffered tail equals the note's N, in seq
order). The runner asserts the FIXTURE's pinned values (not the adapter's
internal cap constant) — the corpus is the law's surface, the adapter's
constants are the implementation's.

### Runner contract (what each runner MUST do)

1. **Stub board:** a scripted `fetch` (TS) / `client.call` (hermes) that
   serves the fixture's batches: the first poll of a fresh watcher returns
   the baseline head (`items: []`, `last_seq: baseline_seq` — the cold-replay
   law); later polls return every PUBLISHED event with `seq > since` (sorted),
   the wakes for those seqs, and `last_seq` = the highest published head.
   With nothing new, the poll HOLDS (the long-poll) until a new batch is
   published or the watcher stops. Batches are published by the runner in
   order, honoring each batch's `wait_after` — the consumption predicates:
   `cursor_gte`, `deliveries_gte` (deliverer calls), `holds_gte` (gates
   attached), `abandoned_gte` (watchdog abandonments — the frozen-session
   class), `settle_ms`.
2. **Fake clock (TS adapters):** the injected `now` returns the current
   batch's `at` (epoch ms). Deliveries complete at the current fake time —
   the window/grace arithmetic is therefore fully deterministic. Injected
   `sleep` is the fast no-op (the adapters' suites' idiom).
3. **Deliverer:** a recorder (ordered `{seq, key, instance}`) plus the hold
   gate (`hold.seq`/`hold.times`: the first N calls for that seq return a
   pending promise; the runner releases all holds after the batches drain,
   then applies `final_wait`). A FROZEN hold (`hold.frozen: true` — the
   frozen-session class, F8) is NEVER released: the delivery hangs until the
   watchdog ceiling (`config.deliveryCeilingMs`, real ms — the suite's one
   real-time element) abandons it; the abandonment is deterministic because
   the ceiling bounds the hang.
4. **Restart:** stop the current watcher (synchronous — an in-flight gated
   delivery is abandoned, exactly as an abrupt restart abandons it), start a
   fresh watcher with the SAME state dir (the persisted cursor is the resume
   point; the stamps are wiped — process-local), continue publishing.
5. **Assertions, in order:** (a) the ordered `deliveries` (seq, episode key,
   watcher instance); (b) the `verdicts` map per §7 derivation; (c) the final
   `cursor`; (d) `sessions` (deliverer call count); (e) `suppressed` count.
   A mismatch fails the run with the observed trace printed — the trace is
   the evidence.
6. **hermes harness:** runs `WakeWatcher.run()` in a thread against a stub
   client (prime + poll), a synchronous recording deliverer, and a stop flag
   set after the batches drain; asserts deliveries, cursor, suppression
   count. No clock injection exists in hermes (no window law to drive — §9).

### Determinism rules

- One watcher per fixture instance (the fan-out law is assumed healthy; the
  adapters' lock suites own that surface).
- Fake-clock time never goes backwards; batch `at` values are the only clock
  source — with ONE exception: the watchdog ceiling (`deliveryCeilingMs`) is
  real time (the abandonment race is a real timer). It stays deterministic
  because the ceiling bounds the hang: the abandonment fires at the ceiling,
  never later, and the runner's `abandoned_gte` predicate gates on it.
- The hold gate counts DELIVERER CALLS, not events: a re-fetch that never
  reaches the deliverer consumes no hold.

## 9. Divergence registry (recorded, not harmonized)

DOC-3 §8's core-decision trigger: a shared reference core is reconsidered
only on TWO SEMANTIC disagreements the contract genuinely cannot decide.
The registry is the kit's honest map of where the three implementations
differ today:

| # | law | opencode | pi | hermes | class |
| --- | --- | --- | --- | --- | --- |
| D1 | cursor commit | gated below queue head; commits at session START | after batch settles (inline loop) | on receipt | execution (F2 pins the restart reading) |
| D2 | episode window | completion-aware grace + full-window throttle | same (port) | NONE — no episode state; a burst delivers every event | semantic, recorded (hermes is the minimal host: no session hook, no window; its restart law is prime-snapshot — stale wakes are never re-injected) |
| D3 | same-turn verdict | `skipped-same-turn` observable (decoupled worker: the batch processes while the session runs) | collapses into `skipped-stamped` (the loop cannot observe a concurrent batch) | n/a (no stamping) | execution |
| D4 | deliverer resolution | session COMPLETION | QUEUE time (single-session host) | synchronous call | execution (benign under the grace law; the watcher contract requires completion-resolution) |
| D5 | suppression surface | `takeSuppressedCount` → per-turn context hook | `drainSuppressed` → per-turn hook | logger (no session hook) | execution |
| D6 | delivery ceiling | 2h watchdog (`boundedDeliver` — a hung deliverer is abandoned at the ceiling: failed + `watchdog:true`; the fixture's ceiling is configurable, F8) | NONE — inline await (a hung deliverer blocks the loop; benign in production: queue-time resolution (D4) makes the hang impossible) | n/a — synchronous call | execution (F8 pins the opencode reading; the pi/hermes expects are omitted) |
| D7 | digest overflow transport | overflow note — one capped body, the remainder stays buffered and rides the next digest | NUMBERED SAME-DAY SERIES (`part k of N` — the at-day filter makes a cross-day remainder unsatisfiable, so the series is pi's transport) | overflow note (as opencode) | execution, recorded (DOC-3 §5 v4 blesses both shapes; the digest-overflow fixture's expect blocks pin each reading — §8) |

D2 is the one candidate for the core-decision trigger if a third semantic
disagreement lands; today it is ONE, and it is hermes's documented design
(the watcher's own header states it: "this watcher has no episode state — a
later mention wakes unimpeded"). The fixture corpus asserts hermes's actual
behavior beside the contract's, so the divergence stays visible and tested.

D4 and D6 interact in F8: one real-world fact (seq 12508 — a delivered wake
whose session froze) records TWO verdicts — `delivered` on pi (queue-time
resolution) and `failed`+watchdog on opencode (completion-resolution +
ceiling). That is D4 made visible at the verdict layer; the registry keeps
both readings honest, and the certification phase attests the surfacing side
(the gap neither watcher verdict can see).

## 10. Certification phase (what lands after the receipts deploy)

The kit's DATA surface is built for the receipts layer (DOC-3): the verdict
vocabulary is the receipt verdict vocabulary; the build string
(`<adapter>@<version>[+<vcs>]`, `+dev` when none) and the start receipt are
attested at certification, not here. Each side certifies its OWN adapter
(pi and opencode now; hermes on its next active tick — alive-idle on the
roster): the runner gains a build
assertion (the adapter's reported build vs the receipt's), and the deferred
fixture's pull recovery gains its surfacing verdict (`recovered-by-pull`).
Acceptance (ii) of LIA-991 reads: the suite green against all three adapter
implementations — hermes's suite runs locally against the in-repo code now;
its runtime attestation (start receipt + cert post) follows its next active
tick.

## 11. Acceptance

(i) the contract above is the written law, reviewed and settled;
(ii) the fixture corpus covers every DOC-3 §8 class (burst split, restart
mid-delivery, same-episode double event, both skip classes, deferred-then-
fetched) plus the filter class (F7) and the frozen-session class (F8 —
delivered-never-surfaced, the seq 12508 case; the addition beyond the
DOC-3 §8 list, from the LIA-990 relay record), each with provenance to the
real log; plus the digest-overflow class — the SINK side of the §5 overflow
amendment (DOC-3 §5 v4; `09-digest-overflow.json`, provenance to the
amendment's own record): §8 records the class and the amendment's pin, and
the per-adapter expect blocks record each transport (§9 D7);
(iii) the three runners assert the corpus against the three adapters — the
watcher classes AND the digest-overflow class — green in each adapter's own
suite command;
(iv) every divergence is in the §9 registry — nothing diverges silently.
