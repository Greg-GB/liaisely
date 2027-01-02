// watcher.test.mjs — the pi resident watcher's law (docs/dispatcher-engagement.md
// §8). The pi watcher (pi/watcher.ts) is a port of the OpenCode watcher's
// core — byte-identical cursor / episode-window / fan-out-lock logic — so
// the same laws are pinned here: the two-line contract (no board logic; it
// holds a channel and delivers the payload), the cursor law (nothing lost,
// nothing re-fetched), the restart law (a fresh watcher baselines past the
// board's history; a returning one resumes from the persisted cursor), one
// session per wake episode (in-batch, and across batches within the episode
// window), the sequential delivery loop (the watcher awaits each delivery
// inline), and the fan-out law (one poller per state dir: N instances elect
// ONE watcher, a stopped or dead leader hands over, a stolen-from leader
// demotes itself, and the beat runs on its own clock so a long delivery is
// never stolen).
//
// The pi difference the tests do NOT encode: pi's production deliverer
// (liaisely.ts → pi.sendUserMessage) resolves when the wake is QUEUED (pi
// is a single-session host; the turn loop is the serialization point and
// the episode window the dedupe), not at session completion as OpenCode's
// does. The sequential-loop test below pins the watcher's inline-await
// contract with a gated deliverer — a property of the loop, true for both.
//
// The board is stubbed (an in-memory durable log + a long-poll that holds
// until a new event lands) and the session primitive is a recorder, so the
// suite drives the real watcher with no network and no session host.
import { test } from "node:test";
import assert from "node:assert/strict";
import { existsSync, mkdtempSync, mkdirSync, readFileSync, statSync, utimesSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { fileURLToPath } from "node:url";
import path from "node:path";
import { createJiti } from "jiti";

const here = path.dirname(fileURLToPath(import.meta.url));
const jiti = createJiti(import.meta.url);
const {
  createWatcher,
  episodeKey,
  groupEpisodes,
  loadCursor,
  nextCursor,
  normalizeBoards,
  planReconcile,
  partitionBatch,
  persistCursor,
  readLockOwner,
  renderWake,
  stateDirFor,
  wakePassesFilter,
} = jiti(path.resolve(here, "../watcher.ts"));

// One isolated state dir per test (the watcher's cursor file lives there;
// a test must never read or write the real extension state dir).
function tmpDir() {
  return mkdtempSync(join(tmpdir(), "liaisely-pi-watcher-"));
}

// --- stubs -----------------------------------------------------------------

// The stubbed board: a durable event log + a `wakes` map (seq -> briefing) +
// a long-poll fetch that holds until a new event lands after `since` (or the
// board goes down). It is the REST `GET /api/v1/events` face, in memory.
function makeStubBoard() {
  const events = [];
  const wakes = {};
  let down = false;
  let gen = 0;

  function post(seq, opts) {
    const kind = opts.kind ?? "task-moved";
    events.push({ seq, kind, task: opts.task, actor: "someone", data: {} });
    if (opts.target) {
      const reason = { seq, kind };
      // The mention shape: a real comment mention carries data.comment_id
      // (the wake filter's predicate reads it — LIA-978). commentId 0 is
      // the CARRIER shape (review assignment — no comment exists).
      if (opts.commentId !== undefined) {
        reason.data = { at: opts.target, comment_id: opts.commentId };
      }
      wakes[seq] = {
        target: opts.target,
        task: { key: opts.task, title: opts.task, status: "ready" },
        reason,
      };
    }
    gen++;
  }

  const fetchImpl = (url, opts) => {
    const since = parseInt(/since=(\d+)/.exec(url)?.[1] ?? "0", 10);
    return new Promise((resolve, reject) => {
      if (down) {
        reject(new Error("ECONNRESET (board down)"));
        return;
      }
      const ready = events.filter((e) => e.seq > since);
      if (ready.length) {
        resolve(ok(ready));
        return;
      }
      // Hold the (long-)poll until a new event lands after `since`.
      const myGen = gen;
      const t = setInterval(() => {
        if (down) {
          clearInterval(t);
          reject(new Error("ECONNRESET (board down)"));
          return;
        }
        if (gen !== myGen) {
          clearInterval(t);
          resolve(ok(events.filter((e) => e.seq > since)));
        }
      }, 5);
      opts?.signal?.addEventListener("abort", () => {
        clearInterval(t);
        reject(new Error("aborted"));
      });
    });
  };

  function ok(items) {
    const lastSeq = events.length ? events[events.length - 1].seq : 0;
    return {
      ok: true,
      status: 200,
      statusText: "OK",
      text: async () => JSON.stringify({ items, last_seq: lastSeq, wakes }),
    };
  }

  return { post, setDown: (d) => (down = d), events, fetch: fetchImpl };
}

// The session primitive, recorded: each delivery is one session start.
function makeDeliverer() {
  const calls = [];
  const fn = (briefing, key, seq) => {
    calls.push({ briefing, key, seq });
  };
  return { fn, calls };
}

// The watcher's backoff sleep, shortened: it must still yield to the
// MACROTASK queue — a Promise.resolve() sleep turns a down-board retry
// loop into pure-microtask churn that starves the test's own timers.
const fastSleep = (_ms) => new Promise((r) => setTimeout(r, 0));

// Poll `cond` every 5ms until true or the timeout (a test watchdog, not the
// watcher's backoff).
async function waitFor(cond, timeoutMs = 3000) {
  const start = Date.now();
  while (!cond()) {
    if (Date.now() - start > timeoutMs) throw new Error("waitFor timed out");
    await new Promise((r) => setTimeout(r, 5));
  }
}

function makeWatcher(board, del, stateDir, extra) {
  return createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "pi",
    board: "liaisely",
    fetch: board.fetch,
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

  board.post(2, { task: "T-1", target: "pi" });
  await waitFor(() => del.calls.length === 1);
  assert.equal(del.calls[0].key, "pi|T-1");
  assert.equal(del.calls[0].briefing.target, "pi");
  assert.equal(del.calls[0].briefing.task?.key, "T-1");
  assert.equal(w.cursor(), 2);

  // A wake addressed to someone else is not delivered to us.
  board.post(3, { task: "T-2", target: "hermes" });
  await waitFor(() => w.cursor() === 3);
  assert.equal(del.calls.length, 1, "the other agent's wake is not ours");

  await w.stop();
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
  board.post(2, { task: "T-1", target: "pi" });
  await waitFor(() => del.calls.length === 1 && w.cursor() === 2);

  // The board goes down mid-hold.
  board.setDown(true);
  await new Promise((r) => setTimeout(r, 30)); // let a poll attempt fail + back off

  // While it is down, new work lands (a new event on T-1, a new row T-3).
  board.post(3, { task: "T-1", target: "pi" });
  board.post(4, { task: "T-3", target: "pi" });

  // The board comes back; the watcher reconnects and replays from cursor 2.
  board.setDown(false);
  await waitFor(() => w.cursor() === 4, 5000);

  // Nothing lost: the cursor reached the head (both new events consumed).
  assert.equal(w.cursor(), 4);
  // No duplicate: seq 2's session is NOT re-started (the cursor replayed
  // from 2), and the history event started nothing. Seq 3 is a new event
  // for T-1 INSIDE the episode window of seq 2's delivery — the same
  // episode, not a new one. T-3 is a new row: a new episode, one session.
  // Two sessions, none repeated.
  assert.equal(del.calls.length, 2);
  const deliveredSeqs = del.calls.map((c) => c.seq).sort((a, b) => a - b);
  assert.deepEqual(deliveredSeqs, [2, 4]);

  await w.stop();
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
  board.post(2, { task: "T-9", target: "pi" });
  board.post(3, { task: "T-9", target: "pi" });
  board.post(4, { task: "T-9", target: "pi" });
  await waitFor(() => w.cursor() === 4);

  assert.equal(del.calls.length, 1, "one burst, one session");
  assert.equal(del.calls[0].key, "pi|T-9");
  assert.equal(del.calls[0].seq, 4, "the newest briefing is the payload");

  await w.stop();
});

