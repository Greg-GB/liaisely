// receipts.test.ts — the wake-chain receipt contract's pure surface
// (DOC-3 settled v1 — LIA-990): the attention summary's shape (the P
// segment only when non-zero — the sign-off amendment), the verdict
// grouping, the receipt-line parser, the digest renderer (seq order, the
// surfacing fold, the overflow law), the build identity resolver, and the
// sink's carrier mechanics (buffer, start receipt, landing spot, the
// day-marker gate, the atomic day claim, the subtractive clear — the
// racing-append pin, the fold, the failed-post retry).
//
// The board is stubbed (an in-memory fetch that records POSTs and serves
// seeded comments), the clock is injectable, so the suite drives the real
// sink with no network.
import { test } from "node:test";
import assert from "node:assert/strict";
import { appendFileSync, existsSync, mkdtempSync, unlinkSync } from "node:fs";
import { join } from "node:path";
import { tmpdir } from "node:os";
import {
  ReceiptSink,
  attentionSummary,
  claimDigestDay,
  parseReceiptLines,
  pruneDigestClaims,
  readReceiptBuffer,
  readReceiptsMarker,
  releaseDigestDay,
  renderDigest,
  resolveBuildId,
  utcDay,
  verdictCounts,
  type DecisionReceipt,
  type ReceiptSinkOptions,
  type ReceiptSurfacing,
} from "../receipts.ts";

function tmpDir(): string {
  return mkdtempSync(join(tmpdir(), "liaisely-receipts-"));
}

// --- the pure helpers ---------------------------------------------------------

test("utcDay: the UTC day key of a timestamp (the digest's day marker)", () => {
  assert.equal(utcDay(Date.parse("2026-12-15T00:00:00.000Z")), "2026-12-15");
  assert.equal(utcDay(Date.parse("2026-12-15T23:59:59.999Z")), "2026-12-15");
  assert.equal(utcDay(Date.parse("2026-12-16T00:00:00.000Z")), "2026-12-16");
});

test("attentionSummary: the verdict group, then surfacing + build-skew; the P segment only when non-zero (§5, as amended)", () => {
  // Zero suppressed: no P segment (a permanent zero segment is noise).
  const zero = attentionSummary({
    delivered: 3,
    skipped: 1,
    failed: 0,
    suppressed: 0,
    surfacingUnknowns: 2,
    buildSkew: 1,
  });
  assert.equal(zero, "3 delivered / 1 skipped / 0 failed · surfacing-unknowns: 2 · build-skew episodes: 1");
  // Non-zero suppressed: the P segment appears (a suppression spike is signal).
  const withP = attentionSummary({
    delivered: 3,
    skipped: 1,
    failed: 2,
    suppressed: 7,
    surfacingUnknowns: 0,
    buildSkew: 0,
  });
  assert.equal(withP, "3 delivered / 1 skipped / 2 failed / 7 suppressed · surfacing-unknowns: 0 · build-skew episodes: 0");
});

test("verdictCounts: the four groups — both skip classes count as skipped (§5)", () => {
  const receipts: DecisionReceipt[] = [
    mk("delivered", 1),
    mk("delivered", 2),
    mk("skipped-stamped", 3),
    mk("skipped-same-turn", 4),
    mk("failed", 5),
    mk("suppressed-filter", 6),
    mk("suppressed-filter", 7),
    mk("suppressed-filter", 8),
  ];
  assert.deepEqual(verdictCounts(receipts), { delivered: 2, skipped: 2, failed: 1, suppressed: 3 });
});

function mk(verdict: DecisionReceipt["verdict"], seq: number): DecisionReceipt {
  return {
    receipt: 1,
    episode: `opencode|T-${seq}`,
    seq,
    verdict,
    completed: verdict === "delivered",
    session: null,
    build: "b@1",
    at: "2026-12-15T00:00:00.000Z",
    reason: "test",
  };
}

