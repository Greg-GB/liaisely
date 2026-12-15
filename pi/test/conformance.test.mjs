// conformance.test.mjs — the watcher conformance kit's pi runner
// (LIA-991, docs/watcher-conformance.md §8).
//
// The shared fixture corpus (docs/watcher-conformance/fixtures/*.json) is
// DATA: the same fixtures drive the opencode runner (opencode-plugin/tests/
// conformance.test.ts) and the hermes harness (hermes/test_conformance.py).
// This runner drives the REAL watcher (pi/watcher.ts, loaded via jiti like
// the sibling suite) against a scripted stub board with a fake clock and a
// recording, hold-gated deliverer, and asserts the corpus: the ordered
// deliveries, the per-event verdicts (the DOC-3 vocabulary, derived from the
// watcher's own debug marks), the final cursor, the session count, and the
// suppression count.
//
// Where this runner's observations differ from the opencode runner's, the
// fixture records it per-adapter (the divergence registry, contract §9):
// pi's inline loop commits the cursor after the batch settles (a mid-batch
// restart re-fetches the whole batch — F2) and cannot observe an in-flight
// episode (F5's verdict collapses into skipped-stamped). Behavior pinned
// here is the contract's; the labels are pi's.
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, readdirSync } from "node:fs";
import { join, dirname } from "node:path";
import { tmpdir } from "node:os";
import { fileURLToPath } from "node:url";
import { createJiti } from "jiti";

const here = dirname(fileURLToPath(import.meta.url));
const jiti = createJiti(import.meta.url);
const { createWatcher } = jiti(join(here, "..", "watcher.ts"));

const FIXTURES_DIR = join(here, "..", "..", "docs", "watcher-conformance", "fixtures");
const AGENT = "pi";

function loadFixtures() {
  return readdirSync(FIXTURES_DIR)
    .filter((f) => f.endsWith(".json"))
    .sort()
    .map((f) => substituteSelf(JSON.parse(readFileSync(join(FIXTURES_DIR, f), "utf8"))));
}

// The <self> parameterization (the runner contract, docs/watcher-conformance.md
// §8): every "<self>" string in the fixture (wake targets, reason data, event
// data) becomes THIS adapter's agent name — the fixture is target-agnostic
// data; each runner instantiates it for its own agent.
function substituteSelf(v) {
  if (typeof v === "string") return v.replaceAll("<self>", AGENT);
  if (Array.isArray(v)) return v.map((x) => substituteSelf(x));
  if (v && typeof v === "object") {
    const out = {};
    for (const [k, val] of Object.entries(v)) out[k] = substituteSelf(val);
    return out;
  }
  return v;
}

const fastSleep = (_ms) => new Promise((r) => setTimeout(r, 0));

async function waitFor(cond, timeoutMs = 5000) {
  const start = Date.now();
  while (!cond()) {
    if (Date.now() - start > timeoutMs) throw new Error("waitFor timed out");
    await new Promise((r) => setTimeout(r, 5));
  }
}

// The scripted board: the fixture's batches, served per the REST events face.
// A poll with nothing published yet returns the BASELINE head (the fresh
// install baselines to the feed head — the cold-replay law); later polls
// return every published event with seq > since plus its wakes; with nothing
// new the poll HOLDS (the long-poll) until a batch publishes or it aborts.
function makeScriptedBoard(fx) {
  let published = 0;
  let gen = 0;
  const head = () => (published ? fx.batches[published - 1].last_seq : fx.baseline_seq);
  const publishedEvents = () => {
    const out = [];
    for (let i = 0; i < published; i++) out.push(...fx.batches[i].events);
    return out.sort((a, b) => a.seq - b.seq);
  };
  const fetchImpl = (url, opts) => {
    const since = parseInt(/since=(\d+)/.exec(url)?.[1] ?? "0", 10);
    return new Promise((resolve, reject) => {
      let settled = false;
      const settle = (fn) => {
        if (settled) return;
        settled = true;
        fn();
      };
      const ready = publishedEvents().filter((e) => e.seq > since);
      if (ready.length || (!published && since < fx.baseline_seq)) {
        settle(() => resolve(ok(ready.length ? ready : [])));
        return;
      }
      const myGen = gen;
      const t = setInterval(() => {
        const now = publishedEvents().filter((e) => e.seq > since);
        if (now.length || gen !== myGen) {
          clearInterval(t);
          settle(() => resolve(ok(publishedEvents().filter((e) => e.seq > since))));
        }
      }, 5);
      opts?.signal?.addEventListener("abort", () => {
        clearInterval(t);
        settle(() => reject(new Error("aborted")));
      });
    });
  };
  function ok(items) {
    const wakes = {};
    for (const e of items) {
      for (const b of fx.batches) {
        const w = b.wakes[String(e.seq)];
        if (w) wakes[String(e.seq)] = w;
      }
    }
    return {
      ok: true,
      status: 200,
      statusText: "OK",
      text: async () => JSON.stringify({ items, last_seq: head(), wakes }),
    };
  }
  return { fetch: fetchImpl, publish: () => { published++; gen++; } };
}

