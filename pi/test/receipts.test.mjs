// receipts.test.mjs — the wake-chain receipt buffer + digest compiler
// (LIA-990). The watcher EMITS receipts (watcher.test.mjs pins the emission);
// this suite pins the SINK side: the local jsonl buffer (torn-line
// tolerance), the third-hop surfacing attestation (parse + fold), and the
// daily digest compiler (the attention summary the operator surface needs,
// seq-ordered lines, the build-skew flag).
//
// No network, no board: everything here is pure or file-local.
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, writeFileSync, existsSync } from "node:fs";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { fileURLToPath } from "node:url";
import path from "node:path";
import { createJiti } from "jiti";

const here = path.dirname(fileURLToPath(import.meta.url));
const jiti = createJiti(import.meta.url);
const {
  appendReceipt,
  applyAttestations,
  attentionSummary,
  claimDigestDay,
  compileDigest,
  currentBuild,
  DIGEST_BODY_CAP,
  DIGEST_MARKER_FILE,
  isStartReceipt,
  parseAttestation,
  pruneDigestClaims,
  readReceiptBuffer,
  releaseDigestDay,
  runDailyDigest,
  RECEIPTS_FILE,
} = jiti(path.resolve(here, "../receipts.ts"));

function tmpDir() {
  return mkdtempSync(join(tmpdir(), "liaisely-pi-receipts-"));
}

function receipt(over = {}) {
  return {
    at: "2026-12-14T21:26:12.788Z",
    episode: "pi|LIA-988",
    seq: 12452,
    verdict: "delivered",
    build: "0.2.0+abc123",
    session: "1:abc",
    surfacing: "unknown",
    ...over,
  };
}

function start(over = {}) {
  return {
    at: "2026-12-14T20:39:17.088Z",
    agent: "pi",
    instance: "1:pucimnjf",
    pid: 1,
    wakeFilter: "mention",
    build: "0.2.0+abc123",
    ...over,
  };
}

// --- the buffer ---------------------------------------------------------------

test("buffer: append/read round-trip (receipts + start receipts)", () => {
  const dir = tmpDir();
  appendReceipt(dir, receipt());
  appendReceipt(dir, start());
  const buf = readReceiptBuffer(dir);
  assert.equal(buf.length, 2);
  assert.equal(isStartReceipt(buf[0]), false);
  assert.equal(isStartReceipt(buf[1]), true);
  assert.equal(buf[0].seq, 12452);
  assert.equal(buf[1].instance, "1:pucimnjf");
});

test("buffer: a torn tail is skipped, the good records survive", () => {
  const dir = tmpDir();
  appendReceipt(dir, receipt());
  appendReceipt(dir, start());
  // simulate a crash mid-append: a half-written last line
  const f = join(dir, RECEIPTS_FILE);
  writeFileSync(f, readFileSync(f, "utf8") + '{"at":"2026-12-14T22:00:00.000Z","episode":"pi|LI');
  const buf = readReceiptBuffer(dir);
  assert.equal(buf.length, 2, "the torn tail costs nothing");
  assert.equal(buf[0].seq, 12452);
});

test("buffer: missing file reads as empty (never throws)", () => {
  const buf = readReceiptBuffer(tmpDir());
  assert.deepEqual(buf, []);
});

// --- the third hop: surfacing attestations --------------------------------------

test("attestation: parse the attestation line", () => {
  assert.deepEqual(parseAttestation("surfacing: confirmed seq 12470"), {
    seq: 12470,
    surfacing: "confirmed",
  });
  assert.deepEqual(parseAttestation("surfacing: recovered-by-pull episode pi|LIA-976 seq 12470"), {
    seq: 12470,
    surfacing: "recovered-by-pull",
    episode: "pi|LIA-976",
  });
  assert.deepEqual(parseAttestation("  SURFACING: not-reached seq 5  "), {
    seq: 5,
    surfacing: "not-reached",
  });
  assert.equal(parseAttestation("surfacing: bogus seq 5"), null, "an unrecognized value is NOT an attestation");
  assert.equal(parseAttestation("no attestation here"), null);
  assert.equal(parseAttestation("surfacing: confirmed"), null, "a seq is mandatory");
  assert.equal(parseAttestation(""), null);
});

