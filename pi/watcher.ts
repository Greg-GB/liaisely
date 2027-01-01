/**
 * liaisely — the resident watcher (the engagement model's pi half,
 * docs/dispatcher-engagement.md §8).
 *
 * The two-line contract is the whole design: the watcher carries no board
 * logic — no decision, no routing, no state beyond its cursor and its
 * debug log. It does exactly two things:
 *
 *   1. **Hold the channel.** A long-poll to `GET /api/v1/events`
 *      (board-scoped, `since` = the cursor) for the life of the pi
 *      process — not the life of a turn. Bounded; on any failure it logs
 *      and reconnects with backoff. A board outage is invisible to the
 *      board, and nothing is lost: the durable log replays from the
 *      cursor.
 *   2. **Deliver the payload.** On a wake addressed to this agent (a
 *      `wakes[seq]` briefing whose `target` is us), start an agent
 *      session with the payload as its first message, through the host's
 *      own session primitive (the injected deliverer). The delivery is
 *      sequential — the poll loop awaits each one inline — so the
 *      production deliverer (which resolves at session completion)
 *      bounds concurrent wake sessions to ONE: a burst queues behind the
 *      running session instead of stacking sessions on the local model
 *      (the pileup law).
 *
 * The cursor law is the safety net (and the dedupe):
 *   - the cursor advances ONLY after a batch is fully processed (every
 *     delivery in it succeeded);
 *   - a network failure never advances the cursor, so a reconnect
 *     replays exactly the unprocessed tail — nothing lost, nothing
 *     re-fetched;
 *   - a burst of events for one row + one target collapses to ONE
 *     session (the episode dedupe — in-batch, and across batches within
 *     the episode window), using the newest briefing in the burst as
 *     the payload.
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
 *   - an episode is (target, row). It is ACTIVE while within the
 *     post-completion grace (default 60s) of its last successful
 *     delivery. A new event for an ACTIVE episode starts NO session —
 *     the agent is engaged with that row (or the delivery just happened),
 *     and the new event reaches it in the next turn's context hook (the
 *     pull-side backstop). Once the grace elapses the episode is
 *     RE-ARMED: a fresh trigger is a new episode and wakes again. The
 *     expiry is completion-based, not wall-clock (the 2026-12-14 LIA-978
 *     diagnosis — the old time-based stamp swallowed a second mention to
 *     an idle agent for the full window). NOTE: pi's production
 *     deliverer resolves at QUEUE time (pi is a single-session host; the
 *     turn loop is the serialization point), so for pi the completion
 *     clock runs from queue — the grace still absorbs a split burst and
 *     the re-arm still fires after it, just measured from queue rather
 *     than session end.
 *   - the stamp is what makes "one session per wake episode" hold ACROSS
 *     batch boundaries: a row's events split over two long-poll batches
 *     (the board's cap lets them arrive in pieces) are one episode, not
 *     two sessions. A FAILED delivery does NOT complete: its stamp keeps
 *     the FULL window (default 15 min) as the retry throttle (a failure
 *     may mean an unhealthy host), and a later event for the row after
 *     the window is the retry path.
 *   - the stamp is process-local (like the cursor's in-batch window): a
 *     restart re-reads the shared cursor, which already sits past the
 *     stamped events — no cross-process duplication, no cross-process
 *     state to corrupt.
 *
 * The wake filter law (LIA-978, opt-in): with wakeFilter "mention", a
 * wake is delivered ONLY when its trigger is a mention on a REAL comment
 * (reason.kind === "mentioned" AND reason.data.comment_id > 0 — the
 * engine's comment-mention shape). CARRIER mentions (comment_id 0 —
 * review assignment / reviewer re-pick) and every other decision-law rung
 * (claim/move, review moves, terminal facts, PR verdicts, fallback) are
 * suppressed at the session boundary — BEFORE episode grouping, per event
 * (a suppressed event can never collapse a mention's payload away, and a
 * mention never rides in on a non-mention briefing): counted
 * (drainSuppressed — the context hook's visibility surface), never stamped
 * (a suppression is not engagement; a later mention for the same row still
 * wakes), and processed (the cursor advances — the pull-side backstop
 * carries what the filter held). "off" (default) delivers every episode
 * addressed to the agent. The ambiguity direction is fail-SAFE: an
 * unrecognized configured value degrades to "off" at the config layer — a
 * filter never silently swallows wakes.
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
 * This module is framework-agnostic and fully injectable (fetch,
 * deliver, sleep, now) so the test suite drives it against a stubbed
 * board with no network and no real session host.
 */

