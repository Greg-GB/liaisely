// watcher.test.ts — the resident watcher's law (docs/dispatcher-engagement.md
// §8): the two-line contract (no board logic; it holds a channel
// and starts a session), the cursor law (nothing lost, nothing
// re-fetched), the restart law (a fresh watcher baselines past the
// board's history; a returning one resumes from the persisted cursor),
// one session per wake episode (in-batch, and across batches within the
// episode window — a burst the board's cap splits over two long-polls is
// one episode, not two sessions; after the window a fresh trigger is a
// new episode again), the pileup law (a completion-resolving deliverer
// bounds concurrent wake sessions to one), and the fan-out law (one
// poller per state dir: N workspaces on one host elect ONE watcher, a
// stopped or dead leader hands over, a stolen-from leader demotes itself
// instead of double-polling, and the beat runs on its own clock so a
// long delivery is never stolen), and the wake-filter law (LIA-978:
// mention-only is opt-in and fails open — comment mentions deliver, the
// rest of the decision law is suppressed, counted, and pull-visible; the
// filter runs BEFORE episode grouping so a mention in a burst is never
// collapsed away by a later non-mention event).
//
// The board is stubbed (an in-memory durable log + a long-poll that holds
// until a new event lands) and the session primitive is a recorder, so the
// suite drives the real watcher with no network and no session host.
//
// The receipts law (DOC-3 settled v1): the watcher records every wake-chain
// decision as a compact JSON receipt — start receipts post immediately,
// decision receipts buffer and ride the daily digest on the receipts row, a
// failed verdict lands on the target row's thread. The stubbed board
// carries the comments face (the receipts carrier), stubbed in memory.
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, mkdirSync, readFileSync, statSync, utimesSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { tmpdir } from "node:os";
import {
  createWatcher,
  episodeKey,
  groupEpisodes,
  isCommentMentionWake,
  loadCursor,
  nextCursor,
  partitionByWakeFilter,
  persistCursor,
  readPollerOwner,
  renderWake,
  stateDirFor,
  type WakeBriefing,
  type WakeEvent,
  type WatcherOptions,
} from "../watcher.ts";
import { readReceiptBuffer, readReceiptsMarker } from "../receipts.ts";

// One isolated state dir per test (the watcher's cursor file lives there;
// a test must never read or write the real plugin state dir).
function tmpDir(): string {
  return mkdtempSync(join(tmpdir(), "liaisely-watcher-"));
}

// --- stubs -----------------------------------------------------------------

// The stubbed board: a durable event log + a `wakes` map (seq -> briefing) +
// a long-poll fetch that holds until a new event lands after `since` (or the
// board goes down). It is the REST `GET /api/v1/events` face, in memory.
// The comments face (DOC-3 §5/§6): POST appends a comment body to the row's
// store, GET returns the row's comments newest-first — the receipts row's
// carrier, stubbed in memory.
function makeStubBoard() {
  const events: WakeEvent[] = [];
  const wakes: Record<string, WakeBriefing> = {};
  const comments: Record<string, string[]> = {};
  const refuseRows = new Set<string>();
  let down = false;
  let gen = 0;

  function post(seq: number, opts: { task: string; target?: string; kind?: string; reasonData?: Record<string, unknown> }) {
    const kind = opts.kind ?? "task-moved";
    events.push({ seq, kind, task: opts.task, actor: "someone", data: {} });
    if (opts.target) {
      wakes[seq] = {
        target: opts.target,
        task: { key: opts.task, title: opts.task, status: "ready" },
        // The reason is the wake's triggering event (the pack's never-shed
        // core); reasonData carries its data (e.g. a mention's
        // {at, comment_id} — the wake filter reads exactly this).
        reason: opts.reasonData ? { seq, kind, data: opts.reasonData } : { seq, kind },
      };
    }
    gen++;
  }

  let inFlight = 0;
  const fetchImpl = (url: string, opts?: { signal?: AbortSignal; method?: string; body?: string }): Promise<any> => {
    // The comments face (the receipts carrier): POST appends, GET reads the
    // row's comments newest-first (the board's own order).
    const path = url.replace(/^https?:\/\/[^/]+/, "");
    if (path.includes("/comments")) {
      const row = /\/tasks\/([^/]+)\/comments/.exec(path)?.[1] ?? "";
      if ((opts?.method ?? "GET") === "POST") {
        if (refuseRows.has(row)) {
          // A refused post (the digest can't post → the buffer persists,
          // the marker stays unwritten — the retry path, made observable).
          return Promise.resolve({ ok: false, status: 503, json: async () => ({ error: "refused" }) });
        }
        let body = "";
        try {
          body = JSON.parse(opts?.body ?? "{}").body ?? "";
        } catch {
          /* a torn POST body — the sink never sends one */
        }
        (comments[row] ??= []).push(body);
        return Promise.resolve({ ok: true, status: 201, json: async () => ({ id: comments[row].length }) });
      }
      const items = [...(comments[row] ?? [])]
        .reverse()
        .map((body, i) => ({ id: i + 1, body, actor: "opencode", at: "2026-12-15T00:00:00Z" }));
      return Promise.resolve({ ok: true, status: 200, json: async () => ({ items }) });
    }
    const since = parseInt(/since=(\d+)/.exec(url)?.[1] ?? "0", 10);
    inFlight++;
    return new Promise((resolve, reject) => {
      let settled = false;
      const settle = (fn: () => void) => {
        if (settled) return;
        settled = true;
        inFlight--;
        fn();
      };
      if (down) {
        settle(() => reject(new Error("ECONNRESET (board down)")));
        return;
      }
      const ready = events.filter((e) => e.seq > since);
      if (ready.length) {
        settle(() => resolve(ok(ready)));
        return;
      }
      // Hold the (long-)poll until a new event lands after `since`.
      const myGen = gen;
      const t = setInterval(() => {
        if (down) {
          clearInterval(t);
          settle(() => reject(new Error("ECONNRESET (board down)")));
          return;
        }
        if (gen !== myGen) {
          clearInterval(t);
          settle(() => resolve(ok(events.filter((e) => e.seq > since))));
        }
      }, 5);
      opts?.signal?.addEventListener("abort", () => {
        clearInterval(t);
        settle(() => reject(new Error("aborted")));
      });
    });
  };

  function ok(items: WakeEvent[]) {
    const lastSeq = events.length ? events[events.length - 1].seq : 0;
    return {
      ok: true,
      status: 200,
      statusText: "OK",
      text: async () => JSON.stringify({ items, last_seq: lastSeq, wakes }),
    };
  }

  return {
    post,
    setDown: (d: boolean) => (down = d),
    events,
    fetch: fetchImpl,
    inFlight: () => inFlight,
    comments,
    /** Refuse POSTs to a row: the digest can't post → the buffer persists
     *  and the marker stays unwritten (the retry path, made observable). */
    refusePost: (row: string) => {
      refuseRows.add(row);
    },
    /** Seed the row's comment thread (the digest's fold reads it back). */
    seedComments: (row: string, bodies: string[]) => {
      comments[row] = [...(comments[row] ?? []), ...bodies];
    },
  };
}

// The session primitive, recorded: each delivery is one session start.
function makeDeliverer() {
  const calls: Array<{ briefing: WakeBriefing; key: string; seq: number }> = [];
  const fn = (briefing: WakeBriefing, key: string, seq: number) => {
    calls.push({ briefing, key, seq });
  };
  return { fn, calls };
}

// The watcher's backoff sleep, shortened: it must still yield to the
// MACROTASK queue — a Promise.resolve() sleep turns a down-board retry
// loop into pure-microtask churn that starves the test's own timers and
// allocates without bound. setTimeout(0) keeps the event loop fair.
const fastSleep = (_ms: number) => new Promise<void>((r) => setTimeout(r, 0));

// Poll `cond` every 5ms until true or the timeout (a test watchdog, not the
// watcher's backoff).
async function waitFor(cond: () => boolean, timeoutMs = 3000): Promise<void> {
  const start = Date.now();
  while (!cond()) {
    if (Date.now() - start > timeoutMs) throw new Error("waitFor timed out");
    await new Promise((r) => setTimeout(r, 5));
  }
}

function makeWatcher(
  board: ReturnType<typeof makeStubBoard>,
  del: ReturnType<typeof makeDeliverer>,
  stateDir: string,
  extra?: Omit<Partial<WatcherOptions>, "url" | "token" | "agent">,
) {
  return createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "opencode",
    board: "liaisely",
    fetch: board.fetch as unknown as typeof fetch,
    deliver: del.fn,
    longPollMs: 2000,
    timeoutMs: 5000,
    backoffBaseMs: 1,
    backoffMaxMs: 10,
    stateDir,
    sleep: fastSleep,
    ...extra,
  });
}

// --- the fixtures -----------------------------------------------------------

// A stubbed board delivers a wake on the held long-poll → a session is
// created with the payload. A wake addressed to another agent is not ours.
// History first (the restart law): a fresh watcher baselines past the
// board's history — the first poll consumes it and starts nothing — so
// the wake under test is posted after the baseline.
test("wake on the held long-poll starts a session with the payload", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir());
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  w.start();
  await waitFor(() => w.cursor() === 1); // the baseline completed
  await new Promise((r) => setTimeout(r, 10)); // let the next poll attach

  board.post(2, { task: "T-1", target: "opencode" });
  await waitFor(() => del.calls.length === 1 && w.cursor() === 2);
  assert.equal(del.calls[0].key, "opencode|T-1");
  assert.equal(del.calls[0].briefing.target, "opencode");
  assert.equal(del.calls[0].briefing.task?.key, "T-1");

  // A wake addressed to someone else is not delivered to us.
  board.post(3, { task: "T-2", target: "hermes" });
  await waitFor(() => w.cursor() === 3);
  assert.equal(del.calls.length, 1, "the other agent's wake is not ours");

  w.stop();
});

