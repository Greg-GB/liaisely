// main.ts — the board page (M12, LIA-154): the existing read surface
// (boards, status columns, task detail with comments + activity, the
// configuration view, who, stats, the live event feed, the ask box)
// plus the M12 minimal write
// surface: task create, comment with @mention, and the workflow-legal
// move (including claim). The engine is the referee for every move —
// the page offers targets and renders the canonical refusal.
//
// Credential law (M13, LIA-319: the ?token= viewer parameter is
// retired; LIA-401: one-time token entry): the token arrives only from
// the in-page sign-in field and lives in memory only until the board
// accepts it — then it is exchanged ONCE for a server-side session, and
// the page stores and rides the SESSION (never the raw token) in
// localStorage. No credential ever rides the URL, and nothing is sent
// to any origin but this one. The page shell itself is public and
// carries no data.
import { Client, LiaiselyError, } from "./api.js";
import { createSpec, describeError, dropTargets, performDrop, } from "./moves.js";
import { ago, dueView } from "./due.js"; // due-chip + relative time (web/tests/due.test.ts)
import { reviewDecision } from "./review-decision.js"; // the card's decision line (web/tests/review-decision.test.ts)
import { funnelLines } from "./review-funnel.js"; // the review funnel (R5: the in-review rows + the 24h completions)
import { makeInteractive } from "./a11y.js"; // keyboard access to the rows (LIA-645)
import { initFeedSort, renderFeed, restartFeed, } from "./feed.js"; // the live event feed + ticker (LIA-422)
import { paletteFilter } from "./palette.js"; // the command palette's typeahead law (LIA-956)
import { configLines } from "./config.js"; // the configuration view (web/tests/config.test.ts)
import { clearSession, isSession, readSession, writeSession, } from "./remember.js"; // the session remember (LIA-401)
import { renderAdmin, } from "./admin.js"; // the admin/portal section (LIA-422)
import { openDetail as openDetailTask, } from "./detail.js"; // the task-detail view (LIA-422)
import { fmtHours, renderRollups, ROLLUP_WINDOWS, windowLabel, windowStartMs, } from "./rollups.js"; // the rollups view + the page-wide duration format + the shared window preset law (LIA-443/562/635)
import { renderOverview } from "./overview.js"; // the cross-board overview (LIA-453)
import { loadLog, LOG_KINDS, initLogSort } from "./log.js"; // the activity-log browser (LIA-448)
import { lensedRows } from "./board-window.js"; // the board window's lens (LIA-649)
import { displayOrder, filterByAssignee } from "./board.js"; // the board view's display laws (LIA-650, the per-agent lens LIA-700)
import { renderTimeline, setWindow, windowedDone, } from "./timeline.js"; // the due/age timeline view (LIA-447) + the board window's done count (LIA-635)
import { renderFlow } from "./flow.js"; // the Flow view (LIA-910): the workflow state machine, drawn live
import { listAll, renderAttention, attentionTitle, } from "./attention.js"; // the attention view (LIA-563) + the title badge (LIA-952)
import { renderDocumentsPage, renderDocumentSearch, openDocDetail } from "./documents.js"; // the documents view (LIA-693) + the search box (LIA-694) + the doc-event link (LIA-695)
const STRICT_TOKEN_NOTE = " If that was the shared board token, it cannot open this page on a --strict-tokens server (the default) — it authenticates the admin surface only. A personal token opens every board on this server: mint one with `liaisely token add <name>` (run with the shared token), and its value prints once";
/* ---- credential (the sign-in field or the stored session; the raw
   token lives in memory only until the board exchanges it) ---------- */
/* The URL is not a credential path (M13, LIA-319): the ?token= viewer
   parameter is retired — a token in the URL leaks into access logs,
   proxies and Referer headers. The field is the only entry; no
   parameter is parsed, so no scrub is needed (LIA-164's scrub died
   with the path it protected). */
let TOKEN = "";
// BOOTED_FROM_STORE: the in-memory credential is the stored session
// (the boot path), not a freshly typed token — its 401 gets the
// "saved session dead" hint, not the fresh-token hint.
let BOOTED_FROM_STORE = false;
const cleanMsg = (e) => String(e?.message ?? e);
const statusOf = (e) => {
    if (e instanceof LiaiselyError)
        return String(e.status);
    const m = /HTTP (\d{3})/.exec(String(e?.message ?? e));
    return m ? m[1] : "?";
};
const isAuthFail = (e) => e instanceof LiaiselyError && e.auth;
/* ---- state ------------------------------------------------------------ */
const state = {
    client: null,
    boards: [],
    board: new URLSearchParams(location.search).get("board") || "",
    tasks: [],
    prFacts: [],
    workflow: null,
    boardInfo: null, // the board's own metadata (LIA-323)
    me: null, // the signed-in identity (LIA-387)
    who: [],
    roster: [],
    admin: null, // the deployment read (M13, LIA-373)
    tokens: [], // the agent token inventory (admin)
    accounts: [], // the mode-B accounts (admin)
    feed: { board: null, since: 0 },
    feedActive: false,
    detail: null, // the task the overlay is showing
    detailEditOpen: false, // the overlay's edit group stays collapsed until expanded (LIA-896, session state)
    dragging: null, // the card under the pointer (M13, LIA-376)
    search: "", // the active search query (LIA-300) — empty = the plain task list
    activeOnly: true, // hide end-role columns (LIA-300); the board opens on the live columns (LIA-907, Greg 2026-12-10) — DONE alone carried 50+ cards above the working columns; unchecking still reveals the end columns for the session
    activeCol: null, // the mobile tab bar's active column (LIA-889): a status key; null = the first
    assignee: "", // the per-agent lens (LIA-700): show only this agent's rows ("" = all)
    ticker: [], // the last events of the long-poll (LIA-301)
    tickerSeen: new Set(), // seqs already rendered (no re-animation)
    feedItems: [], // the feed window (newest last) — sortable (LIA-309)
    feedDesc: true, // feed date order: newest first (default) (LIA-309)
    feedNew: 0, // unseen arrivals in oldest-first order (LIA-647: the "n new" chip)
    view: "board", // the view on screen (LIA-644: the URL's round-trip)
};
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
/* ---- URL state (LIA-644): board + view are the page's shareable
   context ------------------------------------------------------ */
// The view the URL asked for at boot: applied once, after the board
// resolves; an unknown (or absent) view is the board view, the page's
// default.
let BOOT_VIEW = new URLSearchParams(location.search).get("view") || "";
// urlQuery — the page's shareable state as a query string: the board
// (always, when known) and the view (only a non-default one — the
// board view is the page's default). Pure: the pin tests the bytes.
function urlQuery(board, view) {
    const p = new URLSearchParams();
    if (board)
        p.set("board", board);
    if (view && view !== "board")
        p.set("view", view);
    return p.toString();
}
// syncUrl — write the current board + view into the URL. replaceState,
// not pushState: board and view changes are page state, not history —
// the back button never walks them. The URL carries no credential
// (the ?token= path is dead, LIA-319).
function syncUrl() {
    const q = urlQuery(state.board, state.view);
    history.replaceState(null, "", location.pathname + (q ? "?" + q : ""));
}
/* ---- DOM helpers ------------------------------------------------------ */
const $ = (id) => document.getElementById(id);
function el(tag, text, cls) {
    const n = document.createElement(tag);
    if (text !== undefined && text !== null)
        n.textContent = text;
    if (cls)
        n.className = cls;
    return n;
}
function setConn(text, cls) {
    const c = $("conn");
    c.textContent = text;
    c.className = cls;
}
let flashTimer;
function flash(msg, bad = true) {
    const f = $("flash");
    f.textContent = msg;
    f.hidden = false;
    f.className = bad ? "bad" : "good";
    if (flashTimer)
        clearTimeout(flashTimer);
    flashTimer = window.setTimeout(() => {
        f.hidden = true;
    }, bad ? 8000 : 3000);
}
/* ---- boards (selector) ------------------------------------------------ */
async function loadBoards() {
    const page = await state.client.listBoards();
    state.boards = page.items || [];
    const sel = $("board");
    sel.replaceChildren();
    for (const b of state.boards) {
        // The selector sits in the sidebar (LIA-535): when the name repeats
        // the key (the common case) the label is just the key — the full
        // "name (key)" form would clip at the sidebar's width.
        const o = el("option", b.name && b.name !== b.key ? b.name + " (" + b.key + ")" : b.key);
        o.value = b.key;
        sel.appendChild(o);
    }
    if (state.board && state.boards.some((b) => b.key === state.board)) {
        sel.value = state.board;
    }
    else if (state.boards.length) {
        state.board = state.boards[0].key;
        sel.value = state.board;
    }
    syncUrl(); // the resolved board is the URL's state (LIA-644)
    sel.onchange = () => {
        state.board = sel.value;
        syncUrl(); // the picked board is the URL's state (LIA-644)
        restartFeed(feedDeps);
        refreshTasks();
        refreshWho();
        refreshRoster();
        refreshAdmin(); // the admin section (workflow editor + token ACL) is board-scoped
        setAdminPageTitle(); // the admin view's title is board-scoped too (LIA-543)
        refreshRollupsIfOpen(); // the rollups page (LIA-443) is board-scoped too
        refreshLogIfOpen(); // the log page (LIA-448) is board-scoped too
        void refreshAttention(); // the attention view (LIA-563) is board-scoped too
        probeAsk();
    };
    probeAsk();
}
/* ---- ask (the natural-language query box) ------------------------------ */
async function probeAsk() {
    const wrap = $("ask-wrap");
    if (!state.board) {
        wrap.hidden = true;
        return;
    }
    let present = false;
    try {
        await state.client.ask(state.board, "");
        present = true;
    }
    catch (e) {
        present = e instanceof LiaiselyError && e.status === 400;
    }
    wrap.hidden = !present;
    if (present)
        $("ask-out").replaceChildren();
}
let askBusy = false;
async function doAsk() {
    const inp = $("ask");
    const q = inp.value.trim();
    if (!q || askBusy || !state.board)
        return;
    askBusy = true;
    inp.placeholder = "thinking…";
    const out = $("ask-out");
    out.replaceChildren();
    try {
        const res = await state.client.ask(state.board, q);
        const items = res.items || [];
        if (!items.length) {
            out.appendChild(el("div", "no rows matched", "empty"));
        }
        for (const t of items) {
            const parts = [t.key, t.status, t.title].filter(Boolean);
            out.appendChild(el("div", parts.join(" · "), "k"));
        }
    }
    catch (e) {
        out.appendChild(el("div", cleanMsg(e), "empty"));
    }
    finally {
        askBusy = false;
        inp.placeholder = "plain words, e.g. what is hermes blocked on";
    }
}
/* ---- tasks, grouped by status (columns) -------------------------------- */
/* Follow next_cursor until the list is exhausted (LIA-299): the live
   board is bigger than one 200-row page, and a single fetch dropped
   rows silently — the columns under-counted against the page's own
   stats panel. Bounded at 20 pages (4000 rows): the MVP scale law.
   The search box reuses the same loop (LIA-300): results page just
   like the list. */