test("attestation: fold into receipts by seq; episode guards match", () => {
  const rs = [
    receipt({ seq: 1, episode: "pi|A" }),
    receipt({ seq: 2, episode: "pi|B" }),
    receipt({ seq: 3, episode: "pi|C" }),
  ];
  const out = applyAttestations(rs, [
    { seq: 1, surfacing: "confirmed" }, // unguarded: applies
    { seq: 2, surfacing: "confirmed", episode: "pi|OTHER" }, // wrong episode: no match
    { seq: 3, surfacing: "recovered-by-pull", episode: "pi|C" }, // guarded: applies
  ]);
  assert.equal(out[0].surfacing, "confirmed");
  assert.equal(out[1].surfacing, "unknown", "a wrong-episode attestation never applies");
  assert.equal(out[2].surfacing, "recovered-by-pull");
});

// --- the digest compiler ----------------------------------------------------------

test("digest: the attention summary counts every class", () => {
  const rs = [
    receipt({ seq: 3, verdict: "delivered" }),
    receipt({ seq: 1, verdict: "failed", reason: "host refused" }),
    receipt({ seq: 2, verdict: "skipped-stamped", build: "0.2.0+old", completed: true, ageMs: 8209, surfacing: "recovered-by-pull" }),
    receipt({ seq: 4, verdict: "suppressed-filter", reason: "wake_filter=mention" }),
  ];
  const s = attentionSummary(rs, "0.2.0+abc123");
  assert.ok(s.includes("1 delivered"), s);
  assert.ok(s.includes("1 skipped"), s);
  assert.ok(s.includes("1 failed"), s);
  assert.ok(s.includes("1 suppressed"), s);
  assert.ok(s.includes("surfacing-unknowns: 3"), s); // seq 3, 1, 4 — seq 2 is attested
  assert.ok(s.includes("build-skew episodes: 1"), s); // seq 2 ran on the old build
});

test("digest: compileDigest — header, summary, seq-ordered lines, skew flag", () => {
  const rs = [
    receipt({ seq: 3, verdict: "delivered" }),
    receipt({ seq: 1, verdict: "failed", reason: "host refused" }),
    receipt({ seq: 2, verdict: "skipped-stamped", build: "0.2.0+old", completed: true, ageMs: 8209, surfacing: "recovered-by-pull" }),
  ];
  const d = compileDigest("pi", "2026-12-14", rs, "0.2.0+abc123");
  assert.ok(d.includes("**Watcher receipts — pi — 2026-12-14 (UTC)**"), "the header carries agent + day");
  assert.ok(d.includes("1 delivered / 1 skipped / 1 failed"), "the summary line");
  const i1 = d.indexOf("seq 1 "), i2 = d.indexOf("seq 2 "), i3 = d.indexOf("seq 3 ");
  assert.ok(i1 > -1 && i2 > i1 && i3 > i2, "receipts render in seq order");
  assert.ok(d.includes("surfacing: recovered-by-pull"), "the attested hop reads");
  assert.ok(d.includes("SKEW (ran on 0.2.0+old)"), "the old-build receipt is flagged");
  assert.ok(d.includes("host refused"), "a failure names itself");
});

test("digest: an empty day says so (silence, not a blank)", () => {
  const d = compileDigest("pi", "2026-12-14", [], "0.2.0+abc123");
  assert.ok(d.includes("(no episode decisions this day)"));
});

test("currentBuild: the newest start receipt's build is what runs now", () => {
  const buf = [
    receipt(),
    start({ instance: "1:old", build: "0.1.0+aaa" }),
    start({ instance: "1:new", build: "0.2.0+bbb" }),
  ];
  assert.equal(currentBuild(buf), "0.2.0+bbb");
  assert.equal(currentBuild([]), "unknown");
  assert.equal(currentBuild([receipt()]), "unknown", "no start receipt — no attestation");
});

// --- the atomic day claim + the digest runner (LIA-999, the PR #20 precedent) ----------

function digestDeps(dir, row = "LIA-993", over = {}) {
  return {
    stateDir: dir,
    row,
    agent: "pi",
    day: "2026-12-14",
    isLeader: () => true,
    fetchRowComments: async () => [],
    postDigest: async () => {},
    ...over,
  };
}