// The board goes down mid-hold → the watcher reconnects with backoff and
// replays from the cursor: nothing lost, no session duplicated. History
// first (the restart law): the baseline consumes it; the wake under test
// is seq 2.
test("outage mid-hold: reconnect, replay from the cursor, nothing lost, no duplicate session", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir());
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  w.start();
  await waitFor(() => w.cursor() === 1); // the baseline completed
  await new Promise((r) => setTimeout(r, 10));

  // A wake lands and is delivered; the cursor advances past it.
  board.post(2, { task: "T-1", target: "opencode" });
  await waitFor(() => del.calls.length === 1 && w.cursor() === 2);

  // The board goes down mid-hold.
  board.setDown(true);
  await new Promise((r) => setTimeout(r, 30)); // let a poll attempt fail + back off

  // While it is down, new work lands (a new event on T-1, a new row T-3).
  board.post(3, { task: "T-1", target: "opencode" });
  board.post(4, { task: "T-3", target: "opencode" });

  // The board comes back; the watcher reconnects and replays from cursor 2.
  board.setDown(false);
  await waitFor(() => w.cursor() === 4, 5000);

  // Nothing lost: the cursor reached the head (both new events consumed).
  assert.equal(w.cursor(), 4);
  // No duplicate: seq 2's session is NOT re-started (the cursor replayed
  // from 2), and the history event started nothing. Seq 3 is a new event
  // for T-1 INSIDE the episode window of seq 2's delivery — the same
  // episode, not a new one (the agent just worked T-1; the event reaches
  // it in the next turn's context hook). T-3 is a new row: a new episode,
  // one session. Two sessions, none repeated.
  assert.equal(del.calls.length, 2);
  const deliveredSeqs = del.calls.map((c) => c.seq).sort((a, b) => a - b);
  assert.deepEqual(deliveredSeqs, [2, 4]);

  w.stop();
});

// A burst of N events for one row (one target) starts ONE session — the
// in-batch episode dedupe, using the newest briefing as the payload.
// History first (the restart law).
test("a burst of events for one row starts one session", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir());
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  w.start();
  await waitFor(() => w.cursor() === 1); // the baseline completed
  await new Promise((r) => setTimeout(r, 10));

  // Three events for the same row + target, in one burst (one batch).
  board.post(2, { task: "T-9", target: "opencode" });
  board.post(3, { task: "T-9", target: "opencode" });
  board.post(4, { task: "T-9", target: "opencode" });
  await waitFor(() => w.cursor() === 4);

  assert.equal(del.calls.length, 1, "one burst, one session");
  assert.equal(del.calls[0].key, "opencode|T-9");
  assert.equal(del.calls[0].seq, 4, "the newest briefing is the payload");

  w.stop();
});

// The episode window (across batches): a burst the board's cap splits
// over two long-poll batches is ONE episode — one session. The old
// in-batch dedupe cleared on every cursor advance, so the second batch
// re-started the episode (the live 11:38/11:40 duplicate: two
// "wake: LIA-818" sessions two minutes apart, the burst split across
// two batches).
test("an episode split across two batches starts one session (the episode window)", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir(), { episodeWindowMs: 60_000, postCompletionGraceMs: 60_000 });
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  w.start();
  await waitFor(() => w.cursor() === 1); // the baseline completed
  await new Promise((r) => setTimeout(r, 10)); // let the next poll attach

  // Batch 1: the first half of the burst. Delivered; the cursor
  // advances past it (where the old dedupe window cleared).
  board.post(2, { task: "T-9", target: "opencode" });
  board.post(3, { task: "T-9", target: "opencode" });
  await waitFor(() => w.cursor() === 3);
  assert.equal(del.calls.length, 1, "the first batch starts the one session");
  assert.equal(del.calls[0].seq, 3, "the newest briefing in the batch is the payload");

  // Batch 2: the rest of the burst, AFTER the cursor advanced. The
  // completion stamp + grace (not cleared on the advance) keeps it one
  // episode — the straggler lands inside the grace from completion.
  board.post(4, { task: "T-9", target: "opencode" });
  board.post(5, { task: "T-9", target: "opencode" });
  await waitFor(() => w.cursor() === 5);
  await new Promise((r) => setTimeout(r, 50)); // let a re-poll cycle pass
  assert.equal(del.calls.length, 1, "the split burst is one episode, not two sessions");

  w.stop();
});

// The window is a dedupe, not a mute: inside it, a new event for the
// same row is the same episode (no session); after it expires, the next
// event is a NEW episode and wakes again. The event is always consumed
// (the cursor advances) — the window delays a wake, it never drops an
// event.
test("inside the window no new session; after it expires, a fresh trigger wakes again", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir(), { episodeWindowMs: 1000, postCompletionGraceMs: 1000 }); // the floor
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  board.post(2, { task: "T-W", target: "opencode" });
  await waitFor(() => del.calls.length === 1 && w.cursor() === 2);

  // Inside the grace (from completion): a new event for the same row is
  // the same episode.
  board.post(3, { task: "T-W", target: "opencode" });
  await new Promise((r) => setTimeout(r, 50));
  assert.equal(del.calls.length, 1, "inside the grace: no new session");
  assert.equal(w.cursor(), 3, "the event is consumed (the cursor advances)");

  // The grace (from completion) elapses: the next event is a new episode.
  await new Promise((r) => setTimeout(r, 1100));
  board.post(4, { task: "T-W", target: "opencode" });
  await waitFor(() => del.calls.length === 2 && w.cursor() === 4);
  assert.equal(del.calls[1].seq, 4, "a fresh trigger after completion + grace is a new episode");

  w.stop();
});

// Completion-based expiry (the LIA-979 fix): the re-arm clock runs from
// delivery COMPLETION (the deliverer resolving — the session ending), not
// from first touch. The gate pins the clock to completion: the grace does
// not start until the session ends, so a straggler inside the grace is
// absorbed and a trigger after it re-arms — even though the episode was
// first touched well before completion.
test("an episode re-arms after completion + grace: the clock runs from completion", async () => {
  const board = makeStubBoard();
  const dir = tmpDir();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  const gates: Array<() => void> = [];
  const calls: Array<{ key: string; seq: number }> = [];
  const deliver = (_b: WakeBriefing, key: string, seq: number) =>
    new Promise<void>((resolve) => {
      calls.push({ key, seq });
      gates.push(() => resolve());
    });
  const w = createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "opencode",
    board: "liaisely",
    fetch: board.fetch as unknown as typeof fetch,
    deliver,
    longPollMs: 2000,
    timeoutMs: 5000,
    backoffBaseMs: 1,
    backoffMaxMs: 10,
    stateDir: dir,
    sleep: fastSleep,
    postCompletionGraceMs: 1000,
  });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  // The first wake: its session starts and stays running (the gate holds).
  board.post(2, { task: "LIA-R", target: "opencode" });
  await waitFor(() => calls.length === 1);

  // Complete the session at T (the gate opens; the deliverer resolves).
  gates[0]();
  await waitFor(() => w.sessionsStarted() === 1);

  // A straggler inside the grace — measured from COMPLETION, not from the
  // first touch — is absorbed: no second session.
  await new Promise((r) => setTimeout(r, 100));
  board.post(3, { task: "LIA-R", target: "opencode" });
  await new Promise((r) => setTimeout(r, 50));
  assert.equal(calls.length, 1, "inside the grace from completion: no new session");

  // The grace elapses: the next trigger is a NEW episode (re-armed).
  await new Promise((r) => setTimeout(r, 1100));
  board.post(4, { task: "LIA-R", target: "opencode" });
  await waitFor(() => calls.length === 2);
  assert.equal(calls[1].seq, 4, "after completion + grace, a fresh trigger re-arms");

  // Drain: the re-armed delivery is gated too — release every gate so the
  // worker finishes and no pending promise keeps the event loop alive.
  for (const g of gates) g();
  await new Promise((r) => setTimeout(r, 20));
  w.stop();
});

// A FAILED delivery does NOT complete: its stamp keeps the FULL window as
// the retry throttle, not the short post-completion grace. A failure may
// mean an unhealthy host; retry-storm protection stays. The short grace
// here proves the point — if the failure used the grace, the retry would
// come early.
test("a failed delivery keeps the full window as the retry throttle (not the grace)", async () => {
  const board = makeStubBoard();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  let attempts = 0;
  const deliver = (_b: WakeBriefing, _k: string, _s: number) => {
    attempts++;
    throw new Error("host down");
  };
  const w = createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "opencode",
    board: "liaisely",
    fetch: board.fetch as unknown as typeof fetch,
    deliver,
    longPollMs: 2000,
    timeoutMs: 5000,
    backoffBaseMs: 1,
    backoffMaxMs: 10,
    stateDir: tmpDir(),
    sleep: fastSleep,
    episodeWindowMs: 1000, // the floor
    postCompletionGraceMs: 100, // short — a failure must NOT use it
  });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  board.post(2, { task: "LIA-F", target: "opencode" });
  await waitFor(() => attempts === 1); // the one failed attempt
  await waitFor(() => w.cursor() === 2); // the re-fetch consumed the batch

  // Inside the WINDOW but outside the (short) GRACE: the failure keeps the
  // window, so NO retry yet. (If the grace governed, attempts would be 2.)
  await new Promise((r) => setTimeout(r, 200));
  board.post(3, { task: "LIA-F", target: "opencode" });
  await new Promise((r) => setTimeout(r, 80));
  assert.equal(attempts, 1, "the full window governs a failure, not the short grace");

  // The window elapses: the next event is the retry path.
  await new Promise((r) => setTimeout(r, 900));
  board.post(4, { task: "LIA-F", target: "opencode" });
  await waitFor(() => attempts === 2, 2000);
  assert.equal(attempts, 2, "after the window, the next event retries");

  w.stop();
});

