// Unit test for the wake-chain proof harness's pure logic (LIA-994).
// The board-interaction half is exercised live (harness/wake-chain-proof.mjs);
// this pins the verdict logic: parsing, episode matching, the PASS/FAIL/PENDING
// evaluation, and the verdict text.
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  stateDir,
  parseReceiptLines,
  receiptsForEpisode,
  evaluate,
  buildVerdictComment,
} from "../harness/wake-chain-proof.mjs";

const EP = "pi|LIA-TEST";

function receipt(seq, verdict, extra = {}) {
  return { seq, verdict, episode: EP, at: "2026-12-15T00:00:00.000Z", build: "0.2.0+abc", surfacing: "unknown", ...extra };
}

test("stateDir: sha1(url) under ~/.local/share/liaisely-pi", () => {
  const d = stateDir("/home/x", "http://board:8790");
  assert.ok(d.startsWith("/home/x/.local/share/liaisely-pi/"), d);
  // deterministic + url-sensitive
  assert.equal(d, stateDir("/home/x", "http://board:8790"));
  assert.notEqual(d, stateDir("/home/x", "http://other:8790"));
});

test("parseReceiptLines: parses receipts, skips torn lines", () => {
  const text = [
    JSON.stringify(receipt(1, "delivered")),
    "not json at all",
    '{"seq": 2, "verdict": "skipped-stamped"}',
    "",
    '{"nope": true}',
  ].join("\n");
  const out = parseReceiptLines(text);
  assert.equal(out.length, 2, "only the two well-formed receipts survive");
  assert.equal(out[0].seq, 1);
  assert.equal(out[1].seq, 2);
});

test("receiptsForEpisode: filters by episode, seq-ordered", () => {
  const rs = [receipt(3, "skipped-stamped"), receipt(1, "delivered"), { ...receipt(9, "delivered"), episode: "pi|OTHER" }];
  const out = receiptsForEpisode(rs, EP);
  assert.deepEqual(out.map((r) => r.seq), [1, 3], "other episodes excluded, seq order");
});

test("evaluate: no buffer -> PENDING (a state, not a failure)", () => {
  const r = evaluate({ receipts: [], episode: EP, badToken: { ok: true, status: 401 }, bufferPresent: false });
  assert.equal(r.pending, true);
  assert.equal(r.pass, false);
  assert.match(r.verdict, /not deployed/i);
});

test("evaluate: delivered + skipped-stamped + bad-token 401 -> PASS", () => {
  const receipts = [receipt(1, "delivered"), receipt(2, "skipped-stamped", { completed: true, ageMs: 1200 })];
  const r = evaluate({ receipts, episode: EP, badToken: { ok: true, status: 401 }, bufferPresent: true });
  assert.equal(r.pending, false);
  assert.equal(r.pass, true, JSON.stringify(r.checks));
  assert.equal(r.checks.length, 4);
  assert.ok(r.checks.every((c) => c.ok));
});

test("evaluate: a missing delivered receipt -> FAIL naming the gap", () => {
  const receipts = [receipt(2, "skipped-stamped", { completed: true })];
  const r = evaluate({ receipts, episode: EP, badToken: { ok: true, status: 401 }, bufferPresent: true });
  assert.equal(r.pass, false);
  const delivered = r.checks.find((c) => c.name === "stimulus delivered");
  assert.equal(delivered.ok, false);
  assert.match(delivered.detail, /no delivered receipt/i);
});

test("evaluate: a bad token that is NOT 401 -> FAIL (transport masking)", () => {
  const receipts = [receipt(1, "delivered"), receipt(2, "skipped-stamped", { completed: true })];
  const r = evaluate({ receipts, episode: EP, badToken: { ok: true, status: 200 }, bufferPresent: true });
  assert.equal(r.pass, false, "a bad token that passes means the transport is masking");
  const masking = r.checks.find((c) => c.name === "transport not masking");
  assert.equal(masking.ok, false);
});

test("buildVerdictComment: PENDING / PASS / FAIL render distinctly", () => {
  const pending = buildVerdictComment({ episode: "(none)", result: evaluate({ receipts: [], episode: EP, badToken: { ok: true, status: 401 }, bufferPresent: false }), bufferPath: "/b", badToken: { ok: true, status: 401 } });
  assert.match(pending, /PENDING/);

  const passRes = evaluate({ receipts: [receipt(1, "delivered"), receipt(2, "skipped-stamped", { completed: true })], episode: EP, badToken: { ok: true, status: 401 }, bufferPresent: true });
  const pass = buildVerdictComment({ episode: EP, result: passRes, bufferPath: "/b", badToken: { ok: true, status: 401 } });
  assert.match(pass, /PASS/);
  assert.ok(pass.includes("✅"), "passing checks render a tick");

  const failRes = evaluate({ receipts: [], episode: EP, badToken: { ok: true, status: 401 }, bufferPresent: true });
  const fail = buildVerdictComment({ episode: EP, result: failRes, bufferPath: "/b", badToken: { ok: true, status: 401 } });
  assert.match(fail, /FAIL/);
  assert.ok(fail.includes("❌"), "failing checks render a cross");
});