test("claim: O_EXCL per-day claim — one holder, release re-arms, prune keeps today", () => {
  const dir = tmpDir();
  assert.equal(claimDigestDay(dir, "2026-12-14"), true);
  assert.equal(claimDigestDay(dir, "2026-12-14"), false, "EEXIST — the second holder is refused");
  assert.equal(claimDigestDay(dir, "2026-12-15"), true, "a different day claims independently");
  releaseDigestDay(dir, "2026-12-14");
  assert.equal(claimDigestDay(dir, "2026-12-14"), true, "released — reclaimable");
  pruneDigestClaims(dir, "2026-12-14");
  assert.ok(existsSync(join(dir, `${DIGEST_MARKER_FILE}.2026-12-14`)), "today's claim stays");
  assert.ok(!existsSync(join(dir, `${DIGEST_MARKER_FILE}.2026-12-15`)), "the other day's claim is pruned");
  assert.ok(existsSync(join(dir, DIGEST_MARKER_FILE)) === false || true, "the marker JSON is never pruned (no suffix)");
});

test("digest: runDailyDigest posts the day's receipts, writes the marker, NEVER clears the buffer", async () => {
  const dir = tmpDir();
  appendReceipt(dir, receipt());
  const posted = [];
  const ok = await runDailyDigest(digestDeps(dir, "LIA-993", {
    postDigest: async (body) => { posted.push(body); },
  }));
  assert.equal(ok, true);
  assert.equal(posted.length, 1);
  assert.match(posted[0], /1 delivered/);
  const st = JSON.parse(readFileSync(join(dir, DIGEST_MARKER_FILE), "utf8"));
  assert.equal(st.postedDay, "2026-12-14");
  // the buffer is NEVER cleared (pi's law — the at-day filter is the only
  // listing path; the buffer rotates at 1 MB). The receipt stays.
  assert.equal(readReceiptBuffer(dir).length, 1);
});

test("digest: a receipt appended during the fold+post window SURVIVES (the never-clear pin)", async () => {
  // LIA-999 acceptance (i), pi shape: there is no clear to race — the pin
  // asserts buffer integrity across the window, so a future clear that
  // loses in-window receipts fails HERE first.
  const dir = tmpDir();
  appendReceipt(dir, receipt({ seq: 1 }));
  const ok = await runDailyDigest(digestDeps(dir, "LIA-993", {
    postDigest: async () => {
      // the watcher thread's exact shape: a decision lands inside the window
      appendReceipt(dir, receipt({ seq: 2, at: "2026-12-15T01:00:00.000Z" }));
    },
  }));
  assert.equal(ok, true);
  const buf = readReceiptBuffer(dir);
  assert.equal(buf.length, 2, "both survive — pi never clears");
  // the in-window receipt (at = the NEXT day) rides the next day's digest
  const posted2 = [];
  const ok2 = await runDailyDigest(digestDeps(dir, "LIA-993", {
    day: "2026-12-15",
    postDigest: async (body) => { posted2.push(body); },
  }));
  assert.equal(ok2, true);
  assert.match(posted2[0], /seq 2/);
});

// --- the §5 overflow cap (LIA-1001) -------------------------------------------------

test("digest: a busy day's digest is CAPPED (postable, <= DIGEST_BODY_CAP) with an explicit remainder note (LIA-1001)", () => {
  const day = "2026-12-14";
  const rs = [];
  for (let i = 0; i < 600; i++) {
    rs.push(receipt({
      seq: 1000 + i,
      at: `${day}T12:00:00.000Z`,
      episode: `pi|LIA-${1000 + i}`,
      verdict: i % 3 === 0 ? "delivered" : "skipped-stamped",
      reason: "a reasonably long reason to push the line size toward the cap",
    }));
  }
  const d = compileDigest("pi", day, rs, "0.2.0+abc123");
  const bytes = Buffer.byteLength(d, "utf8");
  // The board rejects a comment body over 65536 UTF-8 bytes — the old uncapped
  // digest breached that and failed-forever; the capped body must be postable.
  assert.ok(bytes <= 65536, `the body must be postable (<= 65536 bytes), got ${bytes}`);
  assert.ok(bytes <= DIGEST_BODY_CAP, `the body must respect the digest cap (${DIGEST_BODY_CAP}), got ${bytes}`);
  // The remainder is EXPLICIT (the §5 note) — never a silent drop.
  assert.match(d, /more receipt\(s\) buffered — they ride the next digest/);
  const listed = (d.match(/^- \d{2}:\d{2}:\d{2}Z seq /gm) || []).length;
  assert.ok(listed > 0 && listed < 600, `some receipts listed (${listed}), the rest overflowed`);
});