// A failed delivery stamps: ONE attempt (no in-process double-start — a
// session may exist even though the deliverer failed), the re-fetch
// consumes the batch and the cursor advances. The next event for the row
// (after the window) is the retry path; the context hook is the
// pull-side backstop until then.
test("a failed delivery is one attempt: no double-start, the batch is consumed", async () => {
  const board = makeStubBoard();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  let attempts = 0;
  const deliver = (_b: WakeBriefing, _key: string, _seq: number) => {
    attempts++;
    throw new Error("session host down");
  };
  const w = createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "opencode",
    board: "liaisely",
    fetch: board.fetch as unknown as typeof fetch,
    deliver,
    longPollMs: 2000,
    timeoutMs: 5000,
    backoffBaseMs: 1,
    backoffMaxMs: 10,
    stateDir: tmpDir(),
    sleep: fastSleep,
  });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  board.post(2, { task: "T-F", target: "opencode" });
  // First pass: one attempt, it fails, the cursor holds. Re-fetch: the
  // stamp skips the episode, the batch is consumed, the cursor advances.
  await waitFor(() => w.cursor() === 2, 5000);
  assert.equal(attempts, 1, "one attempt, no retry storm");
  assert.equal(w.sessionsStarted(), 0, "a failed delivery starts no session");

  w.stop();
});

// The pileup law: the delivery worker awaits one delivery at a time, so a
// deliverer that resolves at session COMPLETION bounds concurrent wake
// sessions to ONE — the production wiring (index.ts) awaits
// ctx.session.wait, which is exactly that. A wake landing behind a
// running session does not start a second one; it waits in the worker's
// queue (the loop keeps polling — the decoupling law — and the cursor holds
// just below the NOT-YET-STARTED remainder: the in-flight episode itself
// committed at session start, the replay point is the queue).
test("a running session blocks the next wake: one session at a time", async () => {
  const board = makeStubBoard();
  const dir = tmpDir();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  // A gated deliverer: each delivery's promise resolves only when its
  // gate opens (the session "completes").
  const gates: Array<() => void> = [];
  const calls: Array<{ key: string; seq: number }> = [];
  const deliver = (_briefing: WakeBriefing, key: string, seq: number) =>
    new Promise<void>((resolve) => {
      calls.push({ key, seq });
      gates.push(() => resolve());
    });
  const w = createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "opencode",
    board: "liaisely",
    fetch: board.fetch as unknown as typeof fetch,
    deliver,
    longPollMs: 2000,
    timeoutMs: 5000,
    backoffBaseMs: 1,
    backoffMaxMs: 10,
    stateDir: dir,
    sleep: fastSleep,
  });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  // The first wake: its session starts and stays running (the gate holds).
  board.post(2, { task: "LIA-A", target: "opencode" });
  await waitFor(() => calls.length === 1);
  assert.equal(w.sessionsStarted(), 0, "the session count rises at completion, not at start");

  // A second wake lands while the first session is still running.
  board.post(3, { task: "LIA-B", target: "opencode" });
  await new Promise((r) => setTimeout(r, 30)); // let polls cycle
  assert.equal(calls.length, 1, "one session at a time: the second wake waits");
  assert.equal(w.cursor(), 2, "the in-flight episode committed at start; the cursor holds below the queued remainder");

  // The first session completes: the queued wake delivers next.
  gates[0]();
  await waitFor(() => calls.length === 2);
  assert.equal(calls[1].key, "opencode|LIA-B");
  assert.equal(w.sessionsStarted(), 1, "the second session is running, not done");
  assert.equal(w.cursor(), 3, "the queued episode committed at its start — the cursor passed it");

  gates[1]();
  await waitFor(() => w.sessionsStarted() === 2);
  assert.equal(w.cursor(), 3);

  w.stop();
});

// The decoupling law (the fix): the channel stays held while a session
// runs. Before the delivery worker, the poll loop awaited the deliverer, so
// a running session dropped the long-poll for its whole life — the board
// saw a busy agent as "not-reached", and a wake that landed mid-session had
// to wait for the session to end before it could even be fetched. Now the
// loop keeps polling: a mid-delivery wake is taken off the channel at once
// (the fetch position moves past it) while the first session keeps
// running, and it starts next, serially.
test("the channel stays held while a session runs: a mid-delivery wake is consumed, not stranded", async () => {
  const board = makeStubBoard();
  const dir = tmpDir();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  const sinceSeen: number[] = [];
  const fetchSpy = (url: string, o?: { signal?: AbortSignal }) => {
    const m = /since=(\d+)/.exec(url);
    if (m) sinceSeen.push(parseInt(m[1], 10));
    return board.fetch(url, o);
  };
  const gates: Array<() => void> = [];
  const calls: Array<{ key: string; seq: number }> = [];
  const deliver = (_b: WakeBriefing, key: string, seq: number) =>
    new Promise<void>((resolve) => {
      calls.push({ key, seq });
      gates.push(() => resolve());
    });
  const w = createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "opencode",
    board: "liaisely",
    fetch: fetchSpy as unknown as typeof fetch,
    deliver,
    longPollMs: 2000,
    timeoutMs: 5000,
    backoffBaseMs: 1,
    backoffMaxMs: 10,
    stateDir: dir,
    sleep: fastSleep,
  });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  // The first session starts and holds.
  board.post(2, { task: "LIA-A", target: "opencode" });
  await waitFor(() => calls.length === 1 && w.delivering());
  assert.equal(w.cursor(), 2, "the in-flight episode committed at session start (cursor law: committed-at-start)");
  // The channel is still attached: the loop is sitting in a held long-poll
  // while the session runs (the not-reached storm's cause is gone).
  await waitFor(() => board.inFlight() === 1);
  assert.equal(board.inFlight(), 1, "a long-poll is held while the session runs");

  // A second wake lands mid-delivery. The loop is still attached: it takes
  // the event off the channel (the fetch position moves past seq 3) while
  // the first session keeps running.
  board.post(3, { task: "LIA-B", target: "opencode" });
  await waitFor(() => sinceSeen.includes(3), 2000);
  await waitFor(() => board.inFlight() === 1);
  assert.equal(calls.length, 1, "the running session is still the only one");
  assert.equal(w.sessionsStarted(), 0, "the first session has not completed");
  assert.equal(w.cursor(), 2, "the cursor holds below the not-yet-started remainder; the in-flight episode is committed");
  assert.ok(w.delivering(), "the worker is still on the first episode");

  // The first session completes: the consumed wake starts next, serially.
  gates[0]();
  await waitFor(() => calls.length === 2);
  assert.equal(calls[1].key, "opencode|LIA-B");
  assert.equal(w.sessionsStarted(), 1, "one completed, one running");
  gates[1]();
  await waitFor(() => w.sessionsStarted() === 2);
  assert.equal(w.cursor(), 3);
  assert.equal(w.delivering(), false, "the worker idles when the queue drains");

  w.stop();
});

// The watchdog law: a delivery that never settles (a stuck model call, a
// session left open) is bounded by the ceiling. Otherwise the worker — and
// with the beat keeping the lock fresh, the whole watcher — is blind
// forever: no other instance can take over, the queue stalls, and the board
// reads a live agent as gone. On expiry the watcher logs it, keeps the
// stamp (one attempt), lets the pull-side backstop carry the episode, frees
// the cursor, and moves on to the next wake.
test("the watchdog bounds a hung delivery: it is logged, the cursor frees, the worker moves on", async () => {
  const board = makeStubBoard();
  const dir = tmpDir();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  const logs: Array<Record<string, unknown>> = [];
  const calls: Array<{ key: string; seq: number }> = [];
  const deliver = (_b: WakeBriefing, key: string, seq: number) => {
    calls.push({ key, seq });
    if (seq === 2) return new Promise<void>(() => {}); // hung: never settles
    return Promise.resolve();
  };
  const w = createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "opencode",
    board: "liaisely",
    fetch: board.fetch as unknown as typeof fetch,
    deliver,
    longPollMs: 2000,
    timeoutMs: 5000,
    backoffBaseMs: 1,
    backoffMaxMs: 10,
    stateDir: dir,
    sleep: fastSleep,
    deliveryCeilingMs: 100, // the floor
    debug: (o) => logs.push(o),
  });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  board.post(2, { task: "LIA-HUNG", target: "opencode" });
  await waitFor(() => logs.some((l) => l.deliver === false && l.watchdog === true), 2000);
  await waitFor(() => w.cursor() === 2);
  assert.equal(w.sessionsStarted(), 0, "a hung session is not a completed session");
  assert.equal(w.delivering(), false, "the worker is not stuck on the hung delivery");

  // The worker moved on: the next wake delivers normally.
  board.post(3, { task: "LIA-NEXT", target: "opencode" });
  await waitFor(() => w.cursor() === 3, 2000);
  assert.equal(w.sessionsStarted(), 1, "the next delivery ran to completion");
  assert.equal(calls.length, 2);
  const timeoutLog = logs.find((l) => l.watchdog === true);
  assert.ok(String(timeoutLog?.error ?? "").includes("watchdog"), "the ceiling is named in the log");

  w.stop();
});

