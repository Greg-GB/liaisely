// admin-workflow.test.ts — the structured workflow editor's pure
// helpers (LIA-940), pinned against the EMITTED dist/ (npm run build
// first), like the other view pins. The editor's law: one draft
// object, two views, one save path; the LIA-390 wire semantics (empty
// numeric field = the key omitted, engine-default on the server); the
// engine stays the referee for its ranges (the client only pre-warns).
// The DOM assembly is thin (the view module's stated discipline); the
// helpers below carry the logic.
import { test } from "node:test";
import assert from "node:assert";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import {
  WF_ROLES,
  WF_PROOF_OPTIONS,
  WF_ENABLED_OPTIONS,
  WF_ATTENTION_DEFAULTS,
  wfClone,
  setWfNum,
  wfInUseCounts,
  wfAddStatus,
  wfMoveStatus,
  wfMoveStatusTo,
  wfSensitiveAdd,
  wfSensitiveRemove,
  WF_CONDITION_KINDS,
  wfRuleCondition,
  wfRuleSetCondition,
  wfRoutingAdd,
  wfRoutingRemove,
  wfRoutingMove,
  wfTidy,
  wfRangeWarnings,
  wfJsonText,
  wfParseJson,
} from "../dist/admin.js";

const here = fileURLToPath(new URL(".", import.meta.url));
const adminJs = readFileSync(join(here, "..", "dist", "admin.js"), "utf8");

// A W1Default-shaped workflow with the R2 fields a board may carry.
// (any: the fixture mutates optional fields the literal shape lacks.)
const wf = (): any => ({
  statuses: [
    { key: "backlog", label: "Backlog", role: "start" },
    { key: "ready", label: "Ready", role: "ready" },
    { key: "in_progress", label: "In progress", role: "active" },
    { key: "review", label: "Review", role: "review" },
    { key: "done", label: "Done", role: "end", requires_note: true },
    { key: "cancelled", label: "Cancelled", role: "end" },
    { key: "blocked", label: "Blocked", role: "blocked" },
  ],
  claim: { from: "ready", to: "in_progress", ttl_min: 30, max_held: 1 },
  review: { gated_by: "reviewer" },
  attention: { active_stale_min: 240, blocked_stale_min: 720, review_stale_min: 720, review_unclaimed_min: 120 },
  auto_merge: { proof: "bar" },
});

// --- setWfNum: the LIA-390 wire law --------------------------------------

test("setWfNum: a whole number is written as-is", () => {
  const o: Record<string, unknown> = {};
  assert.equal(setWfNum(o, "ttl_min", "45"), null);
  assert.equal(o.ttl_min, 45);
});

test("setWfNum: empty / whitespace = the key omitted (clear-to-default)", () => {
  const o = { max_held: 3 };
  assert.equal(setWfNum(o, "max_held", ""), null);
  assert.equal("max_held" in o, false);
  assert.equal(setWfNum(o, "max_attempts", "   "), null);
  assert.equal("max_attempts" in o, false);
});

test("setWfNum: type garbage yields a warning and leaves the key unset", () => {
  const o = { ttl_min: 30 };
  const warn = setWfNum(o, "ttl_min", "abc");
  assert.ok(warn && warn.includes("not a number"));
  assert.equal("ttl_min" in o, false, "the garbage key must not reach the wire");
  const warn2 = setWfNum(o, "ttl_min", "1.5");
  assert.ok(warn2 && warn2.includes("whole number"));
  assert.equal("ttl_min" in o, false);
});

test("setWfNum: a float is allowed when whole=false (cost_bound)", () => {
  const o: Record<string, unknown> = {};
  assert.equal(setWfNum(o, "cost_bound", "2.5", false), null);
  assert.equal(o.cost_bound, 2.5);
});

test("setWfNum: out-of-range integers are written (the engine is the referee)", () => {
  const o: Record<string, unknown> = {};
  assert.equal(setWfNum(o, "ttl_min", "99999"), null);
  assert.equal(o.ttl_min, 99999, "the client lets it through; the engine refusal renders verbatim");
});

// --- wfClone ---------------------------------------------------------------

test("wfClone: the draft is independent of the loaded workflow", () => {
  const w = wf();
  const c = wfClone(w);
  c.claim.ttl_min = 60;
  c.statuses[0].label = "Changed";
  assert.equal(w.claim.ttl_min, 30);
  assert.equal(w.statuses[0].label, "Backlog");
});

// --- wfInUseCounts ----------------------------------------------------------