async function allTasks(fetchPage) {
    const tasks = [];
    let cursor;
    for (let page = 0; page < 20; page++) {
        const taskPage = await fetchPage(cursor);
        tasks.push(...(taskPage.items || []));
        cursor = taskPage.next_cursor;
        if (!cursor || !(taskPage.items || []).length)
            break;
    }
    return tasks;
}
async function refreshTasks() {
    if (!state.board)
        return;
    try {
        const [boardPage, prPage] = await Promise.all([
            state.client.getBoard(state.board),
            state.client.prFacts(state.board),
        ]);
        // The search box (LIA-300): a non-empty query switches the list
        // source to the FTS5 route — the same page shape, the same loop.
        const q = state.search;
        const tasks = q
            ? await allTasks((c) => state.client.searchTasks(state.board, q, 200, c))
            : await allTasks((c) => state.client.listTasks(state.board, 200, c));
        state.tasks = tasks;
        state.prFacts = prPage.items || [];
        state.workflow = boardPage.workflow || null;
        state.boardInfo = boardPage;
        renderColumns(boardPage, tasks);
        refreshTimelineIfOpen(); // the timeline page renders the same loaded list
        refreshFlowIfOpen(); // the Flow page renders the same loaded state
        renderSearchState(tasks.length);
        renderConfig();
    }
    catch (e) {
        /* transient: the feed loop surfaces the connection state */
    }
}
/* The search state line (LIA-300): visible while a query is active —
   what is searched, how many rows matched, and how to get back. */
function renderSearchState(n) {
    const box = $("search-state");
    if (!box)
        return;
    if (!state.search) {
        box.hidden = true;
        box.textContent = "";
        return;
    }
    box.hidden = false;
    box.textContent =
        'search: "' + state.search + '" (' + n + (n === 1 ? " row" : " rows") +
            ") — press Esc to clear";
}
/* Per-agent done count from the fetched task list (M7 D2): tasks whose
   status carries the end role, credited to the completing agent. */
/* ---- the board window (LIA-635, lensed LIA-649): the timeframe
   buttons at the top of the board view, reusing the rollups preset law
   (ROLLUP_WINDOWS, windowStartMs, windowLabel — the shared law, not a
   copy). The window is a lens on the done ARCHIVE: the end-role
   columns (done, cancelled) list only the rows that reached the end
   role within the window (lensedRows — the per-agent done count's
   predicate, one law two faces), and the per-agent done counts (a
   number computed over a time span) read the same span. The per-agent
   active count and every present-tense board number (the
   ready/in-progress/review/blocked columns, the status chips,
   attention, held) stay unwindowed — windowing a present-tense number
   would misreport the board. The default is "24h" (owner's call,
   2026-12-09): the done counts and end-role columns open on the last
   day's work; "all" (the whole-truth lens) stays one click away. */
let BOARD_WINDOW = "24h";
function endKeysOf() {
    return new Set((state.workflow?.statuses ?? []).filter((s) => s.role === "end").map((s) => s.key));
}
// windowScope — the done counts' scope suffix: " (last 7d)" for a
// bounded window, "" for all time (the all-time reading carries no
// label, like today). Deterministic.
function windowScope(startMs) {
    return startMs === null ? "" : " (" + windowLabel(BOARD_WINDOW) + ")";
}
function renderBoardWindow() {
    const box = $("board-window");
    box.replaceChildren();
    // The scope label (LIA-644, lensed LIA-649): the buttons scope the
    // done archive (the end-role columns) and the per-agent done counts —
    // say so where the buttons sit, not only in the hover.
    box.appendChild(el("span", "done:", "dim"));
    for (const w of ROLLUP_WINDOWS) {
        const b = el("button", w, "btn" + (w === BOARD_WINDOW ? " on" : ""));
        b.type = "button";
        b.title =
            "the board window: the end-role columns' and the per-agent done counts' scope (the present-tense columns stay point-in-time)";
        b.onclick = () => {
            BOARD_WINDOW = w;
            renderBoardWindow();
            // The lens's visible face: the end-role columns re-list (the
            // scope tag and the windowed empty state ride with them).
            if (state.boardInfo)
                renderColumns(state.boardInfo, state.tasks);
            void refreshWho();
            void refreshStats();
        };
        box.appendChild(b);
    }
}
/* LIA-893: what each column's emptiness means — the contextual message
   for the .empty idiom (the attention view's vocabulary), replacing the
   bare word "empty" that read as a rendering glitch. An unknown role
   falls back to the old word. */
const EMPTY_HINT = {
    start: "nothing queued",
    ready: "nothing ready",
    active: "nothing in flight",
    review: "nothing to review",
    blocked: "nothing blocked",
    end: "nothing finished yet",
};
/* The mobile column tab bar (LIA-889): one tab per visible column —
   the column header's own vocabulary (the status dot, the label, the
   count pill). The active column is the one the phone shows: full
   width, the rest out of the strip (CSS, the media block — the
   desktop strip is untouched). A re-render keeps the active column
   while it stays visible; a vanished one (a board switch, the
   active-only toggle) falls back to the first. */
function renderColTabs(visible) {
    const tabs = $("col-tabs");
    tabs.replaceChildren();
    let active = state.activeCol;
    if (!visible.some((v) => v.st.key === active))
        active = visible.length ? visible[0].st.key : null;
    state.activeCol = active;
    for (const v of visible) {
        const b = el("button", null, "col-tab" + (v.st.key === active ? " on" : ""));
        b.type = "button";
        b.dataset.status = v.st.key;
        b.title =
            v.st.label +
                " — " +
                v.list.length +
                (v.list.length === 1 ? " row" : " rows");
        b.appendChild(el("span", null, "cdot st-" + v.st.key));
        b.appendChild(el("span", v.st.label));
        b.appendChild(el("span", String(v.list.length), "count"));
        b.onclick = () => setActiveCol(v.st.key);
        tabs.appendChild(b);
        v.col.classList.toggle("on", v.st.key === active);
    }
}
// The tab bar's switch (LIA-889): the active column is the one the
// phone shows — full width, the rest out of the strip. The .on mark
// is the page's single active-state treatment; it rides both faces
// (the tab and its column), so a click and a re-render stay in
// agreement.
function setActiveCol(key) {
    if (state.activeCol === key)
        return;
    state.activeCol = key;
    for (const col of $("cols").querySelectorAll(".col")) {
        col.classList.toggle("on", col.dataset.status === key);
    }
    for (const tab of $("col-tabs").querySelectorAll(".col-tab")) {
        tab.classList.toggle("on", tab.dataset.status === key);
    }
}
function renderColumns(board, tasks) {
    const cols = $("cols");
    cols.replaceChildren();
    const wf = board.workflow || { statuses: [] };
    if (!wf.statuses.length) {
        cols.appendChild(el("div", "no board selected", "empty"));
        $("col-tabs").replaceChildren(); // no columns, no tabs (LIA-889)
        state.activeCol = null;
        return;
    }
    // The per-agent lens (LIA-700): when an assignee is selected, the
    // columns show only that agent's rows (client-side — the data is on
    // every row; no new route).
    const rows = filterByAssignee(tasks, state.assignee);
    const byStatus = {};
    for (const t of rows)
        (byStatus[t.status] = byStatus[t.status] || []).push(t);
    // The board window's lens (LIA-649): the end-role columns (the done
    // archive) list only the rows that reached the end role within the
    // window — lensedRows, the same predicate the per-agent done counts
    // read (one law, two faces); the present-tense columns are never
    // lensed. A null window start ("all") lenses nothing.
    const startMs = windowStartMs(BOARD_WINDOW, Date.now());
    // Display order (LIA-650): the working board first, the archive
    // (the end-role columns) last — blocked reads ahead of done. The
    // workflow array is the state machine, not the reading order.
    // LIA-889: the visible columns in display order — the mobile tab
    // bar's tabs and the active column's resolution read this one list.
    const visible = [];
    for (const st of displayOrder(wf.statuses)) {
        // Active-only toggle (LIA-300): the end-role columns (done,
        // cancelled) are hidden — the stats panel keeps showing the truth.
        if (state.activeOnly && st.role === "end")
            continue;
        const windowed = st.role === "end" && startMs !== null;
        const list = lensedRows(byStatus[st.key] || [], st.role, startMs);
        const col = el("div", null, "col");
        col.dataset.status = st.key; // the mobile tab bar's join key (LIA-889)
        // Composite header (LIA-298): the status dot names the column's role
        // at a glance, the count pill carries the row count right-aligned.
        // A lensed column names its window (LIA-649) — the tag sits where
        // the effect is visible, not only in the header buttons.
        const h = el("h2");
        h.appendChild(el("span", null, "cdot st-" + st.key));
        h.appendChild(el("span", st.label));
        if (windowed)
            h.appendChild(el("span", "· " + windowLabel(BOARD_WINDOW), "dim"));
        h.appendChild(el("span", String(list.length), "count"));
        col.appendChild(h);
        // The card list is the column's scrolling child (LIA-297): the
        // header above it stays pinned while the list scrolls.
        const cards = el("div", null, "col-cards");
        for (const t of list)
            cards.appendChild(card(t));
        // An empty column says so (LIA-436): the same .empty idiom as the
        // search, comments, and events states — a lensed empty column names
        // the window that emptied it (LIA-649). LIA-893: the plain word
        // "empty" read as a rendering glitch; each role now says what its
        // emptiness means, the attention view's contextual-message vocabulary.
        if (!list.length)
            cards.appendChild(el("div", windowed
                ? "none in " + windowLabel(BOARD_WINDOW)
                : EMPTY_HINT[st.role] || "empty", "empty"));
        col.appendChild(cards);
        /* The drop target (M13, LIA-376): the column accepts the drag only
           when its status is a legal offer for the row being dragged — the
           same legality the move menu uses (dropTargets). An illegal
           column never preventDefaults dragover, so the browser's no-drop
           cursor stands there. The engine stays the referee on drop. */
        col.addEventListener("dragover", (e) => {
            const t = state.dragging;
            if (!t || !dropTargets(t, state.workflow).includes(st.key))
                return;
            e.preventDefault(); // only a prevented dragover admits the drop
            if (e.dataTransfer)
                e.dataTransfer.dropEffect = "move";
            col.classList.add("droptarget");
        });
        col.addEventListener("dragleave", () => col.classList.remove("droptarget"));
        col.addEventListener("drop", async (e) => {
            e.preventDefault();
            col.classList.remove("droptarget");
            const t = state.dragging;
            state.dragging = null;
            if (!t || !state.board)
                return;
            // The note row (the move verb's law: a note where the workflow
            // requires one); the cancel button is no move. Page-styled
            // inline control — the native prompt() broke the page language
            // (LIA-572).
            const doMove = async (note) => {
                try {
                    const moved = await performDrop(state.client, state.board, t, st.key, note, state.workflow);
                    if (!moved) {
                        flash(t.key + ": " + st.label + " is not a legal move target");
                        return;
                    }
                    flash(t.key + " → " + st.key, false);
                    if (state.detail && state.detail.key === t.key)
                        closeOverlay();
                    refreshTasks();
                    refreshStats();
                }
                catch (err) {
                    flash(describeError(err));
                    if (err instanceof LiaiselyError && err.code === "VERSION_CONFLICT") {
                        // the row moved under us: re-read so the next attempt is fresh
                        openDetail(t.key);
                    }
                }
            };
            const noteRow = el("div", null, "moverow");
            noteRow.appendChild(el("span", "move " + t.key + " to " + st.label + " —", "dim"));
            const note = el("input");
            note.type = "text";
            note.placeholder = "note (required when the target asks for one)";
            note.maxLength = 4000;
            noteRow.appendChild(note);
            const go = el("button", "move", "btn");
            go.onclick = () => {
                noteRow.remove();
                doMove(note.value);
            };
            const cancel = el("button", "cancel", "btn");
            cancel.onclick = () => noteRow.remove();
            noteRow.appendChild(go);
            noteRow.appendChild(cancel);
            col.appendChild(noteRow);
        });
        cols.appendChild(col);
        visible.push({ st, list, col });
    }
    renderColTabs(visible);
}
/* Review-verdict mark (M11, LIA-128): FAIL beside an open-or-merged PR. */
function failPendingFacts(key) {
    const out = [];
    for (const f of state.prFacts || []) {
        if (f.task !== key || f.review_verdict !== "fail")
            continue;
        if (f.state !== "open" && f.state !== "merged")
            continue;
        out.push(f);
    }
    return out;
}
const roleOf = (key) => {
    const s = (state.workflow || { statuses: [] }).statuses.find((x) => x.key === key);
    return s ? s.role : "";
};
/* One stable accent per agent name (LIA-298): an FNV-1a hash of the
   name indexed into the six declared palette hues (web/tokens.json) —
   same name, same accent, and every chip stays in the board's palette.
   A full 360° hash clusters similar short names (seed-a/b/c/d), so the
   fixed six-way palette keeps small rosters visibly apart. LIA-574:
   the accents are token names, not computed hues — a chip can only wear
   a color the theme declares. */
