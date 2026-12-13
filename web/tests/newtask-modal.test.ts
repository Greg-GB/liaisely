/**
 * The new-task modal's field discipline (LIA-897): visible labels on
 * every field, key/label autocomplete, and an explicit Cancel. The pins
 * sit on the EMITTED dist/ (the exact bytes the binary serves — npm run
 * build first), like the other dist pins:
 *
 * - title and description wear visible labels through the form's frow
 *   vocabulary (placeholder-only fields lose their label on input —
 *   the a11y floor);
 * - parent and blocked-by autocomplete against the board's loaded task
 *   keys (the reviewer field's datalist pattern — the form offers, the
 *   engine judges); the label input suggests the board's existing
 *   labels;
 * - an explicit Cancel button closes the form (the x-only close used
 *   to discard typed data silently).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const read = (p: string) =>
  readFileSync(new URL(`../dist/${p}`, import.meta.url), "utf8");

const main = read("main.js");

test("every field wears a visible label (emitted dist)", () => {
  // the title/description labels are new; the rest already rode frow.
  assert.ok(main.includes('frow("title"'), "the title field carries a visible label");
  assert.ok(main.includes('frow("description"'), "the description field carries a visible label");
  assert.ok(main.includes('frow("labels"'));
  assert.ok(main.includes('frow("due"'));
  assert.ok(main.includes('frow("parent"'));
  assert.ok(main.includes('frow("blocked by"'));
  assert.ok(main.includes('frow("risk"'));
});

test("parent/blocked-by autocomplete against board keys; labels suggest board labels (emitted dist)", () => {
  // one key list, both key fields point at it (the datalist pattern).
  assert.ok(main.includes('"newtask-keys"'), "the key-candidate list exists");
  assert.ok(
    main.includes('parent.setAttribute("list", "newtask-keys")'),
    "the parent field autocompletes board keys",
  );
  assert.ok(
    main.includes('blockedBy.setAttribute("list", "newtask-keys")'),
    "the blocked-by field autocompletes board keys",
  );
  // the label suggestions: the union over the loaded rows, sorted.
  assert.ok(main.includes('"newtask-labels"'), "the label-candidate list exists");
  assert.ok(
    main.includes('labels.setAttribute("list", "newtask-labels")'),
    "the label field suggests existing board labels",
  );
});

test("an explicit Cancel closes the form (emitted dist)", () => {
  assert.ok(main.includes('el("button", "cancel"'), "the Cancel button exists");
  // type=button keeps it off the submit path; it closes the overlay.
  assert.ok(main.includes("cancel.type = \"button\""));
  assert.ok(main.includes("cancel.onclick = () => closeOverlay()"));
});