test("parseReceiptLines: receipt objects out; prose, fences, and torn lines skip", () => {
  const body = [
    "**Receipt digest — opencode · 2026-12-15** (receipt schema 1, DOC-3 settled v1)",
    "",
    "1 delivered / 0 skipped / 0 failed · surfacing-unknowns: 1 · build-skew episodes: 0",
    '{"receipt":1,"episode":"opencode|T-1","seq":2,"verdict":"delivered","completed":true,"session":null,"build":"b@1","at":"2026-12-15T00:00:01Z","reason":"ok"}',
    "```",
    '{"receipt":1,"kind":"start","agent":"opencode"}',
    "```",
    "{not json — a torn write",
    '{"receipt":2,"kind":"start"}', // a future schema — not ours to parse
    '{"hello":"world"}', // not a receipt
  ].join("\n");
  const out = parseReceiptLines(body);
  assert.equal(out.length, 1, "only the schema-1 line parses");
  assert.equal(out[0].episode, "opencode|T-1");
  assert.equal(out[0].seq, 2);
  // The empty body and a prose-only body parse to nothing (never throws).
  assert.deepEqual(parseReceiptLines(""), []);
  assert.deepEqual(parseReceiptLines("just prose"), []);
});

test("renderDigest: seq order, the surfacing fold, the unknowns + build-skew counts (§3/§5)", () => {
  const receipts: DecisionReceipt[] = [
    { ...mk("delivered", 9), episode: "opencode|T-9", build: "b@2" },
    { ...mk("delivered", 2), episode: "opencode|T-2", build: "b@1" },
    { ...mk("failed", 5), episode: "opencode|T-5", build: "b@1" },
  ];
  const surfacing = new Map<string, { surfacing: ReceiptSurfacing; at: string }>([
    // The attestation reconciles seq 2; seq 5 and 9 stay unknown.
    ["opencode|T-2|2", { surfacing: "confirmed" as const, at: "2026-12-15T00:01:00Z" }],
  ]);
  const { body, listed, listedReceipts, overflow } = renderDigest({
    agent: "opencode",
    day: "2026-12-15",
    receipts,
    surfacing,
    latestStartBuild: "b@1",
  });
  assert.equal(listed, 3);
  assert.equal(overflow.length, 0);
  // The listed receipts are the objects behind the count — the digest clear
  // subtracts exactly these keys.
  assert.deepEqual(listedReceipts.map((r) => r.seq), [2, 5, 9]);
  // Seq order: 2, 5, 9.
  const lines = body.split("\n").filter((l) => l.startsWith("{"));
  assert.deepEqual(
    lines.map((l) => JSON.parse(l).seq),
    [2, 5, 9],
    "the digest lists receipts in seq order",
  );
  // The counts: 2 delivered / 0 skipped / 1 failed; unknowns = 2 (5, 9);
  // build-skew = 1 (seq 9's build b@2 differs from the latest start b@1).
  assert.match(body, /2 delivered \/ 0 skipped \/ 1 failed/);
  assert.match(body, /surfacing-unknowns: 2/);
  assert.match(body, /build-skew episodes: 1/);
  // The folded receipt carries its attestation.
  const r2 = JSON.parse(lines[0]);
  assert.equal(r2.surfacing, "confirmed");
});

test("renderDigest: the overflow law — a too-large digest lists what fits and reports the remainder (§5)", () => {
  // ~4KB receipts × 30 > the 60KB body cap: the digest lists the recent
  // receipts that fit and reports the overflow (the remainder rides the
  // NEXT digest — the buffer is not lost).
  const receipts: DecisionReceipt[] = [];
  for (let i = 0; i < 30; i++) {
    receipts.push({ ...mk("delivered", i + 1), reason: "x".repeat(4000) });
  }
  const { body, listed, listedReceipts, overflow } = renderDigest({
    agent: "opencode",
    day: "2026-12-15",
    receipts,
    surfacing: new Map(),
    latestStartBuild: null,
  });
  assert.ok(listed > 0 && listed < 30, `some receipts listed, some overflowed (listed=${listed})`);
  assert.equal(listed + overflow.length, 30, "nothing lost — listed + overflow = the buffer");
  assert.equal(listedReceipts.length, listed, "the listed receipts are the objects behind the count");
  assert.ok(body.length <= 65536, "the body stays inside the comment cap");
  assert.match(body, /more receipt\(s\) buffered/, "the overflow is reported");
  // The overflow is the TAIL (the seq order is preserved; the next digest
  // carries the remainder).
  assert.deepEqual(
    overflow.map((r) => r.seq),
    receipts.slice(listed).map((r) => r.seq),
  );
});