// The episode window (across batches): a burst the board's cap splits
// over two long-poll batches is ONE episode — one session.
test("an episode split across two batches starts one session (the episode window)", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir(), { episodeWindowMs: 60_000, postCompletionGraceMs: 60_000 });
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  w.start();
  await waitFor(() => w.cursor() === 1); // the baseline completed
  await new Promise((r) => setTimeout(r, 10)); // let the next poll attach

  // Batch 1: the first half of the burst. Delivered; the cursor advances.
  board.post(2, { task: "T-9", target: "pi" });
  board.post(3, { task: "T-9", target: "pi" });
  await waitFor(() => w.cursor() === 3);
  assert.equal(del.calls.length, 1, "the first batch starts the one session");
  assert.equal(del.calls[0].seq, 3, "the newest briefing in the batch is the payload");

  // Batch 2: the rest of the burst, AFTER the cursor advanced. The
  // completion stamp + grace (not cleared on the advance) keeps it one
  // episode — the straggler lands inside the grace from completion.
  board.post(4, { task: "T-9", target: "pi" });
  board.post(5, { task: "T-9", target: "pi" });
  await waitFor(() => w.cursor() === 5);
  await new Promise((r) => setTimeout(r, 50)); // let a re-poll cycle pass
  assert.equal(del.calls.length, 1, "the split burst is one episode, not two sessions");

  await w.stop();
});

// The window is a dedupe, not a mute: inside it, a new event for the same
// row is the same episode (no session); after it expires, the next event
// is a NEW episode and wakes again. The event is always consumed (the
// cursor advances) — the window delays a wake, it never drops an event.
test("inside the window no new session; after it expires, a fresh trigger wakes again", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir(), { episodeWindowMs: 1000, postCompletionGraceMs: 1000 }); // the floor
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  board.post(2, { task: "T-W", target: "pi" });
  await waitFor(() => del.calls.length === 1 && w.cursor() === 2);

  // Inside the grace (from completion): a new event for the same row is
  // the same episode.
  board.post(3, { task: "T-W", target: "pi" });
  await new Promise((r) => setTimeout(r, 50));
  assert.equal(del.calls.length, 1, "inside the grace: no new session");
  assert.equal(w.cursor(), 3, "the event is consumed (the cursor advances)");

  // The grace (from completion) elapses: the next event is a new episode.
  await new Promise((r) => setTimeout(r, 1100));
  board.post(4, { task: "T-W", target: "pi" });
  await waitFor(() => del.calls.length === 2);
  assert.equal(del.calls[1].seq, 4, "a fresh trigger after completion + grace is a new episode");
  assert.equal(w.cursor(), 4);

  await w.stop();
});

// Completion-based expiry (the LIA-979 fix): the re-arm clock runs from
// delivery resolution, not first touch. pi's deliverer resolves at QUEUE
// time (single-session host), so the grace runs from queue — but the
// completion-based semantics hold: a straggler inside the grace is
// absorbed, a trigger after it re-arms.
test("an episode re-arms after completion + grace: the clock runs from completion", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir(), { episodeWindowMs: 1000, postCompletionGraceMs: 1000 });
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  board.post(2, { task: "LIA-R", target: "pi" });
  await waitFor(() => del.calls.length === 1 && w.cursor() === 2); // delivered; completed at T

  // A straggler inside the grace — measured from completion — is absorbed.
  await new Promise((r) => setTimeout(r, 100));
  board.post(3, { task: "LIA-R", target: "pi" });
  await new Promise((r) => setTimeout(r, 50));
  assert.equal(del.calls.length, 1, "inside the grace from completion: no new session");

  // The grace elapses: the next trigger is a NEW episode (re-armed).
  await new Promise((r) => setTimeout(r, 1100));
  board.post(4, { task: "LIA-R", target: "pi" });
  await waitFor(() => del.calls.length === 2);
  assert.equal(del.calls[1].seq, 4, "after completion + grace, a fresh trigger re-arms");

  await w.stop();
});

// A FAILED delivery does NOT complete: its stamp keeps the FULL window as
// the retry throttle, not the short post-completion grace. The short grace
// here proves the point — if the failure used the grace, the retry would
// come early.
test("a failed delivery keeps the full window as the retry throttle (not the grace)", async () => {
  const board = makeStubBoard();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  let attempts = 0;
  const deliver = (_b, _key, _seq) => {
    attempts++;
    throw new Error("session host down");
  };
  const w = makeWatcher(board, { fn: deliver, calls: [] }, tmpDir(), {
    episodeWindowMs: 1000, // the floor
    postCompletionGraceMs: 100, // short — a failure must NOT use it
  });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  board.post(2, { task: "LIA-F", target: "pi" });
  await waitFor(() => attempts === 1); // the one failed attempt

  // Inside the WINDOW but outside the (short) GRACE: the failure keeps the
  // window, so NO retry yet. (If the grace governed, attempts would be 2.)
  await new Promise((r) => setTimeout(r, 200));
  board.post(3, { task: "LIA-F", target: "pi" });
  await new Promise((r) => setTimeout(r, 80));
  assert.equal(attempts, 1, "the full window governs a failure, not the short grace");

  // The window elapses: the next event is the retry path.
  await new Promise((r) => setTimeout(r, 900));
  board.post(4, { task: "LIA-F", target: "pi" });
  await waitFor(() => attempts === 2, 2000);
  assert.equal(attempts, 2, "after the window, the next event retries");

  await w.stop();
});

// A failed delivery stamps: ONE attempt (no in-process double-start), the
// re-fetch consumes the batch and the cursor advances.
test("a failed delivery is one attempt: no double-start, the batch is consumed", async () => {
  const board = makeStubBoard();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  let attempts = 0;
  const deliver = (_b, _key, _seq) => {
    attempts++;
    throw new Error("session host down");
  };
  const w = createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "pi",
    board: "liaisely",
    fetch: board.fetch,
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

  board.post(2, { task: "T-F", target: "pi" });
  // First pass: one attempt, it fails, the cursor holds. Re-fetch: the
  // stamp skips the episode, the batch is consumed, the cursor advances.
  await waitFor(() => w.cursor() === 2, 5000);
  assert.equal(attempts, 1, "one attempt, no retry storm");
  assert.equal(w.sessionsStarted(), 0, "a failed delivery starts no session");

  await w.stop();
});

