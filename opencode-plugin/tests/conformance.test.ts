// conformance.test.ts — the watcher conformance kit's opencode runner
// (LIA-991, docs/watcher-conformance.md §8).
//
// The shared fixture corpus (docs/watcher-conformance/fixtures/*.json) is
// DATA: the same fixtures drive the pi runner (pi/test/conformance.test.mjs)
// and the hermes harness (hermes/test_conformance.py). This runner drives
// the REAL watcher (createWatcher) against a scripted stub board with a fake
// clock and a recording, hold-gated deliverer, and asserts the corpus: the
// ordered deliveries, the per-event verdicts (the DOC-3 vocabulary, derived
// from the watcher's own debug marks), the final cursor, the session count,
// and the suppression count.
//
// The determinism rules are the runner contract's (docs/watcher-conformance.md
// §8): the fake clock is the fixture's only clock source; the hold gate counts
// deliverer CALLS; one watcher per fixture instance (the fan-out law is
// assumed healthy — the lock suites own that surface).
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync } from "node:fs";
import { readFileSync, readdirSync } from "node:fs";
import { join, dirname } from "node:path";
import { tmpdir } from "node:os";
import { fileURLToPath } from "node:url";
import { createWatcher, type WakeBriefing, type WakeEvent } from "../watcher.ts";
// The digest harness (the §5 overflow amendment's sink side): the REAL digest
// sink, from the adapter's own receipts module.
import { ReceiptSink, type DecisionReceipt } from "../receipts.ts";

const FIXTURES_DIR = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "docs", "watcher-conformance", "fixtures");
const AGENT = "opencode";

type WaitAfter = { cursor_gte?: number; deliveries_gte?: number; holds_gte?: number; abandoned_gte?: number; settle_ms?: number };
type FixtureBatch = {
  at: string;
  last_seq: number;
  events: WakeEvent[];
  wakes: Record<string, WakeBriefing>;
  wait_after?: WaitAfter;
};
type Fixture = {
  $schema: string;
  id: string;
  class: string;
  config: { wakeFilter?: "off" | "mention"; episodeWindowMs?: number; postCompletionGraceMs?: number; deliveryCeilingMs?: number };
  baseline_seq: number;
  batches: FixtureBatch[];
  restart?: { after_batch: number };
  hold?: { seq: number; times: number; frozen?: boolean };
  final_wait?: WaitAfter;
  expect: Record<string, {
    deliveries: Array<{ seq: number; key: string; instance: number }>;
    verdicts: Record<string, string>;
    cursor: number;
    sessions: number;
    suppressed: number;
  }>;
};

// The sink-side class (digest-fixture/v1): the busy-day seed spec + the
// per-adapter expect block. The shape is looser than the watcher Fixture —
// the digest harness reads the fields it drives.
type DigestAdapterExpect = {
  posts?: { min?: number; exactly?: number };
  splitVisible?: string;
  [k: string]: unknown;
};
type DigestFixture = {
  $schema: string;
  id: string;
  class: string;
  seed: {
    agent: string;
    day: string;
    count: number;
    seqBase: number;
    episodePattern: string;
    build: string;
    reason: string;
    verdicts: string[];
  };
  expect: {
    maxBodyBytes: number;
    digestCap: number;
    pi?: DigestAdapterExpect;
    hermes?: DigestAdapterExpect;
    opencode?: DigestAdapterExpect;
  };
};

function loadFixtures(): Fixture[] {
  return readdirSync(FIXTURES_DIR)
    .filter((f) => f.endsWith(".json"))
    .sort()
    .map((f) => substituteSelf(JSON.parse(readFileSync(join(FIXTURES_DIR, f), "utf8")) as Fixture))
    .filter((fx) => fx.$schema === "watcher-fixture/v1");
}

function loadDigestFixtures(): DigestFixture[] {
  return readdirSync(FIXTURES_DIR)
    .filter((f) => f.endsWith(".json"))
    .sort()
    .map((f) => substituteSelf(JSON.parse(readFileSync(join(FIXTURES_DIR, f), "utf8")) as DigestFixture))
    .filter((fx) => fx.$schema === "digest-fixture/v1");
}