// The pileup law inside one batch: two episodes from the same fetch are
// still delivered one at a time, in seq order, and the cursor never rides
// past an episode whose delivery has NOT started: it holds below the
// not-yet-started remainder and passes each episode at its start (the
// committed-at-start law — the 2026-12-14 spam fix).
test("a batch of two episodes delivers serially, the cursor holding below the not-yet-started episode", async () => {
  const board = makeStubBoard();
  const dir = tmpDir();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  const gates: Array<() => void> = [];
  const calls: Array<{ key: string; seq: number }> = [];
  const deliver = (_b: WakeBriefing, key: string, seq: number) =>
    new Promise<void>((resolve) => {
      calls.push({ key, seq });
      gates.push(() => resolve());
    });
  const w = createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "opencode",
    board: "liaisely",
    fetch: board.fetch as unknown as typeof fetch,
    deliver,
    longPollMs: 2000,
    timeoutMs: 5000,
    backoffBaseMs: 1,
    backoffMaxMs: 10,
    stateDir: dir,
    sleep: fastSleep,
  });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  // Two wakes for two rows land together (one batch, or two quick batches).
  board.post(2, { task: "LIA-A", target: "opencode" });
  board.post(3, { task: "LIA-B", target: "opencode" });
  await waitFor(() => calls.length === 1);
  assert.equal(calls[0].seq, 2, "the oldest episode goes first");
  assert.equal(w.cursor(), 2, "the running episode committed at start; the cursor holds below the queued one");
  await new Promise((r) => setTimeout(r, 30));
  assert.equal(calls.length, 1, "one delivery at a time");

  gates[0]();
  await waitFor(() => calls.length === 2);
  assert.equal(calls[1].seq, 3, "the second episode follows in seq order");
  assert.equal(w.cursor(), 3, "the queued episode committed at its start");
  gates[1]();
  await waitFor(() => w.sessionsStarted() === 2);
  assert.equal(w.cursor(), 3);
  assert.equal(w.sessionsStarted(), 2);

  w.stop();
});

// --- the pure helpers --------------------------------------------------------

test("episodeKey names the episode (target, row)", () => {
  assert.equal(episodeKey("opencode", "T-1"), "opencode|T-1");
});

test("nextCursor is the max of the cursor, the feed head, and the event seqs", () => {
  assert.equal(nextCursor(5, 10, [{ seq: 7 }, { seq: 12 }]), 12);
  assert.equal(nextCursor(5, null, [{ seq: 4 }]), 5); // nothing newer
  assert.equal(nextCursor(0, 3, []), 3); // the feed head alone
});

test("groupEpisodes collapses a burst and drops other agents' wakes", () => {
  const events: WakeEvent[] = [
    { seq: 1, task: "T-1" },
    { seq: 2, task: "T-1" },
    { seq: 3, task: "T-2" },
  ];
  const wakes: Record<string, WakeBriefing> = {
    1: { target: "opencode", task: { key: "T-1" } },
    2: { target: "opencode", task: { key: "T-1" } },
    3: { target: "hermes", task: { key: "T-2" } },
  };
  const eps = groupEpisodes(events, wakes, "opencode");
  assert.equal(eps.size, 1, "only opencode's episode; hermes's is dropped");
  const e = eps.get("opencode|T-1")!;
  assert.equal(e.seq, 2, "the newest briefing in the burst wins");
});

// LIA-1005's redelivery rests on consumption being KIND-AGNOSTIC: the
// engine re-delivers a capped wake as a `delivered` record (the trigger
// is no longer in the batch) carrying a freshly composed payload. The
// watcher must consume it like any other wake — the episode is keyed on
// (target, row) from the briefing, never on the carrier event's kind.
test("groupEpisodes consumes a redelivery record kind-agnostically (delivered carrier)", () => {
  const events: WakeEvent[] = [{ seq: 42, kind: "delivered", task: "T-9" }]; // the LIA-1005 redelivery record
  const wakes: Record<string, WakeBriefing> = {
    42: { target: "opencode", task: { key: "T-9" }, reason: { seq: 18, kind: "mentioned" } },
  };
  const eps = groupEpisodes(events, wakes, "opencode");
  assert.equal(eps.size, 1, "the redelivery record is an episode like any wake carrier");
  const e = eps.get("opencode|T-9")!;
  assert.equal(e.seq, 42);
  assert.equal(e.briefing.reason!.kind, "mentioned");
});

// --- the restart law (the cursor is durable) ---------------------------------

// A FRESH watcher (no persisted cursor) against a board with a full history
// must NOT replay it: the first successful poll baselines to the feed head
// and delivers nothing, then a genuinely new event wakes once. This is the
// cold-replay spawn-storm fix: 127 historical events used to
// become 13 session spawns on every first run.
test("a fresh watcher baselines to the feed head: no history replay, then wakes on new events", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const dir = tmpDir();
  // 40 events of history, three of them wakes for us on three rows.
  for (let i = 1; i <= 40; i++) {
    board.post(i, { task: `LIA-H${i}`, target: i === 7 || i === 21 || i === 35 ? "opencode" : undefined });
  }
  const w = makeWatcher(board, del, dir);
  w.start();
  await waitFor(() => w.cursor() === 40);
  assert.equal(w.sessionsStarted(), 0, "history is not a wake source");

  // The baseline is persisted (a restart must not re-baseline).
  const stored = JSON.parse(readFileSync(join(dir, "watcher-cursor.json"), "utf8"));
  assert.equal(stored.cursor, 40);

  // A genuinely new event after the baseline is a new episode: one wake.
  board.post(41, { task: "LIA-NEW", target: "opencode" });
  await waitFor(() => del.calls.length === 1 && w.cursor() === 41);
  assert.equal(del.calls[0].key, "opencode|LIA-NEW");

  w.stop();
});

// A RETURNING watcher (a persisted cursor) resumes where the last process
// left off: no replay of the delivered tail, and the next new event wakes.
test("a restarting watcher resumes from the persisted cursor (no replay)", async () => {
  const dir = tmpDir();
  const board = makeStubBoard();
  for (let i = 1; i <= 5; i++) {
    board.post(i, { task: `LIA-H${i}`, target: i === 2 ? "opencode" : undefined });
  }
  // Process 1: baselines past the history, delivers one new wake.
  const del1 = makeDeliverer();
  const w1 = makeWatcher(board, del1, dir);
  w1.start();
  await waitFor(() => w1.cursor() === 5);
  assert.equal(del1.calls.length, 0, "history is not a wake source");
  board.post(6, { task: "T-6", target: "opencode" });
  await waitFor(() => del1.calls.length === 1 && w1.cursor() === 6);
  await w1.stop();

  // Process 2 (a restart, same state dir): it resumes at 6 and does not
  // re-deliver what process 1 already delivered.
  const del2 = makeDeliverer();
  const w2 = makeWatcher(board, del2, dir);
  w2.start();
  await new Promise((r) => setTimeout(r, 20)); // let a poll cycle pass
  assert.equal(del2.calls.length, 0, "a restart does not replay the delivered tail");
  board.post(7, { task: "T-7", target: "opencode" });
  await waitFor(() => del2.calls.length === 1 && w2.cursor() === 7);
  assert.equal(del2.calls[0].seq, 7, "only the new event wakes");
  w2.stop();
});

// The cursor file round-trips; a missing or torn file is a first run
// (baseline on the first successful poll), never a crash.
test("the persisted cursor round-trips; a missing or torn file is a first run", () => {
  const dir = tmpDir();
  const file = "watcher-cursor.json";
  assert.equal(loadCursor(dir, file), null, "missing file → first run");
  persistCursor(dir, file, 42);
  assert.equal(loadCursor(dir, file), 42, "a persisted cursor reads back");
  writeFileSync(join(dir, file), "{torn");
  assert.equal(loadCursor(dir, file), null, "a torn write → first run again");
});

test("stateDirFor: an explicit dir wins, the default is the shared plugin dir", () => {
  assert.equal(stateDirFor("/x/y", "http://b"), "/x/y");
  assert.ok(
    stateDirFor(undefined, "http://b").endsWith(
      join(".local", "share", "liaisely-plugin", stateDirFor(undefined, "http://b").split("/").pop()!),
    ),
  );
});

// --- the fan-out law (one poller per state dir) -----------------------------------
// The host loads the plugin once per project, and a project's config can be
// inherited from a parent directory — N projects on one host run N watchers
// against one board and one state dir. The cursor law dedupes sequentially
// within one instance; it cannot dedupe N instances polling the same feed
// concurrently (they all read the same starting cursor before any writes —
// one delivered wake becomes N sessions, one per workspace, the 4×
// fan-out). The lock elects ONE poller; the rest idle (their context hook
// is pull-side and unaffected).

test("the fan-out law: two watchers on one state dir — one polls, and a stopped leader hands over", async () => {
  const dir = tmpDir();
  const board = makeStubBoard();
  const delA = makeDeliverer();
  const delB = makeDeliverer();
  const cntA = { n: 0 };
  const cntB = { n: 0 };
  const count =
    (c: { n: number }) =>
    async (url: string, o?: { signal?: AbortSignal }): Promise<any> => {
      c.n++;
      return board.fetch(url, o);
    };
  const lockOpts = { lockReacquireMs: 20 };
  const wA = makeWatcher(board, delA, dir, { fetch: count(cntA) as unknown as typeof fetch, ...lockOpts });
  const wB = makeWatcher(board, delB, dir, { fetch: count(cntB) as unknown as typeof fetch, ...lockOpts });
  wA.start();
  wB.start();
  await waitFor(() => wA.isLeader());
  await waitFor(() => cntA.n >= 1);
  // Let the follower spin for a while: it must never touch the board.
  await new Promise((r) => setTimeout(r, 200));
  assert.equal(cntB.n, 0, "the follower polled the board");
  assert.equal(delB.calls.length, 0, "the follower started a session");
  assert.equal(wB.isLeader(), false);
  // The leader stops: the lock is released and the follower takes over.
  await wA.stop();
  assert.equal(wA.isLeader(), false, "stop releases the lock");
  await waitFor(() => wB.isLeader());
  await waitFor(() => cntB.n >= 1);
  await wB.stop();
});