// The sequential delivery loop: the watcher awaits each delivery inline,
// so a deliverer that takes its time bounds the loop to ONE delivery at a
// time. (pi's production deliverer — pi.sendUserMessage — resolves when the
// wake is queued; this pins the loop's inline-await contract, which is a
// property of the watcher, true regardless of the deliverer's resolution.)
test("the delivery loop awaits each delivery inline: one at a time", async () => {
  const board = makeStubBoard();
  const dir = tmpDir();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  // A gated deliverer: each delivery's promise resolves only when its
  // gate opens.
  const gates = [];
  const calls = [];
  const deliver = (_briefing, key, seq) =>
    new Promise((resolve) => {
      calls.push({ key, seq });
      gates.push(() => resolve());
    });
  const w = createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "pi",
    board: "liaisely",
    fetch: board.fetch,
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

  // The first wake: its delivery starts and stays running (the gate holds).
  board.post(2, { task: "LIA-A", target: "pi" });
  await waitFor(() => calls.length === 1);
  assert.equal(w.sessionsStarted(), 0, "the session count rises at completion, not at start");

  // A second wake lands while the first delivery is still running.
  board.post(3, { task: "LIA-B", target: "pi" });
  await new Promise((r) => setTimeout(r, 30)); // let polls cycle
  assert.equal(calls.length, 1, "one delivery at a time: the second wake waits");
  assert.equal(w.cursor(), 1, "the cursor holds behind the running delivery");

  // The first delivery completes: the queued wake delivers next.
  gates[0]();
  await waitFor(() => calls.length === 2);
  assert.equal(calls[1].key, "pi|LIA-B");
  assert.equal(w.sessionsStarted(), 1, "the second delivery is running, not done");
  assert.equal(w.cursor(), 2, "the cursor holds at the completed delivery");

  gates[1]();
  await waitFor(() => w.cursor() === 3);
  assert.equal(w.sessionsStarted(), 2);

  await w.stop();
});

// --- the pure helpers --------------------------------------------------------

test("episodeKey names the episode (target, row)", () => {
  assert.equal(episodeKey("pi", "T-1"), "pi|T-1");
});

test("nextCursor is the max of the cursor, the feed head, and the event seqs", () => {
  assert.equal(nextCursor(5, 10, [{ seq: 7 }, { seq: 12 }]), 12);
  assert.equal(nextCursor(5, null, [{ seq: 4 }]), 5); // nothing newer
  assert.equal(nextCursor(0, 3, []), 3); // the feed head alone
});

test("groupEpisodes collapses a burst and drops other agents' wakes", () => {
  const events = [
    { seq: 1, task: "T-1" },
    { seq: 2, task: "T-1" },
    { seq: 3, task: "T-2" },
  ];
  const wakes = {
    1: { target: "pi", task: { key: "T-1" } },
    2: { target: "pi", task: { key: "T-1" } },
    3: { target: "hermes", task: { key: "T-2" } },
  };
  const eps = groupEpisodes(events, wakes, "pi");
  assert.equal(eps.size, 1, "only pi's episode; hermes's is dropped");
  const e = eps.get("pi|T-1");
  assert.equal(e.seq, 2, "the newest briefing in the burst wins");
});

// LIA-1005's redelivery rests on consumption being KIND-AGNOSTIC: the
// engine re-delivers a capped wake as a `delivered` record (the trigger
// is no longer in the batch) carrying a freshly composed payload. The
// watcher must consume it like any other wake — the episode is keyed on
// (target, row) from the briefing, never on the carrier event's kind.
test("groupEpisodes consumes a redelivery record kind-agnostically (delivered carrier)", () => {
  const events = [{ seq: 42, kind: "delivered", task: "T-9" }]; // the LIA-1005 redelivery record
  const wakes = {
    42: { target: "pi", task: { key: "T-9" }, reason: { seq: 18, kind: "mentioned" } },
  };
  const eps = groupEpisodes(events, wakes, "pi");
  assert.equal(eps.size, 1, "the redelivery record is an episode like any wake carrier");
  const e = eps.get("pi|T-9");
  assert.equal(e.seq, 42);
  assert.equal(e.briefing.reason.kind, "mentioned");
});

// --- the restart law (the cursor is durable) ---------------------------------

// A FRESH watcher (no persisted cursor) against a board with a full history
// must NOT replay it: the first successful poll baselines to the feed head
// and delivers nothing, then a genuinely new event wakes once. This is the
// cold-replay spawn-storm fix.
test("a fresh watcher baselines to the feed head: no history replay, then wakes on new events", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const dir = tmpDir();
  // 40 events of history, three of them wakes for us on three rows.
  for (let i = 1; i <= 40; i++) {
    board.post(i, { task: `LIA-H${i}`, target: i === 7 || i === 21 || i === 35 ? "pi" : undefined });
  }
  const w = makeWatcher(board, del, dir);
  w.start();
  await waitFor(() => w.cursor() === 40);
  assert.equal(w.sessionsStarted(), 0, "history is not a wake source");

  // The baseline is persisted (a restart must not re-baseline).
  const stored = JSON.parse(readFileSync(join(dir, "watcher-cursor.liaisely.json"), "utf8"));
  assert.equal(stored.cursor, 40);

  // A genuinely new event after the baseline is a new episode: one wake.
  board.post(41, { task: "LIA-NEW", target: "pi" });
  await waitFor(() => del.calls.length === 1);
  assert.equal(del.calls[0].key, "pi|LIA-NEW");
  assert.equal(w.cursor(), 41);

  await w.stop();
});