import { mkdirSync, readFileSync, renameSync, rmSync, statSync, utimesSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { createHash } from "node:crypto";
import os from "node:os";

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

// --- the receipt contract (LIA-990) ------------------------------------------
// Every watcher decision is an observable fact; today they live only in a
// host-local debug log. A RECEIPT is the same fact in the board's contract
// shape — posted by the watcher that handled the event, so delivery→
// injection→action is auditable from the board (the 2026-12-14 LIA-976
// thread: diagnosing one skip cost owner relay + grep + code archaeology
// on each side because the receipt existed only in a local file).
//
// The watcher EMITS; the board POSTING is the wiring's job (liaisely.ts:
// a local jsonl buffer + a daily digest on the receipts row) — the
// two-line contract holds: the watcher carries no board logic, and a
// receipt sink that throws can never affect the wake chain (best-effort,
// the same discipline as the debug sink).

// The CLOSED verdict vocabulary (settled once by LIA-990; every adapter
// implements the same shape). An adapter emits the subset its mechanics
// produce: pi has no same-turn skip (its deliverer resolves at queue time;
// the completion-aware grace covers the split-burst case as skipped-
// stamped), so "skipped-same-turn" may never appear on one side.
export type ReceiptVerdict =
  | "delivered"
  | "skipped-stamped"
  | "skipped-same-turn"
  | "suppressed-filter"
  | "failed";

// The THIRD hop (opencode's addition, grounded in the LIA-976/1545 case):
// the watcher verdict records the WATCHER decision; whether the thought-
// unit actually reached the session is a SEPARATE fact. A skip:stamped
// deferral is correct behavior, but the hook carrier's surfacing is
// unverifiable from the watcher side — the digest distinguishes "skipped
// but surfaced" (fine) from "skipped and never surfaced" (needs
// attention). The watcher always writes "unknown"; the SESSION attests
// (confirmed | recovered-by-pull | not-reached) — an attestation comment
// on the receipts row the digest compiler folds in.
export type ReceiptSurfacing = "unknown" | "confirmed" | "recovered-by-pull" | "not-reached";

export type Receipt = {
  /** board time (ISO, the watcher's clock at the decision). */
  at: string;
  /** the episode key (target|row). */
  episode: string;
  /** the board the decision was made on (LIA-1243, multi-board watchers). */
  board?: string;
  /** the event seq the decision was made on. */
  seq: number;
  verdict: ReceiptVerdict;
  /** why: the filter name (suppressed-filter), the error (failed). */
  reason?: string;
  /** skipped-stamped: age of the stamp at the skip (ms). */
  ageMs?: number;
  /** skipped-stamped: whether the stamp's delivery had completed. */
  completed?: boolean;
  /** the watcher instance that decided (the session identity). */
  session?: string;
  /** the watcher's build identifier (the build-skew attestation). */
  build: string;
  /** the third hop — "unknown" until the session attests. */
  surfacing: ReceiptSurfacing;
};

// The start receipt: one per watcher start (the runtime attestation the
// conformance kit asserts against — which build was live at an event's
// time). Emitted at start(), like the debug start fingerprint; the lock
// owner file names which instance went on to LEAD.
export type StartReceipt = {
  at: string;
  agent: string;
  instance: string;
  pid: number;
  wakeFilter: "off" | "mention";
  /** the boards this watcher holds (LIA-1243); absent = the legacy single/no-board shape. */
  boards?: string[];
  build: string;
};

// The host's session primitive: deliver the wake payload to the agent.
// The real wiring (liaisely.ts) implements this with pi.sendUserMessage —
// the wake is injected into the live pi session as a follow-up user
// message and the agent acts on it in its next turn. pi is a single-session
// host: the turn loop is the serialization point (wakes queue and are
// processed one turn at a time), and the episode window is the dedupe — so
// unlike the OpenCode service (which starts a NEW session per wake and
// awaits its completion to bound concurrency), pi's deliverer resolves when
// the message is queued. The tests inject a recorder or a gate; the watcher
// still awaits each delivery inline (the poll loop is sequential).
export type WakeDeliverer = (briefing: WakeBriefing, episodeKey: string, seq: number) => Promise<void> | void;

export type WatcherOptions = {
  url: string;
  token: string;
  agent: string;
  /**
   * The boards to watch (LIA-1243): one feed per board — its own cursor,
   * baseline flag, and backoff, polled by its own long-poll loop under the
   * ONE leader lock, each registering its own (board, agent) channel.
   * "boards" wins when non-empty; else the legacy single "board"; else the
   * legacy no-board shape (one global feed, no channel registration — the
   * pre-LIA-1243 behavior, preserved for back-compat).
   */
  boards?: string[];
  /** @deprecated legacy single board — prefer "boards". */
  board?: string;
  /** injectable transport (tests stub the board). Defaults to global fetch. */
  fetch?: typeof fetch;
  /** the session-start seam (tests record; liaisely.ts wires pi.sendUserMessage). */
  deliver?: WakeDeliverer;
  /**
   * the episode window (ms; default 900000 — 15 minutes). The RETRY
   * throttle for a FAILED delivery: a failure does not complete the
   * episode, so its stamp keeps the full window before a later event for
   * the row may retry. For a SUCCESSFUL delivery the window does NOT
   * govern — completion does; see postCompletionGraceMs.
   */
  episodeWindowMs?: number;
  /**
   * the post-completion grace (ms; default 60000 — 60s). After a delivery
   * resolves, the episode stays active for this long: a straggler from a
   * burst the board's cap split over batches is absorbed (one episode,
   * not two sessions). Once the grace elapses the episode is RE-ARMED and
   * a fresh trigger wakes again. pi's deliverer resolves at QUEUE time
   * (single-session host), so the grace runs from queue.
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
   * cursor persistence dir (default: the extension's shared state dir,
   * `~/.local/share/liaisely-pi/<sha1(url)>`, parallel to the OpenCode
   * plugin's convention). A missing cursor file is a fresh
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
   * the watch-list re-read (opt-in): a callback that re-resolves
   * the boards watch list from the config source (env + the LIAISELY_CONFIG
   * file). When provided, the watcher reconciles its feeds on a timer
   * (reconcileMs): a board the config ADDS starts being watched, a board it
   * DROPS stops — no pi reload needed (the latent-until-reload class, killed:
   * the acta incident was a boards-list edit that sat inert until the next
   * session because the watch list was read once at startup). Fail-closed: a
   * re-read error (invalid config) keeps the current feeds untouched; the
   * reconcile never empties the watch list (the last feed stands). Absent →
   * the reconcile is disabled (the historical static watch list).
   */
  reReadBoards?: () => string[];
  /**
   * the reconcile interval (ms; default 30000). How often reReadBoards is
   * consulted — only when reReadBoards is provided. Floor 1000ms. Injectably
   * small in tests.
   */
  reconcileMs?: number;
  /**
   * the pid-liveness probe (default: `process.kill(pid, 0)`). Injectable
   * so the suite can pin the dead-owner steal without racing a real pid.
   */
  pidAlive?: (pid: number) => boolean;
  /**
   * the wake filter (LIA-978, opt-in): "mention" delivers ONLY wakes whose
   * trigger is a mention on a REAL comment (reason.kind === "mentioned"
   * AND reason.data.comment_id > 0); carrier mentions (comment_id 0 —
   * review assignment) and every other decision-law rung are SUPPRESSED —
   * not delivered, not stamped, counted per event (drainSuppressed
   * surfaces the count to the per-turn context hook), and the cursor
   * advances past them (a suppression is a processed event; the pull-side
   * backstop — attention/event_wait — still carries it). Filtering runs
   * BEFORE episode grouping. "off" (default) delivers every episode
   * addressed to the agent (the historical behavior). An ambiguous value
   * never reaches here: the config layer degrades it to "off" (the
   * fail-safe direction — a filter must never silently swallow wakes).
   */
  wakeFilter?: "off" | "mention";
  /**
   * the build identifier (LIA-990) stamped on every receipt and start
   * receipt: the watcher's binary/build identity (liaisely.ts wires it
   * from the version carrier + the git rev + a dirty flag). Build-skew
   * is a distinct failure class from semantic drift — the 2026-12-14
   * 15:29 diagnosis needed "which build was running at the event time";
   * the receipt is where that becomes one read. Default "unknown".
   */
  build?: string;
  /**
   * the per-episode receipt sink (LIA-990): called once per watcher
   * decision (delivered / skipped-stamped / suppressed-filter / failed)
   * with the receipt record. Best-effort: a sink error is swallowed —
   * the receipt is an observability side-channel, and its failure must
   * never touch the wake chain. The pi wiring appends to a local jsonl
   * buffer; the board digest is compiled from that buffer (receipts.ts).
   */
  receiptSink?: (r: Receipt) => void;
  /** the start receipt sink (LIA-990): called once per start(). */
  startSink?: (r: StartReceipt) => void;
  /** debug sink (default: a no-op; liaisely.ts wires the extension debug log). */
  debug?: (o: Record<string, unknown>) => void;
  /** injectable clock (tests drive backoff deterministically). */
  now?: () => number;
  /** injectable sleep (tests skip the wall-clock backoff). */
  sleep?: (ms: number) => Promise<void>;
};

export type Watcher = {
  start(): void;
  stop(): Promise<void>;
  /** the current cursor (for tests / inspection): the max across feeds. */
  cursor(): number;
  /** the per-board cursors (LIA-1243): board key -> cursor (the no-board
   *  legacy feed is keyed "-"). */
  cursors(): Record<string, number>;
  /** the number of sessions started so far (for tests / inspection). */
  sessionsStarted(): number;
  /** whether this instance holds the poller lock (the fan-out law). */
  isLeader(): boolean;
  /**
   * wake-filter suppressions since the last drain (LIA-978): the count
   * (per suppressed WAKE/event — decision #2's grain) and the deduped row
   * keys. The per-turn context hook drains this — the count is the
   * "suppressed wakes stay visible" surface (decision #2: a count, not
   * silence). Draining RESETS the counter (a suppression already counted
   * in a prior turn is not recounted).
   */
  drainSuppressed(): { count: number; keys: string[] };
  /** the resolved wake-filter mode ("off" | "mention"). */
  wakeFilterMode(): "off" | "mention";
  /**
   * run one reconcile pass NOW, instead of waiting for the next
   * timer tick: re-read the watch list (opts.reReadBoards) and apply it
   * (add/drop feeds). A no-op when reReadBoards is absent, the watcher is not
   * running, or the legacy no-board shape holds. Exposed for tests
   * (deterministic reconcile, no timer wait) and for an operator's manual
   * "pick up my config edit now".
   */
  reconcileNow(): void;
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
    join(os.homedir(), ".local", "share", "liaisely-pi", createHash("sha1").update(url).digest("hex"))
  );
}

