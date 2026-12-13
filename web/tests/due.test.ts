/**
 * Unit tests for the due-chip verdict (LIA-299): the pure helper that
 * decides what the card renders for a schedule — the date text and the
 * overdue mark. Runtime import points at the EMITTED dist/ (the exact
 * bytes the binary serves — npm run build first), like the other suites.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { dueDate, dueView, parseDue } from "../dist/due.js";

const NOW = Date.parse("2026-11-17T12:00:00Z");

test("absent or unparseable due renders nothing", () => {
  assert.equal(dueView(undefined, true, NOW), null);
  assert.equal(dueView("", true, NOW), null);
  assert.equal(dueView("not-a-date", true, NOW), null);
  assert.equal(parseDue("2026-13-45T99:00:00Z"), null);
});

test("future due in an in-flight column is not overdue", () => {
  const v = dueView("2026-11-20T09:00:00Z", true, NOW);
  assert.ok(v);
  assert.equal(v.date, "2026-11-20");
  assert.equal(v.overdue, false);
});

test("past due in an in-flight column is overdue", () => {
  const v = dueView("2026-11-10T09:00:00Z", true, NOW);
  assert.ok(v);
  assert.equal(v.date, "2026-11-10");
  assert.equal(v.overdue, true);
});

test("past due outside an in-flight column is not overdue", () => {
  // done/cancelled rows keep their due date; the clock stopped when the
  // work stopped — the mark would only add noise.
  const v = dueView("2026-11-10T09:00:00Z", false, NOW);
  assert.ok(v);
  assert.equal(v.overdue, false);
});

test("the due instant itself is not overdue (now == due)", () => {
  const v = dueView("2026-11-17T12:00:00Z", true, NOW);
  assert.ok(v);
  assert.equal(v.overdue, false);
});

test("dueDate is the UTC calendar date of the instant", () => {
  assert.equal(dueDate(Date.parse("2026-11-17T23:59:59Z")), "2026-11-17");
  assert.equal(dueDate(Date.parse("2026-11-18T00:00:00Z")), "2026-11-18");
});