// A RETURNING watcher (a persisted cursor) resumes where the last process
// left off: no replay of the delivered tail, and the next new event wakes.
test("a restarting watcher resumes from the persisted cursor (no replay)", async () => {
  const dir = tmpDir();
  const board = makeStubBoard();
  for (let i = 1; i <= 5; i++) {
    board.post(i, { task: `LIA-H${i}`, target: i === 2 ? "pi" : undefined });
  }
  // Process 1: baselines past the history, delivers one new wake.
  const del1 = makeDeliverer();
  const w1 = makeWatcher(board, del1, dir);
  w1.start();
  await waitFor(() => w1.cursor() === 5);
  assert.equal(del1.calls.length, 0, "history is not a wake source");
  board.post(6, { task: "T-6", target: "pi" });
  await waitFor(() => del1.calls.length === 1 && w1.cursor() === 6);
  await w1.stop();

  // Process 2 (a restart, same state dir): it resumes at 6 and does not
  // re-deliver what process 1 already delivered.
  const del2 = makeDeliverer();
  const w2 = makeWatcher(board, del2, dir);
  w2.start();
  await new Promise((r) => setTimeout(r, 20)); // let a poll cycle pass
  assert.equal(del2.calls.length, 0, "a restart does not replay the delivered tail");
  board.post(7, { task: "T-7", target: "pi" });
  await waitFor(() => del2.calls.length === 1);
  assert.equal(del2.calls[0].seq, 7, "only the new event wakes");
  assert.equal(w2.cursor(), 7);
  await w2.stop();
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

// The start fingerprint (LIA-981): every instance logs its identity when it
// starts — the debug log is the proof surface for WHICH instance holds the
// feed after a pi reload (a fresh start entry = the replacement is live).
test("the start fingerprint: an instance logs its identity (instance + pid) on start", async () => {
  const dir = tmpDir();
  const board = makeStubBoard();
  const entries = [];
  const w = makeWatcher(board, makeDeliverer(), dir, { debug: (e) => entries.push(e) });
  w.start();
  await waitFor(() => w.isLeader());
  const start = entries.find((e) => e.start)?.start;
  assert.ok(start, "a start fingerprint is logged");
  assert.equal(start.pid, process.pid, "the fingerprint names the process");
  assert.match(start.instance, /^\d+:[a-z0-9]+$/, "the fingerprint names a fresh instance");
  await w.stop();
});

test("stateDirFor: an explicit dir wins, the default is the shared extension dir", () => {
  assert.equal(stateDirFor("/x/y", "http://b"), "/x/y");
  assert.ok(
    stateDirFor(undefined, "http://b").endsWith(
      join(".local", "share", "liaisely-pi", stateDirFor(undefined, "http://b").split("/").pop()),
    ),
  );
});

// --- the fan-out law (one poller per state dir) -----------------------------------

test("the fan-out law: two watchers on one state dir — one polls, and a stopped leader hands over", async () => {
  const dir = tmpDir();
  const board = makeStubBoard();
  const delA = makeDeliverer();
  const delB = makeDeliverer();
  const cntA = { n: 0 };
  const cntB = { n: 0 };
  const count =
    (c) =>
    async (url, o) => {
      c.n++;
      return board.fetch(url, o);
    };
  const lockOpts = { lockReacquireMs: 20 };
  const wA = makeWatcher(board, delA, dir, { fetch: count(cntA), ...lockOpts });
  const wB = makeWatcher(board, delB, dir, { fetch: count(cntB), ...lockOpts });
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
  // test process), but the heartbeat is ten minutes old.
  const lock = join(dir, "watcher.lock");
  mkdirSync(lock, { recursive: true });
  writeFileSync(join(lock, "owner.json"), JSON.stringify({ pid: process.pid, instance: "orphan" }));
  const old = (Date.now() - 10 * 60_000) / 1000;
  utimesSync(lock, old, old);
  const w = makeWatcher(board, del, dir, { lockStaleMs: 60_000, lockReacquireMs: 20 });
  w.start();
  await waitFor(() => w.isLeader());
  const owner = JSON.parse(readFileSync(join(lock, "owner.json"), "utf8"));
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
  // The heartbeat is FRESH — only the dead owner can justify this steal.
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
  // heartbeat runs every iteration, so the dir mtime must advance.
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

// The steal race: a delivery runs to completion. A heartbeat tied to the
// poll loop freezes for the whole delivery — a delivery longer than the
// staleness bound read as a dead leader, was stolen, and the stealer
// polled the same feed: one episode delivered twice. The beat runs on its
// OWN clock, so a live (slow) leader never reads as stale.
test("a long delivery is never stolen: the beat is decoupled from the loop", async () => {
  const dir = tmpDir();
  const board = makeStubBoard();
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  const gates = [];
  const calls = [];
  const deliver = (_b, key, seq) =>
    new Promise((resolve) => {
      calls.push({ key, seq });
      gates.push(() => resolve());
    });
  const w = createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "pi",
    board: "liaisely",
    fetch: board.fetch,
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

  // The wake: its delivery runs longer than the staleness bound.
  board.post(2, { task: "T-SLOW", target: "pi" });
  await waitFor(() => calls.length === 1);

  // The loop is blocked awaiting the delivery. The beat (its own clock)
  // keeps the lock fresh far past the staleness bound.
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

  // The delivery completes: the cursor advances, the episode is done.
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
  // A rival steals the lock: the owner file now names someone else.
  const lock = join(dir, "watcher.lock");
  writeFileSync(join(lock, "owner.json"), JSON.stringify({ pid: process.pid, instance: "usurper" }));
  utimesSync(lock, new Date(), new Date());
  // The next beat revalidates: the old leader demotes and stops polling.
  await waitFor(() => !w.isLeader(), 6000);
  assert.equal(w.isLeader(), false);
  // A demoted leader stops BEATING and never rewrites the usurper's file.
  const m1 = statSync(lock).mtimeMs;
  await new Promise((r) => setTimeout(r, 200));
  const m2 = statSync(lock).mtimeMs;
  assert.equal(m2, m1, "a demoted leader no longer beats the lock");
  const owner = JSON.parse(readFileSync(join(lock, "owner.json"), "utf8"));
  assert.equal(owner.instance, "usurper", "the demoted leader never rewrote the owner file");
  await w.stop();
});

// --- renderWake: the payload → the session's first message (LIA-850) --------
// renderWake renders the composed pack (§6) as DATA: the row and the reason
// lead (the never-shed core), the sheddable sections follow when the engine's
// §6 shed (ShedToBudget) left them on the wire. Content is labeled fields and
// quoted sections, never prose the pack speaks (the standing anti-injection
// rule) — so a woken session can decide work-vs-no-work without a board round
// trip.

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

// --- the wake filter (LIA-978) ------------------------------------------------

// The filter's EVENT verdict, as a pure function: "off" passes everything
// (the historical behavior); "mention" passes ONLY a mention on a REAL
// comment — reason.kind === "mentioned" AND data.comment_id a positive
// number. The engine's TWO mention shapes: comment mentions (comment_id
// non-zero) pass; CARRIER mentions (comment_id 0 — review assignment /
// reviewer re-pick) fail — a bare kind check would let the carrier through
// and wake the reviewer on review assignment anyway (the two-shape bug the
// owner's "review move→reviewer" suppression exists to close). A numeric
// id the predicate does not understand (a float) FAILS OPEN (delivered —
// mirrored across adapters); a non-numeric id ("7") fails.
test("wakePassesFilter: off passes everything; mention passes only real-comment mentions", () => {
  const m = "mention";
  const commentMention = { reason: { seq: 1, kind: "mentioned", data: { at: "pi", comment_id: 7 } } };
  const carrier = { reason: { seq: 2, kind: "mentioned", data: { at: "pi", comment_id: 0 } } };
  const noData = { reason: { seq: 3, kind: "mentioned" } };
  const move = { reason: { seq: 4, kind: "task-moved" } };
  // "off": everything passes (the historical behavior)
  assert.equal(wakePassesFilter(commentMention, "off"), true, "off passes everything");
  assert.equal(wakePassesFilter(carrier, "off"), true);
  assert.equal(wakePassesFilter(move, "off"), true);
  assert.equal(wakePassesFilter(undefined, "off"), true);
  // "mention": ONLY a real-comment mention passes
  assert.equal(wakePassesFilter(commentMention, m), true, "a real-comment mention passes");
  assert.equal(wakePassesFilter(carrier, m), false, "a CARRIER mention (comment_id 0) fails — the two-shape fix");
  assert.equal(wakePassesFilter(noData, m), false, "a mention with no data is not a real-comment mention");
  assert.equal(wakePassesFilter(move, m), false, "a non-mention rung fails");
  assert.equal(wakePassesFilter(undefined, m), false, "no wake: nothing passes");
  // a numeric id the predicate does not understand FAILS OPEN (a float is
  // delivered, not suppressed); a non-numeric id fails
  assert.equal(wakePassesFilter({ reason: { kind: "mentioned", data: { comment_id: 7.5 } } }, m), true,
    "a float comment_id fails open (delivered) — mirrored across adapters");
  assert.equal(wakePassesFilter({ reason: { kind: "mentioned", data: { comment_id: "7" } } }, m), false,
    "a non-numeric comment_id fails");
});

// The filter-first ordering law: the partition runs BEFORE groupEpisodes —
// a suppressed event never joins an episode (a mention followed in the same
// burst by a claim keeps its own payload), other-agent wakes and wake-less
// events are neither removed nor counted (they were never delivery
// candidates), and every removal is counted per event (decision #2's grain).
test("partitionBatch: filter-first — suppressed events removed + counted, foreign/wake-less kept untouched", () => {
  const events = [
    { seq: 1, kind: "mentioned", task: "T-1" },
    { seq: 2, kind: "task-moved", task: "T-1" },
    { seq: 3, kind: "task-moved", task: "T-2" },   // addressed to opencode: not ours
    { seq: 4, kind: "task-moved", task: "T-3" },   // no wake: not a candidate
  ];
  const wakes = {
    "1": { target: "pi", task: { key: "T-1" }, reason: { seq: 1, kind: "mentioned", data: { comment_id: 7 } } },
    "2": { target: "pi", task: { key: "T-1" }, reason: { seq: 2, kind: "task-moved" } },
    "3": { target: "opencode", task: { key: "T-2" }, reason: { seq: 3, kind: "task-moved" } },
  };
  const { kept, removed } = partitionBatch(events, wakes, "pi", "mention");
  assert.deepEqual(kept.map((e) => e.seq), [1, 3, 4], "the mention + foreign + wake-less stay kept");
  assert.deepEqual(removed, [{ seq: 2, key: "pi|T-1" }], "only OUR non-mention wake is removed, with its row key");
  // "off": nothing is ever removed
  const all = partitionBatch(events, wakes, "pi", "off");
  assert.equal(all.removed.length, 0, "off removes nothing");
  assert.equal(all.kept.length, 4);
  // no wakes map: nothing removed, nothing kept as candidates
  const none = partitionBatch(events, undefined, "pi", "mention");
  assert.deepEqual(none, { kept: [], removed: [] });
});

// The grouping itself is unchanged: the newest briefing of a burst is the
// episode's payload (the filter decides WHETHER an event becomes an episode;
// grouping decides WHICH briefing survives — separate laws).
test("groupEpisodes: the newest briefing of a burst is the payload; foreign wakes dropped", () => {
  const events = [
    { seq: 1, kind: "task-moved", task: "T-1" },
    { seq: 2, kind: "task-moved", task: "T-1" },
  ];
  const wakes = {
    "1": { target: "pi", task: { key: "T-1" }, reason: { seq: 1, kind: "task-moved" } },
    "2": { target: "pi", task: { key: "T-1" }, reason: { seq: 2, kind: "task-moved" } },
  };
  const eps = groupEpisodes(events, wakes, "pi");
  const e = eps.get("pi|T-1");
  assert.equal(e.seq, 2);
  assert.equal(e.briefing.reason.seq, 2, "the freshest trigger is the payload");
});

// The filter's core law, end to end: a non-mention wake is suppressed —
// no session, counted (the context hook's visibility surface), cursor
// ADVANCES (a suppression is a processed event; the pull-side backstop
// carries it) — and the suppression never stamps the episode: a LATER
// mention for the same row still wakes, unimpeded (a suppression is not
// engagement).
test("wake_filter=mention: a non-mention wake is suppressed, counted, and never stamps the episode", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir(), { wakeFilter: "mention" });
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  // seq 2: a task-moved wake (the default kind) — NOT a mention.
  board.post(2, { task: "T-1", target: "pi" });
  await waitFor(() => w.cursor() === 2, 5000);
  assert.equal(del.calls.length, 0, "a non-mention wake does not start a session");
  const sup = w.drainSuppressed();
  assert.equal(sup.count, 1);
  assert.deepEqual(sup.keys, ["pi|T-1"]);
  assert.deepEqual(w.drainSuppressed(), { count: 0, keys: [] }, "draining resets the counter");

  // The suppression did NOT stamp: a later mention for the SAME row wakes.
  board.post(3, { task: "T-1", target: "pi", kind: "mentioned", commentId: 7 });
  await waitFor(() => del.calls.length === 1, 5000);
  assert.equal(del.calls[0].briefing.task?.key, "T-1");
  assert.equal(w.cursor(), 3);

  // The CARRIER shape (comment_id 0 — review assignment): suppressed too.
  // A bare kind check would have let it through (the two-shape bug).
  board.post(4, { task: "T-1", target: "pi", kind: "mentioned", commentId: 0 });
  await waitFor(() => w.cursor() === 4, 5000);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(del.calls.length, 1, "the carrier mention never reaches the session");
  const sup2 = w.drainSuppressed();
  assert.equal(sup2.count, 1);
  assert.deepEqual(sup2.keys, ["pi|T-1"]);

  await w.stop();
});

test("wake_filter=mention: a mention wake delivers as usual", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir(), { wakeFilter: "mention" });
  board.post(1, { task: "LIA-H" });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  board.post(2, { task: "T-1", target: "pi", kind: "mentioned", commentId: 7 });
  await waitFor(() => del.calls.length === 1, 5000);
  assert.equal(del.calls[0].briefing.reason.kind, "mentioned");
  assert.deepEqual(w.drainSuppressed(), { count: 0, keys: [] }, "a delivered mention suppresses nothing");

  await w.stop();
});

