/**
 * The reviewer field's roster-backed autocomplete (LIA-684): the
 * reviewer input in the detail overlay offers the board's roster as
 * candidates. The pins, on the EMITTED dist/ (the exact bytes the
 * binary serves — npm run build first), like the other dist pins:
 *
 * - the candidate set is the roster, the mention select's pure
 *   derivation (mentionOptions: names, no empties, sorted) — the form
 *   does not judge, it only offers (the engine's role/distinctness
 *   laws are the gate, untouched);
 * - the input binds a native <datalist> (no dependency, no custom UI):
 *   the detail view builds the list from state.who (the roster the
 *   page already loaded for the mention select — no extra fetch) and
 *   points the input at it.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { mentionOptions } from "../dist/moves.js";
import type { Agent } from "../src/api.ts";

const read = (p: string) =>
  readFileSync(new URL(`../dist/${p}`, import.meta.url), "utf8");

const agent = (name: string): Agent =>
  ({
    name,
    capabilities: [],
    roles: [],
    first_seen: "",
    last_seen: "",
    alive: true,
  }) as Agent;

test("the candidate set is the roster, sorted, no empties (mentionOptions)", () => {
  // roster fixture -> the options the datalist renders
  assert.deepEqual(
    mentionOptions([agent("zeta"), agent("owner"), agent(""), agent("pi")]),
    ["owner", "pi", "zeta"],
  );
  // an empty roster offers nothing (the input stays free-text)
  assert.deepEqual(mentionOptions([]), []);
});

test("the reviewer input binds a native datalist fed from state.who", () => {
  const detail = read("detail.js");
  // the datalist element exists and carries the binding id
  assert.ok(
    detail.includes('rkinds.id = "reviewer-kinds"'),
    "the datalist must exist with the binding id",
  );
  // the input points at it
  assert.ok(
    detail.includes('rinp.setAttribute("list", "reviewer-kinds")'),
    "the reviewer input must bind the datalist",
  );
  // the options come from the roster already in page state (the same
  // derivation as the mention select) — no extra fetch, no role filter
  assert.ok(
    detail.includes("mentionOptions(d.state.who)"),
    "the candidates must be the roster from page state",
  );
  // and the datalist is rendered (in the form row, not dropped)
  assert.ok(
    detail.includes("rrow.appendChild(rkinds)"),
    "the datalist must be in the DOM (a list without a host is dead)",
  );
});