const AGENT_ACCENTS = ["--violet", "--cyan", "--emerald", "--amber", "--red", "--pink"];
function agentTint(name) {
    let h = 2166136261;
    for (let i = 0; i < name.length; i++) {
        h ^= name.charCodeAt(i);
        h = Math.imul(h, 16777619) >>> 0;
    }
    // xor-shift before the mod: a raw high-bit slice lets two roster names
    // (opencode/hermes) share an index; the fold spreads them.
    return ((h ^ (h >>> 13)) >>> 0) % 6;
}
function agentChip(name) {
    const chip = el("span", name, "agent");
    chip.title = name; /* full name: the chip ellipsizes in the card (LIA-565) */
    const acc = AGENT_ACCENTS[agentTint(name)];
    // LIA-574: the chip colors derive from the declared token only —
    // 14% of the hue is the fill, 45% the border, and the text mixes
    // 55/45 toward ink. The token spec's contrast check pins the AA
    // floor for every one of these pairs.
    chip.style.background = "color-mix(in srgb, var(" + acc + ") 14%, transparent)";
    chip.style.borderColor = "color-mix(in srgb, var(" + acc + ") 45%, transparent)";
    chip.style.color = "color-mix(in srgb, var(" + acc + ") 55%, var(--ink))";
    return chip;
}
function card(t) {
    // The st-<status> class is the card's role tint (LIA-298): the board
    // reads its state by the column's stripe, not by hunting for labels.
    const c = el("div", null, "card st-" + t.status);
    // The key line's priority span (LIA-436): p1..p5 read hot by
    // urgency (the .prio pN ramp in the style block).
    const k = el("div", null, "k");
    k.appendChild(el("span", t.key + " · "));
    k.appendChild(el("span", "p" + t.priority, "prio p" + t.priority));
    c.appendChild(k);
    const tt = el("div", t.title, "t");
    tt.title = t.title; /* full title: the card row ellipsizes (LIA-565) */
    c.appendChild(tt);
    const m = el("div", null, "m");
    if (t.assignee)
        m.appendChild(agentChip(t.assignee));
    if (t.reviewer)
        m.appendChild(el("span", "review: " + t.reviewer, "dim"));
    // Risk chip (M13, LIA-575): the declared level rendered where the row
    // is read — high in the red (it forces human merge), low/medium dim.
    if (t.risk) {
        const r = el("span", "risk " + t.risk, t.risk === "high" ? "fail" : "dim");
        r.title =
            "declared risk level: high forces human merge, medium requires a posted review verdict, low (and absent) run the normal chain";
        m.appendChild(r);
    }
    // Due chip (LIA-299): the schedule rendered where the row is read —
    // red + overdue only while the work is in flight (active/review role).
    const dueIso = t.due;
    const dv = dueIso
        ? dueView(dueIso, roleOf(t.status) === "active" || roleOf(t.status) === "review", Date.now())
        : null;
    if (dv && dueIso) {
        const d = el("span", "due " + dv.date + (dv.overdue ? " · overdue" : ""), "due" + (dv.overdue ? " overdue" : ""));
        d.title = dueIso;
        m.appendChild(d);
    }
    if (m.childNodes.length)
        c.appendChild(m);
    // Labels, paths, and artifact links: the single tokens carry their full
    // text in the tooltip — the card ellipsizes them (LIA-565).
    if (t.labels)
        for (const l of t.labels) {
            // LIA-892: a label that reads p0-p5 IS priority information — it
            // wears the same ramp as the key line's priority, so "pN" reads
            // priority wherever it appears and never as a second, conflicting
            // encoding. Every other label stays the neutral chip.
            const s = el("span", l, /^p[0-5]$/.test(l) ? "lbl " + l : "lbl");
            s.title = l;
            c.appendChild(s);
        }
    if (t.paths)
        for (const p of t.paths) {
            const s = el("span", p, "lbl path");
            s.title = p;
            c.appendChild(s);
        }
    for (const a of t.artifacts || []) {
        const txt = (a.kind === "pr" ? "PR " + a.ref : a.kind + ":" + a.ref) +
            (a.note ? " (" + a.note + ")" : "");
        if (a.url && /^https?:\/\//.test(a.url)) {
            const link = el("a", txt, "lbl art");
            link.title = txt;
            link.setAttribute("href", a.url);
            link.setAttribute("target", "_blank");
            link.setAttribute("rel", "noopener");
            c.appendChild(link);
        }
        else {
            const s = el("span", txt, "lbl art");
            s.title = txt;
            c.appendChild(s);
        }
    }
    for (const f of failPendingFacts(t.key)) {
        const txt = "⚠ review FAIL pending fix (PR " + f.pr + ")";
        const d = el("div", txt, "fail");
        // The line never truncates bare (LIA-953): the full reading rides
        // the tooltip — the line itself, plus the review note when the
        // store carries one.
        d.title = f.review_note ? txt + "\n" + f.review_note : txt;
        c.appendChild(d);
    }
    if (t.blocked_by && t.blocked_by.length) {
        // The card's caveat lines clamp to one line (LIA-863): the full
        // text rides the tooltip. Terminal rows are history — the card
        // never carries a paragraph.
        const b = el("div", "blocked by: " + t.blocked_by.join(", "), "blk");
        b.title = "blocked by: " + t.blocked_by.join(", ");
        c.appendChild(b);
    }
    if (t.last_gate_refusal) {
        const g = el("div", "gate refused: " + t.last_gate_refusal, "blk");
        g.title = "gate refused: " + t.last_gate_refusal;
        c.appendChild(g);
    }
    const dl = reviewDecision(t);
    if (dl) {
        const d = el("div", dl.line, "blk");
        // The decision line never truncates bare (LIA-953): the tooltip
        // leads with the full line — the reason is what the ellipsis eats
        // — and keeps the rule and the setter behind it.
        d.title = dl.tip ? dl.line + "\n" + dl.tip : dl.line;
        c.appendChild(d);
    }
    if (t.attention_reason) {
        const a = el("div", "⚠ " + t.attention_reason, "att");
        a.title = t.attention_reason;
        c.appendChild(a);
    }
    if (roleOf(t.status) === "ready") {
        const b = el("button", "claim", "btn claimbtn");
        b.onclick = (e) => {
            e.stopPropagation();
            quickClaim(t);
        };
        c.appendChild(b);
    }
    // The done quick action (LIA-801): the active row's one-click path to
    // its evidence line — open the detail and focus the move note (the
    // done move's required input). The write itself stays in the overlay:
    // a done without its evidence note is not a done.
    if (roleOf(t.status) === "active") {
        const b = el("button", "done", "btn donebtn");
        b.onclick = (e) => {
            e.stopPropagation();
            void (async () => {
                overlayOpener = c;
                await openDetail(t.key);
                document.getElementById("move-note")?.focus();
            })();
        };
        c.appendChild(b);
    }
    c.onclick = () => openDetail(t.key);
    // Keyboard (LIA-645): the card is a button — focusable, named, and
    // Enter/Space opens the detail. The card is the overlay's opener
    // (focus returns to it on close).
    makeInteractive(c, () => {
        overlayOpener = c;
        openDetail(t.key);
    }, t.key + " " + t.title);
    /* The drag (M13, LIA-376): a card is ALWAYS draggable — claimed or
       held, ready or blocked — no client-side guessing about claim
       state: the engine is the referee, and its refusal renders verbatim
       like any other write. The move menu and the keyboard stay the
       accessible path; the drag is a convenience layer. */
    c.draggable = true;
    c.addEventListener("dragstart", (e) => {
        if (!e.dataTransfer)
            return;
        e.dataTransfer.effectAllowed = "move";
        e.dataTransfer.setData("text/plain", t.key);
        state.dragging = t; // stashed: the drop event reads it
    });
    c.addEventListener("dragend", () => {
        state.dragging = null;
    });
    return c;
}
/* ---- the write surface ---------------------------------------------------
   M12 minimal: task create, comment (with @mention), and the
   workflow-legal move (including claim). Every refusal is the engine's
   canonical error, rendered verbatim (describeError). */