// The burst case under the filter-first ordering: a non-mention and a
// mention for one row land in ONE batch (posted synchronously while the
// poll is held). The non-mention is REMOVED before grouping (counted —
// decision #2's per-event grain), the mention becomes the episode, and the
// mention's OWN briefing is the payload — the move can never collapse the
// mention away, and the mention never rides in on the move's briefing.
test("wake_filter=mention: a burst containing a mention delivers with the mention's own payload", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir(), { wakeFilter: "mention" });
  board.post(1, { task: "LIA-H" });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  // Both posts land synchronously: one gen bump per post, but the held
  // poll's 5ms tick cannot fire between them — one batch carries both.
  board.post(2, { task: "T-1", target: "pi" }); // task-moved — suppressed
  board.post(3, { task: "T-1", target: "pi", kind: "mentioned", commentId: 7 }); // mentioned
  await waitFor(() => del.calls.length === 1 && w.cursor() === 3, 5000);
  assert.equal(del.calls.length, 1, "one episode, one session");
  assert.equal(del.calls[0].briefing.reason.kind, "mentioned",
    "the mention's OWN briefing is the payload (filter-first: the move was removed before grouping)");
  const sup = w.drainSuppressed();
  assert.equal(sup.count, 1, "the non-mention event of the burst is counted");
  assert.deepEqual(sup.keys, ["pi|T-1"]);

  await w.stop();
});

