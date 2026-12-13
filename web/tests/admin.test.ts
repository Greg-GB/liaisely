// admin.test.ts — the admin section's pure helpers (LIA-691): the
// capabilities comma-input parser. The roster editor's DOM assembly is
// thin (the view module's stated discipline); the parser is the one
// non-trivial piece, pinned here so a trim / dedup / empty-drop
// regression is a red, not a surprise. The engine re-normalizes on the
// server (the single validation entry point) — this pins the CLIENT's
// display hygiene (what the operator sees before they save).
import { test } from "node:test";
import assert from "node:assert";
import { readFileSync } from "node:fs";
import { parseCapList, rosterLabel } from "../dist/admin.js";

test("parseCapList: empty / whitespace-only input is an empty set", () => {
  assert.deepEqual(parseCapList(""), []);
  assert.deepEqual(parseCapList("   "), []);
  assert.deepEqual(parseCapList(" , ,  "), []);
});

test("parseCapList: trims each piece and keeps input order", () => {
  assert.deepEqual(parseCapList("coding, testing, pr"), ["coding", "testing", "pr"]);
  assert.deepEqual(parseCapList("  coding ,  testing  "), ["coding", "testing"]);
  assert.deepEqual(parseCapList("single"), ["single"]);
});

test("parseCapList: drops empty pieces and dedupes (first wins)", () => {
  assert.deepEqual(parseCapList("coding,,testing,"), ["coding", "testing"]);
  assert.deepEqual(parseCapList("coding, coding, testing"), ["coding", "testing"]);
  assert.deepEqual(parseCapList("a, b, a, c, b"), ["a", "b", "c"]);
});

// LIA-707: the roster line shows the last-seen age next to the name, so a
// dead agent is visible at a glance. Pinned against the emitted dist (the
// shipped bytes). The age is relative to now, so the live case uses a
// last_seen computed relative to the test clock; the never-seen cases are
// fixed (the Go zero time, year 1, and the empty string).
test("rosterLabel: name + kind + last-seen age (LIA-707)", () => {
  const threeDaysAgo = new Date(Date.now() - 3 * 86400 * 1000).toISOString();
  assert.equal(
    rosterLabel({ name: "hermes", kind: "agent", capabilities: [], roles: [], last_seen: threeDaysAgo, alive: true }),
    "hermes (agent) · 3d ago",
  );
});

test("rosterLabel: a never-seen agent (zero time / empty) omits the age", () => {
  assert.equal(
    rosterLabel({ name: "owner", kind: "operator", capabilities: [], roles: [], last_seen: "", alive: false }),
    "owner (operator)",
  );
  assert.equal(
    rosterLabel({ name: "ghost", kind: "agent", capabilities: [], roles: [], last_seen: "0001-01-01T00:00:00Z", alive: false }),
    "ghost (agent)",
  );
});

test("the admin render is latest-wins — an overlapping render bails instead of doubling the section (LIA-858)", () => {
  // A boot whose view is admin renders it twice (openAdminPage + the boot's
  // refreshAdmin); renderAdmin clears (replaceChildren) before its first
  // await (info()), so without a guard both calls append the full section
  // and everything shows twice. The guard: a sequence counter + a bail at
  // each checkpoint, so the stale render returns instead of double-appending.
  const admin = readFileSync(new URL("../dist/admin.js", import.meta.url), "utf8");
  assert.match(admin, /let adminRenderSeq = 0;/, "the latest-wins render counter must be emitted");
  assert.match(admin, /const mySeq = \+\+adminRenderSeq;/, "each render must claim a sequence number");
  const bails = admin.match(/if \(mySeq !== adminRenderSeq\)/g) || [];
  assert.ok(bails.length >= 4, `expected a bail at each render checkpoint, got ${bails.length}`);
});
