/**
 * The doc-event link pin (LIA-695): a doc-* event row in the feed and the
 * log opens its document. The document key rides the event's data.doc
 * (all four doc kinds — created/updated/transferred/deleted, LIA-677/678);
 * the row is interactive (makeInteractive, the house law) and navigates to
 * the documents page + opens the doc detail. Non-doc rows are untouched.
 *
 * Two pins: (1) the shared docKeyOf helper (a doc event -> its key, any
 * other kind -> null), run on the emitted dist/events.js; (2) the wiring on
 * the emitted dist/ (the feed and the log both resolve the key and call
 * openDocument for a doc row).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { docKeyOf } from "../dist/events.js";
import type { EventItem } from "../src/api.ts";

const ev = (
  seq: number,
  kind: string,
  data: Record<string, unknown>,
  task?: string,
): EventItem => ({ seq, at: "2026-12-04T00:00:00Z", board: "b", kind, actor: "pi", data, task });

test("docKeyOf: a doc-* event yields its key, any other kind yields null (LIA-695)", () => {
  // each of the four doc kinds rides the key in data.doc
  assert.equal(docKeyOf(ev(1, "doc-created", { doc: "DOC-1", title: "t", owner: "pi" })), "DOC-1");
  assert.equal(docKeyOf(ev(2, "doc-updated", { doc: "DOC-2", version: 3, sha: "abc" })), "DOC-2");
  assert.equal(docKeyOf(ev(3, "doc-transferred", { doc: "DOC-3", from: "a", to: "b" })), "DOC-3");
  assert.equal(docKeyOf(ev(4, "doc-deleted", { doc: "DOC-4", version: 1, sha: "abc", note: "n" })), "DOC-4");
  // a non-doc kind yields null (a task event, a claim)
  assert.equal(docKeyOf(ev(5, "task-moved", { from: "ready", to: "in_progress" }, "LIA-1")), null);
  assert.equal(docKeyOf(ev(6, "claimed", {}, "LIA-2")), null);
  // a doc event with no key in the data yields null (defensive)
  assert.equal(docKeyOf(ev(7, "doc-updated", { version: 2 })), null);
});

test("the feed and the log make a doc row open its document (LIA-695)", () => {
  const feed = readFileSync(new URL("../dist/feed.js", import.meta.url), "utf8");
  const log = readFileSync(new URL("../dist/log.js", import.meta.url), "utf8");
  // both views resolve the key through the shared helper and open the document
  assert.ok(feed.includes("docKeyOf"), "the feed row resolves the doc key via the shared helper");
  assert.ok(feed.includes("openDocument"), "the feed row opens the document");
  assert.ok(log.includes("docKeyOf"), "the log row resolves the doc key via the shared helper");
  assert.ok(log.includes("openDocument"), "the log row opens the document");
});