test("wfInUseCounts: live rows per status key", () => {
  const counts = wfInUseCounts([
    { status: "ready" },
    { status: "in_progress" },
    { status: "in_progress" },
    { status: "review" },
  ]);
  assert.deepEqual(counts, { ready: 1, in_progress: 2, review: 1 });
  assert.deepEqual(wfInUseCounts([]), {});
});

// --- wfAddStatus / wfMoveStatus --------------------------------------------

test("wfAddStatus: appends with a unique generated key, end role", () => {
  const d = wf();
  const st = wfAddStatus(d);
  assert.equal(st.role, "end");
  assert.equal(d.statuses.length, 8);
  assert.equal(d.statuses[7], st);
  const keys = d.statuses.map((s: any) => s.key);
  assert.equal(new Set(keys).size, keys.length, "keys must stay unique");
  // A second add skips the taken key.
  const st2 = wfAddStatus(d);
  assert.notEqual(st2.key, st.key);
  assert.equal(new Set(d.statuses.map((s: any) => s.key)).size, 9);
});

test("wfMoveStatus: swaps within the table, no-op at the bounds", () => {
  const d = wf();
  assert.equal(wfMoveStatus(d, 0, -1), false, "the first row cannot move up");
  assert.equal(wfMoveStatus(d, 6, 1), false, "the last row cannot move down");
  assert.equal(wfMoveStatus(d, 1, -1), true);
  assert.equal(d.statuses[0].key, "ready");
  assert.equal(d.statuses[1].key, "backlog");
  assert.equal(wfMoveStatus(d, 0, 1), true);
  assert.equal(d.statuses[0].key, "backlog", "the move back restores the order");
  assert.equal(d.statuses[1].key, "ready");
});

// --- sensitive paths ---------------------------------------------------------

test("wfSensitiveAdd: trims, refuses empty and duplicates", () => {
  const d = wf();
  assert.equal(wfSensitiveAdd(d, "  internal/  "), null);
  assert.deepEqual(d.review.sensitive_paths, ["internal/"]);
  const dup = wfSensitiveAdd(d, "internal/");
  assert.ok(dup && dup.includes("already"));
  assert.equal(wfSensitiveAdd(d, "   "), "empty path — nothing added");
  assert.deepEqual(d.review.sensitive_paths, ["internal/"], "the refusals change nothing");
});

test("wfSensitiveRemove: drops the path; an emptied list leaves the wire", () => {
  const d = wf();
  wfSensitiveAdd(d, "internal/");
  wfSensitiveAdd(d, "go.mod");
  assert.equal(wfSensitiveRemove(d, 0), true);
  assert.deepEqual(d.review.sensitive_paths, ["go.mod"]);
  assert.equal(wfSensitiveRemove(d, 5), false);
  wfSensitiveRemove(d, 0);
  assert.equal("sensitive_paths" in d.review, false, "empty list = absent = the engine's built-in list");
});

// --- wfTidy -------------------------------------------------------------------

test("wfTidy: sub-objects the form left empty leave the wire", () => {
  const d = wf();
  d.attention = {};
  d.auto_merge = {};
  wfTidy(d);
  assert.equal("attention" in d, false);
  assert.equal("auto_merge" in d, false);
});

test("wfTidy: fields the form does not offer pass through untouched", () => {
  const d = wf();
  d.review.routing = [{ if: "default", class: "human" }];
  d.review.sensitive_paths = ["internal/"];
  d.statuses[4].gate = { cmd: "/bin/true" };
  wfTidy(d);
  assert.deepEqual(d.review.routing, [{ if: "default", class: "human" }]);
  assert.deepEqual(d.review.sensitive_paths, ["internal/"]);
  assert.deepEqual(d.statuses[4].gate, { cmd: "/bin/true" });
  assert.equal(d.claim.from, "ready");
  assert.equal(d.claim.to, "in_progress");
});

// --- wfRangeWarnings -----------------------------------------------------------

test("wfRangeWarnings: a healthy workflow warns about nothing", () => {
  assert.deepEqual(wfRangeWarnings(wf()), []);
});

test("wfRangeWarnings: a cleared ttl warns (the engine has no absent-default)", () => {
  const d = wf();
  delete d.claim.ttl_min;
  const w = wfRangeWarnings(d);
  assert.ok(w.some((x) => x.includes("ttl_min is required")));
});

