/**
 * The detail overlay's read-first shape (LIA-896): the owner's flow is
 * to READ the row — status, description, comments, activity lead, and
 * the edit form is collapsed by default. The pins sit on the EMITTED
 * dist/ (the exact bytes the binary serves — npm run build first),
 * like the other dist pins:
 *
 * - the read content leads: the description render, the comment thread,
 *   and the activity list all appear in the view's code BEFORE the edit
 *   form's save button (the source order IS the render order — the
 *   overlay body appends top to bottom);
 * - the edit group is collapsed by default: the open/closed state rides
 *   the page state (state.detailEditOpen), one toggle control flips it,
 *   and the page's state object seeds it closed;
 * - the description textarea auto-grows (scrollHeight) with the autogrow
 *   class — no nested scrollbar inside the scrolling panel.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const read = (p: string) =>
  readFileSync(new URL(`../dist/${p}`, import.meta.url), "utf8");

const detail = read("detail.js");
const main = read("main.js");

test("read-first: description, comments, and activity lead the edit form (emitted dist)", () => {
  const save = detail.indexOf('"save fields"');
  assert.ok(save > 0, "the edit form's save button must exist");
  assert.ok(
    detail.indexOf("renderMarkdown(") < save,
    "the rendered description must lead the edit form",
  );
  assert.ok(
    detail.indexOf('"comments · "') < save,
    "the comment thread must lead the edit form",
  );
  assert.ok(
    detail.indexOf('"activity"') < save,
    "the activity list must lead the edit form",
  );
});

test("the edit group is collapsed by default, one control flips it (emitted dist)", () => {
  // the state rides the page (session-persistent across re-renders)…
  assert.ok(
    main.includes("detailEditOpen: false"),
    "the page state must seed the edit group closed",
  );
  assert.ok(
    detail.includes("d.state.detailEditOpen"),
    "the view must read/write the page's edit-group state",
  );
  // …and the one control carries the expand/collapse vocabulary.
  assert.ok(detail.includes('"collapse edit fields"'));
  assert.ok(detail.includes('"expand edit fields"'));
  // the form starts hidden unless the session left it open.
  assert.ok(detail.includes("eform.hidden = !d.state.detailEditOpen"));
});

test("the description textarea auto-grows — no nested scrollbar (emitted dist)", () => {
  assert.ok(detail.includes('"autogrow"'), "the textarea carries the autogrow class");
  assert.ok(detail.includes("scrollHeight"), "the textarea grows to its content");
  assert.ok(!detail.includes("descInp.rows = 3"), "the fixed 3-row textarea is gone");
});

test("a re-render while the group shows grows the textarea once (emitted dist)", () => {
  // LIA-919 review finding: every render recreates the textarea at the
  // browser default height. When the session left the edit group open
  // (save, VERSION_CONFLICT re-read), the emitted view must grow it
  // once — and only once the form is attached, because scrollHeight
  // reads 0 while detached. Expand-click and input keep their own grow.
  const attach = detail.indexOf("body.appendChild(eform)");
  assert.ok(attach > 0, "the edit form must attach to the overlay body");
  const grow = detail.lastIndexOf('descInp.style.height = "auto"');
  assert.ok(
    grow > attach,
    "the grow-on-render must follow the attach (scrollHeight is 0 detached)",
  );
  assert.ok(
    detail.includes("d.state.detailEditOpen && descInp"),
    "the grow-on-render must be gated on the group showing and the textarea existing",
  );
});