async function quickClaim(t) {
    try {
        await state.client.claimTask(state.board, t.key);
        flash(t.key + " claimed", false);
        refreshTasks();
    }
    catch (e) {
        flash(describeError(e));
    }
}
/* --- the overlay (task detail / new task) --- */
// overlayOpener (LIA-645): the element that opened the overlay — focus
// returns to it on close. A row that re-rendered in the meantime is not
// in the document; the restore is then a no-op (focus rests on body).
let overlayOpener = null;
function openOverlay(title) {
    const ov = $("overlay");
    ov.hidden = false;
    $("overlay-title").textContent = title;
    $("overlay-body").replaceChildren();
    // Focus enters the panel (LIA-645): the close button is always
    // present; a caller that renders a form (the new-task flow) moves the
    // focus to the first field after rendering.
    $("overlay-close").focus();
}
function closeOverlay() {
    $("overlay").hidden = true;
    state.detail = null;
    // Focus restore (LIA-645): back to the element that opened the
    // overlay, if it is still on the page.
    const opener = overlayOpener;
    overlayOpener = null;
    if (opener && document.contains(opener))
        opener.focus();
}
// initOverlayTrap (LIA-645): while the overlay is open, Tab cycles the
// panel's focusables — wrap at each end, so the page behind the modal
// is unreachable from the keyboard. The listener sits on the overlay
// itself: it only ever fires while focus is inside it.
function initOverlayTrap() {
    const ov = $("overlay");
    ov.addEventListener("keydown", (e) => {
        if (e.key !== "Tab" || ov.hidden)
            return;
        const panel = ov.querySelector(".panel");
        if (!panel)
            return;
        const focusables = [
            ...panel.querySelectorAll('button, [href], input, select, textarea, [tabindex]:not([tabindex="-1"])'),
        ].filter((n) => !n.hasAttribute("disabled") && n.offsetParent !== null);
        if (!focusables.length)
            return;
        const first = focusables[0];
        const last = focusables[focusables.length - 1];
        const active = document.activeElement;
        if (e.shiftKey) {
            if (active === first || !panel.contains(active)) {
                e.preventDefault();
                last.focus();
            }
        }
        else if (active === last || !panel.contains(active)) {
            e.preventDefault();
            first.focus();
        }
    });
}
/* --- the app frame (LIA-535) ------------------------------------------------
   One persistent shell: the sidebar nav, the context header, and the
   content area. The views are in-flow children of the content area —
   switching a view hides the board view (the columns + the aside) and
   shows the view's panel in its place. The sidebar is the single
   navigation; the per-view back buttons are gone. */
const VIEW_PAGES = [
    ["events", "feed-page"],
    ["rollups", "rollups-page"],
    ["overview", "overview-page"],
    ["log", "log-page"],
    ["timeline", "timeline-page"],
    ["flow", "flow-page"],
    ["attention", "attention-page"],
    ["documents", "documents-page"],
    ["admin", "admin-page"],
];
// The view vocabulary (LIA-644): the URL's view is validated against
// the nav's keys — an unknown view is the board view.
const VIEWS = new Set(VIEW_PAGES.map(([v]) => v));
function showView(view) {
    state.view = view;
    $("board-view").hidden = view !== "board";
    $("board-window").hidden = view !== "board";
    for (const [k, id] of VIEW_PAGES)
        $(id).hidden = k !== view;
    for (const n of document.querySelectorAll("#nav-items .nav-item")) {
        const on = n.dataset.view === view;
        n.classList.toggle("on", on);
        if (on)
            n.setAttribute("aria-current", "page");
        else
            n.removeAttribute("aria-current");
    }
    syncUrl(); // the view is the URL's state (LIA-644)
}
/* openView — the view's opener, by key (LIA-644): a nav click and the
   URL boot both dispatch through it, so a link and a click reach the
   same place (the openers are the existing page paths — title +
   render). An unknown key is the board view. */
function openView(view) {
    if (view === "board")
        showView("board");
    else if (view === "events")
        openFeedPage();
    else if (view === "rollups")
        void openRollupsPage();
    else if (view === "overview")
        openOverviewPage();
    else if (view === "log")
        openLogPage();
    else if (view === "timeline")
        openTimelinePage();
    else if (view === "flow")
        openFlowPage();
    else if (view === "attention")
        void openAttentionPage();
    else if (view === "documents")
        void openDocumentsPage();
    else if (view === "admin")
        void openAdminPage();
    else
        showView("board");
}
function initNav() {
    for (const n of document.querySelectorAll("#nav-items .nav-item")) {
        n.onclick = () => openView(n.dataset.view || "");
    }
}
/* --- the feed page (LIA-399): the event feed as a dedicated view of the
   frame (LIA-535). The aside's events list left the panel; the view
   renders the SAME live state — state.feedItems through the existing
   renderFeed — so the long-poll loop stays the single source of truth
   and the view makes no data call of its own. */
function setFeedPageTitle() {
    $("feed-page-title").textContent =
        "events" + (state.board ? " · " + state.board : "");
}
function openFeedPage() {
    setFeedPageTitle();
    showView("events");
    renderFeed(feedDeps);
}
function closeFeedPage() {
    showView("board");
}
/* --- the rollups page (LIA-443): the digest + report rollups as a
   dedicated full-page view. Like the feed page it is a full-page
   surface over existing data — except the rollups are fetched per
   render (the window is a page-level choice, not live state). The two
   pages are siblings: opening one closes the other. */
const rollupDeps = {
    get client() {
        return state.client;
    },
    get board() {
        return state.board;
    },
    el,
    $,
};
function setRollupsPageTitle() {
    $("rollups-page-title").textContent =
        "rollups" + (state.board ? " · " + state.board : "");
}
async function openRollupsPage() {
    setRollupsPageTitle();
    showView("rollups");
    await renderRollups(rollupDeps);
}
function closeRollupsPage() {
    showView("board");
}
/* --- the overview page (LIA-453): the portal-level cross-board view.
   The two merged reads (stats?all=1, the * task union) are
   board-agnostic, so a board change does not refresh the page —
   the page shows every board the token can reach. The drill-down
   selects the row's board (the select's change handler runs the
   board-scoped refreshes) and opens the task detail when a key is
   given. */
const overviewDeps = {
    get client() {
        return state.client;
    },
    el,
    $,
    openBoardTask(board, key) {
        const s = $("board");
        if (![...s.options].some((o) => o.value === board))
            return; // unreachable
        s.value = board;
        s.dispatchEvent(new Event("change"));
        showView("board");
        if (key)
            void openDetail(key);
    },
};
function openOverviewPage() {
    showView("overview");
    void renderOverview(overviewDeps);
}
function closeOverviewPage() {
    showView("board");
}
/* --- the log page (LIA-448): the gapless event log as a dedicated
   full-page view. Read-only history over the existing REST events
   face (the since/limit snapshot read — the engine's filter law is
   M12 LIA-245): filters by kind / actor / task plus a seq range
   (the since input = the range's start), cursor paging per the
   events page law (the next read's since = the page's last_seq),
   deterministic rows. The feed page is the live tail; this page is
   the history. */
const logDeps = {
    get client() {
        return state.client;
    },
    el,
    $,
    openTask: (key) => void openDetail(key),
    openDocument: (key) => openDocumentFromRow(key),
};
function setLogPageTitle() {
    $("log-page-title").textContent = "log" + (state.board ? " · " + state.board : "");
}
function openLogPage() {
    setLogPageTitle();
    showView("log");
    void loadLog(logDeps, state.board, { fresh: true });
}
function closeLogPage() {
    showView("board");
}
// A board change (the rollups page's treatment): the filters stay,
// the scope changes — a fresh page on the new board.
function refreshLogIfOpen() {
    if (!$("log-page").hidden) {
        setLogPageTitle();
        void loadLog(logDeps, state.board, { fresh: true });
    }
}
/* --- the timeline page (LIA-447): the due/age timeline as a
    dedicated full-page view. Like the feed page it renders the SAME
    loaded state — state.tasks through renderTimeline — so the
    refreshTasks loop stays the single source of truth and the page
    makes no data call of its own. Board-scoped: a board change
    re-renders an open page (the hook in refreshTasks). */
const timelineDeps = {
    el,
    $,
    roleOf,
    openTask: (key) => void openDetail(key),
    // The window buttons (LIA-545): set the page's window and re-render
    // from the same loaded list (the feed-page law — no data call).
    onWindow: (w) => {
        setWindow(w);
        renderTimeline(timelineDeps, state.tasks || [], Date.now());
    },
};
function setTimelinePageTitle() {
    $("timeline-page-title").textContent =
        "timeline" + (state.board ? " · " + state.board : "");
}
function openTimelinePage() {
    setTimelinePageTitle();
    showView("timeline");
    renderTimeline(timelineDeps, state.tasks || [], Date.now());
}
function closeTimelinePage() {
    showView("board");
}
/* A board change re-renders an open timeline page from the list
   refreshTasks just loaded (state.tasks — no data call of its own). */