test("wfRangeWarnings: out-of-range values warn, engine-default values do not", () => {
  const d = wf();
  d.claim.ttl_min = 99999;
  d.claim.max_held = 0; // absent/0 = the engine default 1 — legal
  d.claim.max_attempts = -1;
  d.attention.active_stale_min = 0;
  d.attention.review_unclaimed_min = 999999999;
  d.attention.reviewer_stale_days = 366;
  d.attention.cost_bound = 2e9;
  const w = wfRangeWarnings(d).join("\n");
  assert.ok(w.includes("claim ttl_min"), w);
  assert.ok(!w.includes("max_held"), "0 = the engine default, legal");
  assert.ok(w.includes("max_attempts"), w);
  assert.ok(w.includes("active_stale_min"), w);
  assert.ok(w.includes("review_unclaimed_min"), w);
  assert.ok(w.includes("reviewer_stale_days"), w);
  assert.ok(w.includes("cost_bound"), w);
});

test("wfRangeWarnings: reviewer_stale_days 0 is off (legal), 366 is out", () => {
  const d = wf();
  d.attention.reviewer_stale_days = 0;
  assert.deepEqual(wfRangeWarnings(d), []);
  d.attention.reviewer_stale_days = 366;
  assert.ok(wfRangeWarnings(d).some((x) => x.includes("reviewer_stale_days")));
});

test("wfRangeWarnings: structural breaks a JSON edit can make", () => {
  const d = wf();
  d.statuses[1].role = "active"; // duplicates in_progress's role
  const w1 = wfRangeWarnings(d).join("\n");
  assert.ok(w1.includes("duplicate single-slot role active"), w1);
  const d2 = wf();
  d2.statuses[2].requires_note = true; // in_progress is not end-role
  assert.ok(wfRangeWarnings(d2).some((x) => x.includes("requires_note")));
});

// --- wfJsonText / wfParseJson ---------------------------------------------------

test("wfJsonText / wfParseJson: the round-trip is lossless", () => {
  const d = wf();
  const text = wfJsonText(d);
  const res = wfParseJson(text);
  assert.equal(res.ok, true);
  assert.deepEqual(res.draft, d);
});

test("wfParseJson: malformed input is returned, never thrown", () => {
  assert.equal(wfParseJson("{not json").ok, false);
  assert.equal(wfParseJson("[1,2]").ok, false, "an array is not a workflow");
  assert.equal(wfParseJson('"str"').ok, false);
  assert.equal(wfParseJson("null").ok, false);
  const missing = wfParseJson(JSON.stringify({ claim: {}, review: {} }));
  assert.equal(missing.ok, false);
  assert.ok(String(missing.error).includes("statuses"));
});

// --- the emitted surface (text pins, admin-cards style) -------------------------

test("the emitted dist carries the editor's controls and the in-use lock", () => {
  for (const s of [
    "add status",
    "revert to last saved",
    "save workflow",
    "settle-save",
    "in use: ",
    "raw JSON (advanced",
    "one list, two readers",
    "per-board posture",
  ]) {
    assert.ok(adminJs.includes(s), `the editor must emit ${JSON.stringify(s)}`);
  }
});

test("the closed vocabularies match the engine's", () => {
  assert.deepEqual(WF_ROLES, ["start", "ready", "active", "review", "end", "blocked"]);
  assert.deepEqual(WF_PROOF_OPTIONS, [["", "default (bar)"], ["bar", "bar"], ["relaxed", "relaxed"]]);
  assert.deepEqual(WF_ENABLED_OPTIONS, [["", "inherit (server posture)"], ["true", "on (explicit)"], ["false", "off (this board only)"]]);
  assert.deepEqual(WF_ATTENTION_DEFAULTS, {
    active_stale_min: 240,
    blocked_stale_min: 720,
    review_stale_min: 720,
    review_unclaimed_min: 120,
  });
});

// --- the routing rule table (R2, LIA-943) ---------------------------------
// The wire condition is the engine's string form; the helpers split it
// into kind + argument for the editor's two controls. The law mirrored:
// ParseReviewCondition (model.go) — closed vocabulary, diff_over takes
// an optional positive count, default pinned last.

// The live board's real table (8 rules, set 2026-12-09 by hand — LIA-730).
const LIVE_ROUTING = () => [
  { if: "label:no-review", class: "none" },
  { if: "label:critical", class: "human" },
  { if: "owner-named", class: "human" },
  { if: "sensitive", class: "human" },
  { if: "diff_over", class: "agent" },
  { if: "touches:internal/logic/", class: "agent" },
  { if: "multi_author", class: "agent" },
  { if: "default", class: "none" },
];

test("wfRuleCondition: the bare kinds parse with no argument", () => {
  for (const kind of ["sensitive", "multi_author", "owner-named", "default", "diff_over"]) {
    const c = wfRuleCondition(kind);
    assert.equal(c.kind, kind);
    assert.equal(c.arg, "");
    assert.equal(c.known, true, kind + " must be known");
  }
});