// The historical behavior is untouched: with the filter off (default, and
// explicit), every wake addressed to the agent delivers.
test("wake_filter off (default): every wake delivers — the historical behavior", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir());
  board.post(1, { task: "LIA-H" });
  w.start();
  await waitFor(() => w.cursor() === 1);
  await new Promise((r) => setTimeout(r, 10));

  board.post(2, { task: "T-1", target: "pi" }); // non-mention: delivers with the filter off
  await waitFor(() => del.calls.length === 1, 5000);
  assert.equal(w.wakeFilterMode(), "off");
  assert.deepEqual(w.drainSuppressed(), { count: 0, keys: [] });

  await w.stop();
});
// --- receipts (LIA-990): the watcher EMITS, the wiring posts --------------------
// Every decision point (delivered / skipped-stamped / suppressed-filter /
// failed) emits a receipt with the full field set: the watcher fills the
// identity fields (at/build/session/surfacing), the decision site supplies
// the fact. A receipt is an observability side-channel: a throwing sink
// must never touch the wake chain (the same discipline as the debug sink).
test("receipts: every decision point emits a receipt with the full field set", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const receipts = [];
  const w = makeWatcher(board, del, tmpDir(), {
    build: "0.2.0+test123",
    wakeFilter: "mention",
    receiptSink: (r) => receipts.push(r),
  });
  board.post(1, { task: "LIA-H" }); // history: baselined, not delivered
  w.start();
  // try/finally: a failing assert must still stop the watcher — a held
  // long-poll outliving its test leaves a pending promise that hangs
  // node --test forever (the freeze this row's first run hit).
  try {
    await waitFor(() => w.cursor() === 1);
    await new Promise((r) => setTimeout(r, 10));

    // delivered — a real-comment mention passes the filter (the engine's
    // mention shape: kind "mentioned" + data.comment_id > 0)
    board.post(2, { task: "T-1", target: "pi", kind: "mentioned", commentId: 100 });
    await waitFor(() => del.calls.length === 1);
    const delivered = receipts.find((r) => r.verdict === "delivered");
    assert.ok(delivered, "a delivered receipt is emitted");
    assert.equal(delivered.episode, "pi|T-1");
    assert.equal(delivered.seq, 2);
    assert.equal(delivered.build, "0.2.0+test123", "the build identifier rides the receipt");
    assert.ok(delivered.session, "the session identity rides the receipt");
    assert.equal(delivered.surfacing, "unknown", "surfacing is the session's to attest");
    assert.ok(typeof delivered.at === "string" && delivered.at.length > 0, "the board time rides");

    // skipped-stamped — a second event for the same episode inside the grace
    board.post(3, { task: "T-1", target: "pi", kind: "mentioned", commentId: 101 });
    await waitFor(() => receipts.some((r) => r.verdict === "skipped-stamped"));
    const skipped = receipts.find((r) => r.verdict === "skipped-stamped");
    assert.equal(skipped.episode, "pi|T-1");
    assert.equal(skipped.seq, 3);
    assert.equal(typeof skipped.ageMs, "number", "the stamp age rides");
    assert.equal(skipped.completed, true, "the completion flag rides");
    assert.equal(del.calls.length, 1, "the skip started no session");

    // suppressed-filter — a CARRIER mention (commentId 0) fails the filter
    board.post(4, { task: "T-2", target: "pi", kind: "mentioned", commentId: 0 });
    await waitFor(() => receipts.some((r) => r.verdict === "suppressed-filter"));
    const suppressed = receipts.find((r) => r.verdict === "suppressed-filter");
    assert.equal(suppressed.episode, "pi|T-2");
    assert.ok(suppressed.reason.includes("mention"), "the filter names itself");
    assert.equal(del.calls.length, 1, "the suppressed wake never delivered");
  } finally {
    await w.stop();
  }
});

test("receipts: a failed delivery emits a failed receipt naming the error", async () => {
  const board = makeStubBoard();
  const del = { fn: async () => { throw new Error("session host refused"); }, calls: [] };
  const receipts = [];
  const w = makeWatcher(board, del, tmpDir(), { receiptSink: (r) => receipts.push(r) });
  board.post(1, { task: "LIA-H" });
  w.start();
  try {
    await waitFor(() => w.cursor() === 1);
    await new Promise((r) => setTimeout(r, 10));
    board.post(2, { task: "T-1", target: "pi" });
    await waitFor(() => receipts.some((r) => r.verdict === "failed"));
    const failed = receipts.find((r) => r.verdict === "failed");
    assert.equal(failed.episode, "pi|T-1");
    assert.ok(failed.reason.includes("session host refused"), "the failure names itself");
  } finally {
    await w.stop();
  }
});

test("receipts: a throwing sink never touches the wake chain", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const w = makeWatcher(board, del, tmpDir(), {
    receiptSink: () => { throw new Error("sink exploded"); },
    startSink: () => { throw new Error("start sink exploded"); },
  });
  board.post(1, { task: "LIA-H" });
  w.start(); // the throwing startSink must not stop the start
  try {
    await waitFor(() => w.cursor() === 1);
    await new Promise((r) => setTimeout(r, 10));
    board.post(2, { task: "T-1", target: "pi" });
    await waitFor(() => del.calls.length === 1, 5000); // delivery succeeded despite the sink
  } finally {
    await w.stop();
  }
});

test("receipts: the start receipt fires once per start() with the full identity", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const starts = [];
  const w = makeWatcher(board, del, tmpDir(), {
    build: "0.2.0+test",
    wakeFilter: "mention",
    startSink: (r) => starts.push(r),
  });
  w.start();
  try {
    await waitFor(() => starts.length === 1);
    assert.equal(starts[0].agent, "pi");
    assert.equal(starts[0].wakeFilter, "mention");
    assert.equal(starts[0].build, "0.2.0+test");
    assert.equal(starts[0].pid, process.pid);
    assert.ok(starts[0].instance, "the instance identity rides");
    assert.ok(starts[0].at, "the board time rides");
  } finally {
    await w.stop();
  }
});

// --- multi-board (LIA-1243) -------------------------------------------------