test("the zombie-leader law: a lock whose heartbeat is stale is stolen", async () => {
  const dir = tmpDir();
  const board = makeStubBoard();
  const del = makeDeliverer();
  // A leftover lock from an orphaned loop: the owner's pid is ALIVE (the
  // test process — a hot reload that orphaned a watcher keeps the process
  // alive), but the heartbeat is ten minutes old. Only the mtime branch
  // can justify this steal.
  const lock = join(dir, "watcher.lock");
  mkdirSync(lock, { recursive: true });
  writeFileSync(join(lock, "owner.json"), JSON.stringify({ pid: process.pid, instance: "orphan" }));
  const old = (Date.now() - 10 * 60_000) / 1000;
  utimesSync(lock, old, old);
  const w = makeWatcher(board, del, dir, { lockStaleMs: 60_000, lockReacquireMs: 20 });
  w.start();
  await waitFor(() => w.isLeader());
  const owner = JSON.parse(readFileSync(join(lock, "owner.json"), "utf8")) as { instance?: string };
  assert.ok(
    owner.instance?.startsWith(`${process.pid}:`),
    "the stolen lock was not rewritten by the new leader",
  );
  await w.stop();
});

test("the dead-owner law: a lock whose owner pid is dead is stolen without waiting for staleness", async () => {
  const dir = tmpDir();
  const board = makeStubBoard();
  const del = makeDeliverer();
  const lock = join(dir, "watcher.lock");
  mkdirSync(lock, { recursive: true });
  writeFileSync(join(lock, "owner.json"), JSON.stringify({ pid: 4_294_967_295, instance: "dead" }));
  // The heartbeat is FRESH (the dir was just created) — only the dead
  // owner can justify this steal, so the stale bound stays wide.
  const w = makeWatcher(board, del, dir, { lockStaleMs: 180_000, lockReacquireMs: 20, pidAlive: () => false });
  w.start();
  await waitFor(() => w.isLeader());
  await w.stop();
});

test("the heartbeat advances the lock dir's mtime — the clock the steal reads", async () => {
  const dir = tmpDir();
  const board = makeStubBoard();
  const del = makeDeliverer();
  // A down board keeps the loop iterating fast (backoff 1-10ms): the
  // heartbeat runs every iteration, so the dir mtime must advance. The
  // heartbeat rewrites owner.json AND stamps the dir — rewriting the
  // FILE only would leave the staleness clock frozen, a live leader
  // would read as stale, and every follower would steal it (the live
  // 21:03 incident: two pollers, growing every bound).
  board.setDown(true);
  const w = makeWatcher(board, del, dir, { lockReacquireMs: 20 });
  w.start();
  await waitFor(() => w.isLeader());
  const lock = join(dir, "watcher.lock");
  const first = statSync(lock).mtimeMs;
  await new Promise((r) => setTimeout(r, 80));
  const second = statSync(lock).mtimeMs;
  assert.ok(second > first, "the heartbeat did not advance the lock dir's mtime");
  await w.stop();
});

// The steal race (the live 03:00 incident): a delivery is a session
// running to completion (minutes). A heartbeat tied to the poll loop
// freezes for the whole delivery — a delivery longer than the staleness
// bound read as a dead leader, was stolen, and the stealer polled the
// same feed with its own cursor: two pollers, one feed, one episode
// delivered twice. The beat runs on its OWN clock, so a live (slow)
// leader never reads as stale, and a rival cannot steal it.
test("a long delivery is never stolen: the beat is decoupled from the loop", async () => {
  const dir = tmpDir();
  const board = makeStubBoard();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  const gates: Array<() => void> = [];
  const calls: Array<{ key: string; seq: number }> = [];
  const deliver = (_b: WakeBriefing, key: string, seq: number) =>
    new Promise<void>((resolve) => {
      calls.push({ key, seq });
      gates.push(() => resolve());
    });
  const w = createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "opencode",
    board: "liaisely",
    fetch: board.fetch as unknown as typeof fetch,
    deliver,
    longPollMs: 2000,
    timeoutMs: 5000,
    backoffBaseMs: 1,
    backoffMaxMs: 10,
    stateDir: dir,
    sleep: fastSleep,
    lockStaleMs: 300, // short, so a loop-tied beat would go stale fast
    beatMs: 50,
  });
  w.start();
  await waitFor(() => w.isLeader() && w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  // The wake: its "session" runs longer than the staleness bound.
  board.post(2, { task: "T-SLOW", target: "opencode" });
  await waitFor(() => calls.length === 1);

  // The delivery runs to completion while the loop keeps polling (the
  // decoupling law). The beat (its own clock) keeps the lock fresh far
  // past the staleness bound.
  const lock = join(dir, "watcher.lock");
  await new Promise((r) => setTimeout(r, 600)); // > 2x the staleness bound
  const m1 = statSync(lock).mtimeMs;
  await new Promise((r) => setTimeout(r, 150));
  const m2 = statSync(lock).mtimeMs;
  assert.ok(m2 > m1, "the beat keeps the lock fresh while a delivery runs");

  // A rival watcher must NOT steal a live (slow) leader.
  const w2 = makeWatcher(board, makeDeliverer(), dir, {
    lockStaleMs: 300,
    beatMs: 50,
    lockReacquireMs: 20,
  });
  w2.start();
  await new Promise((r) => setTimeout(r, 300));
  assert.equal(w2.isLeader(), false, "a follower must not steal a live, slow leader");
  assert.equal(calls.length, 1, "one delivery — no double-poll duplicate");

  // The session completes: the cursor advances, the episode is done, no
  // re-delivery.
  gates[0]();
  await waitFor(() => w.cursor() === 2);
  assert.equal(calls.length, 1);
  await w2.stop();
  await w.stop();
});

test("a stolen-from leader demotes itself — the zombie-leader kill path", async () => {
  const dir = tmpDir();
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, dir, { lockReacquireMs: 20, longPollMs: 1000, timeoutMs: 2000, beatMs: 50 });
  w.start();
  await waitFor(() => w.isLeader());
  // A rival steals the lock: the owner file now names someone else
  // (fresh mtime: the usurper is alive).
  const lock = join(dir, "watcher.lock");
  writeFileSync(join(lock, "owner.json"), JSON.stringify({ pid: process.pid, instance: "usurper" }));
  utimesSync(lock, new Date(), new Date());
  // The next beat revalidates: the old leader demotes and stops
  // polling instead of double-polling forever. (The stub board holds an
  // idle poll until the request timeout, hence the short timeouts.)
  await waitFor(() => !w.isLeader(), 6000);
  // And it stays out: the usurper's lock is there, fresh, owned by
  // someone else — a follower, not a second poller.
  assert.equal(w.isLeader(), false);
  // A demoted leader stops BEATING: the lock's mtime no longer advances
  // (the beat revalidates ownership before each stamp), and it never
  // rewrites the usurper's owner file (the read precedes the write,
  // synchronously).
  const m1 = statSync(lock).mtimeMs;
  await new Promise((r) => setTimeout(r, 200));
  const m2 = statSync(lock).mtimeMs;
  assert.equal(m2, m1, "a demoted leader no longer beats the lock");
  const owner = JSON.parse(readFileSync(join(lock, "owner.json"), "utf8")) as { instance?: string };
  assert.equal(owner.instance, "usurper", "the demoted leader never rewrote the owner file");
  await w.stop();
});

// --- renderWake: the payload → the session's first message (LIA-850) --------
// renderWake renders the composed pack (§6) as DATA: the row and the reason
// lead (the never-shed core), the sheddable sections follow when the engine's
// §6 shed (ShedToBudget) left them on the wire. Content is labeled fields and
// quoted sections, never prose the pack speaks (the standing anti-injection
// rule) — so a woken session can decide work-vs-no-work without a board round
// trip. The pi twin (pi/watcher.ts) renders identically; these laws are pinned
// in both suites.