test("wfRuleCondition: the prefixed kinds split kind from argument", () => {
  assert.deepEqual(wfRuleCondition("label:critical"), { kind: "label", arg: "critical", known: true });
  assert.deepEqual(wfRuleCondition("touches:internal/logic/"), { kind: "touches", arg: "internal/logic/", known: true });
  assert.deepEqual(wfRuleCondition("touches_core:cmd/"), { kind: "touches_core", arg: "cmd/", known: true });
  assert.deepEqual(wfRuleCondition("diff_over:20"), { kind: "diff_over", arg: "20", known: true });
});

test("wfRuleCondition: what the parser refuses is not known", () => {
  for (const bad of ["label:", "touches:", "touches_core:", "diff_over:0", "diff_over:00", "diff_over:abc", "diff_over: 5", "foo", "foo:x", "", ":x", "LABEL:x"]) {
    assert.equal(wfRuleCondition(bad).known, false, JSON.stringify(bad) + " must not be known");
  }
});

test("wfRuleSetCondition: kind + argument round-trips through the wire form", () => {
  const rule = { if: "", class: "none" };
  wfRuleSetCondition(rule, "label", "critical");
  assert.equal(rule.if, "label:critical");
  assert.deepEqual(wfRuleCondition(rule.if), { kind: "label", arg: "critical", known: true });
  wfRuleSetCondition(rule, "touches", "internal/");
  assert.equal(rule.if, "touches:internal/");
  wfRuleSetCondition(rule, "diff_over", "50");
  assert.equal(rule.if, "diff_over:50");
  // The bare kinds carry no argument.
  wfRuleSetCondition(rule, "sensitive", "");
  assert.equal(rule.if, "sensitive");
  wfRuleSetCondition(rule, "default", "");
  assert.equal(rule.if, "default");
  // diff_over with an empty argument is the bare form (the board bound).
  wfRuleSetCondition(rule, "diff_over", "");
  assert.equal(rule.if, "diff_over");
  // A required-argument kind with an empty argument writes the invalid
  // wire form on purpose — the engine is the referee.
  wfRuleSetCondition(rule, "label", "");
  assert.equal(rule.if, "label:");
  assert.equal(wfRuleCondition(rule.if).known, false);
});

test("wfRoutingAdd: the new row is valid and lands before the default", () => {
  const d = wf();
  d.review.routing = LIVE_ROUTING();
  wfRoutingAdd(d);
  const rules = d.review.routing;
  assert.equal(rules.length, 9);
  assert.deepEqual(rules[8], { if: "default", class: "none" }, "default stays last");
  assert.deepEqual(rules[7], { if: "sensitive", class: "none" }, "the new row lands before the default");
  assert.equal(wfRuleCondition(rules[7].if).known, true);
});

test("wfRoutingAdd: appends to an empty or missing table", () => {
  const d = wf();
  wfRoutingAdd(d); // no routing at all
  assert.equal(d.review.routing.length, 1);
  assert.deepEqual(d.review.routing[0], { if: "sensitive", class: "none" });
  wfRoutingAdd(d);
  assert.equal(d.review.routing.length, 2);
});

test("wfRoutingRemove: the row leaves; an emptied table leaves the wire", () => {
  const d = wf();
  d.review.routing = [{ if: "sensitive", class: "none" }, { if: "default", class: "none" }];
  assert.equal(wfRoutingRemove(d, 0), true);
  assert.deepEqual(d.review.routing, [{ if: "default", class: "none" }]);
  assert.equal(wfRoutingRemove(d, 5), false, "out of range");
  wfRoutingRemove(d, 0);
  assert.equal(d.review.routing, undefined, "an emptied table is dropped from the wire");
});

test("wfRoutingMove: swaps rows; the default entry never moves", () => {
  const d = wf();
  d.review.routing = [
    { if: "label:a", class: "none" },
    { if: "label:b", class: "none" },
    { if: "default", class: "none" },
  ];
  assert.equal(wfRoutingMove(d, 0, 1), true);
  assert.deepEqual(d.review.routing.map((r: { if: string }) => r.if), ["label:b", "label:a", "default"]);
  // The default is pinned last: neither direction touches it, and the
  // row above it cannot swap into its slot.
  assert.equal(wfRoutingMove(d, 2, -1), false, "the default does not move up");
  assert.equal(wfRoutingMove(d, 1, 1), false, "the row above the default does not swap into it");
  assert.deepEqual(d.review.routing.map((r: { if: string }) => r.if), ["label:b", "label:a", "default"]);
  assert.equal(wfRoutingMove(d, 0, -1), false, "out of range");
  const bare = wf();
  assert.equal(wfRoutingMove(bare, 0, 1), false, "no routing table");
});

