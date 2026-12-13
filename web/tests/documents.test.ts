/**
 * The documents view pin (LIA-693): the board's document surface
 * (docs/product-direction.md) renders the store's truth — the
 * list row's sub label and the detail view's field lines are the
 * document's law fields (key, owner, version, sha, refs, the revision
 * log), nothing the face invents. The pins run on the EMITTED dist/
 * (npm run build first), like the other view-module pins.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { docRowSub, docDetailLines } from "../dist/documents.js";
import { readFileSync } from "node:fs";
import type { Document, DocumentView } from "../src/api.ts";

const SHA = "b825db0d8df5882d707d3d59a231f5ecbcba25267a80a6c24ade6e5c916fd417";

const doc: Document = {
  key: "DOC-1",
  title: "the board's dream-share channel",
  body: "the standing thread",
  sha: SHA,
  owner: "pi",
  labels: [],
  version: 2,
  refs: ["LIA-676"],
  created_by: "pi",
  updated_by: "opencode",
  created_at: "2026-12-03T10:00:00Z",
  updated_at: "2026-12-03T11:00:00Z",
};

const view: DocumentView = {
  document: doc,
  revisions: [
    { version: 1, sha: SHA, actor: "pi", note: "the first", at: "2026-12-03T10:00:00Z" },
    { version: 2, sha: SHA, actor: "opencode", note: "", at: "2026-12-03T11:00:00Z" },
  ],
};

test("the list row's sub label is the document's identity (LIA-693)", () => {
  const sub = docRowSub(doc);
  assert.ok(sub.startsWith("pi · v2 · b825db0d · "), `the sub label: owner, version, sha prefix, updated — got ${sub}`);
});

test("the detail's field lines are the store's truth (LIA-693)", () => {
  const lines = docDetailLines(view);
  assert.equal(lines[0], "DOC-1 · owner pi · version v2");
  assert.equal(lines[1], `sha ${SHA}`);
  assert.equal(lines[2], "refs (tasks): LIA-676");
  assert.ok(lines[3].startsWith("created by pi "), `the created/updated line: ${lines[3]}`);
  assert.ok(lines[3].includes("· updated by opencode "));
  // one line per revision, in the store's order (create first).
  assert.ok(lines[5].startsWith("v1 · pi · "), `revision 1: ${lines[5]}`);
  assert.ok(lines[5].includes("sha b825db0d — the first"));
  // a note-less revision carries no em-dash tail.
  assert.ok(lines[6].startsWith("v2 · opencode · "), `revision 2: ${lines[6]}`);
  assert.ok(!lines[6].includes("—"));
});

test("a document with no refs renders 'refs: none' (LIA-693)", () => {
  const v: DocumentView = {
    document: { ...doc, refs: [] },
    revisions: view.revisions,
  };
  assert.equal(docDetailLines(v)[2], "refs: none");
});

test("the page is wired into the frame (LIA-693)", () => {
  const main = readFileSync(new URL("../dist/main.js", import.meta.url), "utf8");
  const docs = readFileSync(new URL("../dist/documents.js", import.meta.url), "utf8");
  assert.ok(main.includes('"documents", "documents-page"'), "the view table carries the documents page");
  assert.ok(main.includes("documents-caption"), "the page sets its caption");
  assert.ok(docs.includes("documents-body"), "the list renders into the documents body");
});

test("the documents page has a search box wired to searchDocuments (LIA-694)", () => {
  const main = readFileSync(new URL("../dist/main.js", import.meta.url), "utf8");
  const docs = readFileSync(new URL("../dist/documents.js", import.meta.url), "utf8");
  // main wires the box: the init handler targets the documents-search input.
  assert.ok(main.includes("initDocumentsSearch"), "main registers the search box's init handler");
  assert.ok(main.includes("documents-search"), "main targets the documents-search input");
  // documents does the work: the shared row renderer + the client search call,
  // and an empty search result says so (a non-empty q with no hits).
  assert.ok(docs.includes("renderDocRows"), "the list and the search share one row renderer");
  assert.ok(docs.includes("renderDocumentSearch"), "documents exports the search renderer");
  assert.ok(docs.includes("searchDocuments"), "the search renderer calls the client's searchDocuments");
  assert.ok(docs.includes("no documents match"), "an empty search result says so");
});

test("the documents empty states are states, and the create form is a section (LIA-871)", () => {
  const docs = readFileSync(new URL("../dist/documents.js", import.meta.url), "utf8");
  // the empty state: a glyph, the message, a hint — the same component
  // for the list's first empty and the search's no-hits.
  assert.ok(docs.includes('"empty-state"'), "the empty state carries its class");
  assert.ok(docs.includes('"es-glyph"'), "the empty state leads with a glyph");
  assert.ok(docs.includes('"es-msg"'), "the empty state carries its message");
  assert.ok(docs.includes('"es-hint"'), "the empty state points at the next action");
  // the create form is a section, not a list card (the .card cursor and
  // rule do not belong on a form).
  assert.ok(docs.includes('"doc-create"'), "the create form carries its section class");
  assert.ok(!docs.includes('"card doc-create"'), "the create form is not a list card");
});

test("the create form hides behind its control and the list leads (LIA-901)", () => {
  const docs = readFileSync(new URL("../dist/documents.js", import.meta.url), "utf8");
  // The always-open create block dominated the page as documents grew;
  // the form now sits behind a "new document" button that expands it.
  assert.ok(docs.includes('"new document"'), "the create control is a button");
  assert.ok(docs.includes("card.hidden = !card.hidden"), "the control toggles the form open and shut");
  assert.ok(docs.includes("aria-expanded"), "the control reports its expanded state");
  // The labeled reading of the row metadata tokens lives in the tooltip —
  // the compact row keeps its dot string, the newcomer parses on hover.
  assert.ok(docs.includes("owner "), "the metadata tooltip labels the owner token");
  assert.ok(docs.includes("version v"), "the metadata tooltip labels the version token");
  assert.ok(docs.includes("sha "), "the metadata tooltip labels the sha token");
});

test("document rows answer the mouse, not only the keyboard (LIA-853)", () => {
  const docs = readFileSync(new URL("../dist/documents.js", import.meta.url), "utf8");
  // renderDocRows used makeInteractive alone — and makeInteractive is keyboard-only
  // by design — so a mouse click on a document row did nothing. The row now carries
  // its own onclick, paired exactly as every other row view does (attention.ts).
  assert.ok(docs.includes("row.onclick = open"), "the document row must wire a mouse click handler");
  // The mouse click and the keyboard activation share ONE callback (open), so the
  // two inputs cannot drift apart.
  assert.ok(docs.includes("makeInteractive(row, open"), "keyboard activation and the mouse click share one callback");
});