function refreshTimelineIfOpen() {
    if (!$("timeline-page").hidden) {
        setTimelinePageTitle();
        renderTimeline(timelineDeps, state.tasks || [], Date.now());
    }
}
/* The Flow view (LIA-910): the workflow state machine, drawn from the
   page's own state — no data call of its own. A node's click is the
   board's own column focus: the mobile tab bar's active column (the
   board narrows to the status) + the view switch + the column into
   view. */
const flowDeps = {
    el,
    $,
    onNode: (key) => {
        setActiveCol(key);
        showView("board");
        const col = document.querySelector('.col[data-status="' + key + '"]');
        if (col)
            col.scrollIntoView({ behavior: "smooth", inline: "start", block: "nearest" });
    },
};
function openFlowPage() {
    setFlowPageTitle();
    showView("flow");
    renderFlow(flowDeps, state.workflow, state.tasks || []);
}
function setFlowPageTitle() {
    $("flow-page-title").textContent =
        "flow" + (state.board ? " · " + state.board : "");
}
/* A board change re-renders an open Flow page from the state the
   refreshTasks loop just loaded (the timeline page's law). */
function refreshFlowIfOpen() {
    if (!$("flow-page").hidden) {
        setFlowPageTitle();
        renderFlow(flowDeps, state.workflow, state.tasks || []);
    }
}
/* A board change re-renders an open rollups page (the feed page's
   title gets the same treatment on board change). */
function refreshRollupsIfOpen() {
    if (!$("rollups-page").hidden) {
        setRollupsPageTitle();
        renderRollups(rollupDeps);
    }
}
/* --- the attention page (LIA-563): the per-actor pending-decision
   window (M13, LIA-311) as a dedicated full-page view — the owner's
   top question, "what needs my click right now?", as a first-class
   answer (the owner's decision 2026-11-25: a view, not a filter).
   Board-scoped and actor-scoped (the signed-in identity): like the
   rollups and log pages it fetches per render; a board change or an
   identity change re-queries (the hooks in the selector handler and
   loadMe). The nav badge carries the row count (hidden at zero) and
   rides the 30s refresher, so it is live while the page is closed. */
// The page's own title, captured before any badge prefix lands.
const BASE_TITLE = document.title;
const attentionDeps = {
    get client() {
        return state.client;
    },
    get board() {
        return state.board;
    },
    get actor() {
        return state.me?.agent ?? "";
    },
    el,
    $,
    openTask: (key) => void openDetail(key),
    setBadge: (count) => {
        const b = $("nav-attention-count");
        b.hidden = count <= 0;
        b.textContent = String(count);
        // The title badge (LIA-952): the same count rides document.title —
        // the one signal that survives a backgrounded tab (Notifications
        // are unavailable on the http:// LAN origin). The base is captured
        // once, so prefixes never stack.
        document.title = attentionTitle(count, BASE_TITLE);
    },
};
function setAttentionPageTitle() {
    $("attention-page-title").textContent =
        "attention" + (state.board ? " · " + state.board : "");
}
async function openAttentionPage() {
    setAttentionPageTitle();
    showView("attention");
    await renderAttention(attentionDeps);
}
function closeAttentionPage() {
    showView("board");
}
// The badge rides the same read as the page: page open → the full
// render (which writes the badge); page closed → the count alone
// (listAll, no rows drawn). Transient failures leave the badge as-is
// (the next tick retries, like the other refreshers).
async function refreshAttention() {
    if (!$("attention-page").hidden) {
        setAttentionPageTitle();
        await renderAttention(attentionDeps);
        return;
    }
    if (!state.board)
        return;
    try {
        const items = await listAll({
            client: state.client,
            board: state.board,
            actor: state.me?.agent || undefined,
        });
        attentionDeps.setBadge(items.length);
    }
    catch {
        /* transient: the next tick retries */
    }
}
/* --- the documents view (LIA-693): the board's document entity
   (docs/product-direction.md) as a dedicated view of the frame —
   the list page + the detail overlay over the existing REST routes.
   The face owns no document law (documents.ts is the thin render); the
   sha, the version, the owner, and the revision log are the store's
   truth. */
const documentsDeps = {
    get client() {
        return state.client;
    },
    get board() {
        return state.board;
    },
    el,
    $,
    flash,
    openOverlay,
    closeOverlay,
};
function setDocumentsPageTitle() {
    $("documents-page-title").textContent =
        "documents" + (state.board ? " · " + state.board : "");
    $("documents-caption").textContent =
        "the board's shared documents (title, body, sha, owner, revisions)";
}
async function openDocumentsPage() {
    setDocumentsPageTitle();
    showView("documents");
    await renderDocumentsPage(documentsDeps);
}
// openDocumentFromRow — a doc-* event row (the feed, the log) opens its
// document: navigate to the documents page, then open the doc's detail
// overlay (LIA-695). The page render runs in the background; the overlay
// is the point of the click.
function openDocumentFromRow(key) {
    void openDocumentsPage();
    void openDocDetail(documentsDeps, key);
}
function closeDocumentsPage() {
    showView("board");
}
/* --- the admin view (LIA-543): the admin surface (M13, LIA-373) as a
   dedicated full-page view of the frame. The admin section left the
   right aside (which keeps the board info: agents, roster, stats,
   configuration). The engine stays the referee — an agent-class
   token gets the deployment-read refusal rendered verbatim, the view
   offered to every viewer like the rest of the page. */
function setAdminPageTitle() {
    $("admin-page-title").textContent = "admin" + (state.board ? " · " + state.board : "");
}
async function openAdminPage() {
    setAdminPageTitle();
    showView("admin");
    await renderAdmin(adminDeps);
}
function closeAdminPage() {
    showView("board");
}
/* The task-detail view (M13: fields + edit/save, the reviewer
   reassignment, the PR-facts banner, the artifacts, the comments,
   the activity, the move/review controls, the task delete) lives
   in web/src/detail.ts (split out of main.ts by LIA-422 stage 2):
   the deps are the page state and the page's shared helpers. This
   wrapper keeps the page-scope call sites. */
const detailDeps = {
    state, el, $, flash,
    token: () => TOKEN,
    roleOf,
    agentChip, // the comment thread's author chips (LIA-880)
    failPendingFacts,
    openOverlay, closeOverlay,
    refreshTasks, refreshStats,
};
async function openDetail(key) {
    await openDetailTask(detailDeps, key);
}
function openNewTask() {
    const wf = state.workflow;
    if (!state.board)
        return;
    overlayOpener = $("new-task"); // focus returns here on close (LIA-645)
    openOverlay("new task · " + state.board);
    const body = $("overlay-body");
    // "newtask" stacks the fields vertically (board.html: the row shape of
    // .composer ran the ten fields past the overlay panel, LIA-396).
    const form = el("form", null, "composer newtask");
    // LIA-897: every field wears a VISIBLE label — placeholder-only
    // fields lose their label on input (the a11y floor). The frow shape
    // is the form's existing row vocabulary, hoisted above the first
    // field so title and description wear it too.
    const frow = (label, input) => {
        const r = el("div", null, "moverow");
        r.appendChild(el("label", label, "dim"));
        r.appendChild(input);
        return r;
    };
    const title = el("input");
    title.type = "text";
    title.placeholder = "title (imperative, required)";
    title.maxLength = 200;
    title.required = true;
    const desc = el("textarea");
    desc.placeholder = "description (context + acceptance)";
    desc.rows = 4;
    desc.maxLength = 8000;
    form.appendChild(frow("title", title));
    form.appendChild(frow("description", desc));
    const prio = el("select");
    for (let p = 0; p <= 5; p++) {
        const o = el("option", "p" + p);
        o.value = String(p);
        if (p === 2)
            o.selected = true;
        prio.appendChild(o);
    }
    const status = el("select");
    const starts = (wf ? wf.statuses : []).filter((s) => s.role === "start" || s.role === "ready");
    for (const s of starts) {
        const o = el("option", s.label + " (" + s.key + ")");
        o.value = s.key;
        status.appendChild(o);
    }
    /* The full-field fields (M13, LIA-377): labels, due, parent,
       blocked_by. Reviewer stays OUT of the create form — the
       self-review law makes a self-referential default worse than
       useless; it is set in the detail view after create. */
    const labels = el("input");
    labels.type = "text";
    labels.placeholder = "labels (comma-separated)";
    labels.maxLength = 2000;
    // LIA-897: the label input suggests the board's existing labels —
    // the union over the loaded rows, sorted (the reviewer field's
    // datalist pattern: the form offers, the engine judges).
    const labelList = el("datalist");
    labelList.id = "newtask-labels";
    const seenLabels = new Set();
    for (const t of state.tasks)
        for (const l of t.labels || [])
            seenLabels.add(l);
    for (const l of [...seenLabels].sort()) {
        const o = el("option");
        o.value = l;
        labelList.appendChild(o);
    }
    labels.setAttribute("list", "newtask-labels");
    const due = el("input");
    due.type = "date";
    const parent = el("input");
    parent.type = "text";
    parent.placeholder = "parent (task key, optional)";
    parent.maxLength = 40;
    const blockedBy = el("input");
    blockedBy.type = "text";
    blockedBy.placeholder = "blocked by (task keys, comma-separated)";
    blockedBy.maxLength = 400;
    // LIA-897: task-key autocomplete for parent/blocked-by — the board's
    // loaded keys as candidates (the same datalist pattern; an unknown
    // key is the engine's named refusal, rendered verbatim).
    const keyList = el("datalist");
    keyList.id = "newtask-keys";
    for (const t of state.tasks) {
        const o = el("option");
        o.value = t.key;
        keyList.appendChild(o);
    }
    parent.setAttribute("list", "newtask-keys");
    blockedBy.setAttribute("list", "newtask-keys");
    /* The risk level (M13, LIA-575, agent-declared): high forces human
       merge, medium requires a posted review verdict, low (and absent)
       run the normal chain. The engine validates the value — a bad
       level is a named refusal, rendered verbatim. */
    const risk = el("select");
    for (const r of ["", "low", "medium", "high"]) {
        const o = el("option", r === "" ? "risk (absent = low)" : r);
        o.value = r;
        risk.appendChild(o);
    }
    const submit = el("button", "create", "btn");
    submit.type = "submit";
    // LIA-897: an explicit Cancel — the x-only close used to discard
    // typed data silently; the discard is now a named act. type=button
    // keeps it off the submit path.
    const cancel = el("button", "cancel", "btn");
    cancel.type = "button";
    cancel.onclick = () => closeOverlay();
    const row = el("div", null, "moverow");
    row.appendChild(el("label", "priority", "dim"));
    row.appendChild(prio);
    row.appendChild(el("label", "start status", "dim"));
    row.appendChild(status);
    form.appendChild(row);
    form.appendChild(frow("labels", labels));
    form.appendChild(frow("due", due));
    form.appendChild(frow("parent", parent));
    form.appendChild(frow("blocked by", blockedBy));
    form.appendChild(frow("risk", risk));
    form.appendChild(labelList);
    form.appendChild(keyList);
    // the actions row: cancel beside create (the btnrow class keeps the
    // phone block's label-above-input rule off the buttons).
    const btnRow = el("div", null, "moverow btnrow");
    btnRow.appendChild(cancel);
    btnRow.appendChild(submit);
    form.appendChild(btnRow);
    form.onsubmit = async (e) => {
        e.preventDefault();
        // The spec law (M13, LIA-377): filled fields only — an empty
        // field is omitted (the engine's defaults apply), never sent as
        // an empty array or empty string. The engine's refusal renders
        // verbatim (an unknown parent key, a bad due shape, ...).
        const spec = createSpec({
            title: title.value,
            description: desc.value,
            priority: Number(prio.value),
            status: status.value,
            labels: labels.value,
            due: due.value,
            parent: parent.value,
            blockedBy: blockedBy.value,
            risk: risk.value,
        });
        submit.disabled = true;
        try {
            const t = await state.client.createTask(state.board, spec);
            flash("created " + t.key, false);
            closeOverlay();
            refreshTasks();
            refreshStats();
        }
        catch (err) {
            flash(describeError(err));
        }
        finally {
            submit.disabled = false;
        }
    };
    body.appendChild(form);
    title.focus();
}
/* ---- configuration (the workflow definition, read-only) --------------- */
/* The board's configuration view (M13, LIA-323): the workflow definition
   the page already fetches — status roles, the pre-end terminal gate
   (the system's most operator-hidden config: nil = ungated is now
   visible as such), the claim/review/attention configs, the board
   metadata. Read-only: the one workflow editor is the admin view's
   JSON block (LIA-569) — the engine is the referee there (the
   operator class passes, a personal agent token gets the canonical
   refusal, rendered verbatim). */