// The multi-board stub: per-board event logs + a GLOBAL seq + a shared wakes
// map, behind the real server's two laws (verified live 2026-12-21): the
// feed is board-scoped (items = that board's events since `since`), but
// last_seq is the GLOBAL head. One stub instance serves every board; the
// watcher's per-feed loops poll it with their own board= param.
function makeMultiStubBoard() {
  const logs = new Map(); // board key -> events[]
  const wakes = {}; // seq -> briefing (global)
  let seq = 0;
  let down = false;
  let gen = 0;

  function post(board, opts) {
    seq++;
    const e = { seq, board, kind: opts.kind ?? "task-moved", task: opts.task, actor: "someone", data: {} };
    if (!logs.has(board)) logs.set(board, []);
    logs.get(board).push(e);
    if (opts.target) {
      const reason = { seq, kind: e.kind };
      if (opts.commentId !== undefined) {
        reason.data = { at: opts.target, comment_id: opts.commentId };
      }
      wakes[seq] = {
        target: opts.target,
        task: { key: opts.task, title: opts.task, status: "ready" },
        reason,
      };
    }
    gen++;
  }

  function globalHead() {
    let head = 0;
    for (const log of logs.values()) for (const e of log) if (e.seq > head) head = e.seq;
    return head;
  }

  function ok(items) {
    return {
      ok: true,
      status: 200,
      statusText: "OK",
      text: async () => JSON.stringify({ items, last_seq: globalHead(), wakes }),
    };
  }

  const fetchImpl = (url, opts) => {
    const since = parseInt(/since=(\d+)/.exec(url)?.[1] ?? "0", 10);
    const board = decodeURIComponent(/board=([^&]+)/.exec(url)?.[1] ?? "");
    return new Promise((resolve, reject) => {
      if (down) {
        reject(new Error("ECONNRESET (board down)"));
        return;
      }
      const log = () => logs.get(board) ?? [];
      const ready = log().filter((e) => e.seq > since);
      if (ready.length) {
        resolve(ok(ready));
        return;
      }
      const myGen = gen;
      const t = setInterval(() => {
        if (down) {
          clearInterval(t);
          reject(new Error("ECONNRESET (board down)"));
          return;
        }
        if (gen !== myGen) {
          clearInterval(t);
          resolve(ok(log().filter((e) => e.seq > since)));
        }
      }, 5);
      opts?.signal?.addEventListener("abort", () => {
        clearInterval(t);
        reject(new Error("aborted"));
      });
    });
  };

  return { post, setDown: (d) => (down = d), fetch: fetchImpl };
}

function makeMultiWatcher(stub, boards, del, stateDir, extra) {
  return createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "pi",
    boards,
    fetch: stub.fetch,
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

test("normalizeBoards: boards wins, legacy board fallback, empty shape (LIA-1243)", () => {
  assert.deepEqual(normalizeBoards(["a", "b"], "c"), ["a", "b"]);
  assert.deepEqual(normalizeBoards([], "c"), ["c"]);
  assert.deepEqual(normalizeBoards(undefined, " c "), ["c"]);
  assert.deepEqual(normalizeBoards(undefined, undefined), []);
  assert.deepEqual(normalizeBoards([" a ", "a", ""], undefined), ["a"]);
});

test("multi-board: an episode from each board injects (LIA-1243)", async () => {
  const dir = tmpDir();
  const stub = makeMultiStubBoard();
  const del = makeDeliverer();
  const w = makeMultiWatcher(stub, ["alpha", "beta"], del, dir);
  w.start();
  try {
    // History on both boards: baseline both feeds, deliver nothing.
    stub.post("alpha", { task: "LIA-HA" });
    stub.post("beta", { task: "LIA-HB" });
    await waitFor(() => w.cursors()["alpha"] >= 1 && w.cursors()["beta"] >= 1);
    assert.equal(del.calls.length, 0, "history is not a wake source");
    // A wake on each board: both inject, independently.
    stub.post("alpha", { task: "LIA-A1", target: "pi" });
    stub.post("beta", { task: "LIA-B1", target: "pi" });
    await waitFor(() => del.calls.length === 2);
    const keys = del.calls.map((c) => c.key).sort();
    assert.deepEqual(keys, ["pi|LIA-A1", "pi|LIA-B1"]);
    assert.ok(w.cursors()["alpha"] >= 2 && w.cursors()["beta"] >= 2, "both feeds consumed");
  } finally {
    await w.stop();
  }
});

test("multi-board: an idle board's cursor jump never eats another board's events (LIA-1243)", async () => {
  const dir = tmpDir();
  const stub = makeMultiStubBoard();
  const del = makeDeliverer();
  const w = makeMultiWatcher(stub, ["alpha", "beta"], del, dir);
  w.start();
  try {
    // Baseline both feeds on one shared history event.
    stub.post("alpha", { task: "LIA-H" });
    await waitFor(() => w.cursors()["beta"] >= 1);
    // Beta gets a wake while alpha stays idle: alpha's empty polls track the
    // global head, but beta's consumption is its own cursor — the wake lands.
    stub.post("beta", { task: "LIA-B", target: "pi" });
    await waitFor(() => del.calls.length === 1);
    assert.equal(del.calls[0].key, "pi|LIA-B");
    assert.ok(w.cursors()["beta"] >= 2, "beta consumed its own event");
  } finally {
    await w.stop();
  }
});

test("multi-board: the legacy single cursor seeds every board, once (LIA-1243)", async () => {
  const dir = tmpDir();
  // A legacy state dir: the old single-board watcher's cursor file at 50.
  persistCursor(dir, "watcher-cursor.json", 50);
  const stub = makeMultiStubBoard();
  // History straddling the legacy cursor: seqs 1-50 carry wakes for pi but
  // sit AT/BELOW the cursor — never replayed, on any board. 51-55 are
  // history above the cursor (no wakes), so the global seq passes 50.
  for (let i = 1; i <= 55; i++) {
    stub.post("alpha", { task: `LIA-H${i}`, target: i <= 50 ? "pi" : undefined });
  }
  const del = makeDeliverer();
  const w = makeMultiWatcher(stub, ["alpha", "beta"], del, dir);
  w.start();
  try {
    await waitFor(() => w.isLeader());
    await new Promise((r) => setTimeout(r, 80)); // let poll cycles pass
    assert.equal(del.calls.length, 0, "events at/below the legacy cursor are not replayed");
    // The legacy file is consumed — one-shot migration (renamed aside).
    assert.ok(!existsSync(join(dir, "watcher-cursor.json")), "the legacy file is gone");
    assert.ok(existsSync(join(dir, "watcher-cursor.json.legacy")), "the legacy file is renamed aside");
    // Alpha consumed the history above the cursor; beta's feed is empty.
    assert.ok(w.cursors()["alpha"] >= 55, "alpha consumed the history above the seed");
    // A new wake on beta (global seq > 55) delivers.
    stub.post("beta", { task: "LIA-NEW-B", target: "pi" });
    await waitFor(() => del.calls.length === 1);
    assert.equal(del.calls[0].key, "pi|LIA-NEW-B");
  } finally {
    await w.stop();
  }
});

test("multi-board: the wake filter applies per board identically (LIA-1243)", async () => {
  const dir = tmpDir();
  const stub = makeMultiStubBoard();
  const del = makeDeliverer();
  const w = makeMultiWatcher(stub, ["alpha", "beta"], del, dir, { wakeFilter: "mention" });
  w.start();
  try {
    stub.post("alpha", { task: "LIA-HA" });
    stub.post("beta", { task: "LIA-HB" });
    await waitFor(() => w.cursors()["alpha"] >= 1 && w.cursors()["beta"] >= 1);
    // Carrier mentions (commentId 0 — review assignment): suppressed on BOTH.
    stub.post("alpha", { task: "LIA-CARRIER-A", target: "pi", commentId: 0, kind: "mentioned" });
    stub.post("beta", { task: "LIA-CARRIER-B", target: "pi", commentId: 0, kind: "mentioned" });
    await new Promise((r) => setTimeout(r, 80)); // let the polls process them
    assert.equal(del.calls.length, 0, "carrier mentions never inject (either board)");
    // Real comment mentions: inject on both.
    stub.post("alpha", { task: "LIA-REAL-A", target: "pi", commentId: 7, kind: "mentioned" });
    stub.post("beta", { task: "LIA-REAL-B", target: "pi", commentId: 8, kind: "mentioned" });
    await waitFor(() => del.calls.length === 2);
    const keys = del.calls.map((c) => c.key).sort();
    assert.deepEqual(keys, ["pi|LIA-REAL-A", "pi|LIA-REAL-B"]);
  } finally {
    await w.stop();
  }
});

test("multi-board: one leader lock, N loops — a follower polls nothing (LIA-1243)", async () => {
  const dir = tmpDir();
  const stub = makeMultiStubBoard();
  const del1 = makeDeliverer();
  const del2 = makeDeliverer();
  const w1 = makeMultiWatcher(stub, ["alpha", "beta"], del1, dir);
  const w2 = makeMultiWatcher(stub, ["alpha", "beta"], del2, dir);
  w1.start();
  w2.start();
  try {
    await waitFor(() => w1.isLeader() !== w2.isLeader());
    const leader = w1.isLeader() ? w1 : w2;
    const follower = w1.isLeader() ? w2 : w1;
    const leadDel = leader === w1 ? del1 : del2;
    const followDel = leader === w1 ? del2 : del1;
    // Baseline the LEADER's feeds on history first (the follower never
    // polls): a wake posted before a feed's first poll would be baselined
    // past, not delivered.
    stub.post("alpha", { task: "LIA-H" });
    await waitFor(() => leader.cursors()["alpha"] >= 1);
    stub.post("alpha", { task: "LIA-LEAD-A", target: "pi" });
    stub.post("beta", { task: "LIA-LEAD-B", target: "pi" });
    await waitFor(() => leadDel.calls.length === 2);
    assert.equal(followDel.calls.length, 0, "the follower delivers nothing");
    // The owner file names the leader's boards (the forensics field).
    const owner = readLockOwner(dir);
    assert.deepEqual(owner?.boards, ["alpha", "beta"]);
  } finally {
    await w1.stop();
    await w2.stop();
  }
});

// --- the self-maintaining watch list -------------------------------
// The watcher reconciles its feeds against the config source on a timer (when
// reReadBoards is provided): a board the config adds starts being watched, a
// board it drops stops — no pi reload needed. These pin the pure plan and the
// apply: add/drop, fail-closed re-read, the never-empty guard, and the
// back-compat (absent reReadBoards → static watch list).

test("planReconcile: an identical list yields no churn", () => {
  const p = planReconcile(["alpha", "beta"], ["alpha", "beta"]);
  assert.deepEqual(p, { add: [], remove: [] });
});

test("planReconcile: a desired board the watcher does not hold is added (desired order)", () => {
  const p = planReconcile(["alpha"], ["beta", "alpha", "gamma"]);
  assert.deepEqual(p.add, ["beta", "gamma"]);
  assert.deepEqual(p.remove, []);
});

test("planReconcile: a held board the config dropped is removed", () => {
  const p = planReconcile(["alpha", "beta"], ["alpha"]);
  assert.deepEqual(p.add, []);
  assert.deepEqual(p.remove, ["beta"]);
});

test("planReconcile: add and remove together; empty/falsy entries ignored", () => {
  const p = planReconcile(["alpha", "beta", ""], ["alpha", "gamma", ""]);
  assert.deepEqual(p.add, ["gamma"]);
  assert.deepEqual(p.remove, ["beta"]);
});

// A reconcile watcher: boards=[alpha], a mutable desired list behind
// reReadBoards, short poll/abort bounds so held long-polls clean up fast.
function makeReconcileWatcher(board, del, stateDir, getDesired, withReRead = true) {
  return createWatcher({
    url: "http://stub-board",
    token: "t",
    agent: "pi",
    boards: ["alpha"],
    fetch: board.fetch,
    deliver: del.fn,
    longPollMs: 100,
    timeoutMs: 250,
    backoffBaseMs: 1,
    backoffMaxMs: 10,
    stateDir,
    sleep: fastSleep,
    ...(withReRead ? { reReadBoards: getDesired } : {}),
  });
}

test("reconcile: a config-added board starts being watched; a dropped board stops", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const dir = tmpDir();
  let desired = ["alpha"];
  const w = makeReconcileWatcher(board, del, dir, () => desired);
  try {
    w.start();
    assert.deepEqual(Object.keys(w.cursors()), ["alpha"], "starts watching alpha only");
    desired = ["alpha", "beta"];
    w.reconcileNow();
    assert.ok("beta" in w.cursors(), "the config-added board is watched after reconcile");
    assert.ok("alpha" in w.cursors(), "the standing board is kept");
    desired = ["alpha"];
    w.reconcileNow();
    assert.ok(!("beta" in w.cursors()), "the dropped board is no longer watched");
    assert.ok("alpha" in w.cursors(), "the standing board survives the drop");
  } finally {
    await w.stop();
  }
});