test("wfRangeWarnings: the routing table's laws are pre-pointed", () => {
  const ok = wf();
  ok.review.routing = LIVE_ROUTING();
  assert.deepEqual(wfRangeWarnings(ok).filter((w) => w.includes("routing")), [], "the live table is clean");

  const d = wf();
  d.review.routing = [
    { if: "default", class: "none" }, // not last
    { if: "foo:x", class: "bogus" }, // unknown condition + class
  ];
  const warns = wfRangeWarnings(d);
  assert.ok(warns.some((w) => w.includes("default entry must be last")), "default-last warned");
  assert.ok(warns.some((w) => w.includes("closed vocabulary")), "unknown condition warned");
  assert.ok(warns.some((w) => w.includes("must be \"none\", \"agent\" or \"human\"")), "class warned");

  const two = wf();
  two.review.routing = [
    { if: "default", class: "none" },
    { if: "default", class: "none" },
  ];
  assert.ok(wfRangeWarnings(two).some((w) => w.includes("at most one default")), "two defaults warned");
});

test("the 8-rule table edits, reorders, and round-trips through the JSON view", () => {
  const d = wf();
  d.review.routing = LIVE_ROUTING();
  // Reorder: the label:critical rule moves up to the top.
  assert.equal(wfRoutingMove(d, 1, -1), true);
  assert.equal(wfRoutingMove(d, 0, -1), false, "the top row cannot move up");
  assert.deepEqual(d.review.routing.slice(0, 3).map((r: { if: string }) => r.if), [
    "label:critical",
    "label:no-review",
    "owner-named",
  ]);
  // The JSON view carries the same order (one draft, two views).
  const res = wfParseJson(wfJsonText(d));
  assert.equal(res.ok, true);
  assert.deepEqual((res as { ok: true; draft: any }).draft.review.routing.map((r: { if: string }) => r.if), d.review.routing.map((r: { if: string }) => r.if));
  // The default is still last after the reorders.
  assert.equal(d.review.routing[7].if, "default");
});

test("WF_CONDITION_KINDS carries the full closed vocabulary", () => {
  assert.deepEqual(WF_CONDITION_KINDS.map((k) => k.kind), [
    "label",
    "sensitive",
    "touches",
    "touches_core",
    "diff_over",
    "multi_author",
    "owner-named",
    "default",
  ]);
  const argless = WF_CONDITION_KINDS.filter((k) => k.arg === "none").map((k) => k.kind);
  assert.deepEqual(argless, ["sensitive", "multi_author", "owner-named", "default"]);
});


// --- LIA-941: the drag-reorder move (wfMoveStatusTo) ---------------------
// The builder drags a node onto another; the move lifts `from` and drops
// it at `to`. Same-law guard as wfMoveStatus: out of bounds or a no-op
// returns false and touches nothing.

test("wfMoveStatusTo: lifting a status onto a later index moves it there", () => {
  const draft = wf();
  assert.equal(wfMoveStatusTo(draft, 0, 2), true);
  assert.deepEqual(
    draft.statuses.map((s: { key: string }) => s.key),
    ["ready", "in_progress", "backlog", "review", "done", "cancelled", "blocked"],
  );
});

test("wfMoveStatusTo: lifting a status onto an earlier index moves it there", () => {
  const draft = wf();
  assert.equal(wfMoveStatusTo(draft, 6, 0), true);
  assert.deepEqual(
    draft.statuses.map((s: { key: string }) => s.key),
    ["blocked", "backlog", "ready", "in_progress", "review", "done", "cancelled"],
  );
});

test("wfMoveStatusTo: a drop on itself is a no-op", () => {
  const draft = wf();
  assert.equal(wfMoveStatusTo(draft, 2, 2), false);
  assert.equal(draft.statuses[2].key, "in_progress");
});

test("wfMoveStatusTo: out-of-bounds indices are refused", () => {
  const draft = wf();
  const before = draft.statuses.map((s: { key: string }) => s.key);
  assert.equal(wfMoveStatusTo(draft, -1, 1), false);
  assert.equal(wfMoveStatusTo(draft, 0, draft.statuses.length), false);
  assert.equal(wfMoveStatusTo(draft, draft.statuses.length, 0), false);
  assert.deepEqual(draft.statuses.map((s: { key: string }) => s.key), before);
});

test("wfMoveStatusTo: an empty status list is a no-op", () => {
  const draft = wf();
  draft.statuses = [];
  assert.equal(wfMoveStatusTo(draft, 0, 0), false);
  assert.deepEqual(draft.statuses, []);
});