function renderConfig() {
    const box = $("config");
    if (!box)
        return;
    box.replaceChildren();
    // LIA-543: the edit workflow control left the panel for the admin
    // view (it is the operator's operation); the panel keeps the
    // read-only lines.
    for (const row of configLines(state.boardInfo, state.workflow)) {
        box.appendChild(el("div", row.text, row.cls));
    }
}
/* ---- who (liveness + held tasks) ---------------------------------------- */
/* ---- signed-in identity (M13, LIA-387) ------------------------------------ */
/* The chip beside the connection indicator: whose eyes the human is
   looking through. The call never blocks boot — a me failure (an older
   server without the route) just leaves the chip hidden. */
async function loadMe() {
    try {
        state.me = await state.client.me();
    }
    catch {
        state.me = null; /* the chip is a convenience, not a gate */
    }
    renderMe();
    void refreshAttention(); // the attention view's actor is this identity (LIA-563)
}
function renderMe() {
    const chip = $("me");
    const m = state.me;
    if (!m) {
        chip.hidden = true;
        return;
    }
    const kind = m.kind === "agent"
        ? "personal"
        : m.kind === "operator"
            ? "operator"
            : m.kind === "account"
                ? "account"
                : m.kind === "shared"
                    ? "shared token"
                    : "open board";
    chip.textContent = m.agent ? m.agent + " · " + kind : kind;
    chip.hidden = false;
}
async function refreshWho() {
    try {
        const page = await state.client.who();
        state.who = page.items || [];
        populateAssigneeFilter();
        const box = $("who");
        box.replaceChildren();
        if (!state.who.length) {
            box.appendChild(el("div", "no agents seen yet", "empty"));
            return;
        }
        const start = windowStartMs(BOARD_WINDOW, Date.now());
        const done = windowedDone(state.tasks || [], endKeysOf(), start);
        const scope = windowScope(start);
        for (const a of state.who) {
            const row = el("div", null, "row");
            row.appendChild(el("span", null, "dot " + (a.alive ? "on" : "off")));
            const name = a.name +
                (a.held_task ? " — holding " + a.held_task : "") +
                (a.blocked_task ? " — parked on " + a.blocked_task : "") +
                (done[a.name] ? " · " + done[a.name] + " done" + scope : "");
            const nm = el("span", name, "ellip");
            nm.title = name; /* the full text: the row ellipsizes (LIA-564) */
            row.appendChild(nm);
            // Relative time, the absolute instant in the tooltip (LIA-299).
            const ts = el("span", " · " + ago(a.last_seen));
            ts.title = a.last_seen;
            row.appendChild(ts);
            box.appendChild(row);
        }
    }
    catch (e) {
        /* transient: the next interval retries */
    }
}
/* ---- roster (per-board liveness + the token inventory) --------------------- */
async function refreshRoster() {
    try {
        const page = await state.client.roster(state.board);
        state.roster = page.items || [];
        const box = $("roster");
        box.replaceChildren();
        if (!state.roster.length) {
            box.appendChild(el("div", "no agents on this board yet", "empty"));
            return;
        }
        for (const a of state.roster) {
            const row = el("div", null, "row");
            row.appendChild(el("span", null, "dot " + (a.alive ? "on" : "off")));
            const name = a.name +
                (a.kind === "operator" ? " · operator" : "") +
                (a.held_task ? " — holding " + a.held_task : "");
            const nm = el("span", name, "ellip");
            nm.title = name; /* the full text: the row ellipsizes (LIA-564) */
            row.appendChild(nm);
            if (a.has_token) {
                const tk = el("span", " · token", "dim");
                tk.title = a.issued_at ? "issued " + a.issued_at : "";
                row.appendChild(tk);
            }
            if (a.last_seen) {
                const ts = el("span", " · " + ago(a.last_seen));
                ts.title = a.last_seen;
                row.appendChild(ts);
            }
            box.appendChild(row);
        }
    }
    catch (e) {
        /* transient: the next interval retries */
    }
}
/* ---- stats ---------------------------------------------------------------- */
async function refreshStats() {
    try {
        const st = await state.client.stats();
        const box = $("stats");
        box.replaceChildren();
        const chips = el("div");
        const bs = st.by_status || {};
        for (const k of Object.keys(bs).sort())
            chips.appendChild(el("span", k + " " + bs[k], "chip"));
        box.appendChild(chips);
        if (st.blocked_oldest)
            box.appendChild(el("div", "oldest blocked: " + st.blocked_oldest.key + " (" + fmtHours(st.blocked_oldest.age_h) + ")", "dim"));
        const ba = st.by_agent || {};
        // The per-agent DONE half is the board window's reading (LIA-635):
        // windowed client-side over the fetched task list; the ACTIVE half
        // and every other number in this box stay point-in-time (the
        // server's all-time done count is kept for the all-time window —
        // today's reading, unchanged).
        const start = windowStartMs(BOARD_WINDOW, Date.now());
        const wdone = start === null ? null : windowedDone(state.tasks || [], endKeysOf(), start);
        const scope = windowScope(start);
        // The search scope (LIA-646): while a search is active, the
        // windowed done counts run over state.tasks — the matches — while
        // every other number in this box is board-wide (the server's stats
        // call). Say so where the numbers are read.
        if (state.search)
            box.appendChild(el("div", "scope: the done counts below are the matches for '" + state.search +
                "' — the other numbers in this box are board-wide", "dim"));
        for (const n of Object.keys(ba).sort())
            box.appendChild(el("div", n +
                ": " +
                ba[n].active +
                " active / " +
                (wdone ? (wdone[n] ?? 0) : ba[n].done) +
                " done" +
                scope, "dim"));
        if (st.attention && st.attention.length)
            box.appendChild(el("div", "attention: " + st.attention.join(", "), "att"));
        if (st.fail_pending && st.fail_pending.length)
            box.appendChild(el("div", "fail-pending: " + st.fail_pending.join(", "), "att"));
        if (st.done_open_pr && st.done_open_pr.length)
            box.appendChild(el("div", "done-open-pr: " + st.done_open_pr.map((d) => d.key + " pr " + d.pr + " (" + fmtHours(d.age_h) + ")").join(", "), "att"));
        const w = st.waiting_on;
        if (w && w.held && w.held.length)
            box.appendChild(el("div", "held: " + w.held.map((h) => h.key + " " + fmtHours(h.claim_age_h)).join(", "), "dim"));
        if (w && w.dead_reviewer && w.dead_reviewer.length)
            box.appendChild(el("div", "dead-reviewer: " + w.dead_reviewer.map((d) => d.key + " (" + d.reviewer + ")").join(", "), "att"));
        // The review funnel (R5): the in-review rows (class, reviewer, time,
        // the firing mark) and the trailing-24h completions by path — the
        // board's one-glance "what is in review, what happened".
        if (st.review_funnel)
            for (const line of funnelLines(st.review_funnel, fmtHours))
                box.appendChild(el("div", "funnel: " + line, "dim"));
        if (st.pr_poller)
            box.appendChild(el("div", "pr-poller: " + st.pr_poller.facts + " facts / " + st.pr_poller.stateless + " stateless", "dim"));
        box.appendChild(el("div", "seq " + st.last_seq + " · up " + fmtHours((st.uptime_s || 0) / 3600), "dim"));
    }
    catch (e) {
        /* transient */
    }
}
/* ---- admin (M13, LIA-373) --------------------------------------------------- */
/* The admin/portal section (M13, LIA-373/391/392: deployment read,
   workflow editor, agent-token mint/revoke, the mode-B account
   surface, the board-delete control) lives in web/src/admin.ts
   (split out of main.ts by LIA-422): the deps are the page state
   and the page's shared helpers. This wrapper keeps the
   page-scope call sites. */
