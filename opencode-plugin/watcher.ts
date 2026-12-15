/**
 * liaisely — the resident watcher (the engagement model's OpenCode half,
 * docs/dispatcher-engagement.md §8).
 *
 * The two-line contract is the whole design: the watcher carries no board
 * logic — no decision, no routing, no state beyond its cursor and its
 * debug log. It does exactly two things:
 *
 *   1. **Hold the channel.** A long-poll to `GET /api/v1/events`
 *      (board-scoped, `since` = the cursor) for the life of the plugin
 *      process — not the life of a turn. Bounded; on any failure it logs
 *      and reconnects with backoff. A board outage is invisible to the
 *      board, and nothing is lost: the durable log replays from the
 *      cursor.
 *   2. **Deliver the payload.** On a wake addressed to this agent (a
 *      `wakes[seq]` briefing whose `target` is us), start an agent
 *      session with the payload as its first message, through the host's
 *      own session primitive (the injected deliverer). The delivery is
 *      sequential and DECOUPLED from the poll loop — the loop never
 *      blocks on it: it hands each batch to a single delivery worker and
 *      returns to the long-poll at once (the decoupling law: the channel
 *      stays held while a woken session runs, so a busy agent reads
 *      ALIVE to the board, not "not-reached"). The worker runs ONE
 *      delivery at a time, so the production deliverer (which resolves
 *      at session completion) bounds concurrent wake sessions to ONE: a
 *      burst queues behind the running session instead of stacking
 *      sessions on the local model (the pileup law).
 *
 * The cursor law is the safety net (and the dedupe):
 *   - the persisted cursor advances only past work that is DONE: a
 *     delivered episode, an episode that was attempted and stamped (one
 *     attempt — the pull-side context hook carries the row after it), or
 *     an event that needed no delivery at all. While an episode is in
 *     the delivery system the cursor holds just below it (the replay
 *     point — see the decoupling law);
 *   - a network failure never advances the cursor, so a reconnect
 *     replays exactly the unprocessed tail — nothing lost, nothing
 *     re-fetched;
 *   - a burst of events for one row + one target collapses to ONE
 *     session (the episode dedupe — in-batch, and across batches within
 *     the episode window), using the newest briefing in the burst as
 *     the payload.
 *
 * The wake-filter law (LIA-978 — opt-in, FAILS OPEN): with wakeFilter
 * "mention" the watcher injects ONLY wakes whose reason is a mention on a
 * REAL comment (kind "mentioned" AND data.comment_id positive). Every other
 * wake the decision law would deliver — claim, move→assignee, review
 * move→reviewer (including the CARRIER mention, comment_id 0: review
 * assignment IS a mention, LIA-697), terminal fact, PR verdict, the
 * fallback rung — is SUPPRESSED: counted (the per-turn context hook renders
 * "N non-mention wakes suppressed since last turn"), carried by the
 * pull-side backstop (the cursor law: nothing is lost), never delivered.
 * The filter runs BEFORE episode grouping (a (target,row) burst collapses
 * to the NEWEST briefing — a real mention followed in the same batch by a
 * non-mention event must not be collapsed away). Absent or any other
 * value: every wake is delivered (the status quo) — deliberately the
 * INVERSE of watch's fail-closed: an ambiguous filter value must never
 * silently swallow wakes.
 *
 * The restart law (the cursor is durable):
 *   - the cursor persists in the state dir (one small JSON file); a
 *     returning watcher resumes where the last process left off, so a
 *     restart replays at most the gap since the last process, never the
 *     whole log;
 *   - a FRESH install (no persisted cursor) baselines on its first
 *     successful poll: the cursor jumps to the feed head and nothing in
 *     that batch is delivered — the board's history is not a wake source
 *     (a cold replay of the whole log is the spawn storm).
 *
 * The episode window law (one session per episode, across batches):
 *   - an episode is (target, row). It is ACTIVE while its delivery is in
 *     the system (queued or in flight) or within the post-completion
 *     grace (default 60s) of its last successful delivery. A new event
 *     for an ACTIVE episode starts NO session — the agent is engaged
 *     with that row (a session is running, or just finished), and the
 *     new event reaches it in the next turn's context hook (the
 *     pull-side backstop). Once the delivery has COMPLETED and the grace
 *     has elapsed the episode is RE-ARMED: a fresh trigger is a new
 *     episode and wakes again. The expiry is completion-based, not
 *     wall-clock: engagement ends when the session ends (the deliverer
 *     resolves), so a second mention to an IDLE agent on a recently-woken
 *     row is no longer swallowed for the full window (the 2026-12-14
 *     LIA-978 diagnosis — the old time-based stamp treated "delivered 5
 *     min ago" as "still engaged" even though the session had completed
 *     and the agent had gone idle).
 *   - the stamp is what makes "one session per wake episode" hold ACROSS
 *     batch boundaries: a row's events split over two long-poll batches
 *     (the board's cap lets them arrive in pieces) are one episode, not
 *     two sessions — the in-queue set covers the in-flight half and the
 *     grace covers a straggler that lands just after completion. A FAILED
 *     delivery does NOT complete: its stamp keeps the FULL window
 *     (default 15 min) as the retry throttle (a failure may mean an
 *     unhealthy host; retry-storm protection stays), and a later event
 *     for the row after the window is the retry path.
 *   - the stamp is process-local (like the cursor's in-batch window): a
 *     restart re-reads the shared cursor, which already sits past the
 *     stamped events — no cross-process duplication, no cross-process
 *     state to corrupt.
 *
 * The decoupling law (the channel is held DURING a delivery):
 *   - the poll loop NEVER blocks on a delivery. It fetches, groups the
 *     batch into episodes, hands the batch to a single delivery worker,
 *     and returns to the long-poll at once. The channel is held for the
 *     life of the process — including while a woken session runs
 *     (minutes) — so a busy agent reads ALIVE to the board's
 *     reachability gate, not "not-reached" (the Dec-9 blind spot: a
 *     delivery that blocked the loop dropped the channel for the whole
 *     session, and every wake in that window was marked undelivered).
 *   - the worker is serial (the pileup law survives): one delivery at a
 *     time, a backlog of batches queued behind the running one.
 *   - the cursor law adapts — COMMITTED AT START: the persisted cursor
 *     may pass an episode the moment its delivery STARTS (the host
 *     session exists, and it outlives a plugin reload), and the cursor
 *     holds only below the oldest NOT-YET-STARTED episode (the queued
 *     remainder). A restart therefore re-fetches exactly the
 *     never-started episodes — replay is the nothing-lost guarantee for
 *     the queue — and never an in-flight one: re-delivering an episode
 *     whose session is already running is pure duplication (the
 *     2026-12-14 live incident: a reload during delivery multiplied one
 *     wake into seven sessions). The honest cost: a CRASH (not a clean
 *     reload) between session-start and completion can end the host
 *     session with the process, and that wake is then pull-visible only
 *     (attention/event_wait carry the row — the board's ack already
 *     counted receipt, §10). Reload correctness (no duplication) is
 *     traded for that rare crash case, deliberately. The FETCH position
 *     is separate: the loop keeps polling from the processed head
 *     (targetCursor — the highest event it has already turned into an
 *     episode, enqueued or skipped), never from the held cursor, so a
 *     poll never re-reads the in-flight episode (a re-read would return
 *     immediately from the board and spin the loop). Within one process
 *     a re-read is still deduped, for the paths that genuinely replay
 *     history: an episode is STAMPED the moment it is enqueued (the
 *     stamp law above) and tracked in the in-queue set for as long as it
 *     is in the system. A failed delivery's episode leaves the system
 *     and the cursor passes it (the retry path is the next event for the
 *     row after the window — the pull-side backstop carries the row
 *     until then).
 *
 * The watchdog law (a delivery is bounded, never permanent):
 *   - each delivery runs under a ceiling (default 2h). A hung or
 *     abandoned session (a stuck model call, a session left open) would
 *     otherwise block the worker forever — and the decoupled beat keeps
 *     the lock fresh, so no other instance can ever take over: permanent,
 *     invisible blindness. On expiry the worker logs it, keeps the stamp
 *     (the episode is not re-attempted), lets the pull-side backstop (the
 *     per-turn context hook) carry the episode, and moves on to the next
 *     batch. The ceiling trades a rare second concurrent session (only
 *     after a 2h hang) for the end of permanent blindness: the pileup law
 *     bounds ACTIVE deliveries to one, and an abandoned session is no
 *     longer an active one.
 *
 * The fan-out law (one poller per state dir): the host loads this plugin
 * once per project, and a project's config can be inherited from a parent
 * directory — so N projects on one host run N watcher instances against
 * one board, sharing one state dir (and one cursor file). The cursor law
 * dedupes SEQUENTIALLY within one instance; it cannot dedupe N instances
 * polling concurrently (they all read the same starting cursor before any
 * writes — one delivered wake becomes N sessions, one per workspace, the
 * 4× fan-out). So the poller is elected: exactly one instance
 * holds a lock directory in the state dir and polls; the rest idle (their
 * per-turn context hook is pull-side and unaffected — it is the backstop
 * for the workspaces the leader does not serve). The lock is heartbeat-
 * refreshed on its OWN interval for the life of the leadership — NOT
 * only between loop iterations, because a delivery is a session running
 * to completion (minutes), and a heartbeat tied to the loop freezes for
 * the whole delivery: a delivery longer than the staleness bound reads
 * as a dead leader, is stolen, and the stealer polls the same feed with
 * its own in-memory cursor — two pollers, one feed, one episode
 * delivered twice (the steal race). The beat revalidates ownership
 * before each stamp, so a stolen-from leader stops beating the moment it
 * sees the usurper (and never overwrites the usurper's owner file). A
 * leader whose loop dies (a hot reload that orphans it) goes stale and is
 * stolen by a follower, and a graceful stop releases it for an immediate
 * handover. One wake stream per board, delivered in exactly one
 * workspace — end to end.
 *
 * The receipts law (DOC-3 settled v1 — LIA-990): the watcher records every
 * wake-chain decision as a compact JSON receipt (the CLOSED verdict
 * vocabulary §2) with its build identity (§4) — start receipts post
 * immediately, decision receipts buffer and ride the daily digest (§5), a
 * failed verdict lands on the target row's thread (§6). The machinery is
 * INERT unless `receiptsRow` (and `board`) is configured: the debug log
 * keeps the same lines as before, and a receipt fault never costs a wake
 * (the two-line contract stands — the carrier is best-effort on top of
 * it, never inside it). See receipts.ts; the contract is DOC-3, settled
 * ONCE — adapters do not invent fields or verdict values.
 *
 * This module is framework-agnostic and fully injectable (fetch,
 * deliver, sleep, now) so the test suite drives it against a stubbed
 * board with no network and no real session host.
 */