// The verdict derivation (the runner contract, docs/watcher-conformance.md
// §7): from the watcher's own debug marks + the deliverer recorder.
function deriveVerdicts(dbg) {
  const out = {};
  for (const r of dbg) {
    const seq = typeof r.seq === "number" ? String(r.seq) : undefined;
    if (!seq) continue;
    if (r.deliver === true) out[seq] = "delivered";
    else if (r.deliver === false) out[seq] = "failed";
    else if (r.skip === "filter") out[seq] = "suppressed-filter";
    else if (r.skip === "in-queue") out[seq] = "skipped-same-turn";
    else if (r.skip === "stamped") out[seq] = r.completed === true ? "skipped-stamped" : "skipped-same-turn";
  }
  return out;
}

for (const fx of loadFixtures()) {
  const expected = fx.expect.pi;
  if (!expected) continue; // the class does not apply to this adapter (registry §9)

  test(`conformance [${fx.class}] ${fx.id}`, async () => {
    const dir = mkdtempSync(join(tmpdir(), "liaisely-conformance-pi-"));
    const board = makeScriptedBoard(fx);
    let clock = Date.parse(fx.batches[0].at);
    const dbg = [];
    const calls = [];
    const gates = [];
    let holdRemaining = fx.hold?.times ?? 0;
    let instance = 1;

    const deliver = (briefing, key, seq) => {
      calls.push({ seq, key: key.replaceAll("<self>", AGENT), instance });
      if (fx.hold && seq === fx.hold.seq && holdRemaining > 0) {
        holdRemaining--;
        return new Promise((resolve) => {
          gates.push(resolve);
        });
      }
    };

    const mk = () =>
      createWatcher({
        url: "http://stub-board",
        token: "t",
        agent: AGENT,
        board: "liaisely",
        fetch: board.fetch,
        deliver,
        longPollMs: 1000,
        timeoutMs: 3000,
        backoffBaseMs: 1,
        backoffMaxMs: 10,
        stateDir: dir,
        sleep: fastSleep,
        now: () => clock,
        wakeFilter: fx.config.wakeFilter,
        episodeWindowMs: fx.config.episodeWindowMs,
        postCompletionGraceMs: fx.config.postCompletionGraceMs,
        debug: (o) => dbg.push(o),
      });

    let w = mk();
    w.start();
    await waitFor(() => w.cursor() >= fx.baseline_seq);
    await new Promise((r) => setTimeout(r, 10));

    for (let i = 0; i < fx.batches.length; i++) {
      const batch = fx.batches[i];
      clock = Date.parse(batch.at);
      board.publish();
      const wait = batch.wait_after ?? {};
      if (wait.cursor_gte !== undefined) await waitFor(() => w.cursor() >= wait.cursor_gte);
      if (wait.deliveries_gte !== undefined) await waitFor(() => calls.length >= wait.deliveries_gte);
      if (wait.holds_gte !== undefined) await waitFor(() => gates.length >= wait.holds_gte);
      if (wait.settle_ms !== undefined) await new Promise((r) => setTimeout(r, wait.settle_ms));

      if (fx.restart && fx.restart.after_batch === i + 1) {
        // The abrupt restart: stop is synchronous — the in-flight gated
        // delivery is abandoned exactly as a process death abandons it.
        // pi's cursor law (D1): the stuck batch never committed, so the
        // restart re-fetches the WHOLE batch — the fixture's pi expects
        // record the re-delivery (registry §9).
        await w.stop();
        instance++;
        w = mk();
        w.start();
        await waitFor(() => calls.length > 0 || w.cursor() >= fx.baseline_seq);
      }
    }

    for (const g of gates) g();
    const fw = fx.final_wait ?? {};
    if (fw.cursor_gte !== undefined) await waitFor(() => w.cursor() >= fw.cursor_gte);
    if (fw.deliveries_gte !== undefined) await waitFor(() => calls.length >= fw.deliveries_gte);
    await new Promise((r) => setTimeout(r, 30));

    // --- the assertions, in the contract's order ---------------------------
    assert.deepEqual(
      calls.map((c) => ({ seq: c.seq, key: c.key, instance: c.instance })),
      expected.deliveries,
      `deliveries: ${JSON.stringify(calls)}`,
    );
    const verdicts = deriveVerdicts(dbg);
    assert.deepEqual(verdicts, expected.verdicts, `verdicts (observed ${JSON.stringify(verdicts)})`);
    assert.equal(w.cursor(), expected.cursor, `cursor: ${w.cursor()}`);
    assert.equal(calls.length, expected.sessions, "session count");
    assert.equal(w.drainSuppressed().count, expected.suppressed, "suppression count");

    await w.stop();
  });
}
