/**
 * Unit tests for the configuration view (M13, LIA-323): the renderer
 * data for the workflow definition the page already fetches — the
 * status roles (with the pre-end terminal gate, the system's most
 * operator-hidden config), the claim/review/attention configs, and
 * the board metadata.
 *
 * Runtime imports point at the EMITTED dist/ (the bytes the binary
 * serves — npm run build first); the type imports stay at src (erased
 * at runtime, checked by tsc).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  configLines,
  gateDesc,
} from "../dist/config.js";
import type { Board, Workflow } from "../src/api.ts";

// The fixture workflow: the full definition the view renders.
const WF: Workflow = {
  statuses: [
    { key: "backlog", label: "Backlog", role: "start" },
    { key: "ready", label: "Ready", role: "ready" },
    { key: "in_progress", label: "In Progress", role: "active" },
    { key: "review", label: "Review", role: "review" },
    {
      key: "done",
      label: "Done",
      role: "end",
      requires_note: true,
      gate: { cmd: "/usr/local/bin/gate-check", argv: ["--strict"], timeout_s: 120, env: ["GIT_DIR"] },
    },
    { key: "cancelled", label: "Cancelled", role: "end" },
  ],
  claim: { from: "ready", to: "in_progress", ttl_min: 30, max_held: 1 },
  review: { gated_by: "review" },
  attention: { active_stale_min: 60 },
};

const B: Board = {
  key: "liaisely",
  name: "Liaisely",
  key_prefix: "LIA-",
  workflow: null,
  created_at: "2026-11-01T12:00:00Z",
};

test("configLines: board metadata line (prefix, created, owner when set)", () => {
  const rows = configLines({ ...B, owner: "alice" }, WF);
  assert.equal(rows[0].text, "board liaisely · prefix LIA- · created 2026-11-01 · owner alice");
  assert.equal(rows[0].cls, "dim");
});

test("configLines: one row per status with role; the note flag only where set", () => {
  const rows = configLines(null, WF);
  const byKey = Object.fromEntries(
    rows.map((r) => [r.text.match(/\((\w+)\)/)?.[1], r.text]),
  );
  assert.equal(byKey.backlog, "Backlog (backlog) — start");
  assert.equal(byKey.done, "Done (done) — end · note");
  assert.ok(!byKey.cancelled.includes("note"));
});

test("configLines: the terminal gate prints the command, bound, and env allowlist", () => {
  const rows = configLines(null, WF);
  const gate = rows.find((r) => r.text.startsWith("gate: "));
  assert.ok(gate, "a gate row exists for the gated end status");
  assert.equal(gate.text, "gate: /usr/local/bin/gate-check --strict · 120s · env GIT_DIR");
  assert.equal(gate.cls, "att");
  // an ungated end status gets no gate row
  const gates = rows.filter((r) => r.text.startsWith("gate: "));
  assert.equal(gates.length, 1);
});

test("configLines: claim, review, attention rows", () => {
  const rows = configLines(null, WF);
  assert.ok(rows.some((r) => r.text === "claim: ready -> in_progress · ttl 30m · max_held 1"));
  assert.ok(rows.some((r) => r.text === "review: gated by review"));
  // attention prints the set thresholds only (absent = the engine default)
  assert.ok(rows.some((r) => r.text === "attention: active 60m"));
});

test("configLines: attention with nothing set prints nothing", () => {
  const rows = configLines(null, { ...WF, attention: {}, review: { gated_by: "none" } });
  assert.ok(!rows.some((r) => r.text.startsWith("attention:")));
  assert.ok(!rows.some((r) => r.text.startsWith("review:")));
});

test("configLines: a board without a workflow says so", () => {
  const rows = configLines(B, null);
  assert.equal(rows.length, 2);
  assert.equal(rows[1].text, "no workflow definition");
  assert.equal(rows[1].cls, "empty");
});

test("gateDesc: bare command with the defaults omitted", () => {
  assert.equal(gateDesc({ cmd: "/bin/true" }), "gate: /bin/true");
});

test("gateDesc: argv joins element-per-argument", () => {
  assert.equal(gateDesc({ cmd: "/bin/echo", argv: ["a b", "c"] }), "gate: /bin/echo a b c");
});
