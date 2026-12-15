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
import { mkdtempSync, readFileSync, writeFileSync } from "node:fs";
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
  compileDigest,
  currentBuild,
  isStartReceipt,
  parseAttestation,
  readReceiptBuffer,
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