test("resolveBuildId: <adapter>@<version>[+<vcs>] — +dev when no stamp (§4)", () => {
  // From the plugin's own directory: package.json 0.2.0 + the repo's git
  // stamp (or +dev when the tree carries none — a release tarball).
  const id = resolveBuildId("opencode-plugin");
  assert.match(id, /^opencode-plugin@\d+\.\d+\.\d+(\+[0-9a-f]{12}|\+dev)$/);
  // An explicit baseDir without a package.json or a repo degrades, never
  // throws: 0.0.0+dev is the honest empty shape.
  const empty = resolveBuildId("hermes-watcher", tmpDir());
  assert.equal(empty, "hermes-watcher@0.0.0+dev");
});

// --- the sink ------------------------------------------------------------------

// The stubbed board for the sink: POST comments are recorded per row; GET
// serves the seeded comments newest-first (the API's order).
function makeSinkFetch(seeded: Record<string, string[]> = {}) {
  const comments: Record<string, string[]> = { ...seeded };
  const posts: Array<{ row: string; body: string }> = [];
  let failNext = false;
  const fetchImpl = async (url: string, init?: { method?: string; body?: string }) => {
    const path = String(url).replace(/^https?:\/\/[^/]+/, "");
    const row = /\/tasks\/([^/]+)\/comments/.exec(path)?.[1] ?? "";
    if ((init?.method ?? "GET") === "POST") {
      if (failNext) {
        failNext = false;
        throw new Error("ECONNRESET (board down)");
      }
      const body = JSON.parse(init?.body ?? "{}").body ?? "";
      (comments[row] ??= []).push(body);
      posts.push({ row, body });
      return { ok: true, status: 201, json: async () => ({ id: comments[row].length }) };
    }
    const items = [...(comments[row] ?? [])]
      .reverse()
      .map((body, i) => ({ id: i + 1, body, actor: "opencode", at: "2026-12-15T00:00:00Z" }));
    return { ok: true, status: 200, json: async () => ({ items }) };
  };
  return {
    comments,
    posts,
    fetch: fetchImpl as unknown as typeof fetch,
    fail: () => (failNext = true),
  };
}

function makeSink(over: Partial<ReceiptSinkOptions> & { stateDir: string; fetch: typeof fetch }) {
  let clock = Date.parse("2026-12-15T12:00:00Z");
  const debugged: Array<Record<string, unknown>> = [];
  const sink = new ReceiptSink({
    url: "http://stub-board",
    token: "t",
    agent: "opencode",
    board: "liaisely",
    row: "LIA-R",
    build: "opencode-plugin@0.2.0+cafe1234",
    instance: "42:abc",
    wakeFilter: "mention",
    now: () => clock,
    debug: (o) => debugged.push(o),
    ...over,
  });
  return { sink, clock: () => clock, setClock: (ms: number) => (clock = ms), debugged };
}

test("sink.emit: decision receipts buffer (jsonl); torn lines cost the line, never the buffer (§5)", () => {
  const dir = tmpDir();
  const board = makeSinkFetch();
  const { sink } = makeSink({ stateDir: dir, fetch: board.fetch });
  sink.emit(mk("delivered", 2));
  sink.emit({ ...mk("failed", 5), episode: "opencode|T-5" });
  // The buffer file is the file's own words: append-only jsonl.
  const buffered = readReceiptBuffer(dir);
  assert.equal(buffered.length, 2);
  assert.equal(buffered[0].verdict, "delivered");
  assert.equal(buffered[1].verdict, "failed");
  // A torn line (a crash mid-append) costs the line, never the buffer.
  appendFileSync(join(dir, "receipts.jsonl"), '{"receipt":1,"episode":"openc');
  const after = readReceiptBuffer(dir);
  assert.equal(after.length, 2, "the torn line skips");
  // A missing dir reads as an empty buffer (a fresh state dir).
  assert.deepEqual(readReceiptBuffer(join(dir, "nope")), []);
});