const adminDeps = {
    state, el, $, flash,
    renderConfig, refreshAdmin, refreshTasks, loadBoards, restartFeed: () => restartFeed(feedDeps),
    refreshWho, refreshRoster, openOverlay, closeOverlay, probeAsk,
};
async function refreshAdmin() {
    await renderAdmin(adminDeps);
}
/* ---- live event feed (long-poll loop) -------------------------------------- */
/* The live feed + ticker (LIA-301/309/398) live in web/src/feed.ts
   (split out of main.ts by LIA-422 stage 3): the deps are the page
   state and the page's shared helpers; the call sites below pass
   feedDeps. */
const feedDeps = {
    state, el, $, setConn, sleep,
    isAuthFail, statusOf, showTokenForm,
    strictTokenNote: STRICT_TOKEN_NOTE,
    setFeedPageTitle, refreshTasks, refreshStats,
    openTask: (key) => void openDetail(key),
    openDocument: (key) => openDocumentFromRow(key),
};
/* Keyboard shortcuts (LIA-301): f opens the events view (the sidebar's
   view switcher), n opens the new-task overlay, / focuses the search.
   Cmd/Ctrl+K opens the command palette (LIA-956) — checked before the
   typing guard: the palette is the escape hatch FROM a field. The
   single-key shortcuts stay ignored while typing in a field (the field
   keeps its own keys) and while the overlay is open (it owns the
   window; Esc already closes it). */
function initShortcuts() {
    document.addEventListener("keydown", (e) => {
        if ((e.metaKey || e.ctrlKey) && (e.key === "k" || e.key === "K")) {
            e.preventDefault();
            openPalette();
            return;
        }
        const t = e.target;
        const typing = !!t && (t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.tagName === "SELECT");
        if (typing || e.key === "Escape" || state.detail)
            return;
        if (e.key === "f" || e.key === "F") {
            openFeedPage();
        }
        else if (e.key === "n" || e.key === "N") {
            openNewTask();
        }
        else if (e.key === "/") {
            e.preventDefault();
            $("search")?.focus();
        }
    });
}
function paletteActions() {
    return [
        { label: "board", run: () => openView("board") },
        ...VIEW_PAGES.map(([v]) => ({
            label: v,
            keys: v === "events" ? "f" : undefined,
            run: () => openView(v),
        })),
        { label: "new task", keys: "n", run: () => openNewTask() },
        {
            label: "focus search",
            keys: "/",
            run: () => $("search")?.focus(),
        },
        {
            label: "active only",
            run: () => {
                // The registered toggle handler stays the only writer: flip the
                // checkbox and let its change listener do the state write + render.
                const box = $("active-only");
                if (!box)
                    return;
                box.checked = !box.checked;
                box.dispatchEvent(new Event("change"));
            },
        },
    ];
}
function openPalette() {
    const ov = $("overlay");
    if (!ov || !ov.hidden)
        return; // the overlay owns the window — no stacking
    const acts = paletteActions();
    openOverlay("actions");
    const body = $("overlay-body");
    const input = el("input", null, "pal-filter");
    input.placeholder = "filter…";
    input.autocomplete = "off";
    input.spellcheck = false;
    const list = el("div", null, "pal-list");
    body.replaceChildren(input, list);
    let shown = acts;
    let sel = 0;
    const runSel = () => {
        const a = shown[sel];
        if (!a)
            return;
        closeOverlay();
        a.run();
    };
    const markSel = () => {
        Array.from(list.children).forEach((r, i) => r.classList.toggle("on", i === sel));
    };
    const render = () => {
        list.replaceChildren();
        shown.forEach((a, i) => {
            const row = el("button", null, "pal-row");
            row.type = "button";
            row.appendChild(el("span", a.label));
            if (a.keys)
                row.appendChild(el("span", a.keys, "pal-key"));
            row.onclick = () => {
                sel = i;
                runSel();
            };
            row.onmouseenter = () => {
                sel = i;
                markSel();
            };
            list.appendChild(row);
        });
        markSel();
    };
    input.addEventListener("keydown", (e) => {
        if (e.key === "ArrowDown" || e.key === "ArrowUp") {
            e.preventDefault();
            if (!shown.length)
                return;
            sel = (sel + (e.key === "ArrowDown" ? 1 : shown.length - 1)) % shown.length;
            render();
            list.children[sel]?.scrollIntoView({ block: "nearest" });
        }
        else if (e.key === "Enter") {
            e.preventDefault();
            runSel();
        }
        // Esc: the global handler closes the topmost surface — the overlay.
    });
    input.addEventListener("input", () => {
        shown = paletteFilter(acts, input.value);
        sel = 0;
        render();
    });
    render();
    input.focus(); // the palette opens ready to type (LIA-645's focus law)
}
/* ---- search box + active-only toggle (LIA-300) ------------------------------- */
function initSearch() {
    const inp = $("search");
    if (!inp)
        return;
    inp.addEventListener("keydown", (e) => {
        if (e.key === "Enter") {
            e.preventDefault();
            const q = inp.value.trim();
            if (q !== state.search) {
                state.search = q;
                refreshTasks();
            }
        }
        else if (e.key === "Escape") {
            // Esc clears the query — the plain list comes back.
            if (state.search || inp.value) {
                inp.value = "";
                state.search = "";
                refreshTasks();
            }
        }
    });
}
// initDocumentsSearch — the documents page's search box (LIA-694): Enter
// runs searchDocuments and renders the hits with the shared row renderer,
// Esc clears the box and returns to the plain list. The same shape as the
// board search box (initSearch); the target is the documents body.
function initDocumentsSearch() {
    const inp = $("documents-search");
    if (!inp)
        return;
    inp.addEventListener("keydown", (e) => {
        if (e.key === "Enter") {
            e.preventDefault();
            void renderDocumentSearch(documentsDeps, inp.value);
        }
        else if (e.key === "Escape") {
            if (inp.value) {
                inp.value = "";
                void renderDocumentSearch(documentsDeps, "");
            }
        }
    });
}
function initActiveOnly() {
    const box = $("active-only");
    if (!box)
        return;
    // LIA-907: the checkbox follows the state — the board opens on the
    // live columns (state.activeOnly starts true), and the control and
    // the rendered columns agree on every render.
    box.checked = state.activeOnly;
    box.addEventListener("change", () => {
        state.activeOnly = box.checked;
        renderColumns({ workflow: state.workflow }, state.tasks);
        renderSearchState(state.tasks.length);
    });
}
// populateAssigneeFilter (LIA-700): fill the per-agent lens picker from
// the roster (state.who, already on the page): "all agents" first, then
// each agent. Called whenever the roster refreshes. Restores the current
// selection if it is still a live agent; otherwise resets to "all".
function populateAssigneeFilter() {
    const sel = $("assignee-filter");
    if (!sel)
        return;
    const cur = state.assignee;
    sel.replaceChildren();
    const all = document.createElement("option");
    all.value = "";
    all.textContent = "all agents";
    sel.appendChild(all);
    for (const a of state.who) {
        const o = document.createElement("option");
        o.value = a.name;
        o.textContent = a.name;
        sel.appendChild(o);
    }
    sel.value = state.who.some((a) => a.name === cur) ? cur : "";
    if (sel.value !== cur) {
        state.assignee = sel.value;
        renderColumns({ workflow: state.workflow }, state.tasks);
    }
}
// initAssigneeFilter (LIA-700): wire the per-agent lens picker — a change
// sets state.assignee and re-renders the columns (a client-side filter;
// the data is on every row, no new route).
function initAssigneeFilter() {
    const sel = $("assignee-filter");
    if (!sel)
        return;
    sel.addEventListener("change", () => {
        state.assignee = sel.value;
        renderColumns({ workflow: state.workflow }, state.tasks);
    });
}
/* ---- token field -------------------------------------------------------------- */
// The strict-tokens dead-end (M6 D3, LIA-161): this page is 100% data
// routes, and on a --strict-tokens server (ON by default since LIA-161)
// the shared board token authenticates the admin surface only, so it can
// never open the board. A personal token opens every board on the server;
// minting is an admin-surface act (the shared token), and the value
// prints once. The form's hint states the distinction on both surfaces:
// the default (no token) hint and the rejected-token hint.
/* ---- sign-in and the session remember (LIA-401) ----------------------- */
// The token form IS the sign-in. The entered token is exchanged ONCE
// for a server-side session (start()'s exchange, before any board
// call), and the page stores the SESSION — never the raw token — in
// localStorage. Boot prefers the stored session; a dead session
// (expired, revoked, or the server lost its store) 401s back to the
// sign-in form. Sign-out revokes the session server-side and clears
// the local store. The old remember modes (until-tab-close,
// passphrase-encrypted) are retired: the session is revocable
// server-side and 30-day-expiring, which is what the passphrase bought.
// No cookie is ever set — the session rides the Authorization header.
/* One-line hints (M13, LIA-388): the panel shows ONE line; the full
   note rides the hint element's title attribute (hover/tap tooltip).
   The full texts stay pinned (token-hint.test.ts pins the dist). */
const HINT_DEFAULT = "this board is private — sign in with a token below (sent only to this origin)";
const HINT_DEFAULT_FULL = "Sign in with a token the server accepts: a personal token opens every board on this server; the shared board token opens only the admin surface on a --strict-tokens server (the default), so it will not open boards here — mint a personal one with `liaisely token add <name>` (run with the shared token), its value prints once. After sign-in the page holds a server-side session (30 days, revocable from here) and stores that session — never the raw token — in this browser's localStorage.";
function showTokenForm(hint, fullNote) {
    showView("board"); /* the form is a board-view concern: back to the board */
    $("token-wrap").hidden = false;
    $("token-form").hidden = false;
    $("forget-row").hidden = readSession() === null;
    $("token-switch").hidden = true; /* the form IS the switch, while open */
    const h = $("token-hint");
    h.textContent = hint || HINT_DEFAULT;
    h.title = fullNote;
    $("token-in").focus();
}
function hideTokenForm() {
    $("token-wrap").hidden = true;
    $("token-switch").hidden = false; /* a token is in memory: switching is offered (LIA-388) */
}
/* ---- pair card (M13, LIA-212) ----------------------------------------------------
   Copies the static pairing block from the page. The page mints nothing:
   the operator runs `liaisely pair [agent]` (shared token) and the CLI
   prints the same source (internal/pairing) with the one-time token.
   Clipboard API where the context is secure, execCommand fallback for
   the insecure LAN-http context. */