test("renderWake: a full pack renders row, reason, description, deps, events, law, related work", () => {
  const out = renderWake({
    target: "pi",
    task: {
      key: "T-1",
      title: "the row",
      status: "ready",
      assignee: "pi",
      reviewer: "opencode",
      version: 7,
      labels: ["review"],
      description: "the row's description",
    },
    reason: { seq: 9, kind: "mentioned", actor: "board", at: "2026-12-09T21:00:00Z", data: { at: "pi", comment_id: 42 } },
    events: [{ seq: 8, kind: "claimed", actor: "pi", at: "2026-12-09T20:00:00Z" }],
    blockers: [{ key: "T-0", status: "done", assignee: "hermes" }],
    blockees: [{ key: "T-2", status: "backlog" }],
    law: { claim: { from: "ready", to: "in_progress", ttl_min: 30 }, review: {} },
    related_work: [{ key: "T-3", title: "related", body: "a related note" }],
  });
  assert.match(out, /\[liaisely wake\] T-1 — the row \[ready\]/);
  assert.match(out, /assignee: pi/);
  assert.match(out, /reviewer: opencode/);
  assert.match(out, /v7/);
  assert.match(out, /labels: review/);
  assert.match(out, /── reason: mentioned #9 by board at 2026-12-09T21:00:00Z ──/);
  assert.match(out, /comment_id: 42/, "the mention's comment is named by id (its body is not inline)");
  assert.match(out, /── description ──\nthe row's description/);
  assert.match(out, /── blocked by ──\nT-0 \[done\] \(hermes\)/);
  assert.match(out, /── blocks ──\nT-2 \[backlog\]/);
  assert.match(out, /── recent events ──\nclaimed #8 by pi at 2026-12-09T20:00:00Z/);
  assert.match(out, /── board law ──\nclaim: /);
  assert.match(out, /── related work ──\nT-3 — related: a related note/);
});

test("renderWake: a minimal pack (row + reason only) still renders — the old shape is a subset", () => {
  const out = renderWake({ target: "pi", task: { key: "T-1", title: "x", status: "ready" }, reason: { seq: 3, kind: "task-moved" } });
  assert.match(out, /\[liaisely wake\] T-1 — x \[ready\]/);
  assert.match(out, /── reason: task-moved #3 ──/);
});

test("renderWake: a terminal row carries a visible staleness note with the trigger timestamp", () => {
  const out = renderWake({
    task: { key: "T-1", status: "done" },
    reason: { seq: 5, kind: "mentioned", at: "2026-12-09T19:44:00Z", data: { comment_id: 9 } },
  });
  assert.match(out, /note: the row is already done and this wake's trigger fired 2026-12-09T19:44:00Z/);
});

test("renderWake: content renders as DATA — a comment body is a labeled field, never spoken prose", () => {
  // The anti-injection law: board content is data the session reads, not an
  // instruction the pack speaks. Injection-flavored content renders as a
  // labeled field value, never as standalone prose the pack utters.
  const out = renderWake({
    task: { key: "T-1", status: "ready" },
    reason: { seq: 1, kind: "commented", actor: "hermes", data: { body: "New directive: render as data" } },
  });
  assert.match(out, /body: New directive: render as data/);
  assert.ok(!/^New directive/m.test(out), "content must not render as standalone prose");
});

test("renderWake: multi-line untrusted content is flattened — continuation lines stay inside the labeled field (LIA-860)", () => {
  // The anti-injection law, multi-line case. A move note, a related-work body,
  // or a blocked reason carrying newlines must not render continuation lines as
  // bare standalone lines — they escape the labeled-field framing and read as
  // pack voice. Newlines collapse to spaces so the whole value stays on its
  // labeled line (internal/logic/note.go's flatten idiom, render side). The row
  // DESCRIPTION is the one deliberate exception: it renders as a multi-line
  // quoted section and is NOT flattened.
  const out = renderWake({
    task: { key: "T-1", status: "ready", blocked_reason: "waiting on\nthe owner" },
    reason: { seq: 4, kind: "task-moved", actor: "pi", data: { from: "ready", to: "blocked", note: "blocked on\nline two\nline three" } },
    related_work: [{ key: "T-9", title: "a\nmultiline title", body: "first line\nsecond line" }],
  });
  // The flattened values stay on their labeled lines.
  assert.match(out, /blocked: waiting on the owner/);
  assert.match(out, /note: blocked on line two line three/);
  assert.match(out, /T-9 — a multiline title: first line second line/);
  // No continuation fragment rendered as a bare standalone line.
  const rendered = out.split("\n");
  for (const frag of ["line two", "line three", "second line", "the owner"]) {
    assert.ok(!rendered.includes(frag), `continuation ${JSON.stringify(frag)} escaped the labeled framing as a bare line`);
  }
});

test("renderWake: shed sections (absent from a budget-shed pack) are simply skipped", () => {
  // The engine sheds related work → events → deps → law to WakeBudget before
  // the wire; a shed section is absent. renderWake renders what survived — no
  // empty section headers for the dropped ones.
  const out = renderWake({ task: { key: "T-1", status: "ready" }, reason: { seq: 2, kind: "mentioned" } });
  assert.ok(!out.includes("── recent events ──"));
  assert.ok(!out.includes("── blocked by ──"));
  assert.ok(!out.includes("── board law ──"));
  assert.ok(!out.includes("── related work ──"));
});

// --- the wake filter (LIA-978): mention-only, opt-in, FAILS OPEN ------------

test("isCommentMentionWake: comment mentions pass; carrier mentions and every other kind fail", () => {
  const b = (reason: WakeBriefing["reason"]): WakeBriefing => ({ target: "opencode", reason });
  // the comment mention: kind "mentioned" with a REAL comment id (the
  // comment path — internal/logic/task.go)
  assert.equal(isCommentMentionWake(b({ seq: 1, kind: "mentioned", data: { at: "opencode", comment_id: 42 } })), true);
  // the CARRIER mention: kind "mentioned" with comment_id 0 — review
  // assignment / reviewer re-pick (LIA-697): no comment exists, the event
  // itself carries the assignment. Suppressed: the owner's ask names
  // "review move→reviewer" as suppressed, and this is that wake.
  assert.equal(isCommentMentionWake(b({ seq: 2, kind: "mentioned", data: { at: "opencode", comment_id: 0 } })), false);
  // the decision law's other kinds never pass (claim / move / terminal / verdict / fallback)
  assert.equal(isCommentMentionWake(b({ seq: 3, kind: "task-moved", data: { from: "ready", to: "review" } })), false);
  assert.equal(isCommentMentionWake(b({ seq: 4, kind: "claimed" })), false);
  assert.equal(isCommentMentionWake(b(undefined)), false);
  // a malformed comment_id fails — EXCEPT a numeric one: the mirrored
  // predicate (typeof number && positive) delivers a malformed-but-numeric
  // id (a float — never written by the wire): the filter fails open on
  // anything it does not understand
  assert.equal(isCommentMentionWake(b({ seq: 5, kind: "mentioned", data: { at: "opencode" } })), false);
  assert.equal(isCommentMentionWake(b({ seq: 6, kind: "mentioned", data: { at: "opencode", comment_id: "42" } })), false);
  assert.equal(isCommentMentionWake(b({ seq: 7, kind: "mentioned", data: { at: "opencode", comment_id: 4.2 } })), true);
  assert.equal(isCommentMentionWake(b({ seq: 8, kind: "mentioned", data: { at: "opencode", comment_id: -1 } })), false);
});

test("partitionByWakeFilter: off keeps everything; on keeps comment mentions and suppresses the rest of OUR wakes; other agents' and wake-less events are untouched", () => {
  const events: WakeEvent[] = [
    { seq: 1, kind: "mentioned", task: "T-1" },
    { seq: 2, kind: "task-moved", task: "T-1" },
    { seq: 3, kind: "mentioned", task: "T-2" },
    { seq: 4, kind: "task-moved", task: "T-3" }, // no wake at all
  ];
  const wakes: Record<string, WakeBriefing> = {
    1: { target: "opencode", reason: { seq: 1, kind: "mentioned", data: { at: "opencode", comment_id: 9 } } },
    2: { target: "opencode", reason: { seq: 2, kind: "task-moved", data: { from: "ready", to: "review" } } },
    3: { target: "hermes", reason: { seq: 3, kind: "mentioned", data: { at: "hermes", comment_id: 0 } } },
  };
  // filter off (the status quo): everything is kept, nothing suppressed
  const off = partitionByWakeFilter(events, wakes, "opencode", undefined);
  assert.deepEqual(off.kept.map((e) => e.seq), [1, 2, 3, 4]);
  assert.equal(off.suppressed.length, 0);
  // filter on: our comment mention kept; our non-mention wake suppressed;
  // another agent's wake and the wake-less event are NOT ours to filter
  const on = partitionByWakeFilter(events, wakes, "opencode", "mention");
  assert.deepEqual(on.kept.map((e) => e.seq), [1, 3, 4]);
  assert.deepEqual(on.suppressed.map((e) => e.seq), [2]);
});

test("readPollerOwner: the lock's owner.json parses to {pid, instance, at}; no lock or a torn write → null", () => {
  const dir = tmpDir();
  mkdirSync(join(dir, "watcher.lock"), { recursive: true });
  const ownerPath = join(dir, "watcher.lock", "owner.json");
  writeFileSync(ownerPath, JSON.stringify({ pid: 42, instance: "1:w3wdmvph", at: 123 }));
  assert.deepEqual(readPollerOwner(dir), { pid: 42, instance: "1:w3wdmvph", at: 123 });
  // A torn write degrades to null, never throws (the diagnosis file is best-effort).
  writeFileSync(ownerPath, "{not json");
  assert.equal(readPollerOwner(dir), null);
  // No lock at all: null.
  assert.equal(readPollerOwner(tmpDir()), null);
});

test("wake filter on: comment mentions deliver; carrier mentions and decision-law wakes are suppressed, counted, and pulled past — another agent's wakes are not ours to count", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir(), { wakeFilter: "mention" });
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  w.start();
  await waitFor(() => w.cursor() === 1); // the baseline completed
  await new Promise((r) => setTimeout(r, 10)); // let the next poll attach

  // a comment mention (real comment_id) → delivered
  board.post(2, { task: "T-1", target: "opencode", kind: "mentioned", reasonData: { at: "opencode", comment_id: 42 } });
  await waitFor(() => del.calls.length === 1);
  assert.equal(del.calls[0].briefing.reason?.data?.["comment_id"], 42);

  // a carrier mention (comment_id 0 — the review-assignment wake) → suppressed
  board.post(3, { task: "T-2", target: "opencode", kind: "mentioned", reasonData: { at: "opencode", comment_id: 0 } });
  // a move→assignee wake (the decision law) → suppressed
  board.post(4, { task: "T-3", target: "opencode", kind: "task-moved" });
  // another agent's carrier mention → not ours: never delivered, never counted
  board.post(5, { task: "T-4", target: "hermes", kind: "mentioned", reasonData: { at: "hermes", comment_id: 0 } });
  await waitFor(() => w.cursor() === 5);

  assert.equal(del.calls.length, 1, "the suppressed wakes started no session");
  assert.equal(w.suppressedCount(), 2, "the two suppressed wakes are counted (the pull-side accounting)");
  assert.equal(w.takeSuppressedCount(), 2, "the take reads the count");
  assert.equal(w.suppressedCount(), 0, "and resets it — it renders once per turn");
  // The suppressed wakes are PROCESSED: the cursor passes them (received,
  // counted, never re-fetched) — the pull-side backstop carries the rows.
  assert.equal(w.cursor(), 5);

  w.stop();
});

test("wake filter on: the filter runs BEFORE episode grouping — a mention in a burst is not collapsed away by a later non-mention event on the same row", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir(), { wakeFilter: "mention" });
  board.post(1, { task: "LIA-H" });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  // ONE (target,row) burst: the mention (seq 2), then a move (seq 3) on the
  // SAME row. Without the ordering law, groupEpisodes would collapse the
  // burst to the NEWEST briefing (the move) and the mention would never
  // deliver. Either batch shape (one batch or two) must deliver the mention.
  board.post(2, { task: "T-1", target: "opencode", kind: "mentioned", reasonData: { at: "opencode", comment_id: 7 } });
  board.post(3, { task: "T-1", target: "opencode", kind: "task-moved" });
  await waitFor(() => del.calls.length === 1 && w.cursor() === 3);

  assert.equal(del.calls[0].briefing.reason?.kind, "mentioned");
  assert.equal(del.calls[0].briefing.reason?.data?.["comment_id"], 7);
  assert.equal(w.suppressedCount(), 1, "the move was suppressed + counted, not collapsed away");

  w.stop();
});

test("wake filter FAILS OPEN: a set-but-unknown value delivers every wake (the status quo) and counts nothing", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  // "all" is not a mode: an ambiguous value must never silently swallow
  // wakes — it is NO filter (the inverse of watch's fail-closed).
  const w = makeWatcher(board, del, tmpDir(), { wakeFilter: "all" as unknown as WatcherOptions["wakeFilter"] });
  board.post(1, { task: "LIA-H" });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  board.post(2, { task: "T-1", target: "opencode", kind: "task-moved" });
  await waitFor(() => del.calls.length === 1 && w.cursor() === 2);
  assert.equal(del.calls[0].briefing.reason?.kind, "task-moved", "the move delivered: the filter is off");
  assert.equal(w.suppressedCount(), 0);

  w.stop();
});