// The boards normalization (LIA-1243): "boards" wins when it carries at
// least one usable entry; else the legacy single "board"; else the empty
// list (the legacy no-board shape — one global feed). Trimmed, deduped,
// non-strings dropped. The config layer is the strict gate (fail-closed);
// this is the watcher's own defensive normalization for direct API users.
export function normalizeBoards(boards?: string[], board?: string): string[] {
  const out: string[] = [];
  for (const b of boards ?? []) {
    if (typeof b !== "string") continue;
    const t = b.trim();
    if (t && !out.includes(t)) out.push(t);
  }
  if (out.length) return out;
  const one = (board ?? "").trim();
  return one ? [one] : [];
}

// The watch-list reconcile plan: the boards to ADD (in the desired
// order, not currently watched) and the boards to REMOVE (currently watched, no
// longer desired). A pure function — the reconcile timer computes the plan, then
// applies it (add feed + start loop / stop feed + drop). An identical list yields
// an empty plan (no churn). Empty/falsy entries are ignored (the legacy no-board
// feed carries no board key).
export function planReconcile(
  currentBoards: string[],
  desiredBoards: string[],
): { add: string[]; remove: string[] } {
  const current = (currentBoards ?? []).filter((b) => typeof b === "string" && b);
  const desired = (desiredBoards ?? []).filter((b) => typeof b === "string" && b);
  const add = desired.filter((b) => !current.includes(b));
  const remove = current.filter((b) => !desired.includes(b));
  return { add, remove };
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

// The elected poller's identity (LIA-978 decision #5): owner.json in the
// lock dir names the instance holding it ({pid, instance, at}). The
// per-turn context hook reads it so the operator always knows WHICH session
// receives wakes — the 2026-12-14 lesson: wakes landed in the leader while
// the operator watched a follower in the TUI, and the gap was only closed
// by forensics after the fact. Missing/torn owner file → null (no lock, or
// a torn write): the hook degrades to "no elected poller", never throws.
export function readLockOwner(
  stateDir: string,
): { pid?: number; instance?: string; boards?: string[]; at?: number } | null {
  try {
    const owner = JSON.parse(readFileSync(join(stateDir, "watcher.lock", "owner.json"), "utf8")) as {
      pid?: unknown;
      instance?: unknown;
      boards?: unknown;
      at?: unknown;
    };
    return {
      pid: typeof owner.pid === "number" ? owner.pid : undefined,
      instance: typeof owner.instance === "string" ? owner.instance : undefined,
      boards: Array.isArray(owner.boards)
        ? (owner.boards as unknown[]).filter((b): b is string => typeof b === "string")
        : undefined,
      at: typeof owner.at === "number" ? owner.at : undefined,
    };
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

// The wake filter's event verdict (LIA-978): a wake PASSES the "mention"
// filter when its trigger is a mention on a REAL comment — reason.kind
// === "mentioned" AND reason.data.comment_id is a positive number. The
// engine carries TWO mention shapes: comment mentions ({at, comment_id:
// <non-zero>}, the comment path) and CARRIER mentions ({at, comment_id:
// 0} — no comment exists; written for review assignment (move.go) and
// reviewer re-pick (review_reflex.go)). Carrier mentions FAIL: they are
// the decision law's review rung, which the owner's ask suppresses — a
// bare kind check would let them through and wake the reviewer on review
// assignment anyway (the owner's "review move→reviewer" line would be a
// no-op). Comment mentions survive: cross-review requests (the author's
// @-mention), stale-escalation re-pings, moot exits (board-authored
// mentions with a real comment id). Every other rung (claim/move, review
// moves, terminal facts, PR verdicts, fallback) fails. "off" passes
// everything (the historical behavior). A numeric comment_id the predicate
// does not understand (a float) FAILS OPEN — delivered, not suppressed
// (mirrored across adapters). Pure and exported so the suite can pin the
// two-shape distinction without a board.
export function wakePassesFilter(
  wake: WakeBriefing | undefined,
  mode: "off" | "mention",
): boolean {
  if (mode !== "mention") return true;
  if (!wake) return false;
  const reason = wake.reason;
  if (!reason || reason.kind !== "mentioned") return false;
  const cid = reason.data?.comment_id;
  return typeof cid === "number" && cid > 0;
}

// The filter-first partition (LIA-978): split a batch's events into those
// that may become episodes for `agent` and those the wake filter removes,
// BEFORE groupEpisodes runs. An event is REMOVED only when it carries a
// wake addressed to THIS agent whose trigger fails the filter; events with
// no wake, or a wake addressed to someone else, are neither removed nor
// counted — they were never this agent's wakes to begin with
// (groupEpisodes skips them). Filtering before grouping is the burst
// argument's shape: a suppressed event can never be collapsed into an
// episode's briefing (a mention followed in the same batch by a claim
// keeps its own payload), and every removal is counted (decision #2: the
// count is per suppressed WAKE, not per episode). Pure and exported so the
// suite can pin the ordering law without a board.
export function partitionBatch(
  events: WakeEvent[],
  wakes: Record<string, WakeBriefing> | undefined,
  agent: string,
  mode: "off" | "mention",
): { kept: WakeEvent[]; removed: { seq: number; key: string }[] } {
  const kept: WakeEvent[] = [];
  const removed: { seq: number; key: string }[] = [];
  if (!wakes) return { kept, removed };
  for (const e of events) {
    const b = wakes[String(e.seq)];
    if (!b || b.target !== agent) {
      kept.push(e); // not ours (or no wake): groupEpisodes skips it; never counted
      continue;
    }
    if (wakePassesFilter(b, mode)) kept.push(e);
    else removed.push({ seq: e.seq, key: episodeKey(b.target, b.task?.key ?? "") });
  }
  return { kept, removed };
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
  // The receipt emitter (LIA-990): the same best-effort discipline as dbg.
  // The watcher fills in the identity fields (at/build/session/surfacing);
  // the decision site supplies the fact.
  const build = opts.build ?? "unknown";
  const emitReceipt = (
    r: Pick<Receipt, "episode" | "seq" | "verdict"> &
      Partial<Pick<Receipt, "board" | "reason" | "ageMs" | "completed">>,
  ): void => {
    if (!opts.receiptSink) return;
    try {
      opts.receiptSink({
        at: new Date(now()).toISOString(),
        episode: r.episode,
        ...(r.board !== undefined ? { board: r.board } : {}),
        seq: r.seq,
        verdict: r.verdict,
        ...(r.reason !== undefined ? { reason: r.reason } : {}),
        ...(r.ageMs !== undefined ? { ageMs: r.ageMs } : {}),
        ...(r.completed !== undefined ? { completed: r.completed } : {}),
        session: instance,
        build,
        surfacing: "unknown",
      });
    } catch {
      /* best-effort: a receipt failure never touches the wake chain */
    }
  };

  // The restart law: a returning watcher resumes from its persisted
  // cursor; a fresh install (no file) baselines on its first successful
  // poll (see onePoll) so the board's history is never a wake source.
  //
  // Multi-board (LIA-1243): one FEED per watched board — its own cursor,
  // baseline flag, and backoff, polled by its own loop under the ONE
  // leader lock, registering its own (board, agent) channel. The cursor
  // is a global seq position (the feed's last_seq is the global head), so
  // the legacy single-cursor file is a valid starting position for EVERY
  // board: the migration seeds each feed that lacks a per-board file from
  // it, then renames the legacy file aside — one-shot, so a board added
  // later baselines fresh instead of replaying from a stale legacy
  // position. The cursor FILES are per board
  // (watcher-cursor.<board>.json): torn-write isolation, and the same
  // loadCursor/persistCursor helpers, unchanged. The no-board legacy
  // shape keeps the legacy file name (its own cursor, back-compat).
  const stateDir = stateDirFor(opts.stateDir, opts.url);
  const LEGACY_CURSOR_FILE = "watcher-cursor.json";
  const boards = normalizeBoards(opts.boards, opts.board);
  type Feed = {
    board?: string;
    cursorFile: string;
    cursor: number;
    baselined: boolean;
    backoff: number;
    /** set by the reconcile when the config drops the board: the
     *  feed's loop exits at its next iteration, and the feed leaves the array. */
    stopped?: boolean;
  };
  const feeds: Feed[] = boards.length
    ? boards.map((b) => ({
        board: b,
        cursorFile: `watcher-cursor.${encodeURIComponent(b)}.json`,
        cursor: 0,
        baselined: false,
        backoff: backoffBaseMs,
      }))
    : [{ board: undefined, cursorFile: LEGACY_CURSOR_FILE, cursor: 0, baselined: false, backoff: backoffBaseMs }];
  if (boards.length) {
    const legacy = loadCursor(stateDir, LEGACY_CURSOR_FILE);
    for (const f of feeds) {
      if (loadCursor(stateDir, f.cursorFile) !== null) continue; // the per-board file wins
      if (legacy !== null) {
        f.cursor = legacy;
        f.baselined = true;
      }
    }
    if (legacy !== null) {
      // One-shot: the legacy file is consumed by the migration. Best-effort
      // — a failed rename retries on the next start; per-board files win
      // meanwhile, so a retry can never re-seed over real state.
      try {
        renameSync(join(stateDir, LEGACY_CURSOR_FILE), join(stateDir, LEGACY_CURSOR_FILE + ".legacy"));
      } catch {
        /* best-effort */
      }
    }
  } else {
    const stored = loadCursor(stateDir, LEGACY_CURSOR_FILE);
    if (stored !== null) {
      feeds[0].cursor = stored;
      feeds[0].baselined = true;
    }
  }
  let running = false;
  let stopped = false;
  let sessions = 0;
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
  // Completion-aware expiry: a delivery that RESOLVES records its
  // completion time here; the episode re-arms after postCompletionGraceMs
  // (not the full window). A FAILED delivery never records completion —
  // its stamp keeps the full window as the retry throttle.
  const postCompletionGraceMs = Math.max(0, opts.postCompletionGraceMs ?? 60_000);
  const completedAt = new Map<string, number>();
  // The wake filter (LIA-978, opt-in): "mention" delivers only wakes whose
  // trigger is a mention on a REAL comment (comment_id > 0 — carrier
  // mentions, the review rung, fail); the rest are suppressed — counted
  // per event (drainSuppressed surfaces the count to the context hook),
  // never stamped (a suppression is not engagement: a LATER mention for
  // the same row must still wake, unimpeded), and processed (the cursor
  // advances past them — the pull-side backstop carries what the filter
  // held). "off" (default) is the historical behavior: every episode
  // addressed to the agent delivers.
  const wakeFilter = opts.wakeFilter === "mention" ? "mention" : "off";
  let suppressedCount = 0;
  let suppressedKeys: string[] = [];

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
  // for the life of the leadership, not only between loop iterations. A
  // delivery is a session running to completion (minutes); a heartbeat
  // tied to the loop freezes for the whole delivery, and a delivery
  // longer than the staleness bound reads as a dead leader — stolen, and
  // the stealer polls the same feed with its own cursor (two pollers, one
  // feed, one episode delivered twice). The beat revalidates ownership
  // before each stamp (refreshLock), so a stolen-from leader stops
  // beating the moment it sees the usurper — and never overwrites the
  // usurper's owner file (the read precedes the write, synchronously).
  // Default: the staleness bound / 12 — twelve missed beats before a
  // live leader reads as dead.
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

  // --- the self-maintaining watch list ------------------------------
  // The feeds are reconciled against the config source on a timer (when
  // opts.reReadBoards is provided): a board the config ADDS starts being
  // watched, a board it DROPS stops — no pi reload needed. This kills the
  // latent-until-reload class (the acta incident: a boards-list edit sat inert
  // until the next session, because the watch list was read once at startup and
  // a config change could not reach a live watcher). Fail-closed: a re-read
  // error (invalid config) keeps the current feeds untouched; the reconcile
  // never empties the watch list (the last feed stands — an empty list is an
  // operator fix, not a silent stop); the legacy no-board shape (a feed without
  // a board) is left untouched. Absent reReadBoards → the reconcile is disabled
  // and the watch list is the historical static one.
  let reconcileTimer: ReturnType<typeof setInterval> | null = null;
  function reconcile(): void {
    if (stopped || !running || !opts.reReadBoards) return;
    // The legacy no-board shape is left untouched: a feed without a board cannot
    // be cleanly added/removed against a board list (the back-compat corner keeps
    // its historical static behavior).
    if (feeds.some((f) => f.board === undefined)) {
      dbg({ reconcile: "skipped", reason: "legacy-no-board-shape" });
      return;
    }
    let desired: string[];
    try {
      desired = normalizeBoards(opts.reReadBoards(), undefined);
    } catch (err) {
      // Fail-closed: an invalid config (a torn write, a bad key) keeps the
      // current feeds — a transient config error must never drop watches.
      dbg({ reconcile: "reread-failed", error: String(err) });
      return;
    }
    const current = feeds.map((f) => f.board as string);
    const plan = planReconcile(current, desired);
    if (!plan.add.length && !plan.remove.length) return; // no churn
    // Never empty the watch list: dropping the last feed would leave the watcher
    // with nothing to poll (and break the cursor read). An empty desired list is
    // a config the operator must fix, not a silent stop. The guard counts the
    // POST-ADD state (feeds + adds - removes), so a REPLACEMENT — drop one board,
    // add another, a rename — applies, while pure emptying still refuses.
    if (feeds.length + plan.add.length - plan.remove.length <= 0) {
      dbg({ reconcile: "refused", reason: "would-empty-watch-list", remove: plan.remove });
      return;
    }
    for (const b of plan.remove) {
      const i = feeds.findIndex((f) => f.board === b);
      if (i >= 0) {
        feeds[i].stopped = true; // the loop exits at its next iteration
        feeds.splice(i, 1);
        dbg({ reconcile: "remove", board: b });
      }
    }
    for (const b of plan.add) {
      const nf: Feed = {
        board: b,
        cursorFile: `watcher-cursor.${encodeURIComponent(b)}.json`,
        cursor: 0,
        baselined: false,
        backoff: backoffBaseMs,
      };
      // A board watched before (and dropped) keeps its cursor file: resume from
      // it. A brand-new board baselines fresh on its first poll.
      const stored = loadCursor(stateDir, nf.cursorFile);
      if (stored !== null) {
        nf.cursor = stored;
        nf.baselined = true;
      }
      feeds.push(nf);
      dbg({ reconcile: "add", board: b });
      void loop(nf); // one concurrent loop per feed, as start() does
    }
    dbg({ reconcile: "applied", add: plan.add, remove: plan.remove, boards: feeds.map((f) => f.board) });
  }
  function startReconcile(): void {
    if (reconcileTimer || !opts.reReadBoards) return;
    const ms = Math.max(1000, opts.reconcileMs ?? 30_000);
    reconcileTimer = setInterval(reconcile, ms);
  }
  function stopReconcile(): void {
    if (reconcileTimer) {
      clearInterval(reconcileTimer);
      reconcileTimer = null;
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

  function writeOwner(): void {
    // Best-effort by design: the dir's MTIME is the liveness signal (the
    // heartbeat), the owner file is diagnosis (who holds it).
    try {
      writeFileSync(
        join(lockPath, "owner.json"),
        JSON.stringify({ pid: process.pid, instance, boards, at: now() }),
      );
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
    // The new leader resumes from the SHARED cursors: the files may have
    // advanced while this instance idled as a follower (the leader owns
    // them). Max, never backwards. The episode stamps are time-based, not
    // position-based, so they survive the handover: the stamped events
    // sit at or below the cursor the new leader resumes from, and a NEW
    // event for a stamped row is the window's to judge (still stamped →
    // no session; expired → a fresh episode).
    for (const f of feeds) {
      const stored = loadCursor(stateDir, f.cursorFile);
      if (stored !== null) {
        f.cursor = Math.max(f.cursor, stored);
        f.baselined = true;
      }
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

  async function onePoll(f: Feed): Promise<boolean> {
    // Returns true on a successful fetch (even an empty batch — the
    // long-poll's normal heartbeat), false on any failure (the caller
    // backs off and retries).
    const longPollSec = Math.min(55, Math.floor(longPollMs / 1000));
    const qs =
      (f.board ? `board=${encodeURIComponent(f.board)}&` : "") +
      `since=${f.cursor}&timeout=${longPollSec}`;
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
    f.backoff = backoffBaseMs;

    const events = batch.items ?? [];
    if (!f.baselined) {
      // A fresh install's first successful poll: baseline to the feed
      // head and deliver nothing from this batch — it is history, not a
      // wake (the cold-replay spawn storm). The next poll is
      // since=head: only genuinely new events.
      f.baselined = true;
      f.cursor = nextCursor(f.cursor, batch.last_seq, events);
      persistCursor(stateDir, f.cursorFile, f.cursor);
      dbg({ board: f.board, baseline: true, cursor: f.cursor, events: events.length });
      return true;
    }
    // The wake filter (LIA-978), filter-FIRST: split the batch BEFORE
    // grouping — a suppressed event never joins an episode (a mention
    // followed in the same burst by a claim/move/verdict keeps its own
    // payload; the suppressed event is counted, never collapsed away), and
    // the survivors group as before. Suppression happens before the
    // stamp/prune/deliver machinery: a suppressed wake is never stamped (a
    // suppression is not engagement — a later mention for the same row
    // still wakes) and never throttles a real wake. The count is per
    // suppressed EVENT (decision #2's grain); the debug log records every
    // removal.
    const { kept, removed } = partitionBatch(events, batch.wakes, opts.agent, wakeFilter);
    if (removed.length > 0) {
      suppressedCount += removed.length;
      for (const r of removed) {
        if (!suppressedKeys.includes(r.key)) suppressedKeys.push(r.key);
        dbg({ board: f.board, skip: "filter", episode: r.key, seq: r.seq, filter: wakeFilter });
        emitReceipt({ board: f.board, episode: r.key, seq: r.seq, verdict: "suppressed-filter", reason: `wake_filter=${wakeFilter}` });
      }
    }
    const episodes = groupEpisodes(kept, batch.wakes, opts.agent);
    // Prune expired stamps: the map is bounded (one entry per recent
    // episode, never the whole log). Expired = COMPLETED and the grace
    // elapsed, or (never completed — a failure) the full window elapsed.
    for (const [k, t] of stamped) {
      const done = completedAt.get(k);
      const expired =
        done !== undefined ? now() - done >= postCompletionGraceMs : now() - t >= episodeWindowMs;
      if (expired) {
        stamped.delete(k);
        completedAt.delete(k);
      }
    }
    // Deliver in seq order (deterministic), ONE AT A TIME (the loop
    // awaits each delivery inline — the pileup law: a completion-
    // resolving deliverer bounds concurrent sessions to one); a burst
    // for one episode is already collapsed to one entry by
    // groupEpisodes.
    const ordered = [...episodes.values()].sort((a, b) => a.seq - b.seq);
    let allOk = true;
    for (const { briefing, seq } of ordered) {
      const key = episodeKey(briefing.target ?? opts.agent, briefing.task?.key ?? "");
      const stamp = stamped.get(key);
      if (stamp !== undefined) {
        const done = completedAt.get(key);
        const active =
          done !== undefined
            ? now() - done < postCompletionGraceMs // completed: grace from completion
            : now() - stamp < episodeWindowMs; // failed: full window (retry throttle)
        if (active) {
          // The episode is ACTIVE: delivered within the grace. The agent is
          // engaged with the row (or the delivery just happened), and this
          // event reaches it in the next turn's context hook (the
          // pull-side backstop). No session: a burst the board's cap split
          // over two batches is one episode, and a routing echo is not a
          // wake. A skip is a PROCESSED event — the cursor may (and must)
          // advance past it.
          dbg({ board: f.board, skip: "stamped", episode: key, seq, ageMs: now() - stamp, completed: done !== undefined });
          emitReceipt({ board: f.board, episode: key, seq, verdict: "skipped-stamped", ageMs: now() - stamp, completed: done !== undefined });
          continue;
        }
        // Grace elapsed (or a failure's window elapsed): the episode is
        // RE-ARMED. This trigger is a new episode — a fresh session, not a
        // duplicate. Drop the stale stamp so the attempt below re-stamps it.
        stamped.delete(key);
        completedAt.delete(key);
      }
      stamped.set(key, now()); // stamp BEFORE the attempt: a failure stamps too
      try {
        await deliver(briefing, key, seq);
        sessions++;
        // Completion-aware stamp: the grace clock starts HERE (the
        // deliverer resolved). A failure path never reaches this line —
        // its stamp keeps the full window (retry throttle).
        completedAt.set(key, now());
        dbg({ board: f.board, deliver: true, episode: key, seq });
        emitReceipt({ board: f.board, episode: key, seq, verdict: "delivered" });
      } catch (err) {
        // One attempt: the stamp keeps the re-fetch from double-starting
        // (a session may exist even though the deliverer failed), and the
        // re-fetch consumes the batch on the next pass (the cursor then
        // advances). The next event for the row, after the window, is the
        // retry path; the context hook is the pull-side backstop until
        // then.
        allOk = false;
        dbg({ board: f.board, deliver: false, episode: key, seq, error: String(err) });
        emitReceipt({ board: f.board, episode: key, seq, verdict: "failed", reason: String(err) });
      }
    }
    const newCursor = nextCursor(f.cursor, batch.last_seq, events);
    if (allOk && newCursor > f.cursor) {
      f.cursor = newCursor;
      persistCursor(stateDir, f.cursorFile, f.cursor);
      // The stamps are NOT cleared: they are time-based (the episode
      // window), not position-based — a cursor advance does not end an
      // episode.
      dbg({ board: f.board, cursor: f.cursor, events: events.length, episodes: episodes.size, sessions });
    } else if (!allOk) {
      // The cursor holds; the stamps are kept for the re-fetch.
      dbg({ board: f.board, cursor: f.cursor, events: events.length, episodes: episodes.size, held: true });
    }
    return true;
  }

  // One loop per feed (LIA-1243). The loops run CONCURRENTLY (each feed's
  // long-poll blocks ~longPollMs; a sequential round-robin would starve
  // the other boards). The lock, the beat, the episode stamps, and the
  // deliverer are shared; each feed's cursor and backoff are its own.
  // The fail-safe law is unchanged and now global: a loop-level failure
  // kills the WHOLE watcher (running=false stops every feed's loop, the
  // beat stops, the lock is released) — a silently half-dead watcher
  // serving some boards is worse than a loud stop (the context hook is
  // the pull-side backstop either way).
  async function loop(f: Feed): Promise<void> {
    while (running && !stopped && !f.stopped) {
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
        try {
          await onePoll(f);
        } catch (err) {
          // Outage discipline: log, back off, reconnect. The cursor is
          // untouched, so nothing is lost and nothing is re-fetched.
          // Per-feed backoff: one board's outage never slows another.
          dbg({ board: f.board, reconnect: true, backoffMs: f.backoff, error: String(err) });
          await sleep(f.backoff);
          f.backoff = Math.min(f.backoff * 2, backoffMaxMs);
        }
        // The in-loop beat: an immediate stamp after each iteration. The
        // beat interval (startBeat) covers what the loop cannot — the
        // DELIVERY gap, where the loop is blocked awaiting a session that
        // runs to completion (minutes) and a loop-tied heartbeat would
        // freeze for the whole delivery (the steal race).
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
        stopReconcile();
        releaseLock();
        dbg({ board: f.board, loop: "dead", error: String(err) });
        return;
      }
    }
  }

  return {
    start() {
      if (running) return;
      running = true;
      // The start fingerprint (LIA-981): every instance logs its identity
      // when it starts. The debug log is then the proof surface for WHICH
      // instance holds the feed after a pi reload — a fresh `start` entry
      // with a new instance is the replacement watcher taking over; the
      // old instance's last entries are the record of what it did.
      dbg({ start: { instance, pid: process.pid, wakeFilter, boards } });
      if (opts.startSink) {
        try {
          opts.startSink({
            at: new Date(now()).toISOString(),
            agent: opts.agent,
            instance,
            pid: process.pid,
            wakeFilter,
            boards: boards.length ? boards : undefined,
            build,
          });
        } catch {
          /* best-effort: the debug start fingerprint still holds */
        }
      }
      startBeat(); // the decoupled heartbeat (the steal-race fix)
      startReconcile(); // the self-maintaining watch list
      for (const f of feeds) void loop(f); // one concurrent loop per feed (LIA-1243)
    },
    async stop() {
      stopped = true;
      running = false;
      stopBeat();
      stopReconcile();
      releaseLock(); // an immediate handover; the heartbeat freeze is the fallback
    },
    cursor: () => Math.max(...feeds.map((f) => f.cursor)),
    cursors: () => Object.fromEntries(feeds.map((f) => [f.board ?? "-", f.cursor])),
    sessionsStarted: () => sessions,
    isLeader: () => leader,
    drainSuppressed: () => {
      const out = { count: suppressedCount, keys: suppressedKeys };
      suppressedCount = 0;
      suppressedKeys = [];
      return out;
    },
    wakeFilterMode: () => wakeFilter,
    reconcileNow: reconcile,
  };
}