// The <self> parameterization (the runner contract, docs/watcher-conformance.md
// §8): every "<self>" string in the fixture (wake targets, reason data, event
// data) becomes THIS adapter's agent name — the fixture is target-agnostic
// data; each runner instantiates it for its own agent.
function substituteSelf<T>(v: T): T {
  if (typeof v === "string") return v.replaceAll("<self>", AGENT) as unknown as T;
  if (Array.isArray(v)) return v.map((x) => substituteSelf(x)) as unknown as T;
  if (v && typeof v === "object") {
    const out: Record<string, unknown> = {};
    for (const [k, val] of Object.entries(v as Record<string, unknown>)) out[k] = substituteSelf(val);
    return out as T;
  }
  return v;
}

const fastSleep = (_ms: number) => new Promise<void>((r) => setTimeout(r, 0));

async function waitFor(cond: () => boolean, timeoutMs = 5000): Promise<void> {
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
function makeScriptedBoard(fx: Fixture) {
  let published = 0;
  let gen = 0;
  const head = () => (published ? fx.batches[published - 1].last_seq : fx.baseline_seq);
  const publishedEvents = (): WakeEvent[] => {
    const out: WakeEvent[] = [];
    for (let i = 0; i < published; i++) out.push(...fx.batches[i].events);
    return out.sort((a, b) => a.seq - b.seq);
  };
  const fetchImpl = (url: string, opts?: { signal?: AbortSignal }): Promise<any> => {
    const since = parseInt(/since=(\d+)/.exec(url)?.[1] ?? "0", 10);
    return new Promise((resolve, reject) => {
      let settled = false;
      const settle = (fn: () => void) => {
        if (settled) return;
        settled = true;
        fn();
      };
      const ready = publishedEvents().filter((e) => e.seq > since);
      if (ready.length || (!published && since < fx.baseline_seq)) {
        // The baseline poll: the fresh install's first fetch — the feed head,
        // no items (history is not a wake).
        if (!published && since < fx.baseline_seq) {
          settle(() => resolve(ok([])));
        } else {
          settle(() => resolve(ok(ready)));
        }
        return;
      }
      // Hold the long-poll until a new batch publishes after `since`.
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
  function ok(items: WakeEvent[]) {
    const wakes: Record<string, WakeBriefing> = {};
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
  return { fetch: fetchImpl as unknown as typeof fetch, publish: () => { published++; gen++; } };
}

// The verdict derivation (the runner contract, docs/watcher-conformance.md
// §7): from the watcher's own debug marks + the deliverer recorder.
function deriveVerdicts(dbg: Array<Record<string, unknown>>, deliveredSeqs: Set<number>): Record<string, string> {
  const out: Record<string, string> = {};
  for (const r of dbg) {
    // The batch-level suppression record (the opencode shape): the per-event
    // filter marks arrive as one batch record carrying suppressed_detail —
    // handled BEFORE the per-event seq guard (the batch record has no seq).
    if (Array.isArray(r.suppressed_detail)) {
      for (const d of r.suppressed_detail as Array<{ seq?: number }>) {
        if (typeof d?.seq === "number") out[String(d.seq)] = "suppressed-filter";
      }
    }
    const seq = typeof r.seq === "number" ? String(r.seq) : undefined;
    if (!seq) continue;
    if (r["deliver"] === true) out[seq] = "delivered";
    else if (r["deliver"] === false) out[seq] = "failed";
    else if (r.skip === "filter") out[seq] = "suppressed-filter";
    else if (r.skip === "in-queue") out[seq] = "skipped-same-turn";
    else if (r.skip === "stamped") out[seq] = r.completed === true ? "skipped-stamped" : "skipped-same-turn";
  }
  return out;
}

for (const fx of loadFixtures()) {
  const expected = fx.expect.opencode;
  if (!expected) continue; // the class does not apply to this adapter (registry §9)

  test(`conformance [${fx.class}] ${fx.id}`, async () => {
    const dir = mkdtempSync(join(tmpdir(), "liaisely-conformance-oc-"));
    const board = makeScriptedBoard(fx);
    let clock = Date.parse(fx.batches[0].at);
    const dbg: Array<Record<string, unknown>> = [];
    const calls: Array<{ seq: number; key: string; instance: number }> = [];
    const gates: Array<() => void> = [];
    let holdRemaining = fx.hold?.times ?? 0;
    let instance = 1;

    const deliver = (briefing: WakeBriefing, key: string, seq: number) => {
      calls.push({ seq, key: key.replaceAll("<self>", AGENT), instance });
      if (fx.hold && seq === fx.hold.seq && holdRemaining > 0) {
        holdRemaining--;
        return new Promise<void>((resolve) => {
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
        // The fixture's config vocabulary ("off" | "mention") is the shared
        // DATA shape (pi + hermes accept it natively); this adapter's option
        // type is narrower ("mention" | undefined — the watcher normalizes
        // anything else to off, watcher.ts), so the runner maps the shared
        // vocabulary onto the adapter's option surface.
        wakeFilter: fx.config.wakeFilter === "mention" ? "mention" : undefined,
        episodeWindowMs: fx.config.episodeWindowMs,
        postCompletionGraceMs: fx.config.postCompletionGraceMs,
        // The watchdog ceiling (registry D6 — opencode only): the fixture's
        // value is REAL milliseconds (the watchdog is a real-time race, the
        // one real-time element of the suite); the frozen-session fixture
        // sets a small ceiling so the abandonment is fast and deterministic.
        deliveryCeilingMs: fx.config.deliveryCeilingMs,
        debug: (o) => dbg.push(o),
      });

    let w = mk();
    w.start();
    // The fresh install baselines to the feed head (the cold-replay law).
    await waitFor(() => w.cursor() >= fx.baseline_seq);
    await new Promise((r) => setTimeout(r, 10)); // let the next poll attach

    for (let i = 0; i < fx.batches.length; i++) {
      const batch = fx.batches[i];
      clock = Date.parse(batch.at);
      board.publish();
      const wait = batch.wait_after ?? {};
      if (wait.cursor_gte !== undefined) await waitFor(() => w.cursor() >= wait.cursor_gte!);
      if (wait.deliveries_gte !== undefined) await waitFor(() => calls.length >= wait.deliveries_gte!);
      if (wait.holds_gte !== undefined) await waitFor(() => gates.length >= wait.holds_gte!);
      // The watchdog abandonment predicate (the frozen-session class): the
      // count of deliver:false marks carrying the watchdog flag.
      if (wait.abandoned_gte !== undefined)
        await waitFor(
          () => dbg.filter((r) => r["deliver"] === false && r.watchdog === true).length >= wait.abandoned_gte!,
        );
      if (wait.settle_ms !== undefined) await new Promise((r) => setTimeout(r, wait.settle_ms));

      if (fx.restart && fx.restart.after_batch === i + 1) {
        // The abrupt restart: stop is synchronous — the in-flight gated
        // delivery is abandoned exactly as a process death abandons it.
        w.stop();
        instance++;
        w = mk();
        w.start();
        await waitFor(() => w.cursor() >= fx.baseline_seq || calls.length > 0);
      }
    }

    // Release every hold (the sessions "complete") — UNLESS the fixture's
    // hold is frozen: a frozen hold is never released (the frozen-session
    // class — the delivery hangs until the watchdog ceiling abandons it).
    if (!fx.hold?.frozen) for (const g of gates) g();
    const fw = fx.final_wait ?? {};
    if (fw.cursor_gte !== undefined) await waitFor(() => w.cursor() >= fw.cursor_gte!);
    if (fw.deliveries_gte !== undefined) await waitFor(() => calls.length >= fw.deliveries_gte!);
    await new Promise((r) => setTimeout(r, 30)); // let the last marks land

    // --- the assertions, in the contract's order ---------------------------
    const deliveredSeqs = new Set(calls.map((c) => c.seq));
    assert.deepEqual(
      calls.map((c) => ({ seq: c.seq, key: c.key, instance: c.instance })),
      expected.deliveries,
      `deliveries: ${JSON.stringify(calls)}`,
    );
    const verdicts = deriveVerdicts(dbg, deliveredSeqs);
    assert.deepEqual(verdicts, expected.verdicts, `verdicts (observed ${JSON.stringify(verdicts)})`);
    assert.equal(w.cursor(), expected.cursor, `cursor: ${w.cursor()}`);
    assert.equal(calls.length, expected.sessions, "session count");
    assert.equal(w.suppressedCount(), expected.suppressed, "suppression count");

    await w.stop();
  });
}

// --- the digest-overflow class (digest-fixture/v1, §8) --------------------------------
//
// The SINK side of the §5 overflow amendment (DOC-3 v4): materialize the
// fixture's busy-day seed into the adapter's buffer (the §8 materialization
// law — identical across the three runners, through the adapter's own emit
// path), run the REAL digest entry point (ReceiptSink.maybeDigest) with a
// stub board, and assert the per-adapter expect block: opencode's transport
// is the OVERFLOW NOTE — one postable body listing what fits, the remainder
// staying buffered to ride the next digest.

function materializeDigestSeed(fx: DigestFixture): DecisionReceipt[] {
  const s = fx.seed;
  const out: DecisionReceipt[] = [];
  for (let i = 0; i < s.count; i++) {
    const verdict = s.verdicts[i % s.verdicts.length] as DecisionReceipt["verdict"];
    out.push({
      receipt: 1,
      episode: s.episodePattern.replaceAll("{i}", String(i)),
      seq: s.seqBase + i,
      verdict,
      completed: verdict === "delivered",
      session: null,
      build: s.build,
      at: `${s.day}T12:00:00.000Z`,
      reason: s.reason,
      surfacing: "unknown",
    });
  }
  return out;
}

for (const fx of loadDigestFixtures()) {
  const expected = fx.expect.opencode;
  if (!expected) continue; // the class does not apply to this adapter (registry §9)

  test(`conformance [${fx.class}] ${fx.id} — the §5 overflow note`, async () => {
    const dir = mkdtempSync(join(tmpdir(), "liaisely-conformance-oc-digest-"));
    const seed = materializeDigestSeed(fx);
    const posts: string[] = [];
    const fixedMs = Date.parse(`${fx.seed.day}T12:00:00.000Z`);
    const sink = new ReceiptSink({
      url: "http://board.invalid",
      token: "<fixture>",
      agent: AGENT,
      board: "liaisely",
      row: "digest-carrier",
      build: fx.seed.build,
      instance: "1:test",
      wakeFilter: "off",
      stateDir: dir,
      fetch: (async (_url: string, init?: { method?: string; body?: string }) => {
        if (init?.method === "POST" && init.body) {
          posts.push(JSON.parse(init.body).body as string);
          return { ok: true, json: async () => ({}) };
        }
        return { ok: true, json: async () => ({ items: [], next_cursor: "" }) };
      }) as unknown as typeof fetch,
      now: () => fixedMs,
      debug: () => {},
    });

    // The seed through the adapter's own emit path (the §8 materialization law).
    for (const rec of seed) sink.emit(rec);

    await sink.maybeDigest(true);

    // Exactly one digest post for the day (opencode's transport: the capped
    // single body + the overflow note — NOT a series).
    assert.equal(posts.length, expected.posts?.exactly ?? 1, `posts: ${posts.length}`);
    const body = posts[0];

    // Postable: the board's cap (UTF-16 code units — the adapter's measure —
    // and UTF-8 bytes) and the digest's own cap.
    assert.ok(Buffer.byteLength(body, "utf8") <= fx.expect.maxBodyBytes,
      `body must be postable (<= ${fx.expect.maxBodyBytes} bytes), got ${Buffer.byteLength(body, "utf8")}`);
    assert.ok(body.length <= fx.expect.digestCap,
      `body must respect the digest cap (${fx.expect.digestCap}), got ${body.length}`);

    // The header + the visible split (the overflow note).
    assert.ok(body.startsWith(String(expected.headerPrefix)), "the digest header");
    const m = body.match(/… (\d+) more receipt\(s\) buffered/);
    assert.ok(m, "the overflow note is present");
    const nOverflow = parseInt(m[1], 10);
    assert.ok(body.includes(String(expected.overflowMarker)),
      "the overflow note names the next digest");
    assert.ok(nOverflow > 0, "a busy day overflows — the note is not decorative");

    // listed + overflow = the seed — nothing silently dropped.
    const listed = body.split("\n")
      .filter((l) => l.startsWith('{"receipt"'))
      .map((l) => JSON.parse(l) as DecisionReceipt);
    assert.equal(listed.length + nOverflow, seed.length,
      `listed (${listed.length}) + overflow (${nOverflow}) != seed (${seed.length})`);
    const seqs = listed.map((r) => r.seq);
    assert.deepEqual(seqs, [...seqs].sort((a, b) => a - b), "listed receipts are in seq order");

    // The remainder stays buffered — it rides the NEXT digest (the overflow
    // law), and it is the seq-ordered TAIL of the seed.
    const remaining = sink.loadBuffer();
    assert.equal(remaining.length, nOverflow, `remainder buffered: ${remaining.length}`);
    const base = fx.seed.seqBase;
    assert.deepEqual(remaining.map((r) => r.seq),
      Array.from({ length: nOverflow }, (_, j) => base + listed.length + j),
      "the remainder is the seed's tail");
  });
}