test("sink.emitStart: the start receipt posts IMMEDIATELY — own comment, full field set (§4)", () => {
  const dir = tmpDir();
  const board = makeSinkFetch();
  const { sink } = makeSink({ stateDir: dir, fetch: board.fetch });
  sink.emitStart();
  return new Promise<void>((resolve) => setImmediate(() => setImmediate(resolve))).then(() => {
    assert.equal(board.posts.length, 1);
    assert.equal(board.posts[0].row, "LIA-R");
    const r = JSON.parse(board.posts[0].body);
    assert.equal(r.receipt, 1);
    assert.equal(r.kind, "start");
    assert.equal(r.agent, "opencode");
    assert.equal(r.instance, "42:abc");
    assert.equal(r.wakeFilter, "mention");
    assert.equal(r.build, "opencode-plugin@0.2.0+cafe1234");
    assert.equal(r.board, "liaisely");
    assert.equal(typeof r.pid, "number");
    assert.equal(r.at, "2026-12-15T12:00:00.000Z");
    // The start receipt is NOT buffered (it posts immediately — §4).
    assert.deepEqual(readReceiptBuffer(dir), []);
  });
});

test("sink.landingSpot: the failed verdict lands on the TARGET row's thread (§6); no row named → nowhere to land", async () => {
  const dir = tmpDir();
  const board = makeSinkFetch();
  const { sink } = makeSink({ stateDir: dir, fetch: board.fetch });
  sink.landingSpot("T-9", "opencode|T-9", 7, Object.assign(new Error("host exploded"), { name: "DeliveryCeiling" }));
  await new Promise<void>((resolve) => setImmediate(() => setImmediate(resolve)));
  assert.equal(board.posts.length, 1);
  assert.equal(board.posts[0].row, "T-9", "the landing spot is the target's thread");
  assert.match(board.posts[0].body, /episode opencode\|T-9/);
  assert.match(board.posts[0].body, /seq 7/);
  assert.match(board.posts[0].body, /DeliveryCeiling/, "the error class is named");
  // No row named: nowhere to land — no post, no throw (the digest counts it).
  board.posts.length = 0;
  sink.landingSpot("", "opencode|T-9", 8, new Error("x"));
  await new Promise<void>((resolve) => setImmediate(() => setImmediate(resolve)));
  assert.equal(board.posts.length, 0);
});

test("sink.maybeDigest: once per UTC day — the marker gates, the buffer clears, a failed post retries (§5)", async () => {
  const dir = tmpDir();
  const board = makeSinkFetch();
  const { sink, setClock } = makeSink({ stateDir: dir, fetch: board.fetch });
  sink.emit(mk("delivered", 2));
  sink.emit({ ...mk("failed", 5), episode: "opencode|T-5" });

  // Not the leader: no digest (the caller gates on leadership).
  await sink.maybeDigest(false);
  assert.equal(board.posts.length, 0);

  // The leader, first tick of the day: the digest posts.
  await sink.maybeDigest(true);
  assert.equal(board.posts.length, 1);
  assert.equal(board.posts[0].row, "LIA-R");
  const digest = board.posts[0].body;
  assert.match(digest, /\*\*Receipt digest — opencode · 2026-12-15\*\*/);
  assert.match(digest, /1 delivered \/ 0 skipped \/ 1 failed/);
  assert.doesNotMatch(digest, /suppressed/);
  // The marker is written; the buffer is cleared.
  assert.equal(readReceiptsMarker(dir), "2026-12-15");
  assert.deepEqual(readReceiptBuffer(dir), []);

  // The same day again: the marker gates — no second post.
  await sink.maybeDigest(true);
  assert.equal(board.posts.length, 1);

  // The next UTC day, nothing buffered: the digest is not a heartbeat.
  setClock(Date.parse("2026-12-16T00:00:01Z"));
  await sink.maybeDigest(true);
  assert.equal(board.posts.length, 1);

  // The next day WITH receipts: the digest posts again.
  sink.emit(mk("delivered", 9));
  await sink.maybeDigest(true);
  assert.equal(board.posts.length, 2);
  assert.equal(readReceiptsMarker(dir), "2026-12-16");

  // A failed post keeps the buffer and leaves the marker unwritten (the
  // next tick retries — the (agent, seq, schema) keying is replay-safe).
  setClock(Date.parse("2026-12-17T00:00:01Z"));
  sink.emit(mk("delivered", 11));
  board.fail();
  await sink.maybeDigest(true);
  assert.equal(readReceiptsMarker(dir), "2026-12-16", "the marker stays on the last SUCCESSFUL post");
  assert.equal(readReceiptBuffer(dir).length, 1, "the buffer survives the failed post");
  board.posts.length = 0;
  await sink.maybeDigest(true); // the retry
  assert.equal(board.posts.length, 1);
  assert.equal(readReceiptsMarker(dir), "2026-12-17");
  assert.deepEqual(readReceiptBuffer(dir), []);
});