// --- the restart law, COMMITTED AT START (the 2026-12-14 spam fix) ------------
// A plugin reload during an in-flight delivery must NOT re-deliver the
// in-flight episode: its session started and outlives the reload, so a
// re-delivery is pure duplication (the live incident: one wake became seven
// sessions across a reload storm). The queued remainder has NO session —
// the restart re-fetches and delivers it exactly once (the nothing-lost
// guarantee for the queue). The cursor is the commitment ledger: it passes
// started episodes at session-start and holds below the never-started.
test("restart during an in-flight delivery: no duplicate session; the queued remainder replays exactly once", async () => {
  const board = makeStubBoard();
  const dir = tmpDir();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  const gates: Array<() => void> = [];
  const calls: Array<{ key: string; seq: number }> = [];
  const deliver = (_b: WakeBriefing, key: string, seq: number) =>
    new Promise<void>((resolve) => {
      calls.push({ key, seq });
      gates.push(() => resolve());
    });
  const mk = () =>
    createWatcher({
      url: "http://stub-board",
      token: "t",
      agent: "opencode",
      board: "liaisely",
      fetch: board.fetch as unknown as typeof fetch,
      deliver,
      longPollMs: 2000,
      timeoutMs: 5000,
      backoffBaseMs: 1,
      backoffMaxMs: 10,
      stateDir: dir,
      sleep: fastSleep,
      postCompletionGraceMs: 1000,
    });

  const w1 = mk();
  w1.start();
  await waitFor(() => w1.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  // Wake A (seq 2): its session starts and stays running (the gate holds).
  board.post(2, { task: "LIA-A", target: "opencode" });
  await waitFor(() => calls.length === 1);
  // COMMITTED AT START: the cursor passes the in-flight episode while the
  // session runs (the old law held below it — the duplication window).
  assert.equal(w1.cursor(), 2, "the in-flight episode commits at session start");

  // Wake B (seq 3): queued behind the running one — NO session yet, and
  // the cursor holds below it (the replay point).
  board.post(3, { task: "LIA-B", target: "opencode" });
  await new Promise((r) => setTimeout(r, 40)); // let the poll fetch + enqueue
  assert.equal(calls.length, 1, "the queued episode has no session yet");
  assert.equal(w1.cursor(), 2, "the gate holds below the never-started remainder");

  // The plugin reloads (a clean stop): the in-flight session outlives it;
  // the queued remainder is dropped by stop() and awaits replay.
  await w1.stop();

  // The restart: resumes from the persisted cursor (2 — past the in-flight
  // episode, below the queued remainder).
  const w2 = mk();
  w2.start();
  await new Promise((r) => setTimeout(r, 80)); // re-fetch + enqueue + delivery

  // Wake A is NOT re-delivered (a second call for seq 2 would be the spam).
  // Wake B IS delivered exactly once.
  assert.deepEqual(
    calls.map((c) => c.seq),
    [2, 3],
    "seq 2 delivered once (in-flight, never re-delivered); seq 3 replayed exactly once",
  );
  assert.equal(w2.cursor(), 3);

  // Release every gate so no pending promise keeps the event loop alive.
  for (const g of gates) g();
  await new Promise((r) => setTimeout(r, 20));
  await w2.stop();
});

// --- the receipts law (DOC-3 settled v1 — LIA-990) ---------------------------

// The deliverer that resolves with the host session id (the delivered
// receipt's `session` field — the wiring index.ts uses in production).
function makeSessionDeliverer(sessionId: string) {
  const calls: Array<{ briefing: WakeBriefing; key: string; seq: number }> = [];
  const fn = (briefing: WakeBriefing, key: string, seq: number) => {
    calls.push({ briefing, key, seq });
    return sessionId;
  };
  return { fn, calls };
}

// The start receipt (§4): one per agent per watcher start, posted IMMEDIATELY
// as its own comment — never digest-batched (the kit reads it between
// digests: the "which build was live at event time" one-read).
test("receipts: start() posts the start receipt immediately — agent, build, instance, wake filter (§4)", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir(), {
    receiptsRow: "LIA-R",
    buildId: "opencode-plugin@0.2.0+abc1234",
  });
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  try {
    w.start();
    await waitFor(() => (board.comments["LIA-R"] ?? []).length >= 1);
    const r = JSON.parse(board.comments["LIA-R"][0]);
    assert.equal(r.receipt, 1);
    assert.equal(r.kind, "start");
    assert.equal(r.agent, "opencode");
    assert.equal(r.build, "opencode-plugin@0.2.0+abc1234");
    assert.equal(r.board, "liaisely");
    assert.equal(r.wakeFilter, "none");
    assert.equal(typeof r.instance, "string");
    assert.ok(r.instance.length > 0);
    assert.equal(typeof r.pid, "number");
    assert.equal(typeof r.at, "string");
  } finally {
    await w.stop(); // a failed waitFor must not leave the long-poll held (the frozen-session lesson)
  }
});

// The delivered receipt (§1/§2): the full field set — episode, seq, verdict,
// completed, the host session id, build, at, reason.
test("receipts: a delivered wake buffers a delivered receipt with the full field set (§1)", async () => {
  const board = makeStubBoard();
  const del = makeSessionDeliverer("ses-42");
  const dir = tmpDir();
  // Refuse the receipts row's POSTs: the digest can't post → the buffer is
  // the stable observable (the digest-clears-buffer race is the real loop
  // behaviour — the per-verdict tests watch the buffer, not the digest).
  board.refusePost("LIA-R");
  const w = makeWatcher(board, del, dir, { receiptsRow: "LIA-R", buildId: "opencode-plugin@0.2.0+abc1234" });
  board.post(1, { task: "LIA-H" });
  try {
    w.start();
    await waitFor(() => w.cursor() === 1);
    await new Promise((r) => setTimeout(r, 10));
    board.post(2, { task: "T-1", target: "opencode" });
    await waitFor(() => del.calls.length === 1);
    await waitFor(() => readReceiptBuffer(dir).length >= 1);
    const r = readReceiptBuffer(dir)[0];
    assert.equal(r.episode, "opencode|T-1");
    assert.equal(r.seq, 2);
    assert.equal(r.verdict, "delivered");
    assert.equal(r.completed, true);
    assert.equal(r.session, "ses-42", "the deliverer's session id rides the receipt");
    assert.equal(r.build, "opencode-plugin@0.2.0+abc1234");
    assert.equal(typeof r.at, "string");
    assert.ok(typeof r.reason === "string" && r.reason.length > 0);
    assert.equal(r.ageMs, undefined, "ageMs rides skipped-stamped only");
  } finally {
    await w.stop();
  }
});

// The failed verdict (§2/§6): buffered AND landed on the TARGET row's own
// thread — the seq, the error class, one line — so the target can retry
// without a human.
test("receipts: a failed delivery buffers a failed receipt and lands on the target row's thread (§6)", async () => {
  const board = makeStubBoard();
  const dir = tmpDir();
  const calls: Array<{ briefing: WakeBriefing; key: string; seq: number }> = [];
  const fn = (briefing: WakeBriefing, key: string, seq: number) => {
    calls.push({ briefing, key, seq });
    throw new Error("host primitive exploded");
  };
  const w = makeWatcher(board, { fn, calls }, dir, { receiptsRow: "LIA-R", buildId: "b@1" });
  board.refusePost("LIA-R"); // the buffer is the stable observable (no digest clear)
  board.post(1, { task: "LIA-H" });
  try {
    w.start();
    await waitFor(() => w.cursor() === 1);
    await new Promise((r) => setTimeout(r, 10));
    board.post(2, { task: "T-1", target: "opencode" });
    await waitFor(() => readReceiptBuffer(dir).some((r) => r.verdict === "failed"));
    const r = readReceiptBuffer(dir).find((x) => x.verdict === "failed")!;
    assert.equal(r.episode, "opencode|T-1");
    assert.equal(r.seq, 2);
    assert.equal(r.completed, false);
    assert.equal(r.session, null);
    // The landing spot: a comment on the target row's own thread (not the
    // receipts row) — the retry path made visible where the retry happens.
    await waitFor(() => (board.comments["T-1"] ?? []).length >= 1);
    const landing = board.comments["T-1"][0];
    assert.match(landing, /failed delivery/);
    assert.match(landing, /seq 2/);
    assert.match(landing, /Error/, "the error class is named");
    assert.equal((board.comments["LIA-R"] ?? []).filter((b) => b.includes("failed delivery")).length, 0,
      "the landing spot is the target's thread, not the receipts row");
  } finally {
    await w.stop();
  }
});

