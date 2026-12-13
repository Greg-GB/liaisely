/**
 * Unit tests for the attention view's pure helpers (LIA-563): the
 * pending-decision window (M13, LIA-311) as a dedicated view of the
 * frame. The pure helpers pin the engine's reason vocabulary (an
 * unknown class renders verbatim — the page never hides a reason it
 * does not know) and the row's sublabels.
 *
 * Runtime import points at the EMITTED dist/ (the exact bytes the
 * binary serves — npm run build first), like the other suites.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { reasonText, rowSub, byUrgency, attentionTitle } from "../dist/attention.js";
import type { AttentionEntry } from "../src/api.ts";

test("the empty attention queue is a designed state (LIA-872)", () => {
  const att = readFileSync(new URL("../dist/attention.js", import.meta.url), "utf8");
  // glyph + message — the documents view's class vocabulary, not a
  // plain dim sentence adrift in the panel.
  assert.ok(att.includes('"empty-state"'), "the empty branch builds the designed state");
  assert.ok(att.includes('"es-glyph"'), "the state leads with a glyph");
  assert.ok(att.includes('"es-msg"'), "the state carries its message");
  // the message string is byte-identical — it rides along unchanged.
  assert.ok(att.includes("nothing needs a click"), "EMPTY_TEXT is unchanged");
});

test("reasonText: the engine's classes, the mention's sequence, the verbatim fallback", () => {
  assert.equal(reasonText({ reason: "review-gate" }), "review gate");
  assert.equal(reasonText({ reason: "mention" }), "mention");
  // the mention carries its comment sequence (the thread's newest
  // unresolved @mention)
  assert.equal(reasonText({ reason: "mention", comment_seq: 42 }), "mention #42");
  assert.equal(reasonText({ reason: "ops-block" }), "ops block");
  assert.equal(reasonText({ reason: "merge-gate" }), "merge gate");
  assert.equal(reasonText({ reason: "review-gate-empty" }), "review gate empty");
  assert.equal(reasonText({ reason: "review-escalated" }), "review escalated");
  // an unknown class (a future engine class) renders verbatim — the
  // page never hides a reason it does not know
  assert.equal(reasonText({ reason: "future-class" }), "future-class");
});

const entry = (over: {
  status?: string;
  priority?: number;
  assignee?: string;
  reviewer?: string;
  created?: string;
  review_class?: string;
} = {}) => ({
  key: "LIA-7",
  reasons: [],
  task: {
    title: "the row",
    status: over.status ?? "review",
    priority: over.priority ?? 3,
    assignee: over.assignee,
    reviewer: over.reviewer,
    created_at: over.created ?? "2026-11-26T00:00:00Z",
    review_class: over.review_class,
  },
});

test("rowSub: the recorded review class — the human row names its one-click, the agent row names its lane", () => {
  // The human class: the owner's verdict IS the pending decision — the
  // row says so (R5: the one-click approval is legible in the window).
  assert.deepEqual(
    rowSub(entry({ review_class: "human" })),
    ["p3", "review", "human class — your approve is the decision"],
  );
  // The agent class: the machine's lane (the review runs in parallel
  // with the merge, R4) — named, not actionable by the owner.
  assert.deepEqual(
    rowSub(entry({ review_class: "agent" })),
    ["p3", "review", "agent class"],
  );
  // The none class: no review is required — the row says nothing is owed.
  assert.deepEqual(
    rowSub(entry({ review_class: "none" })),
    ["p3", "review", "no review required"],
  );
  // The uncomputed row (no recorded decision): no class label — the
  // pre-routing reading stands.
  assert.deepEqual(rowSub(entry()), ["p3", "review"]);
});

test("rowSub: priority, status, then the owners — absent owners drop out", () => {
  assert.deepEqual(rowSub(entry()), ["p3", "review"]);
  assert.deepEqual(
    rowSub(entry({ priority: 5, status: "blocked", assignee: "go" })),
    ["p5", "blocked", "→ go"],
  );
  assert.deepEqual(
    rowSub(
      entry({
        priority: 0,
        status: "in_progress",
        assignee: "go",
        reviewer: "hermes",
      }),
    ),
    ["p0", "in_progress", "→ go", "reviewer hermes"],
  );
});

test("byUrgency: the most urgent first, the longest-waiting click leads within a priority (LIA-648)", () => {
  // The projection's order is not the queue's: the p2 row leads the
  // input. Priority ascending (the low number is the high urgency),
  // created_at ascending within a priority (the oldest created first —
  // the longest-waiting click leads).
  const items = [
    entry({ priority: 2, created: "2026-11-25T00:00:00Z" }),
    entry({ priority: 1, created: "2026-11-26T00:00:00Z" }),
    entry({ priority: 1, created: "2026-11-24T00:00:00Z" }),
  ];
  assert.deepEqual(
    byUrgency(items).map((e: AttentionEntry) => e.task.priority + "@" + e.task.created_at),
    ["1@2026-11-24T00:00:00Z", "1@2026-11-26T00:00:00Z", "2@2026-11-25T00:00:00Z"],
  );
  // The projection's rows are not mutated (the sort works on a copy).
  assert.equal(items[0].task.priority, 2);
  // The key is the final tie-break: equal priority AND created_at
  // order by key, so the order is deterministic for any projection.
  const tied = [
    { ...entry({ priority: 1, created: "2026-11-26T00:00:00Z" }), key: "LIA-9" },
    { ...entry({ priority: 1, created: "2026-11-26T00:00:00Z" }), key: "LIA-2" },
  ];
  assert.deepEqual(byUrgency(tied).map((e: AttentionEntry) => e.key), ["LIA-2", "LIA-9"]);
  // An empty queue is empty.
  assert.deepEqual(byUrgency([]), []);
});

test("attentionTitle: the count rides document.title, zero leaves the base (LIA-952)", () => {
  const base = "liaisely · board";
  // count > 0 prefixes "(N)" — the tab announces the decision window
  // while it is backgrounded (Notifications are unavailable on the
  // http:// LAN origin).
  assert.equal(attentionTitle(3, base), "(3) liaisely · board");
  assert.equal(attentionTitle(1, base), "(1) liaisely · board");
  // At zero the base returns unchanged — no "(0)" litter.
  assert.equal(attentionTitle(0, base), base);
  // Pure over the base it is given: the never-stack law lives in the
  // caller (main.ts captures BASE_TITLE once and passes it every
  // time), so whatever the last count was, the next prefix is computed
  // from the base alone.
  assert.equal(attentionTitle(2, base), "(2) liaisely · board");
  // The wiring pin: the badge funnel is the ONE place the title is
  // written, so the page-open render and the 30s count-only refresh
  // (refreshAttention -> setBadge) both carry it — no second poll.
  const main = readFileSync(new URL("../dist/main.js", import.meta.url), "utf8");
  assert.ok(
    main.includes("attentionTitle(count, BASE_TITLE)"),
    "main.js: setBadge must write document.title through attentionTitle over the captured base",
  );
});