// --- the race laws (the PR #20 precedent, ported) ----------------------------------

test("sink.maybeDigest: a receipt appended during the fold+post window SURVIVES the clear (the subtractive-clear pin)", async () => {
  // The fold+post window is real across awaits, and the blind truncate wiped
  // a decision landing inside it silently (not overflow, never listed, its
  // emit had succeeded). The clear is SUBTRACTIVE: only the LISTED
  // (episode, seq) keys drop — in-window arrivals survive and ride the next
  // digest.
  const dir = tmpDir();
  const board = makeSinkFetch();
  let raced = false;
  const racingFetch = (async (url: string, init?: { method?: string; body?: string }) => {
    const res = await board.fetch(url, init);
    if (!raced && (init?.method ?? "GET") === "POST") {
      raced = true;
      // The watcher thread's exact shape: a decision lands inside the window
      // (the append is synchronous — the buffer holds it before the clear
      // re-reads).
      appendFileSync(join(dir, "receipts.jsonl"), JSON.stringify(mk("delivered", 3)) + "\n");
    }
    return res;
  }) as unknown as typeof fetch;
  const { sink, setClock } = makeSink({ stateDir: dir, fetch: racingFetch });
  sink.emit(mk("delivered", 2));
  await sink.maybeDigest(true);
  assert.equal(board.posts.length, 1);
  const digest = board.posts[0].body;
  assert.ok(digest.includes('"seq":2'), "the pre-window receipt was listed");
  assert.ok(!digest.includes('"seq":3'), "the in-window arrival was NOT listed (it rides the next digest)");
  const buf = readReceiptBuffer(dir);
  assert.deepEqual(buf.map((r) => r.seq), [3], "seq 2 was listed (dropped); seq 3 arrived in-window and SURVIVES");
  assert.equal(buf[0].episode, "opencode|T-3");
  // It rides the next digest (the marker gates today; tomorrow lists it).
  setClock(Date.parse("2026-12-16T00:00:01Z"));
  await sink.maybeDigest(true);
  assert.equal(board.posts.length, 2, "the in-window receipt rides the next digest");
  assert.ok(board.posts[1].body.includes('"seq":3'));
  assert.deepEqual(readReceiptBuffer(dir), []);
});

test("sink.maybeDigest: the overflow rides the next digest — the clear keeps it (§5)", async () => {
  // ~4KB receipts × 20 > the 60KB body cap: the digest lists what fits and
  // reports the remainder — the overflow stays buffered (the clear is
  // subtractive: unlisted lines survive) and rides the NEXT digest.
  const dir = tmpDir();
  const board = makeSinkFetch();
  const { sink, setClock } = makeSink({ stateDir: dir, fetch: board.fetch });
  for (let i = 0; i < 20; i++) sink.emit({ ...mk("delivered", i + 1), reason: "x".repeat(4000) });
  await sink.maybeDigest(true);
  assert.equal(board.posts.length, 1);
  assert.match(board.posts[0].body, /more receipt\(s\) buffered/);
  const remaining = readReceiptBuffer(dir);
  assert.ok(remaining.length > 0 && remaining.length < 20, `the overflow stayed buffered (${remaining.length})`);
  setClock(Date.parse("2026-12-16T00:00:01Z"));
  await sink.maybeDigest(true);
  assert.equal(board.posts.length, 2);
  assert.deepEqual(readReceiptBuffer(dir), [], "the overflow rode the next digest — nothing lost");
});