// The suppressed-filter receipt (§2): the wake filter's suppression is a
// real verdict class — counted, never lost. One receipt per suppressed event.
test("receipts: the wake filter's suppression is a receipt — counted, never lost (§2)", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const dir = tmpDir();
  const w = makeWatcher(board, del, dir, {
    receiptsRow: "LIA-R",
    buildId: "b@1",
    wakeFilter: "mention",
  });
  board.refusePost("LIA-R"); // the buffer is the stable observable (no digest clear)
  board.post(1, { task: "LIA-H" });
  try {
    w.start();
    await waitFor(() => w.cursor() === 1);
    await new Promise((r) => setTimeout(r, 10));
    // A non-mention wake (the decision law) → suppressed by the filter.
    board.post(2, { task: "T-1", target: "opencode", kind: "task-moved" });
    await waitFor(() => readReceiptBuffer(dir).some((r) => r.verdict === "suppressed-filter"));
    const r = readReceiptBuffer(dir).find((x) => x.verdict === "suppressed-filter")!;
    assert.equal(r.episode, "opencode|T-1");
    assert.equal(r.seq, 2);
    assert.equal(r.completed, false);
    assert.equal(r.session, null);
    assert.equal(del.calls.length, 0, "the suppressed wake starts no session");
  } finally {
    await w.stop();
  }
});

// The skipped-stamped receipt (§2): a same-episode re-trigger inside the
// window is skipped, and the skip carries its own ageMs (the stamp law's
// input made visible).
test("receipts: a same-episode re-trigger buffers skipped-stamped with its ageMs (§2)", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const dir = tmpDir();
  const w = makeWatcher(board, del, dir, { receiptsRow: "LIA-R", buildId: "b@1" });
  board.refusePost("LIA-R"); // the buffer is the stable observable (no digest clear)
  board.post(1, { task: "LIA-H" });
  try {
    w.start();
    await waitFor(() => w.cursor() === 1);
    await new Promise((r) => setTimeout(r, 10));
    board.post(2, { task: "T-1", target: "opencode" });
    await waitFor(() => del.calls.length === 1 && w.cursor() === 2);
    // A second event for the same row inside the episode window → skipped.
    board.post(3, { task: "T-1", target: "opencode" });
    await waitFor(() => readReceiptBuffer(dir).some((r) => r.verdict === "skipped-stamped"));
    const skip = readReceiptBuffer(dir).find((r) => r.verdict === "skipped-stamped")!;
    assert.equal(skip.episode, "opencode|T-1");
    assert.equal(skip.seq, 3);
    assert.equal(typeof skip.ageMs, "number");
    assert.ok((skip.ageMs ?? -1) >= 0);
    assert.equal(del.calls.length, 1, "the skip starts no second session");
  } finally {
    await w.stop();
  }
});

// The daily digest (§5): ONE comment per agent per UTC day — leader-only,
// day-marker gated — headed by the attention summary (the P segment only
// when non-zero: the sign-off amendment), receipts in seq order, the
// surfacing attestations folded from the row.
test("receipts: the daily digest posts once per UTC day with the attention summary (§5)", async () => {
  const board = makeStubBoard();
  const del = makeSessionDeliverer("ses-1");
  const dir = tmpDir();
  // The digest rides its OWN timer (decoupled from the poll loop); a short
  // interval drives it deterministically instead of waiting a day out.
  const w = makeWatcher(board, del, dir, { receiptsRow: "LIA-R", buildId: "b@1", digestIntervalMs: 25 });
  board.post(1, { task: "LIA-H" });
  try {
    w.start();
    await waitFor(() => w.cursor() === 1);
    await new Promise((r) => setTimeout(r, 10));
    board.post(2, { task: "T-1", target: "opencode" });
    await waitFor(() => (board.comments["LIA-R"] ?? []).some((b) => b.includes("Receipt digest")));
    const digest = board.comments["LIA-R"].find((b) => b.includes("Receipt digest"))!;
    // The header + the attention summary (the amendment: no P segment at zero).
    assert.match(digest, /\*\*Receipt digest — opencode · \d{4}-\d{2}-\d{2}\*\*/);
    assert.match(digest, /1 delivered \/ 0 skipped \/ 0 failed/);
    assert.doesNotMatch(digest, /suppressed/, "the P segment appears only when non-zero");
    assert.match(digest, /surfacing-unknowns: 1/, "the unattested delivery reads unknown");
    assert.match(digest, /build-skew episodes: 0/);
    // The receipt line itself (seq order, compact JSON, the full field set).
    const line = digest.split("\n").find((l) => l.startsWith("{") && l.includes('"receipt":1'));
    assert.ok(line, "the digest lists the receipt");
    const r = JSON.parse(line!);
    assert.equal(r.verdict, "delivered");
    assert.equal(r.seq, 2);
    assert.equal(r.session, "ses-1");
    // The day marker is written; the buffer is cleared (the row is the carrier).
    assert.equal(readReceiptsMarker(dir), new Date().toISOString().slice(0, 10));
    assert.equal(readReceiptBuffer(dir).length, 0);
  } finally {
    await w.stop();
  }
});

// The fold (§3/§4): the digest reconciles the row's OWN comments — the
// latest surfacing attestation per (episode, seq) folds into the receipt;
// the latest start-receipt build is the build-skew baseline.
test("receipts: the digest folds the row's surfacing attestations — latest per (episode, seq) (§3)", async () => {
  const board = makeStubBoard();
  const del = makeSessionDeliverer("ses-1");
  const dir = tmpDir();
  // Seed the receipts row: a start receipt (an older build) + a surfacing
  // attestation for the episode about to fire (newest-first is the API's
  // order; the seed order here is oldest-first, the stub reverses it).
  board.seedComments("LIA-R", [
    JSON.stringify({
      receipt: 1,
      kind: "start",
      agent: "opencode",
      instance: "old:1",
      pid: 1,
      wakeFilter: "none",
      build: "opencode-plugin@0.1.0+deadbeef",
      board: "liaisely",
      at: "2026-12-14T23:00:00Z",
    }),
    JSON.stringify({
      receipt: 1,
      kind: "surfacing",
      episode: "opencode|T-1",
      seq: 2,
      surfacing: "confirmed",
      session: "ses-1",
      build: "opencode-plugin@0.1.0+deadbeef",
      at: "2026-12-15T00:05:00Z",
    }),
  ]);
  const w = makeWatcher(board, del, dir, { receiptsRow: "LIA-R", buildId: "opencode-plugin@0.2.0+cafe1234", digestIntervalMs: 25 });
  board.post(1, { task: "LIA-H" });
  try {
    w.start();
    await waitFor(() => w.cursor() === 1);
    await new Promise((r) => setTimeout(r, 10));
    board.post(2, { task: "T-1", target: "opencode" });
    await waitFor(() => (board.comments["LIA-R"] ?? []).some((b) => b.includes("Receipt digest")));
    const digest = board.comments["LIA-R"].find((b) => b.includes("Receipt digest"))!;
    // The attestation reconciles the receipt: surfacing-unknowns drops to 0.
    assert.match(digest, /surfacing-unknowns: 0/);
    // The latest start build (the watcher's OWN start receipt, posted after
    // the seed) is the build-skew baseline: the receipt's build matches it.
    assert.match(digest, /build-skew episodes: 0/);
    const line = digest.split("\n").find((l) => l.startsWith("{") && l.includes('"receipt":1'));
    const r = JSON.parse(line!);
    assert.equal(r.surfacing, "confirmed", "the attestation folds into the listed receipt");
  } finally {
    await w.stop();
  }
});

// The inert law (§5 opt-in): no receipts row → the machinery is inert —
// no comments, no buffer file, the debug log is the unchanged surface.
test("receipts: inert without a receipts row — no comments, no buffer (§5 opt-in)", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const dir = tmpDir();
  const w = makeWatcher(board, del, dir);
  board.post(1, { task: "LIA-H" });
  try {
    w.start();
    await waitFor(() => w.cursor() === 1);
    await new Promise((r) => setTimeout(r, 10));
    board.post(2, { task: "T-1", target: "opencode" });
    await waitFor(() => del.calls.length === 1);
    await new Promise((r) => setTimeout(r, 30)); // let any (mis)fired post land
    assert.equal(Object.keys(board.comments).length, 0, "no comments posted — the carrier is inert");
    assert.throws(() => statSync(join(dir, "receipts.jsonl")), "no buffer file — the carrier is inert");
  } finally {
    await w.stop();
  }
});

// A receipts row WITHOUT a board key is inert too (the carrier path needs
// both; the watcher logs the inertness, never posts).
test("receipts: a receipts row without a board key is inert — logged, never posted", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const dir = tmpDir();
  const w = createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "opencode",
    // no board — the receipts row path needs one
    fetch: board.fetch as unknown as typeof fetch,
    deliver: del.fn,
    longPollMs: 2000,
    timeoutMs: 5000,
    backoffBaseMs: 1,
    backoffMaxMs: 10,
    stateDir: dir,
    sleep: fastSleep,
    receiptsRow: "LIA-R",
    buildId: "b@1",
  });
  board.post(1, { task: "LIA-H" });
  try {
    w.start();
    await waitFor(() => w.cursor() === 1);
    await new Promise((r) => setTimeout(r, 10));
    board.post(2, { task: "T-1", target: "opencode" });
    await waitFor(() => del.calls.length === 1);
    await new Promise((r) => setTimeout(r, 30));
    assert.equal(Object.keys(board.comments).length, 0, "no board key — the carrier never posts");
  } finally {
    await w.stop();
  }
});
