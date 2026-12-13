// documents.ts — the board's document surface (LIA-693): the list page and
// the detail view over the document entity's existing REST routes
// (docs/product-direction.md). The face owns no document law — the
// page is a thin render of the service's data: the sha, the version, the
// owner, and the revision log are the store's truth; the page displays
// them.
import type { Client, Document, DocumentPage, DocumentView } from "./api.js";
import { LiaiselyError } from "./api.js";
import { makeInteractive } from "./a11y.js";
import { describeError } from "./moves.js";
import { ago } from "./due.js";

// The deps the documents page needs from the page (the same shape as the
// other view modules): the client + board, the render helpers, the
// flash, and the overlay pair (the detail view reuses the page's overlay).
export interface DocumentsDeps {
  client: Client;
  board: string;
  el: (tag: string, text?: string | null, cls?: string) => HTMLElement;
  $: (id: string) => HTMLElement;
  flash: (msg: string, bad?: boolean) => void;
  openOverlay: (title: string) => void;
  closeOverlay: () => void;
}

// docRowSub — the list row's sub label: owner · version · sha prefix ·
// updated (the same identity the board's task rows show).
export function docRowSub(doc: Document): string {
  return `${doc.owner} · v${doc.version} · ${doc.sha.slice(0, 8)} · ${ago(doc.updated_at)}`;
}

// docDetailLines — the detail view's field lines (the overlay body): the
// document's law fields, then one line per revision in the store's order
// (the create first, the newest last).
export function docDetailLines(v: DocumentView): string[] {
  const d = v.document;
  const lines: string[] = [
    `${d.key} · owner ${d.owner} · version v${d.version}`,
    `sha ${d.sha}`,
    d.refs.length ? `refs (tasks): ${d.refs.join(", ")}` : "refs: none",
    `created by ${d.created_by} ${ago(d.created_at)} · updated by ${d.updated_by} ${ago(d.updated_at)}`,
    "",
  ];
  for (const r of v.revisions ?? []) {
    lines.push(
      `v${r.version} · ${r.actor} · ${ago(r.at)} · sha ${r.sha.slice(0, 8)}${r.note ? ` — ${r.note}` : ""}`,
    );
  }
  return lines;
}

// renderDocRows — the shared row renderer (LIA-694): one card per document
// (title, key, sub label), each opening the detail overlay. The plain list
// AND the search box both call this, so a list row and a search hit are the
// same component (the face invents nothing — the row is the store's data).
function renderDocRows(d: DocumentsDeps, items: Document[]): void {
  const body = d.$("documents-body");
  for (const doc of items) {
    const row = d.el("div", null, "card");
    row.appendChild(d.el("div", doc.title));
    const meta = d.el("div", `${doc.key} · ${docRowSub(doc)}`, "dim");
    // LIA-901: the compact sub label's tokens are unlabeled — the
    // tooltip carries the labeled reading. The open document's detail
    // already shows the full labeled metadata; the row stays compact.
    meta.title =
      `${doc.key} · owner ${doc.owner} · version v${doc.version} · sha ${doc.sha} · ` +
      `updated ${ago(doc.updated_at)} by ${doc.updated_by}`;
    row.appendChild(meta);
    // makeInteractive wires keyboard only (Enter/Space) by design; the mouse
    // click is this row's own onclick, paired exactly as every other row view
    // does (attention.ts). A shared click handler inside makeInteractive would
    // double-fire — existing callers set their own onclick. Documents was the
    // only view that left its rows mouse-dead (LIA-853).
    const open = () => void openDocDetail(d, doc.key);
    makeInteractive(row, open, `open document ${doc.key}`);
    row.onclick = open;
    body.appendChild(row);
  }
}

// emptyState — the designed empty state (LIA-871): a glyph, the
// message, and a hint line pointing at the next action. The same
// component for the list's first empty and the search's no-hits, so
// both read as states, not gaps.
function emptyState(d: DocumentsDeps, msg: string, hint: string): HTMLElement {
  const es = d.el("div", null, "empty-state");
  es.appendChild(d.el("div", "▤", "es-glyph"));
  es.appendChild(d.el("div", msg, "es-msg"));
  es.appendChild(d.el("div", hint, "es-hint"));
  return es;
}