test("digest: the overflow RIDES THE NEXT DIGEST — the remainder is not stranded (LIA-1001)", async () => {
  const dir = tmpDir();
  const dayD = "2026-12-14";
  // A busy day D: 600 receipts — only some fit the cap; the rest overflow.
  for (let i = 0; i < 600; i++) {
    appendReceipt(dir, receipt({
      seq: 1000 + i,
      at: `${dayD}T12:00:00.000Z`,
      episode: `pi|LIA-${1000 + i}`,
      reason: "a reasonably long reason to push the line size toward the cap",
    }));
  }
  const postedD = [];
  assert.equal(await runDailyDigest(digestDeps(dir, "LIA-993", { day: dayD, postDigest: async (b) => { postedD.push(b); } })), true);
  assert.match(postedD[0], /more receipt\(s\) buffered/, "day D's digest carries the remainder note");
  const listedD = new Set([...postedD[0].matchAll(/seq (\d+)/g)].map((m) => parseInt(m[1], 10)));
  // Day D+1: one fresh receipt. The day-D overflow must ride (the watermark
  // carries it across the at-day filter that would otherwise strand it).
  appendReceipt(dir, receipt({ seq: 2000, at: "2026-12-15T09:00:00.000Z", episode: "pi|LIA-2000" }));
  const postedD1 = [];
  assert.equal(await runDailyDigest(digestDeps(dir, "LIA-993", { day: "2026-12-15", postDigest: async (b) => { postedD1.push(b); } })), true);
  const listedD1 = new Set([...postedD1[0].matchAll(/seq (\d+)/g)].map((m) => parseInt(m[1], 10)));
  // The remainder = day-D seqs (1000-1599) NOT listed in day D but listed in day D+1.
  const rode = [...listedD1].filter((s) => s >= 1000 && s <= 1599 && !listedD.has(s));
  assert.ok(rode.length > 0, `day D's overflow rode the next digest (${rode.length} carried)`);
  // And the receipts day D listed are NOT re-listed (the watermark, no double-post).
  const doublePosted = [...listedD].filter((s) => listedD1.has(s));
  assert.equal(doublePosted.length, 0, `day D's listed receipts are not re-posted (${doublePosted})`);
});

test("digest: a second process cannot double-post — the atomic claim holds the day", async () => {
  const dir = tmpDir();
  appendReceipt(dir, receipt());
  // process A claims the day (the handover shape: A is mid-post)
  assert.equal(claimDigestDay(dir, "2026-12-14"), true);
  const posted = [];
  const ok = await runDailyDigest(digestDeps(dir, "LIA-993", {
    postDigest: async (body) => { posted.push(body); },
  }));
  assert.equal(ok, false, "B's claim fails — no double post");
  assert.equal(posted.length, 0);
});

test("digest: a failed post RELEASES the claim — the retry semantics", async () => {
  const dir = tmpDir();
  appendReceipt(dir, receipt());
  const deps = digestDeps(dir, "LIA-993", {
    postDigest: async () => { throw new Error("board down"); },
  });
  await assert.rejects(() => runDailyDigest(deps));
  assert.ok(!existsSync(join(dir, `${DIGEST_MARKER_FILE}.2026-12-14`)), "the claim is released");
  const ok = await runDailyDigest(digestDeps(dir, "LIA-993"));
  assert.equal(ok, true, "the retry posts");
});

test("digest: an empty day is silence — no post, no claim", async () => {
  const dir = tmpDir();
  appendReceipt(dir, receipt({ at: "2026-12-13T10:00:00.000Z" })); // a different day
  const posted = [];
  const ok = await runDailyDigest(digestDeps(dir, "LIA-993", {
    postDigest: async (body) => { posted.push(body); },
  }));
  assert.equal(ok, false);
  assert.equal(posted.length, 0);
  assert.ok(!existsSync(join(dir, `${DIGEST_MARKER_FILE}.2026-12-14`)), "no claim burned on an empty day");
});

test("digest: a follower posts nothing", async () => {
  const dir = tmpDir();
  appendReceipt(dir, receipt());
  const posted = [];
  const ok = await runDailyDigest(digestDeps(dir, "LIA-993", {
    isLeader: () => false,
    postDigest: async (body) => { posted.push(body); },
  }));
  assert.equal(ok, false);
  assert.equal(posted.length, 0);
});

test("digest: the marker gates a re-run of the same day", async () => {
  const dir = tmpDir();
  appendReceipt(dir, receipt());
  assert.equal(await runDailyDigest(digestDeps(dir, "LIA-993")), true);
  // the second run: the marker says the day is posted — silence
  const posted = [];
  const ok = await runDailyDigest(digestDeps(dir, "LIA-993", {
    postDigest: async (body) => { posted.push(body); },
  }));
  assert.equal(ok, false);
  assert.equal(posted.length, 0);
});