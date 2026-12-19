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
  const r = evaluate({ receipts: [], episode: EP, badToken: { status: 401 }, bufferPresent: false });
  assert.equal(r.pending, true);
  assert.equal(r.pass, false);
  assert.match(r.verdict, /not deployed/i);
});

test("evaluate: delivered + skipped-stamped + bad-token 401 -> PASS", () => {
  const receipts = [receipt(1, "delivered"), receipt(2, "skipped-stamped", { completed: true, ageMs: 1200 })];
  const r = evaluate({ receipts, episode: EP, badToken: { status: 401 }, bufferPresent: true });
  assert.equal(r.pending, false);
  assert.equal(r.pass, true, JSON.stringify(r.checks));
  assert.equal(r.checks.length, 4);
  assert.ok(r.checks.every((c) => c.ok));
});

test("evaluate: skipped-same-turn satisfies the control leg (v2: either skip proves no second session)", () => {
  const receipts = [receipt(1, "delivered"), receipt(2, "skipped-same-turn")];
  const r = evaluate({ receipts, episode: EP, badToken: { status: 401 }, bufferPresent: true });
  assert.equal(r.pass, true, JSON.stringify(r.checks));
  const ctrl = r.checks.find((c) => c.name.startsWith("control"));
  assert.ok(ctrl.ok);
  assert.match(ctrl.detail, /skipped-same-turn/);
});

test("evaluate: a SECOND delivered inside the grace -> FAIL (the true double-wake)", () => {
  const at = "2026-12-15T00:00:00.000Z";
  const receipts = [
    { ...receipt(1, "delivered"), at },
    { ...receipt(3, "delivered"), at }, // 0s apart — inside the 60s grace
  ];
  const r = evaluate({ receipts, episode: EP, badToken: { status: 401 }, bufferPresent: true });
  assert.equal(r.pass, false);
  const ctrl = r.checks.find((c) => c.name.startsWith("control"));
  assert.equal(ctrl.ok, false);
  assert.match(ctrl.name, /DOUBLE WAKE/);
});

test("evaluate: a re-armed control (wake at/after the grace, or limiter trace) -> pass with the F4 note", () => {
  const t1 = "2026-12-15T00:00:00.000Z";
  const t2 = "2026-12-15T00:01:05.000Z"; // 65s later — at/after the grace
  const late = [
    { ...receipt(1, "delivered"), at: t1 },
    { ...receipt(9, "delivered"), at: t2 },
  ];
  const r = evaluate({ receipts: late, episode: EP, badToken: { status: 401 }, bufferPresent: true });
  assert.equal(r.pass, true, "re-arm after the grace is correct on both sides — not a failure");
  const ctrl = r.checks.find((c) => c.name.startsWith("control"));
  assert.match(ctrl.name, /re-armed/);
  // the limiter trace alone classifies it too, even inside the grace
  const r2 = evaluate({ receipts: late.map((x) => ({ ...x, at: t1 })), episode: EP, badToken: { status: 401 }, bufferPresent: true, limiterTrace: true });
  assert.equal(r2.pass, true);
});

test("evaluate: control blocked by the session closing the row -> pass (the wake→action hop)", () => {
  const receipts = [receipt(1, "delivered")];
  const r = evaluate({ receipts, episode: EP, badToken: { status: 401 }, bufferPresent: true, rowTerminal: true });
  assert.equal(r.pass, true);
  const ctrl = r.checks.find((c) => c.name.startsWith("control"));
  assert.match(ctrl.name, /blocked/);
});

test("evaluate: no control decision on a LIVE row -> FAIL", () => {
  const receipts = [receipt(1, "delivered")];
  const r = evaluate({ receipts, episode: EP, badToken: { status: 401 }, bufferPresent: true });
  assert.equal(r.pass, false);
  const ctrl = r.checks.find((c) => c.name.startsWith("control"));
  assert.equal(ctrl.ok, false);
});

test("evaluate: badToken needs only status (v1 read .ok the live client never set)", () => {
  const receipts = [receipt(1, "delivered"), receipt(2, "skipped-stamped", { completed: true })];
  const r = evaluate({ receipts, episode: EP, badToken: { status: 401 }, bufferPresent: true });
  assert.equal(r.pass, true, "a bare {status:401} — exactly what the live client sends — must pass");
});

test("evaluate: a missing delivered receipt -> FAIL naming the gap", () => {
  const receipts = [receipt(2, "skipped-stamped", { completed: true })];
  const r = evaluate({ receipts, episode: EP, badToken: { status: 401 }, bufferPresent: true });
  assert.equal(r.pass, false);
  const delivered = r.checks.find((c) => c.name === "stimulus delivered");
  assert.equal(delivered.ok, false);
  assert.match(delivered.detail, /no delivered receipt/i);
});

test("evaluate: a bad token that is NOT 401 -> FAIL (transport masking)", () => {
  const receipts = [receipt(1, "delivered"), receipt(2, "skipped-stamped", { completed: true })];
  const r = evaluate({ receipts, episode: EP, badToken: { status: 200 }, bufferPresent: true });
  assert.equal(r.pass, false, "a bad token that passes means the transport is masking");
  const masking = r.checks.find((c) => c.name === "transport not masking");
  assert.equal(masking.ok, false);
});

test("buildVerdictComment: PENDING / PASS / FAIL render distinctly", () => {
  const pending = buildVerdictComment({ episode: "(none)", result: evaluate({ receipts: [], episode: EP, badToken: { status: 401 }, bufferPresent: false }), bufferPath: "/b", badToken: { status: 401 } });
  assert.match(pending, /PENDING/);

  const passRes = evaluate({ receipts: [receipt(1, "delivered"), receipt(2, "skipped-stamped", { completed: true })], episode: EP, badToken: { status: 401 }, bufferPresent: true });
  const pass = buildVerdictComment({ episode: EP, result: passRes, bufferPath: "/b", badToken: { status: 401 }, rowKey: "LIA-TEST", prRef: "999999", digestNote: "ok — no day marker yet" });
  assert.match(pass, /PASS/);
  assert.ok(pass.includes("✅"), "passing checks render a tick");
  assert.ok(pass.includes("LIA-TEST"), "the proof row is named");
  assert.ok(pass.includes("digest wiring"), "the digest-wiring note rides the verdict");

  const failRes = evaluate({ receipts: [], episode: EP, badToken: { status: 401 }, bufferPresent: true });
  const fail = buildVerdictComment({ episode: EP, result: failRes, bufferPath: "/b", badToken: { status: 401 } });
  assert.match(fail, /FAIL/);
  assert.ok(fail.includes("❌"), "failing checks render a cross");
});