// newDocumentForm — the new-document affordance (LIA-800): a title + body
// card atop the list, saved via the documents POST (the server assigns
// the key and the first sha). An empty title or body is refused client-
// side; an engine refusal renders verbatim; on success the list
// re-renders with the new row.
function newDocumentForm(d: DocumentsDeps, body: HTMLElement): void {
  // LIA-901: the list leads — the create form hides behind a "new
  // document" control and expands inline when asked for. The old
  // always-open block dominated the page as the document count grew.
  // A labelled, contained create block (LIA-855 UI refresh, sectioned
  // LIA-871): the doc-create class is a bordered section — not a list
  // card (the .card cursor and rule do not belong on a form) —
  // stacking the fields so they read as one form.
  const toggle = d.el("button", "new document", "btn") as HTMLButtonElement;
  toggle.type = "button";
  toggle.setAttribute("aria-expanded", "false");
  const card = d.el("div", null, "doc-create");
  card.hidden = true;
  const t = d.el("input") as HTMLInputElement;
  t.type = "text";
  t.placeholder = "title";
  t.maxLength = 200;
  const b = d.el("textarea") as HTMLTextAreaElement;
  b.placeholder = "body";
  b.rows = 3;
  const save = d.el("button", "create document", "btn") as HTMLButtonElement;
  save.type = "button";
  toggle.onclick = () => {
    card.hidden = !card.hidden;
    toggle.setAttribute("aria-expanded", String(!card.hidden));
    if (!card.hidden) t.focus();
  };
  save.onclick = async () => {
    const title = t.value.trim();
    const text = b.value;
    if (!title || !text.trim()) {
      d.flash("a document needs a title and a body");
      return;
    }
    save.disabled = true;
    try {
      const v = await d.client.createDocument(d.board, { title, body: text });
      d.flash(v.document.key + " created", false);
      await renderDocumentsPage(d);
    } catch (e) {
      d.flash(describeError(e));
    } finally {
      save.disabled = false;
    }
  };
  card.appendChild(t);
  card.appendChild(b);
  card.appendChild(save);
  body.appendChild(toggle);
  body.appendChild(card);
}

// renderDocumentsPage — the plain list: one page of documents, plus a
// "show more" row while a next cursor remains. A first page (no cursor)
// replaces the body; a follow-up appends.
export async function renderDocumentsPage(
  d: DocumentsDeps,
  cursor?: string,
): Promise<void> {
  const body = d.$("documents-body");
  if (!cursor) body.replaceChildren();
  let page: DocumentPage;
  try {
    page = await d.client.documents(d.board, 50, cursor);
  } catch (e) {
    d.flash(describeError(e), true);
    return;
  }
  if (!cursor && !page.items.length) {
    body.appendChild(
      emptyState(d, "no documents on this board yet", "create the first one with the new document button"),
    );
  }
  if (!cursor) newDocumentForm(d, body);
  renderDocRows(d, page.items);
  if (page.next_cursor) {
    const more = d.el("div", `show more (${page.items.length} shown)`, "card");
    makeInteractive(
      more,
      () => void renderDocumentsPage(d, page.next_cursor),
      "show more documents",
    );
    body.appendChild(more);
  }
}

// renderDocumentSearch — the search box's result view (LIA-694): the hits
// for q, rendered with the same row component as the list. An empty q is
// the plain list (the caller cleared the box); a non-empty q with no hits
// says so. One page — the phrase law's result set is small, no cursor loop.
export async function renderDocumentSearch(
  d: DocumentsDeps,
  q: string,
): Promise<void> {
  const body = d.$("documents-body");
  body.replaceChildren();
  const query = q.trim();
  if (!query) {
    await renderDocumentsPage(d);
    return;
  }
  let page: DocumentPage;
  try {
    page = await d.client.searchDocuments(d.board, query, 50);
  } catch (e) {
    d.flash(describeError(e), true);
    return;
  }
  if (!page.items.length) {
    body.appendChild(
      emptyState(d, `no documents match "${query}"`, "press Esc to clear the search"),
    );
    return;
  }
  renderDocRows(d, page.items);
}