test("claimDigestDay/releaseDigestDay/pruneDigestClaims: O_EXCL per-day claim — one holder, release re-arms, prune keeps today", () => {
  const dir = tmpDir();
  assert.equal(claimDigestDay(dir, "2026-12-14"), true);
  assert.equal(claimDigestDay(dir, "2026-12-14"), false, "EEXIST — the second holder is refused");
  assert.equal(claimDigestDay(dir, "2026-12-15"), true, "a different day claims independently");
  releaseDigestDay(dir, "2026-12-14");
  assert.equal(claimDigestDay(dir, "2026-12-14"), true, "released — reclaimable");
  pruneDigestClaims(dir, "2026-12-14");
  assert.ok(existsSync(join(dir, "receipts-digest.json.2026-12-14")), "today's claim stays");
  assert.ok(!existsSync(join(dir, "receipts-digest.json.2026-12-15")), "the other day's claim is pruned");
});

test("sink.maybeDigest: a second process cannot double-post — the atomic day claim holds the day", async () => {
  // The marker JSON is gone; the CLAIM remains — a second watcher on the
  // shared state dir must not post the same day's digest again.
  const dir = tmpDir();
  const board = makeSinkFetch();
  const { sink } = makeSink({ stateDir: dir, fetch: board.fetch });
  sink.emit(mk("delivered", 2));
  await sink.maybeDigest(true);
  assert.equal(board.posts.length, 1);
  unlinkSync(join(dir, "receipts-digest.json")); // the marker gone; the claim remains
  const { sink: sinkB } = makeSink({ stateDir: dir, fetch: board.fetch });
  sinkB.emit(mk("delivered", 5));
  await sinkB.maybeDigest(true);
  assert.equal(board.posts.length, 1, "the CLAIM gates, not the marker — no double post");
  assert.equal(readReceiptBuffer(dir).length, 1, "B's receipt stays buffered (it rides a later digest)");
  // The claim also gates BEFORE the fold: a day claimed by another process
  // posts nothing even from a clean start.
  const dir2 = tmpDir();
  const board2 = makeSinkFetch();
  assert.equal(claimDigestDay(dir2, "2026-12-15"), true);
  const { sink: sinkC } = makeSink({ stateDir: dir2, fetch: board2.fetch });
  sinkC.emit(mk("delivered", 2));
  await sinkC.maybeDigest(true);
  assert.equal(board2.posts.length, 0, "another process holds the day");
});

test("sink.maybeDigest: a failed post RELEASES the claim — the retry semantics", async () => {
  const dir = tmpDir();
  const board = makeSinkFetch();
  const { sink } = makeSink({ stateDir: dir, fetch: board.fetch });
  sink.emit(mk("delivered", 2));
  board.fail();
  await sink.maybeDigest(true);
  assert.equal(board.posts.length, 0);
  assert.ok(!existsSync(join(dir, "receipts-digest.json.2026-12-15")), "the claim is released");
  assert.equal(readReceiptsMarker(dir), null, "the marker stays unwritten");
  await sink.maybeDigest(true); // the retry: the claim is reclaimable, the post lands
  assert.equal(board.posts.length, 1);
  assert.equal(readReceiptsMarker(dir), "2026-12-15");
  assert.deepEqual(readReceiptBuffer(dir), []);
});