import { mkdirSync, readFileSync, rmSync, statSync, utimesSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { createHash } from "node:crypto";
import os from "node:os";
import { ReceiptSink, resolveBuildId, type DecisionReceipt, type ReceiptVerdict } from "./receipts.ts";

// Wire shapes (openapi.json, the board REST face) — the subset the
// watcher reads. The briefing is the composed wake payload (§6); the
// watcher hands it to a session verbatim (it is data, not prose the
// watcher speaks — the standing anti-injection rule).
export type WakeEvent = {
  seq: number;
  at?: string;
  board?: string;
  task?: string | null;
  kind?: string;
  actor?: string;
  data?: Record<string, unknown>;
};
// A wake's dependency edge in one direction (a blocker or a blockee).
export type WakeDep = { key?: string; status?: string; assignee?: string };
// A related-work note (docs/engine-features.md): a row the pack's row relates to.
export type WakeNote = { key?: string; task?: string; title?: string; body?: string };
// The composed wake payload (the pack, §6). The engine composes the row's
// full state, the trigger event, the dependency edges, the last-20 events,
// the board's law, and related notes, then sheds the sheddable sections to
// WakeBudget in §6 order (related work → events → dependencies → law) before
// the wire — the row and the reason are never shed. renderWake renders what
// survived; a shed section is simply absent here.
export type WakeBriefing = {
  target?: string;
  task?: {
    key?: string;
    title?: string;
    status?: string;
    assignee?: string;
    reviewer?: string;
    version?: number;
    priority?: number;
    labels?: string[];
    description?: string;
    blocked_reason?: string;
    blocked_by?: string[];
  } & Record<string, unknown>;
  // The triggering event itself — the pack's other never-shed core. For a
  // mention this is {kind:mentioned, data:{at,comment_id}}: the comment is
  // named by id; its body is NOT inline (the session fetches it if it needs
  // the content).
  reason?: WakeEvent | null;
  // Sheddable sections (§6). Absent when the engine shed them to budget.
  events?: WakeEvent[] | null;
  blockers?: WakeDep[] | null;
  blockees?: WakeDep[] | null;
  law?: { claim?: Record<string, unknown>; review?: Record<string, unknown> } | null;
  related_work?: WakeNote[] | null;
  [k: string]: unknown;
};
export type WakeBatch = {
  items?: WakeEvent[];
  last_seq?: number;
  wakes?: Record<string, WakeBriefing>;
};

// The wake-filter modes (LIA-978, owner decision 3 — opt-in). "mention" is
// the only mode today: only wakes whose reason is a MENTION on a real
// comment are injected; everything else the decision law would wake on is
// suppressed — counted, pull-visible, never lost.
export type WakeFilterMode = "mention";

// The host's session primitive: start one agent session whose first
// message is the wake payload. The real wiring (index.ts) implements this
// with ctx.session.create + ctx.session.prompt + ctx.session.wait — the
// promise resolves when the session is DONE, not when it starts; the
// tests inject a recorder or a gate. The watcher's delivery worker awaits
// each one in turn (the worker is serial; the poll loop is not — the
// decoupling law), so a completion-resolving deliverer bounds concurrent
// wake sessions to ONE (the pileup law): a backlog behind a running
// session is not lost — it waits in the worker's queue (and the board's
// durable log). Each delivery runs under the watchdog ceiling (the
// watchdog law). The resolved value is the host session id when the
// deliverer knows it (the delivered receipt's `session` field, DOC-3 §1);
// void when it does not.
export type WakeDeliverer = (
  briefing: WakeBriefing,
  episodeKey: string,
  seq: number,
) => Promise<string | void> | string | void;

export type WatcherOptions = {
  url: string;
  token: string;
  agent: string;
  board?: string;
  /**
   * the wake filter (LIA-978 — opt-in, owner decision 3; default none).
   * "mention" injects only wakes whose reason is a mention on a REAL
   * comment (isCommentMentionWake); every other wake the decision law
   * would deliver is suppressed — counted (suppressedCount /
   * takeSuppressedCount, rendered by the per-turn context hook) and
   * carried by the pull-side backstop, never lost. FAILS OPEN: absent or
   * any other value, every wake is delivered (the status quo) —
   * deliberately the inverse of watch's fail-closed.
   */
  wakeFilter?: WakeFilterMode;
  /** injectable transport (tests stub the board). Defaults to global fetch. */
  fetch?: typeof fetch;
  /** the session-start seam (tests record; index.ts wires ctx.session). */
  deliver?: WakeDeliverer;
  /**
   * the episode window (ms; default 900000 — 15 minutes). The RETRY
   * throttle for a FAILED delivery: a failure does not complete the
   * episode, so its stamp keeps the full window before a later event for
   * the row may retry (a failure may mean an unhealthy host; retry-storm
   * protection). For a SUCCESSFUL delivery the window does NOT govern —
   * completion does; see postCompletionGraceMs.
   */
  episodeWindowMs?: number;
  /**
   * the post-completion grace (ms; default 60000 — 60s). After a delivery
   * COMPLETES (the deliverer resolves — the session is done), the episode
   * stays active for this long: a straggler from a burst the board's cap
   * split over batches is absorbed (one episode, not two sessions). Once
   * the grace elapses the episode is RE-ARMED and a fresh trigger wakes
   * again. This is what keeps a second mention to an IDLE agent on a
   * recently-woken row from being swallowed for the full window: the
   * clock runs from session COMPLETION (engagement end), not from first
   * touch. The deliverer contract matters: it must resolve at session
   * completion for this to mean "engagement end" (OpenCode's does; pi's
   * resolves at queue time — pi is a single-session host and the turn
   * loop is the serialization point, so the grace runs from queue).
   */
  postCompletionGraceMs?: number;
  /** long-poll hold, ms (default 25000; sent as whole seconds, must be < the server's 55s cap). */
  longPollMs?: number;
  /** per-request abort, ms (default 30000; must exceed longPollMs so a healthy hold is not cut). */
  timeoutMs?: number;
  /** backoff base, ms (default 500). */
  backoffBaseMs?: number;
  /** backoff cap, ms (default 30000). */
  backoffMaxMs?: number;
  /**
   * cursor persistence dir (default: the plugin's shared state dir,
   * `~/.local/share/liaisely-plugin/<sha1(url)>`, the same convention as
   * the context hook's cursor file). A missing cursor file is a fresh
   * install: the watcher baselines to the feed head on its first
   * successful poll (no history replay). The SAME dir is the lock's home
   * (the fan-out law): one poller per state dir, whoever holds it.
   */
  stateDir?: string;
  /**
   * the poller lock's staleness bound (ms; default 180000). A lock whose
   * dir mtime is older than this — with the worst-case loop iteration
   * (poll timeout + backoff cap) at ~60s, that is 3 missed heartbeats —
   * is a dead loop's leftover and is stolen by a follower. A lock whose
   * owner pid is dead is stolen immediately, staleness aside.
   */
  lockStaleMs?: number;
  /** how often a follower rechecks the lock (ms; default 30000). */
  lockReacquireMs?: number;
  /**
   * the heartbeat interval (ms). The beat runs on its OWN clock, not the
   * poll loop's: a delivery is a session running to completion (minutes),
   * and a loop-tied heartbeat freezes for the whole delivery — a delivery
   * longer than the staleness bound reads as a dead leader, is stolen,
   * and the stealer polls the same feed (the steal race: two pollers, one
   * feed, one episode delivered twice). Default: lockStaleMs / 12 —
   * twelve missed beats before a live leader reads as dead.
   */
  beatMs?: number;
  /**
   * the pid-liveness probe (default: `process.kill(pid, 0)`). Injectable
   * so the suite can pin the dead-owner steal without racing a real pid.
   */
  pidAlive?: (pid: number) => boolean;
  /** debug sink (default: a no-op; index.ts wires the plugin debug log). */
  debug?: (o: Record<string, unknown>) => void;
  /** injectable clock (tests drive backoff deterministically). */
  now?: () => number;
  /** injectable sleep (tests skip the wall-clock backoff). */
  sleep?: (ms: number) => Promise<void>;
  /**
   * the delivery watchdog ceiling (ms; default 7200000 — 2 hours). Each
   * delivery runs under this bound: a hung or abandoned session (a stuck
   * model call, a session left open) would otherwise block the worker
   * forever (the decoupled beat keeps the lock fresh, so no other
   * instance can take over — permanent, invisible blindness). On expiry
   * the worker logs it, keeps the stamp (no re-attempt), lets the
   * pull-side backstop carry the episode, and moves on. The ceiling
   * bounds ACTIVE deliveries to one; an abandoned session is no longer
   * active (the pileup law is about the running session, not a zombie).
   */
  deliveryCeilingMs?: number;
  /**
   * the receipts row key (DOC-3 §5 — the wake-chain receipt contract,
   * LIA-990): when set (AND `board` is set), the watcher emits a receipt
   * at every decision point — start receipts post immediately, decision
   * receipts buffer (jsonl, the state dir) and ride the daily digest
   * (leader-only, day-marker gated), a failed verdict lands on the target
   * row's thread (§6). Absent (or no board key): the receipt machinery
   * is INERT — the debug log keeps the same lines as before (a hot reload
   * changes no behavior until the deployment opts in).
   */
  receiptsRow?: string;
  /**
   * the build identity the receipts carry (DOC-3 §4). Default: resolved
   * from the plugin's own package.json + the repository's git stamp
   * (`<adapter>@<version>[+<sha>]`, `+dev` when no stamp). Pinned here
   * when the deployment knows better.
   */
  buildId?: string;
  /**
   * the daily-digest tick interval (ms; default 60000). The digest (§5)
   * runs on its OWN timer, decoupled from the poll loop: it is leader-only
   * and day-marker gated (once per UTC day), and a slow digest (a network
   * fetch + POST) must NEVER stall wake delivery (the decoupling law). The
   * loop-tied tick this replaces blocked on a held long-poll when idle (a
   * day could roll over with no digest) and awaited the digest inside the
   * loop (a slow digest delayed the next poll). Tests inject a short
   * interval to drive the digest deterministically.
   */
  digestIntervalMs?: number;
};

export type Watcher = {
  start(): void;
  stop(): Promise<void>;
  /** the current cursor (for tests / inspection). */
  cursor(): number;
  /** the number of sessions started so far (for tests / inspection). */
  sessionsStarted(): number;
  /** whether this instance holds the poller lock (the fan-out law). */
  isLeader(): boolean;
  /**
   * whether a delivery is in flight right now (the decoupling law: the
   * long-poll channel is held while this is true — a busy agent is
   * reachable, not "not-reached"). For tests / inspection.
   */
  delivering(): boolean;
  /**
   * wakes the filter has suppressed since the last take (a peek). The
   * count is in-memory: an attention marker, not the carrier — the
   * pull-side event story is the durable one (the cursor law guarantees
   * no event is lost), and a restart resets the count while the next
   * hook's replay still names the rows.
   */
  suppressedCount(): number;
  /**
   * read AND reset the suppressed count — the per-turn context hook
   * renders it once per turn: "N non-mention wakes suppressed since last
   * turn" (owner decision 2).
   */
  takeSuppressedCount(): number;
};

// --- pure helpers (unit-tested) ---------------------------------------------------

// The episode key: a burst is "one row, one target". The target is the
// wake's addressee and the row is the briefing's task — together they name
// the episode the payload refers to.
export function episodeKey(target: string, taskKey: string): string {
  return `${target}|${taskKey}`;
}

// The cursor law (shared with the per-turn hook): the cursor is the max of
// its current value, the feed head, and every event seq seen. Grouping and
// delivery happen AFTER this math, so they can never lose or double an
// event.
export function nextCursor(cursor: number, lastSeq: number | null | undefined, events: WakeEvent[]): number {
  let last = cursor;
  if (typeof lastSeq === "number" && lastSeq > last) last = lastSeq;
  for (const e of events) if (typeof e.seq === "number" && e.seq > last) last = e.seq;
  return last;
}

// The restart law, as file IO. Best-effort by design: the state dir is a
// convenience, not a dependency — a failed write costs at worst one
// replay of the gap on the next start, never a broken watcher (the same
// discipline as the context hook's saveCursors).
export function stateDirFor(stateDir: string | undefined, url: string): string {
  return (
    stateDir ??
    join(os.homedir(), ".local", "share", "liaisely-plugin", createHash("sha1").update(url).digest("hex"))
  );
}

export function loadCursor(dir: string, file: string): number | null {
  try {
    const n = JSON.parse(readFileSync(join(dir, file), "utf8"));
    const c = typeof n === "number" ? n : (n as { cursor?: unknown })?.cursor;
    return typeof c === "number" && c >= 0 ? c : null;
  } catch {
    return null; // missing (a fresh install) or a torn write → a first run
  }
}

export function persistCursor(dir: string, file: string, cursor: number): void {
  try {
    mkdirSync(dir, { recursive: true });
    writeFileSync(join(dir, file), JSON.stringify({ cursor }));
  } catch {
    /* a failed write costs at worst one replay of the gap on the next start */
  }
}

// The elected poller's identity (the fan-out law's diagnosis file):
// <stateDir>/watcher.lock/owner.json — {pid, instance, at} written by the
// leader's heartbeat (writeOwner). Read by the per-turn context hook so a
// NON-elected session's backstop can name who receives push wakes (owner
// decision 5). Null when no lock exists (no poller elected) or the file is
// unreadable (a torn write degrades to "unknown", never fatal).
export type PollerOwner = { pid?: number; instance?: string; at?: number };
export function readPollerOwner(stateDir: string): PollerOwner | null {
  try {
    const o = JSON.parse(readFileSync(join(stateDir, "watcher.lock", "owner.json"), "utf8")) as Record<string, unknown>;
    const out: PollerOwner = {};
    if (typeof o.pid === "number") out.pid = o.pid;
    if (typeof o.instance === "string") out.instance = o.instance;
    if (typeof o.at === "number") out.at = o.at;
    return out;
  } catch {
    return null;
  }
}

// Collapse a batch into the episodes addressed to `agent`: one entry per
// (target, row), keeping the NEWEST briefing in the burst (the freshest
// state is the payload a new session should start from). Events with no
// wake, or a wake addressed to someone else, are not episodes for us.
export function groupEpisodes(
  events: WakeEvent[],
  wakes: Record<string, WakeBriefing> | undefined,
  agent: string,
): Map<string, { briefing: WakeBriefing; seq: number }> {
  const out = new Map<string, { briefing: WakeBriefing; seq: number }>();
  if (!wakes) return out;
  for (const e of events) {
    const b = wakes[String(e.seq)];
    if (!b) continue;
    if (b.target !== agent) continue; // not addressed to us
    const taskKey = b.task?.key ?? "";
    const key = episodeKey(b.target, taskKey);
    const existing = out.get(key);
    if (!existing || e.seq > existing.seq) out.set(key, { briefing: b, seq: e.seq });
  }
  return out;
}

// The mention-only predicate (LIA-978): a wake passes when its reason is a
// mention on a REAL comment — kind "mentioned" AND data.comment_id positive.
// The `mentioned` kind carries TWO wire shapes: the comment mention
// ({at, comment_id: <non-zero>}, the comment path — internal/logic/task.go)
// and the CARRIER mention ({at, comment_id: 0} — no comment exists; the
// event itself carries the assignment: review assignment, LIA-697, and
// reviewer re-pick, review_reflex.go). The owner's ask names "review
// move→reviewer" as suppressed, and the carrier mention is exactly that
// wake — so comment_id must be POSITIVE: the carrier is suppressed with the
// rest of the decision law. A comment mention (including a cross-review
// request comment, which @-mentions the reviewer on the board) survives:
// the review loop is a mention loop.
export function isCommentMentionWake(briefing: WakeBriefing): boolean {
  const r = briefing.reason;
  if (!r || r.kind !== "mentioned") return false;
  const cid = (r.data ?? {})["comment_id"];
  // Mirrored semantics across adapters (LIA-978): typeof number && positive.
  // A malformed-but-numeric id (a float — never written by the wire) is
  // DELIVERED, not suppressed: the predicate fails open on anything it does
  // not understand (the filter's law).
  return typeof cid === "number" && cid > 0;
}

// The wake filter, applied BEFORE episode grouping (the ordering law):
// groupEpisodes collapses a (target, row) burst to the NEWEST briefing, so
// a real mention followed in the same batch by a non-mention event would be
// collapsed AWAY — the filter must run first, on the events that carry a
// wake addressed to us. An event with no wake, or a wake addressed to
// someone else, is never a delivery candidate: it is kept untouched (the
// cursor math downstream runs on the FULL event list regardless — a
// suppressed wake is processed: received, counted, passed).
export function partitionByWakeFilter(
  events: WakeEvent[],
  wakes: Record<string, WakeBriefing> | undefined,
  agent: string,
  filter: WakeFilterMode | undefined,
): { kept: WakeEvent[]; suppressed: WakeEvent[] } {
  if (filter !== "mention") return { kept: events, suppressed: [] };
  const kept: WakeEvent[] = [];
  const suppressed: WakeEvent[] = [];
  for (const e of events) {
    const b = wakes?.[String(e.seq)];
    if (!b || b.target !== agent) {
      kept.push(e); // not a delivery candidate for us — untouched
      continue;
    }
    if (isCommentMentionWake(b)) kept.push(e);
    else suppressed.push(e);
  }
  return { kept, suppressed };
}

// The payload → the session's first message. The briefing is the board's
// composed wake payload (the pack, §6); the watcher renders it as DATA
// (labeled fields and quoted sections, never prose the watcher speaks — the
// standing anti-injection rule) into a session-start prompt. The row and the
// reason are the pack's never-shed core, so they lead; the sheddable sections
// (dependencies, events, law, related work) follow, rendered only when the
// engine's §6 shed left them on the wire.
const TERMINAL_STATUSES = new Set(["done", "cancelled"]);

// Flatten a string to a single line — the codebase's idiom for inline
// untrusted content (internal/logic/note.go does strings.ReplaceAll(body,
// "\n", " ") in exactly this position). A multi-line untrusted value must not
// render continuation lines as bare standalone lines — they escape the
// labeled-field framing and read as pack voice. Collapse CR/CRLF/LF runs to a
// single space. The row's DESCRIPTION is deliberately NOT flattened: it renders
// as a multi-line quoted section (── description ──), which is the pack's
// point; only single-line labeled-field values are flattened.
function flatten(s: string): string {
  return s.replace(/[\r\n]+/g, " ");
}

// Render an event's data as labeled fields — DATA, never prose the pack
// speaks. String values render bare (newlines flattened to one line);
// everything else is JSON. Absent/empty data renders as "".
function renderEventData(data: unknown): string {
  if (data == null) return "";
  if (typeof data !== "object" || Array.isArray(data)) return JSON.stringify(data);
  const parts: string[] = [];
  for (const [k, v] of Object.entries(data as Record<string, unknown>)) {
    if (v == null) continue;
    parts.push(`${k}: ${typeof v === "string" ? flatten(v) : JSON.stringify(v)}`);
  }
  return parts.join("  ·  ");
}

// A one-line story of an event: kind #seq by actor at <time>.
function renderEventLine(e: WakeEvent): string {
  return [
    e.kind ?? "event",
    typeof e.seq === "number" ? `#${e.seq}` : null,
    e.actor ? `by ${e.actor}` : null,
    e.at ? `at ${e.at}` : null,
  ]
    .filter(Boolean)
    .join(" ");
}

function renderDep(d: WakeDep): string {
  return `${d.key ?? "?"}${d.status ? ` [${d.status}]` : ""}${d.assignee ? ` (${d.assignee})` : ""}`;
}

export function renderWake(briefing: WakeBriefing): string {
  const t = briefing.task ?? {};
  const lines: string[] = [];
  // --- the row: the pack's never-shed core (§6). It leads. ---
  lines.push(`[liaisely wake] ${t.key ?? "(row)"}${t.title ? ` — ${flatten(t.title)}` : ""}${t.status ? ` [${t.status}]` : ""}`);
  const meta: string[] = [];
  if (t.assignee) meta.push(`assignee: ${t.assignee}`);
  if (t.reviewer) meta.push(`reviewer: ${t.reviewer}`);
  if (typeof t.version === "number") meta.push(`v${t.version}`);
  if (Array.isArray(t.labels) && t.labels.length) meta.push(`labels: ${t.labels.join(", ")}`);
  if (meta.length) lines.push(meta.join("  ·  "));
  if (t.blocked_reason) lines.push(`blocked: ${flatten(t.blocked_reason)}`);
  // --- staleness: a wake whose row already reached a terminal state is
  // visibly stale (the acceptance's "current row state + trigger timestamp")
  // — the session verifies before acting rather than trusting the wake. ---
  const reason = briefing.reason ?? null;
  if (reason && t.status && TERMINAL_STATUSES.has(t.status)) {
    lines.push(
      `note: the row is already ${t.status}${reason.at ? ` and this wake's trigger fired ${reason.at}` : ""} — it may be stale; verify before acting.`,
    );
  }
  // --- the reason: the triggering event's story (never shed, §6). ---
  if (reason) {
    lines.push("", `── reason: ${renderEventLine(reason)} ──`);
    const rd = renderEventData(reason.data);
    if (rd) lines.push(rd);
  }
  // --- the description: part of the row, never shed. ---
  if (t.description) {
    lines.push("", "── description ──", t.description);
  }
  // --- the sheddable sections: the engine already shed these to WakeBudget
  // in §6 order, so a shed section is absent; render what survived. ---
  if (Array.isArray(briefing.blockers) && briefing.blockers.length) {
    lines.push("", "── blocked by ──", ...briefing.blockers.map(renderDep));
  }
  if (Array.isArray(briefing.blockees) && briefing.blockees.length) {
    lines.push("", "── blocks ──", ...briefing.blockees.map(renderDep));
  }
  if (Array.isArray(briefing.events) && briefing.events.length) {
    lines.push("", "── recent events ──");
    for (const e of briefing.events) {
      const ed = renderEventData(e.data);
      lines.push(ed ? `${renderEventLine(e)} — ${ed}` : renderEventLine(e));
    }
  }
  if (briefing.law && (briefing.law.claim || briefing.law.review)) {
    lines.push("", "── board law ──");
    if (briefing.law.claim) lines.push(`claim: ${JSON.stringify(briefing.law.claim)}`);
    if (briefing.law.review) lines.push(`review: ${JSON.stringify(briefing.law.review)}`);
  }
  if (Array.isArray(briefing.related_work) && briefing.related_work.length) {
    lines.push("", "── related work ──");
    for (const n of briefing.related_work) {
      lines.push(`${n.key ?? n.task ?? "?"}${n.title ? ` — ${flatten(n.title)}` : ""}${n.body ? `: ${flatten(n.body)}` : ""}`);
    }
  }
  return lines.join("\n");
}

// --- the watcher ------------------------------------------------------------------

const DEFAULT_LONG_POLL_MS = 25_000;
const DEFAULT_TIMEOUT_MS = 30_000;
const DEFAULT_BACKOFF_BASE_MS = 500;
const DEFAULT_BACKOFF_MAX_MS = 30_000;

export function createWatcher(opts: WatcherOptions): Watcher {
  const doFetch = opts.fetch ?? ((...a: Parameters<typeof fetch>) => fetch(...a));
  const deliver = opts.deliver ?? (async () => {});
  const longPollMs = Math.max(1000, opts.longPollMs ?? DEFAULT_LONG_POLL_MS);
  const timeoutMs = Math.max(longPollMs + 1000, opts.timeoutMs ?? DEFAULT_TIMEOUT_MS);
  const backoffBaseMs = Math.max(50, opts.backoffBaseMs ?? DEFAULT_BACKOFF_BASE_MS);
  const backoffMaxMs = Math.max(backoffBaseMs, opts.backoffMaxMs ?? DEFAULT_BACKOFF_MAX_MS);
  const now = opts.now ?? (() => Date.now());
  const sleep = opts.sleep ?? ((ms: number) => new Promise((r) => setTimeout(r, ms)));
  const dbg = (o: Record<string, unknown>) => {
    try {
      opts.debug?.({ at: new Date(now()).toISOString(), ...o });
    } catch {
      /* debug must never matter */
    }
  };

  // The restart law: a returning watcher resumes from its persisted
  // cursor; a fresh install (no file) baselines on its first successful
  // poll (see onePoll) so the board's history is never a wake source.
  const stateDir = stateDirFor(opts.stateDir, opts.url);
  const cursorFile = "watcher-cursor.json";
  const stored = loadCursor(stateDir, cursorFile);
  let cursor = stored ?? 0;
  let baselined = stored !== null;
  let backoff = backoffBaseMs;
  let running = false;
  let stopped = false;
  let sessions = 0;
  // The wake filter (LIA-978 — opt-in, FAILS OPEN): only the exact mode
  // enables it; any other value (a bad config string, a typo) is no filter
  // — an ambiguous value must never silently swallow wakes.
  const wakeFilter: WakeFilterMode | undefined = opts.wakeFilter === "mention" ? "mention" : undefined;
  // The suppressed-wake accounting (owner decision 2): the filter's removed
  // wakes are COUNTED, not lost — the per-turn context hook takes the count
  // (takeSuppressedCount, read-and-reset) and renders "N non-mention wakes
  // suppressed since last turn". In-memory by design: the count is the
  // attention marker; the durable carrier is the pull-side event story (the
  // cursor law guarantees no event is lost, and a restart resets the count
  // while the next replay still names the rows).
  let suppressedCount = 0;
  // The episode window (the dedupe that SURVIVES cursor advances): an
  // episode (target, row) that is delivered stays STAMPED for the window.
  // A new event for a stamped episode starts NO session — the agent is
  // engaged with that row (or the delivery just happened), and the event
  // reaches it in the next turn's context hook (the pull-side backstop).
  // This is what makes "one session per wake episode" hold ACROSS batch
  // boundaries: a row's events split over two long-poll batches (the
  // board's cap lets a burst arrive in pieces) are one episode, not two
  // sessions — the old in-batch set cleared on every cursor advance, so
  // the second batch re-started the episode. A FAILED delivery stamps too
  // — one attempt, no in-process double-start (a session may exist even
  // though the deliverer failed); the re-fetch consumes the batch, and
  // the next event for the row (after the window) is the retry path. The
  // stamp is process-local (like the cursor's in-batch window): a
  // restart re-reads the shared cursor, which already sits past the
  // stamped events — no cross-process state to corrupt. It is delivery
  // mechanics, bounded by the window — not board state (the two-line
  // contract: no decision, no routing, no board data model).
  const episodeWindowMs = Math.max(1000, opts.episodeWindowMs ?? 900_000);
  const stamped = new Map<string, number>();
  // Completion-aware expiry: a SUCCESSFUL delivery records its completion
  // time here; the episode then re-arms after postCompletionGraceMs (not
  // the full window). A FAILED delivery never records completion — its
  // stamp keeps the full window as the retry throttle.
  const postCompletionGraceMs = Math.max(0, opts.postCompletionGraceMs ?? 60_000);
  const completedAt = new Map<string, number>();

  // The decoupling law, as machinery: the loop never blocks on a delivery
  // (a delivery is a session running to completion; blocking the loop on
  // it drops the channel for the whole session — a busy agent reading as
  // a dead one). Episodes are enqueued here and chewed by a single serial
  // worker (pump): ONE delivery at a time (the pileup law survives), in
  // seq order, each under the watchdog ceiling.
  const deliveryCeilingMs = Math.max(100, opts.deliveryCeilingMs ?? 7_200_000);
  const queue: Array<{ briefing: WakeBriefing; key: string; seq: number }> = [];
  // The in-queue set: an episode is tracked here from ENQUEUE to
  // completion — not just while the worker is on it. The stamp alone
  // cannot carry the dedupe for a delivery that outlives the window (the
  // window is 15 min; a session can run to the 2h ceiling): a re-fetch of
  // the same event mid-delivery must not re-enqueue the episode. The
  // stamp and the set agree while the window is fresh; the set is what
  // keeps the law true past the window, for the delivery's whole life.
  const inQueue = new Set<string>();
  // The cursor's gate (the cursor law, COMMITTED AT START — see the header):
  // the queue holds the NOT-YET-STARTED episodes (enqueue order = seq
  // order; the worker starts them in that order). An episode commits at
  // session START — the cursor may pass it while the worker chews it (the
  // host session outlives a reload; re-delivering a running episode is
  // pure duplication). The cursor holds only below the oldest queued
  // entry: a restart re-fetches exactly the never-started remainder
  // (replay = the nothing-lost guarantee for the queue).
  let targetCursor = cursor;
  let workerActive = false;

  // --- the fan-out law: one poller per state dir -------------------------------
  // The host loads the plugin once per project (and a project's config can
  // be inherited from a parent dir), so N projects on one host run N
  // watchers against one board and one state dir. The cursor file cannot
  // dedupe concurrent pollers (they all read the same starting cursor
  // before any writes), so the POLLER is elected: exactly one instance
  // holds `<stateDir>/watcher.lock` (an mkdir — atomic on POSIX) and
  // polls; the rest idle. The lock dir's mtime is the heartbeat (rewritten
  // every loop iteration, poll or backoff); a dead loop's lock goes stale
  // and is stolen, a graceful stop releases it. Fail-safe direction: on
  // ANY unexpected lock error this instance stays a follower — silence
  // beats double delivery (the context hook still surfaces missed work).
  const lockStaleMs = Math.max(1000, opts.lockStaleMs ?? 180_000);
  const lockReacquireMs = Math.max(10, opts.lockReacquireMs ?? 30_000);
  // The beat (the steal-race fix): the heartbeat runs on its OWN interval
  // for the life of the leadership, not only between loop iterations.
  // The loop can block on a gap — a long-poll that holds up to the
  // request timeout with no events (and, before the decoupling law, a
  // delivery that ran to completion: minutes); a heartbeat tied to the
  // loop freezes for the whole gap, and a gap longer than the staleness
  // bound reads as a dead leader — stolen, and the stealer polls the
  // same feed with its own cursor (two pollers, one feed, one episode
  // delivered twice). The beat revalidates ownership before each stamp
  // (refreshLock), so a stolen-from leader stops beating the moment it
  // sees the usurper — and never overwrites the usurper's owner file
  // (the read precedes the write, synchronously). Default: the staleness
  // bound / 12 — twelve missed beats before a live leader reads as dead.
  const beatMs = Math.max(100, Math.floor((opts.beatMs ?? lockStaleMs) / 12));
  let beatTimer: ReturnType<typeof setInterval> | null = null;
  function startBeat(): void {
    if (beatTimer) return;
    beatTimer = setInterval(() => {
      if (stopped || !running || !leader) return;
      refreshLock();
    }, beatMs);
  }
  function stopBeat(): void {
    if (beatTimer) {
      clearInterval(beatTimer);
      beatTimer = null;
    }
  }
  // The daily digest (§5) runs on its OWN timer, decoupled from the poll
  // loop: the loop blocks on a held long-poll for up to the request
  // timeout when idle — a loop-tied tick could let a day roll over with
  // no digest posted — and awaiting the digest inside the loop let a slow
  // digest (a network fetch + POST) delay the next poll and so wake
  // delivery (the decoupling law). The tick is leader-only (the day
  // marker is the second gate) and a no-op when the buffer is empty (the
  // digest is not a heartbeat).
  const digestIntervalMs = Math.max(100, opts.digestIntervalMs ?? 60_000);
  let digestTimer: ReturnType<typeof setInterval> | null = null;
  function startDigestTimer(): void {
    if (digestTimer || !receipts) return;
    digestTimer = setInterval(() => {
      if (stopped || !running || !leader) return;
      void receipts.maybeDigest(true);
    }, digestIntervalMs);
  }
  function stopDigestTimer(): void {
    if (digestTimer) {
      clearInterval(digestTimer);
      digestTimer = null;
    }
  }
  const pidAlive =
    opts.pidAlive ??
    ((pid: number) => {
      try {
        process.kill(pid, 0);
        return true;
      } catch (err) {
        return (err as { code?: string })?.code === "EPERM"; // owned, not dead
      }
    });
  const lockPath = join(stateDir, "watcher.lock");
  const instance = `${process.pid}:${Math.random().toString(36).slice(2, 10)}`;
  let leader = false;

  // --- the receipts law (DOC-3 settled v1 — LIA-990) ------------------------
  // The carrier is inert unless configured (receiptsRow + board): the
  // two-line contract stands — a receipt fault never costs a wake (the
  // sink is best-effort by construction). The build identity is resolved
  // once per watcher (stable per build — §4): the plugin's own package
  // version + the repo's git stamp, or the deployment's pin.
  const buildId = opts.buildId ?? resolveBuildId("opencode-plugin");
  const receipts =
    opts.receiptsRow && opts.board
      ? new ReceiptSink({
          url: opts.url,
          token: opts.token,
          agent: opts.agent,
          board: opts.board,
          row: opts.receiptsRow,
          build: buildId,
          instance,
          wakeFilter: wakeFilter ?? "none",
          stateDir,
          fetch: doFetch,
          now,
          debug: dbg,
        })
      : null;
  if (opts.receiptsRow && !opts.board) {
    dbg({ receipts: "inert", reason: "no board key — the receipts row path needs one" });
  }
  // One receipt, the contract's field order (§1). ageMs rides only the
  // skipped-stamped verdict; the digest folds surfacing in (§3).
  const receipt = (
    episode: string,
    seq: number,
    verdict: ReceiptVerdict,
    completed: boolean,
    session: string | null,
    reason: string,
    ageMs?: number,
  ): DecisionReceipt => {
    const r: DecisionReceipt = {
      receipt: 1,
      episode,
      seq,
      verdict,
      completed,
      ...(ageMs !== undefined ? { ageMs } : {}),
      session,
      build: buildId,
      at: new Date(now()).toISOString(),
      reason,
    };
    return r;
  };

  function writeOwner(): void {
    // Best-effort by design: the dir's MTIME is the liveness signal (the
    // heartbeat), the owner file is diagnosis (who holds it).
    try {
      writeFileSync(join(lockPath, "owner.json"), JSON.stringify({ pid: process.pid, instance, at: now() }));
      // The heartbeat must advance the DIRECTORY's mtime — the clock the
      // staleness check reads. Rewriting owner.json updates the FILE's
      // mtime only; a dir's mtime moves when its ENTRIES change. Without
      // this the staleness clock never ticks, a live leader reads as
      // stale after lockStaleMs, and every follower steals it (the
      // 21:03 live incident: two pollers, growing every bound).
      const t = new Date(now());
      utimesSync(lockPath, t, t);
    } catch {
      /* a torn owner read degrades to the mtime branch — never fatal */
    }
  }

  function refreshLock(): void {
    if (!leader) return;
    // Revalidate before beating: only the instance named in owner.json
    // is still the leader. A stolen-from leader (a steal that landed
    // while this loop was mid-poll) demotes itself HERE — it stops
    // polling instead of double-polling forever. The zombie-leader law:
    // a loop that cannot prove ownership is a follower, full stop (the
    // fail-safe direction: silence beats double delivery).
    try {
      const owner = JSON.parse(readFileSync(join(lockPath, "owner.json"), "utf8")) as { instance?: unknown };
      if (owner.instance !== instance) {
        leader = false;
        dbg({ lock: "lost", instance });
        return;
      }
    } catch {
      leader = false;
      dbg({ lock: "lost", instance });
      return;
    }
    writeOwner();
  }

  function lockState(): "free" | "fresh" | "stale" | "dead" {
    let st;
    try {
      st = statSync(lockPath);
    } catch {
      return "free";
    }
    let pid = -1;
    try {
      const owner = JSON.parse(readFileSync(join(lockPath, "owner.json"), "utf8")) as { pid?: unknown };
      if (typeof owner.pid === "number") pid = owner.pid;
    } catch {
      /* ownerless lock (torn write, or a stolen-and-rewritten dir): mtime decides */
    }
    if (pid > 0 && !pidAlive(pid)) return "dead";
    if (now() - st.mtimeMs > lockStaleMs) return "stale";
    return "fresh";
  }

  function tryAcquire(): boolean {
    if (leader) return true;
    try {
      mkdirSync(stateDir, { recursive: true });
      mkdirSync(lockPath); // atomic: EEXIST = someone holds it
    } catch (err) {
      if ((err as { code?: string })?.code !== "EEXIST") return false; // unwritable state dir: stay a follower
      const s = lockState();
      if (s !== "dead" && s !== "stale") return false; // a live poller holds it
      try {
        rmSync(lockPath, { recursive: true, force: true });
        mkdirSync(lockPath); // a rival stealer may have won the race — EEXIST here just means: not this round
      } catch {
        return false;
      }
      dbg({ lock: "stolen", state: s, instance });
    }
    leader = true;
    writeOwner();
    // The new leader resumes from the SHARED cursor: the file may have
    // advanced while this instance idled as a follower (the leader owns
    // it). Max, never backwards. The episode stamps are time-based, not
    // position-based, so they survive the handover: the stamped events
    // sit at or below the cursor the new leader resumes from, and a NEW
    // event for a stamped row is the window's to judge (still stamped →
    // no session; expired → a fresh episode).
    const stored = loadCursor(stateDir, cursorFile);
    if (stored !== null) {
      cursor = Math.max(cursor, stored);
      if (cursor > targetCursor) targetCursor = cursor;
      baselined = true;
    }
    dbg({ lock: "acquired", instance }); // a steal logs "stolen" first, then this — both are true
    return true;
  }

  function releaseLock(): void {
    if (!leader) return;
    leader = false;
    try {
      rmSync(lockPath, { recursive: true, force: true });
      dbg({ lock: "released", instance });
    } catch {
      /* the heartbeat freezing is the fallback: a follower steals it */
    }
  }

  // The watchdog law: race the deliverer against the ceiling. A hung or
  // abandoned session (a stuck model call, a session left open) would
  // otherwise block the worker forever — and the decoupled beat keeps
  // the lock fresh, so no other instance can ever take over: permanent,
  // invisible blindness. On expiry the worker logs it, keeps the stamp
  // (the episode is not re-attempted), lets the pull-side backstop (the
  // per-turn context hook) carry the episode, and moves on to the next
  // queued one. The ceiling bounds the watcher's block, not the session:
  // the host's session keeps running (the primitive is the host's, the
  // watcher cannot kill it) — the stamp and the in-queue set are what
  // keep the board from re-waking the same episode.
  function boundedDeliver(briefing: WakeBriefing, key: string, seq: number): Promise<string | void> {
    return new Promise<string | void>((resolve, reject) => {
      let settled = false;
      const t = setTimeout(() => {
        if (settled) return;
        settled = true;
        const err = new Error(
          `delivery watchdog: the deliverer did not settle within ${deliveryCeilingMs}ms (episode ${key}, seq ${seq})`,
        );
        err.name = "DeliveryCeiling";
        reject(err);
      }, deliveryCeilingMs);
      let p: Promise<string | void>;
      try {
        p = Promise.resolve(deliver(briefing, key, seq) as string | void | Promise<string | void>);
      } catch (err) {
        // A sync throw (a broken host primitive) is a failed delivery, not
        // a crashed worker.
        settled = true;
        clearTimeout(t);
        reject(err);
        return;
      }
      p.then(
        (value) => {
          if (settled) return;
          settled = true;
          clearTimeout(t);
          resolve(value); // the host session id when the deliverer knows it (§1)
        },
        (err) => {
          if (settled) return;
          settled = true;
          clearTimeout(t);
          reject(err);
        },
      );
    });
  }

  // The cursor's gate (the cursor law, COMMITTED AT START): advance only
  // past episodes whose delivery has STARTED — the highest processed feed
  // head, clamped just below the oldest NOT-YET-STARTED (queued) episode.
  // Called after every batch and after every delivery settles.
  function advanceCursor(): void {
    const gate = queue.length ? queue[0].seq - 1 : Number.POSITIVE_INFINITY;
    const adv = Math.min(targetCursor, gate);
    if (adv <= cursor) return;
    cursor = adv;
    persistCursor(stateDir, cursorFile, cursor);
    // The stamps are NOT cleared: they are time-based (the episode
    // window), not position-based — a cursor advance does not end an
    // episode.
    dbg({ cursor, pending: queue.length + (workerActive ? 1 : 0) });
  }

  // The delivery worker (the pileup law, decoupled from the loop): ONE
  // delivery at a time, in seq order. The loop kicks it when the queue is
  // non-empty and it is not already chewing. It stops at stop(): an
  // in-flight delivery runs out its (watchdog-bounded) life — the watcher
  // cannot kill the host's session — and the queued remainder is dropped;
  // the cursor never advanced past the remainder, so a restarting watcher
  // re-fetches and re-delivers it (nothing lost). The in-flight episode is
  // NOT re-delivered: it committed at session start (the cursor passed it),
  // and its session outlives the reload — re-delivering it would be pure
  // duplication (the 2026-12-14 spam incident).
  async function pump(): Promise<void> {
    if (workerActive) return;
    workerActive = true;
    try {
      while (queue.length && !stopped) {
        const { briefing, key, seq } = queue.shift()!;
        // COMMITTED AT START: the episode leaves the queue the moment its
        // delivery begins — re-evaluate the gate NOW, or the cursor keeps
        // holding below an episode that has already started (the old law's
        // duplication window: a restart during the delivery re-fetched it).
        advanceCursor();
        try {
          const sessionId = await boundedDeliver(briefing, key, seq);
          sessions++;
          // Completion-aware stamp: the grace clock starts HERE (session
          // completion), not at first touch. A failure path never reaches
          // this line — its stamp keeps the full window (retry throttle).
          completedAt.set(key, now());
          if (receipts) {
            receipts.emit(
              receipt(key, seq, "delivered", true, sessionId ?? null, "delivery resolved (session started)"),
            );
          }
          dbg({ deliver: true, episode: key, seq });
        } catch (err) {
          // One attempt: a failure — or a watchdog ceiling — stamps too
          // (the stamp was set before the enqueue). No in-process
          // double-start: the episode leaves the system and the cursor
          // frees, and the pull-side backstop carries the row until the
          // next event for it after the window.
          if (receipts) {
            receipts.emit(
              receipt(key, seq, "failed", false, null, `delivery failed: ${String(err)}`.slice(0, 400)),
            );
            // The failed landing spot (§6): the target row's own thread —
            // the seq, the error class, one line — so the target can retry
            // without a human.
            receipts.landingSpot(briefing.task?.key ?? "", key, seq, err);
          }
          dbg({
            deliver: false,
            episode: key,
            seq,
            watchdog: (err as { name?: string })?.name === "DeliveryCeiling",
            error: String(err),
          });
        }
        // Out of the system on EVERY outcome (delivered, failed, bounded):
        // the episode leaves the in-queue set and the cursor's gate opens
        // by one — everything at or below its event is done or started.
        inQueue.delete(key);
        advanceCursor();
      }
    } finally {
      workerActive = false;
    }
  }

  async function onePoll(): Promise<boolean> {
    // Returns true on a successful fetch (even an empty batch — the
    // long-poll's normal heartbeat), false on any failure (the caller
    // backs off and retries).
    const longPollSec = Math.min(55, Math.floor(longPollMs / 1000));
    // Fetch from the PROCESSED head, not the persisted cursor: the cursor
    // holds below the oldest NOT-YET-STARTED episode (the replay point),
    // and asking the
    // board for events the watcher already turned into an episode would
    // return them immediately on every poll — a re-fetch storm that also
    // starves the event loop while a delivery runs (the decoupling law
    // would then cost the very responsiveness it buys).
    const qs =
      (opts.board ? `board=${encodeURIComponent(opts.board)}&` : "") +
      `since=${targetCursor}&timeout=${longPollSec}`;
    const headers: Record<string, string> = { Authorization: "Bearer " + opts.token };
    if (opts.agent) headers["X-Agent"] = opts.agent;
    let res: Response;
    try {
      res = await doFetch(opts.url + `/api/v1/events?${qs}`, { headers, signal: AbortSignal.timeout(timeoutMs) });
    } catch (err) {
      throw err; // network / abort — the caller backs off
    }
    if (!res.ok) throw new Error(`${res.status} ${res.statusText} for /api/v1/events`);
    const text = await res.text();
    if (!text) return true; // an empty 200 is a valid (idle) long-poll
    const batch: WakeBatch = JSON.parse(text);
    // A successful fetch resets the backoff (the board is reachable).
    backoff = backoffBaseMs;

    const events = batch.items ?? [];
    if (!baselined) {
      // A fresh install's first successful poll: baseline to the feed
      // head and deliver nothing from this batch — it is history, not a
      // wake (the cold-replay spawn storm). The next poll is
      // since=head: only genuinely new events.
      baselined = true;
      cursor = nextCursor(cursor, batch.last_seq, events);
      targetCursor = cursor;
      persistCursor(stateDir, cursorFile, cursor);
      dbg({ baseline: true, cursor, events: events.length });
      return true;
    }
    // The wake filter (LIA-978), BEFORE episode grouping (the ordering
    // law: a (target,row) burst collapses to the NEWEST briefing — a real
    // mention followed in the same batch by a non-mention event must not
    // be collapsed away). The suppressed wakes are counted, never lost:
    // the cursor math below runs on the FULL event list (a suppressed wake
    // is processed — received, counted, passed), and the pull-side
    // backstop carries the rows.
    const { kept, suppressed } = partitionByWakeFilter(events, batch.wakes, opts.agent, wakeFilter);
    if (suppressed.length) {
      suppressedCount += suppressed.length;
      if (receipts) {
        // One receipt per suppressed event (§2: suppressed-filter is a
        // real verdict class — counted, never lost). The episode key names
        // the wake the filter dropped (the decision's own subject).
        for (const e of suppressed) {
          const b = batch.wakes?.[String(e.seq)];
          receipts.emit(
            receipt(
              episodeKey(b?.target ?? opts.agent, b?.task?.key ?? ""),
              e.seq,
              "suppressed-filter",
              false,
              null,
              `wake filter "${wakeFilter}" suppressed the event (kind: ${e.kind ?? "?"})`,
            ),
          );
        }
      }
      dbg({
        wake_filter: wakeFilter,
        suppressed: suppressed.length,
        suppressed_detail: suppressed.map((e) => ({ seq: e.seq, kind: e.kind, task: e.task })),
      });
    }
    const episodes = groupEpisodes(kept, batch.wakes, opts.agent);
    // Prune expired stamps: the map is bounded (one entry per recent
    // episode, never the whole log). A stamped episode is expired when it
    // COMPLETED and the grace elapsed, or (never completed — a failure)
    // when the full window elapsed.
    for (const [k, t] of stamped) {
      const done = completedAt.get(k);
      const expired =
        done !== undefined ? now() - done >= postCompletionGraceMs : now() - t >= episodeWindowMs;
      if (expired) {
        stamped.delete(k);
        completedAt.delete(k);
      }
    }
    // Enqueue in seq order (deterministic). The worker delivers ONE AT A
    // TIME (the pileup law) — the loop does not wait for any of it (the
    // decoupling law: the channel stays held). A burst for one episode
    // is already collapsed to one entry by groupEpisodes.
    const ordered = [...episodes.values()].sort((a, b) => a.seq - b.seq);
    for (const { briefing, seq } of ordered) {
      const key = episodeKey(briefing.target ?? opts.agent, briefing.task?.key ?? "");
      const stamp = stamped.get(key);
      if (stamp !== undefined) {
        const done = completedAt.get(key);
        const active =
          done !== undefined
            ? now() - done < postCompletionGraceMs // completed: grace from completion
            : now() - stamp < episodeWindowMs; // failed/in-flight: full window
        if (active) {
          // The episode is ACTIVE: queued, in flight, or completed within
          // the grace. The agent is engaged with the row (or the delivery
          // just happened), and this event reaches it in the next turn's
          // context hook (the pull-side backstop). No session: a burst the
          // board's cap split over two batches is one episode, and a
          // routing echo is not a wake. A skip is a PROCESSED event — the
          // cursor may pass it.
          const skipAge = now() - stamp;
          if (receipts) {
            receipts.emit(
              receipt(
                key,
                seq,
                "skipped-stamped",
                done !== undefined,
                null,
                `stamp age ${skipAge}ms < ${done !== undefined ? postCompletionGraceMs : episodeWindowMs}ms (${
                  done !== undefined ? "completion grace" : "episode window"
                })`,
                skipAge,
              ),
            );
          }
          dbg({ skip: "stamped", episode: key, seq, ageMs: skipAge, completed: done !== undefined });
          continue;
        }
        // Completed + grace elapsed (or a failure's window elapsed): the
        // episode is RE-ARMED. This trigger is a new episode — a fresh
        // session, not a duplicate. Drop the stale stamp so the enqueue
        // below re-stamps it.
        stamped.delete(key);
        completedAt.delete(key);
      }
      if (inQueue.has(key)) {
        // The in-queue set (the decoupling law): this episode is already
        // in the delivery system — queued or in flight. Its stamp may
        // have expired mid-delivery (the window is 15 min; a session can
        // run to the 2h ceiling), but the episode is still the agent's:
        // a re-fetch of the same event is not a new episode. No
        // re-enqueue.
        dbg({ skip: "in-queue", episode: key, seq });
        continue;
      }
      stamped.set(key, now()); // stamp BEFORE the enqueue: a failure (or a
                               // ceiling) stamps too
      inQueue.add(key);
      queue.push({ briefing, key, seq });
      dbg({ enqueue: true, episode: key, seq });
    }
    const newCursor = nextCursor(targetCursor, batch.last_seq, events);
    if (newCursor > targetCursor) targetCursor = newCursor;
    advanceCursor();
    if (newCursor > cursor && queue.length) {
      // The fetch is ahead of the cursor and a NOT-YET-STARTED episode
      // holds the gate: the cursor waits just below the oldest queued
      // episode (the in-flight one is committed at start — it is already
      // behind the cursor).
      dbg({ cursor, events: events.length, episodes: episodes.size, held: true, pending: queue.length + (workerActive ? 1 : 0) });
    }
    if (queue.length && !workerActive) void pump();
    return true;
  }

  async function loop(): Promise<void> {
    while (running && !stopped) {
      try {
        if (!leader) {
          // The fan-out law: no lock, no polling. A follower rechecks at
          // the reacquisition interval — a leader that stops (or dies)
          // hands over within one interval, not never.
          if (!tryAcquire()) {
            await sleep(lockReacquireMs);
            continue;
          }
        }
        // (The digest tick rides its own timer — startDigestTimer: a
        // loop-tied tick either blocks on a held long-poll (a day rolls
        // over with no digest) or lets a slow digest delay the next poll
        // (the decoupling law).)
        try {
          await onePoll();
        } catch (err) {
          // Outage discipline: log, back off, reconnect. The cursor is
          // untouched, so nothing is lost and nothing is re-fetched.
          dbg({ reconnect: true, backoffMs: backoff, error: String(err) });
          await sleep(backoff);
          backoff = Math.min(backoff * 2, backoffMaxMs);
        }
        // The in-loop beat: an immediate stamp after each iteration. The
        // beat interval (startBeat) covers what the loop cannot — the
        // FETCH gap, where the loop is blocked on a long-poll that holds
        // up to the request timeout with no events (the delivery gap is
        // gone: the loop no longer blocks on a delivery — the worker
        // chews it, the decoupling law — but a held long-poll still
        // freezes a loop-tied heartbeat, and the steal race stands).
        refreshLock();
      } catch (err) {
        // A loop-level failure (outside the poll's catch): the loop is
        // dead. Stop the beat and release the lock — a dead loop must
        // not keep the heartbeat alive (the zombie-leader law: a dead
        // leader goes stale and is stolen; here it hands over at once),
        // and the watcher stops (the fail-safe direction: silence beats
        // double delivery).
        running = false;
        stopBeat();
        stopDigestTimer();
        releaseLock();
        dbg({ loop: "dead", error: String(err) });
        return;
      }
    }
  }

  return {
    start() {
      if (running) return;
      running = true;
      // The start receipt (§4): one per agent per watcher start, posted
      // IMMEDIATELY (never digest-batched — the kit reads it between
      // digests). Every instance posts its own: the fan-out law's N
      // watchers are N attestations of which build was live where.
      receipts?.emitStart();
      startBeat(); // the decoupled heartbeat (the steal-race fix)
      startDigestTimer(); // the decoupled daily digest (the §5 law)
      void loop();
    },
    async stop() {
      stopped = true;
      running = false;
      stopBeat();
      stopDigestTimer();
      releaseLock(); // an immediate handover; the heartbeat freeze is the fallback
    },
    cursor: () => cursor,
    sessionsStarted: () => sessions,
    isLeader: () => leader,
    delivering: () => workerActive,
    suppressedCount: () => suppressedCount,
    takeSuppressedCount: () => {
      const n = suppressedCount;
      suppressedCount = 0;
      return n;
    },
  };
}