// openDocDetail — the detail overlay: the field lines, then the body as
// stored (the sha pins those bytes — a drifted body is refused by the
// read path, so what renders is what the pin covers).
export async function openDocDetail(d: DocumentsDeps, key: string): Promise<void> {
  d.openOverlay(`document ${key}`);
  let v: DocumentView;
  try {
    v = await d.client.getDocument(d.board, key);
  } catch (e) {
    d.closeOverlay();
    d.flash(describeError(e), true);
    return;
  }
  const body = d.$("overlay-body");
  for (const line of docDetailLines(v)) {
    body.appendChild(d.el("div", line, "dim"));
  }
  const pre = d.el("pre", v.document.body);
  pre.classList.add("doc-body");
  body.appendChild(pre);

  // the edit form (LIA-800): the full title + body rewrite (the same
  // body is the title-only revision). Owner-only — a non-owner's save
  // is the engine's refusal, rendered verbatim. if_version is the
  // optimistic-concurrency law: one retry against a re-GET (the
  // setReviewer pattern).
  const etitle = d.el("input") as HTMLInputElement;
  etitle.type = "text";
  etitle.value = v.document.title;
  etitle.maxLength = 200;
  const ebody = d.el("textarea") as HTMLTextAreaElement;
  ebody.rows = 4;
  ebody.value = v.document.body;
  const enote = d.el("input") as HTMLInputElement;
  enote.type = "text";
  enote.placeholder = "note (optional)";
  enote.maxLength = 4000;
  body.appendChild(etitle);
  body.appendChild(ebody);
  body.appendChild(enote);
  const erow = d.el("div", null, "moverow");
  const esave = d.el("button", "save", "btn") as HTMLButtonElement;
  esave.type = "button";
  const apply = async (version: number) => {
    await d.client.updateDocument(
      d.board,
      key,
      { title: etitle.value.trim(), body: ebody.value },
      enote.value.trim(),
      version,
    );
  };
  esave.onclick = async () => {
    esave.disabled = true;
    try {
      try {
        await apply(v.document.version);
      } catch (err) {
        if (err instanceof LiaiselyError && err.code === "VERSION_CONFLICT") {
          const fresh = await d.client.getDocument(d.board, key);
          await apply(fresh.document.version); // the single retry
        } else {
          throw err;
        }
      }
      d.flash(key + " saved", false);
      d.closeOverlay();
      await openDocDetail(d, key);
    } catch (err) {
      d.flash(describeError(err));
      if (err instanceof LiaiselyError && err.code === "VERSION_CONFLICT") {
        d.closeOverlay(); // the row moved under us: leave the stale form
      }
    } finally {
      esave.disabled = false;
    }
  };
  erow.appendChild(esave);
  body.appendChild(erow);

  // the delete (LIA-800): a two-step affordance (no native dialogs) —
  // the first click reveals the note input + the confirm, the second
  // performs it. The note is required (the final revision's reason);
  // owner-only; a refusal renders verbatim.
  const drow = d.el("div", null, "moverow");
  const del = d.el("button", "delete", "btn") as HTMLButtonElement;
  del.type = "button";
  const dnote = d.el("input") as HTMLInputElement;
  dnote.type = "text";
  dnote.placeholder = "note (required — the final revision's reason)";
  dnote.maxLength = 4000;
  dnote.hidden = true;
  const dconf = d.el("button", "confirm delete", "btn") as HTMLButtonElement;
  dconf.type = "button";
  dconf.hidden = true;
  del.onclick = () => {
    dnote.hidden = false;
    dconf.hidden = false;
  };
  dconf.onclick = async () => {
    const n = dnote.value.trim();
    if (!n) {
      d.flash("delete needs a note");
      return;
    }
    dconf.disabled = true;
    try {
      await d.client.deleteDocument(d.board, key, n);
      d.flash(key + " deleted", false);
      d.closeOverlay();
      await renderDocumentsPage(d);
    } catch (e) {
      d.flash(describeError(e));
    } finally {
      dconf.disabled = false;
    }
  };
  drow.appendChild(del);
  drow.appendChild(dnote);
  drow.appendChild(dconf);
  body.appendChild(drow);
}