test("sink.maybeDigest: the fold — the row's attestations + start builds reconcile the digest (§3/§4)", async () => {
  const dir = tmpDir();
  const board = makeSinkFetch({
    "LIA-R": [
      // An older start receipt (a previous build was live earlier).
      JSON.stringify({
        receipt: 1,
        kind: "start",
        agent: "opencode",
        instance: "1:old",
        pid: 1,
        wakeFilter: "none",
        build: "opencode-plugin@0.1.0+deadbeef",
        board: "liaisely",
        at: "2026-12-14T23:00:00Z",
      }),
      // The latest start receipt (the current build — the skew baseline).
      JSON.stringify({
        receipt: 1,
        kind: "start",
        agent: "opencode",
        instance: "2:new",
        pid: 2,
        wakeFilter: "mention",
        build: "opencode-plugin@0.2.0+cafe1234",
        board: "liaisely",
        at: "2026-12-15T11:00:00Z",
      }),
      // Two attestations for the SAME (episode, seq): the LATEST wins.
      JSON.stringify({
        receipt: 1,
        kind: "surfacing",
        episode: "opencode|T-2",
        seq: 2,
        surfacing: "not-reached",
        session: "s1",
        build: "b@1",
        at: "2026-12-15T11:30:00Z",
      }),
      JSON.stringify({
        receipt: 1,
        kind: "surfacing",
        episode: "opencode|T-2",
        seq: 2,
        surfacing: "confirmed",
        session: "s1",
        build: "b@1",
        at: "2026-12-15T11:40:00Z",
      }),
      // Another agent's attestation: not ours to fold.
      JSON.stringify({
        receipt: 1,
        kind: "surfacing",
        episode: "pi|T-2",
        seq: 2,
        surfacing: "confirmed",
        session: "s2",
        build: "b@1",
        at: "2026-12-15T11:40:00Z",
      }),
    ],
  });
  const { sink } = makeSink({ stateDir: dir, fetch: board.fetch });
  // The receipt rides the CURRENT build (the fold's latest start receipt):
  // a receipt from an older build would count as skew — the honest shape.
  sink.emit({ ...mk("delivered", 2), build: "opencode-plugin@0.2.0+cafe1234" });
  await sink.maybeDigest(true);
  assert.equal(board.posts.length, 1);
  const digest = board.posts[0].body;
  // The latest attestation (confirmed, 11:40) reconciles seq 2 → 0 unknowns.
  assert.match(digest, /surfacing-unknowns: 0/);
  // The latest start build (cafe1234) matches the receipt's build → no skew.
  assert.match(digest, /build-skew episodes: 0/);
  const line = digest.split("\n").find((l) => l.startsWith("{") && l.includes('"receipt":1'));
  assert.equal(JSON.parse(line!).surfacing, "confirmed");
});

test("sink.maybeDigest: a fold fault degrades, never blocks — the digest posts with what the buffer holds (§5)", async () => {
  const dir = tmpDir();
  // A fetch that fails every GET (the fold read) but serves POSTs.
  const posts: string[] = [];
  const fetchImpl = (async (url: string, init?: { method?: string; body?: string }) => {
    if ((init?.method ?? "GET") === "POST") {
      posts.push(JSON.parse(init?.body ?? "{}").body ?? "");
      return { ok: true, status: 201, json: async () => ({}) };
    }
    throw new Error("ECONNRESET (comments unreadable)");
  }) as unknown as typeof fetch;
  const { sink } = makeSink({ stateDir: dir, fetch: fetchImpl });
  sink.emit(mk("delivered", 2));
  await sink.maybeDigest(true);
  assert.equal(posts.length, 1, "the digest posts despite the fold fault");
  // Degraded and honest: no attestation folded → unknowns count the receipt.
  assert.match(posts[0], /surfacing-unknowns: 1/);
  assert.match(posts[0], /build-skew episodes: 0/, "no start build read → no skew claimed");
  assert.equal(readReceiptsMarker(dir), "2026-12-15");
});

test("sink: receipts carry no secrets — the posted bodies are the contract's fields only (§10)", () => {
  // The sink never puts the token in a receipt: the POSTed bodies are the
  // contract's fields, and the token never appears in any of them.
  const dir = tmpDir();
  const board = makeSinkFetch();
  const { sink } = makeSink({ stateDir: dir, fetch: board.fetch, token: "SECRET-TOKEN-VALUE" });
  sink.emit(mk("delivered", 2));
  sink.emitStart();
  return new Promise<void>((resolve) => setImmediate(() => setImmediate(resolve))).then(() => {
    for (const p of board.posts) {
      assert.ok(!p.body.includes("SECRET-TOKEN-VALUE"), "the token never rides a receipt");
    }
    const r = JSON.parse(board.posts.find((p) => p.row === "LIA-R" && p.body.includes('"kind":"start"'))!.body);
    assert.deepEqual(Object.keys(r).sort(), ["agent", "at", "board", "build", "instance", "kind", "pid", "receipt", "wakeFilter"]);
  });
});