test("reconcile: a re-read error is fail-closed — the current feeds stand", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const dir = tmpDir();
  let boom = false;
  const w = makeReconcileWatcher(board, del, dir, () => {
    if (boom) throw new Error("bad config");
    return ["alpha", "beta"];
  });
  try {
    w.start();
    boom = true;
    w.reconcileNow();
    assert.deepEqual(Object.keys(w.cursors()), ["alpha"], "a failed re-read keeps the current feeds");
    boom = false;
    w.reconcileNow();
    assert.ok("beta" in w.cursors(), "a healthy re-read after the error reconciles");
  } finally {
    await w.stop();
  }
});

test("reconcile: never empties the watch list — the last feed stands", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const dir = tmpDir();
  let desired = ["alpha"];
  const w = makeReconcileWatcher(board, del, dir, () => desired);
  try {
    w.start();
    desired = []; // an empty watch list is an operator fix, not a silent stop
    w.reconcileNow();
    assert.deepEqual(Object.keys(w.cursors()), ["alpha"], "the last feed is never dropped");
  } finally {
    await w.stop();
  }
});

test("reconcile: a replacement (drop one board, add another) applies — a rename is not emptying", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const dir = tmpDir();
  let desired = ["alpha"];
  const w = makeReconcileWatcher(board, del, dir, () => desired);
  try {
    w.start();
    assert.deepEqual(Object.keys(w.cursors()), ["alpha"], "starts watching alpha");
    desired = ["beta"]; // a rename: drop alpha, add beta — the list stays non-empty
    w.reconcileNow();
    assert.ok("beta" in w.cursors(), "the replacement board is watched");
    assert.ok(!("alpha" in w.cursors()), "the renamed-away board is dropped");
  } finally {
    await w.stop();
  }
});

test("reconcile: absent reReadBoards disables it — reconcileNow is a no-op (back-compat)", async () => {
  const board = makeStubBoard();
  const del = makeDeliverer();
  const dir = tmpDir();
  const w = makeReconcileWatcher(board, del, dir, () => ["alpha"], false);
  try {
    w.start();
    w.reconcileNow(); // no-op: no reReadBoards
    assert.deepEqual(Object.keys(w.cursors()), ["alpha"], "the static watch list is unchanged");
  } finally {
    await w.stop();
  }
});