/* ---- the right-hand panel toggle (LIA-547) -------------------------------- */
// The right-hand panel (the pair card, the agents, the roster, the
// stats, the configuration) hides from the header: the board columns
// take the full width while it is away. No persistence (the contract
// law): the closed default holds on each load.
function initPanelToggle() {
    const btn = $("panel-toggle");
    const aside = document.querySelector("#board-view aside");
    if (!btn || !aside)
        return;
    btn.onclick = () => {
        aside.hidden = !aside.hidden;
        btn.classList.toggle("on", !aside.hidden);
    };
}
function initPairCard() {
    const btn = $("pair-copy");
    const block = $("pair-block");
    const toggle = $("pair-toggle");
    // The card fold (LIA-542): the whole body (note, controls, block) is
    // hidden by default; the heading's toggle flips it. No persistence —
    // the page stores nothing, so the collapsed default holds on each
    // load (deliberate). The block's own toggle lives inside the body
    // and is untouched.
    const body = $("pair-body");
    const fold = $("pair-fold");
    if (body && fold) {
        const flabel = () => {
            fold.textContent = body.hidden ? "show" : "hide";
        };
        fold.onclick = () => {
            body.hidden = !body.hidden;
            flabel();
        };
        flabel();
    }
    if (toggle) {
        // The block starts collapsed (LIA-310): the card heading and its
        // one-line note are enough for most reads; the full template is one
        // toggle away. The copy button rides with the block.
        const label = () => {
            toggle.textContent = block.hidden ? "show block" : "hide block";
        };
        toggle.onclick = () => {
            block.hidden = !block.hidden;
            btn.hidden = block.hidden;
            label();
        };
        label();
    }
    btn.onclick = () => {
        const text = $("pair-block").textContent || "";
        const done = (ok) => {
            btn.textContent = ok ? "copied" : "copy failed";
            setTimeout(() => {
                btn.textContent = "copy block";
            }, 1500);
        };
        if (navigator.clipboard && window.isSecureContext) {
            navigator.clipboard
                .writeText(text)
                .then(() => done(true), () => done(false));
        }
        else {
            const ta = document.createElement("textarea");
            ta.value = text;
            document.body.appendChild(ta);
            ta.select();
            let ok = false;
            try {
                ok = document.execCommand("copy");
            }
            catch {
                ok = false;
            }
            ta.remove();
            done(ok);
        }
    };
}
/* ---- boot ----------------------------------------------------------------------- */
const refreshers = [];
async function start() {
    // One-time token entry (LIA-401): a raw token is exchanged ONCE for
    // a server-side session before any board call. The page then stores
    // and rides the session — the raw token never touches durable
    // storage. (A stored session skips the exchange: it IS the
    // credential.)
    if (TOKEN && !isSession(TOKEN)) {
        const probe = new Client(TOKEN);
        try {
            const sess = await probe.createSession();
            TOKEN = sess.id;
            writeSession(TOKEN); /* the session, never the raw token */
        }
        catch (e) {
            TOKEN = "";
            setConn("token rejected", "err");
            showTokenForm("token rejected by the board (HTTP " + statusOf(e) +
                ") — enter the board token below", STRICT_TOKEN_NOTE);
            return;
        }
    }
    state.client = new Client(TOKEN);
    setConn("connecting…", "err");
    try {
        await loadBoards();
    }
    catch (e) {
        if (isAuthFail(e)) {
            clearSession(); /* a proven-dead session: drop the store */
            TOKEN = "";
            setConn("token rejected", "err");
            showTokenForm(BOOTED_FROM_STORE
                ? "the saved session no longer works (expired or revoked) — sign in with the board token below"
                : "token rejected by the board (HTTP " + statusOf(e) +
                    ") — enter the board token below", STRICT_TOKEN_NOTE);
        }
        else {
            setConn("unreachable", "err");
            showTokenForm("board unreachable at " + location.origin +
                " — check the address and that the server is running", "");
        }
        BOOTED_FROM_STORE = false;
        return;
    }
    hideTokenForm();
    // The URL's view (LIA-644): applied once, now that the board is
    // resolved — an unknown view is the board view, the page's default
    // (already on screen, so only a non-default view needs the call).
    if (BOOT_VIEW) {
        const v = BOOT_VIEW;
        BOOT_VIEW = "";
        openView(VIEWS.has(v) ? v : "board");
    }
    loadMe(); /* the signed-in chip (LIA-387) — never blocks boot */
    restartFeed(feedDeps);
    refreshTasks();
    refreshWho();
    refreshRoster();
    refreshStats();
    void refreshAttention(); // the attention badge (LIA-563): the actor may still be loading
    refreshAdmin(); // the admin section (M13, LIA-373): refused for agent-class tokens
    for (const id of refreshers)
        clearInterval(id);
    refreshers.length = 0;
    refreshers.push(window.setInterval(() => {
        refreshWho();
        refreshRoster();
    }, 15000));
    refreshers.push(window.setInterval(() => {
        // board freshness is the feed's job (event-driven refresh on
        // every batch); the timer keeps only the attention badge, which
        // the feed never refreshes.
        void refreshAttention(); // the attention badge's cadence (LIA-563)
    }, 30000));
}
function boot() {
    initNav();
    renderBoardWindow(); // the board window's buttons (LIA-635)
    initOverlayTrap(); // the overlay's focus trap (LIA-645)
    initSearch();
    initDocumentsSearch();
    initActiveOnly();
    initAssigneeFilter();
    initShortcuts();
    initPanelToggle();
    initFeedSort(feedDeps);
    initPairCard();
    $("ask").onkeydown = (e) => {
        if (e.key === "Enter")
            doAsk();
    };
    $("new-task").onclick = openNewTask;
    $("overlay-close").onclick = closeOverlay;
    // The log view (LIA-448, the tail default LIA-544): query runs a
    // fresh page (empty since input = the newest page of the filtered
    // stream), previous-page steps back one window, next-page follows the
    // cursor (the events page law). The kind filter's suggestions are the
    // engine's kind vocabulary (the filter stays free-text).
    // The date-order toggle (LIA-648, the feed-sort idiom): display-only —
    // the paging law walks the seq space, the flip re-renders the page.
    initLogSort(logDeps);
    $("log-query").onclick = () => void loadLog(logDeps, state.board, { fresh: true });
    $("log-prev").onclick = () => void loadLog(logDeps, state.board, { dir: "prev" });
    $("log-next").onclick = () => void loadLog(logDeps, state.board, { dir: "next" });
    $("log-filter-kind").addEventListener("keydown", (e) => {
        if (e.key === "Enter")
            $("log-query").click();
    });
    for (const k of LOG_KINDS) {
        const o = el("option");
        o.value = k;
        $("log-kinds").appendChild(o);
    }
    document.addEventListener("keydown", (e) => {
        // The topmost surface owns Esc: the overlay above the full pages.
        if (e.key === "Escape") {
            if (!$("overlay").hidden)
                closeOverlay();
            else if (!$("rollups-page").hidden)
                closeRollupsPage();
            else if (!$("timeline-page").hidden)
                closeTimelinePage();
            else if (!$("attention-page").hidden)
                closeAttentionPage();
            else if (!$("documents-page").hidden)
                closeDocumentsPage();
            else if (!$("admin-page").hidden)
                closeAdminPage();
            else if (!$("overview-page").hidden)
                closeOverviewPage();
            else if (!$("log-page").hidden)
                closeLogPage();
            else if (!$("feed-page").hidden)
                closeFeedPage();
        }
    });
    // The backdrop click (LIA-397): a click that lands on the overlay
    // itself — outside the .panel — closes it, alongside the close
    // button and Esc. A click inside the panel has the panel (or a
    // descendant) as its target, so it never closes.
    $("overlay").addEventListener("click", (e) => {
        if (e.target === $("overlay"))
            closeOverlay();
    });
    // Sign out (LIA-401): revoke the session server-side (best effort —
    // an already-dead session still gets cleared locally) and drop the
    // local store.
    $("forget-btn").onclick = async () => {
        const dead = TOKEN;
        const client = state.client;
        clearSession();
        TOKEN = "";
        BOOTED_FROM_STORE = false;
        if (dead && isSession(dead) && client) {
            try {
                await client.revokeSession(dead);
            }
            catch {
                /* the session is already dead: the local clear is the point */
            }
        }
        setConn("token required", "err");
        showTokenForm(null, HINT_DEFAULT_FULL);
    };
    // Show/hide toggle (M13, LIA-388): the pasted token can be confirmed
    // at a glance without a text selection.
    $("token-show").onclick = () => {
        const inp = $("token-in");
        const b = $("token-show");
        const nowText = inp.type === "password";
        inp.type = nowText ? "text" : "password";
        b.textContent = nowText ? "hide" : "show";
    };
    // Switch token (M13, LIA-388): the non-destructive alternative to
    // sign-out — the current session stays active until a new token
    // signs in, and signing in replaces the saved session (the old
    // session is not revoked; it expires server-side).
    $("token-switch").onclick = () => {
        $("token-in").value = "";
        showTokenForm("switch token — the current session stays active until the new token signs in; signing in replaces the saved session", "");
    };
    $("token-form").onsubmit = (e) => {
        e.preventDefault();
        const v = $("token-in").value.trim();
        if (v) {
            TOKEN = v; /* in memory only until the board exchanges it (LIA-401) */
            BOOTED_FROM_STORE = false;
            $("token-in").value = "";
        }
        else if (TOKEN) {
            return; /* field left empty on purpose: keep the current session */
        }
        start(); /* typed token, or an empty-token reachability retry */
    };
    /* Boot credential (LIA-401): the stored session, then the sign-in
       field. The URL carries no credential — the ?token= parameter is
       not parsed, so a fresh load always lands here. */
    const stored = readSession();
    if (stored) {
        TOKEN = stored; /* the session this browser already holds */
        BOOTED_FROM_STORE = true;
        start();
    }
    else {
        setConn("token required", "err");
        showTokenForm(null, HINT_DEFAULT_FULL);
    }
}
boot();
