// detail.ts — the task-detail view of the board page (M13: the detail
// overlay — fields (edit + save, the engine is the referee), the
// reviewer reassignment, the PR-facts banner, the artifacts (raw
// anchor + the render route's rendered HTML), the comments (mention
// select from the roster), the activity (the task's event slice, the
// page's event route with a load-more cursor), the move/review
// controls (version-pinned), the task delete; split out of main.ts by
// LIA-422 stage 2). Every mutation rides an existing engine route — a
// refusal (the wrong caller class, a move the workflow doesn't allow,
// a version that moved under us, the self-review refusal) renders the
// engine's message verbatim; a VERSION_CONFLICT gets the engine's
// single-retry with a fresh read. No module state of its own: the page
// state (the shared mutable object) and the page's DOM/flash helpers
// arrive as deps, the pure-helper discipline applied to a view module.
import { LiaiselyError, RENDERABLE_ARTIFACT_KINDS, renderArtifact } from "./api.js";
import { describeError, mentionOptions, moveTargets } from "./moves.js";
import { ago, dueView } from "./due.js";
import { evExtra } from "./events.js"; // the activity rows' extra text
import { renderWhy } from "./why.js"; // the progression node graph
import { renderMarkdown } from "./md.js"; // the description's markdown subset (LIA-865)
// ---- the checklist's pure helpers (the steps feature, PR 2) ----
// The detail overlay's checklist: the task's steps as a list with a
// done/cancelled toggle per step, an "add a step" affordance, and an
// "n of m steps done" progress line. Each edit posts the WHOLE list
// through the task patch surface (PR 1's whole-replacement law) — the
// page is a thin render + edit of the store's data, no client-side law.
// The helpers are pure (in -> out, no DOM, no state) so the emitted
// dist/ pins them (web/tests/detail-checklist.test.ts).
// stepNext — the toggle semantics: a step already in `to`'s state
// reverts to pending (no dead end: every step can always be reset),
// otherwise it moves to `to`.
export function stepNext(state, to) {
    return state === to ? "pending" : to;
}
// stepsProgress — the at-a-glance line: "n of m steps done" (n counts
// the done steps, m the whole list).
export function stepsProgress(steps) {
    const n = steps.filter((s) => s.state === "done").length;
    return n + " of " + steps.length + " steps done";
}
// stepsToggled — the new list with the step at `index` moved to `to`
// (or back to pending, stepNext). An `index` past the end is a no-op
// (the re-based retry on a moved row never crashes on a shorter list).
export function stepsToggled(steps, index, to) {
    return steps.map((s, i) => i === index ? { text: s.text, state: stepNext(s.state, to) } : s);
}
// stepsAdded — the new list with a fresh pending step appended (the
// "add a step" affordance).
export function stepsAdded(steps, text) {
    return [...steps, { text, state: "pending" }];
}
export async function openDetail(d, key) {
    const board = d.state.board;
    if (!board)
        return;
    let task;
    let comments;
    try {
        [task, comments] = await Promise.all([
            d.state.client.getTask(board, key),
            d.state.client.listComments(board, key),
        ]);
    }
    catch (e) {
        d.flash(describeError(e));
        return;
    }
    d.state.detail = task;
    d.openOverlay(task.key + " · " + task.title);
    const body = d.$("overlay-body");
    // The status badge (LIA-698): the state leads the overlay — a colored
    // dot (the st-* role tint, the same palette the board's cards use) plus
    // the status label. The state is the first thing you see, not a word
    // buried in the meta line below.
    {
        const sb = d.el("div", null, "statusline");
        sb.appendChild(d.el("span", null, "cdot st-" + task.status));
        sb.appendChild(d.el("span", task.status.replace(/_/g, " "), "statuslabel"));
        body.appendChild(sb);
    }
    // The meta facts (LIA-698): a wrapping row of small label/value
    // segments — each fact is scannable on its own, not one run-on "·"
    // line. The status now leads in the badge above (no longer repeated
    // here). The priority value takes the card's urgency ramp (p1 hot →
    // p5 recedes to grey); the risk value its high/medium/low accent; an
    // overdue due reads hot.
    {
        const facts = [];
        facts.push(["priority", "p" + task.priority, "p" + task.priority]);
        if (task.assignee)
            facts.push(["assignee", task.assignee, ""]);
        if (task.reviewer)
            facts.push(["reviewer", task.reviewer, ""]);
        // The risk level (M13, LIA-575, agent-declared): high forces human
        // merge, medium requires a posted review verdict, low (and absent)
        // run the normal chain.
        if (task.risk)
            facts.push(["risk", task.risk, "risk-" + task.risk]);
        if (task.claim_expires_at)
            facts.push(["claim expires", ago(task.claim_expires_at), ""]);
        // The last-gate-refusal mark (M13, LIA-367): the board-visible trace
        // of why the row waits in the owner's merge queue (claim expires
        // renders null while the row is exempt, so the reason is what this
        // fact carries).
        if (task.last_gate_refusal)
            facts.push(["gate refused", task.last_gate_refusal, ""]);
        // The review decision (the review-rules rollout, R1; LIA-724): who
        // must pass the row's gate and why — the transparency surface. The
        // tooltip carries the rule that fired and the setter.
        if (task.review_decision) {
            const rd = task.review_decision;
            facts.push([
                "review decision",
                rd.class + (rd.reviewer ? " (" + rd.reviewer + ")" : "") + " — " + rd.reason,
                rd.rule ? "rule: " + rd.rule : "",
            ]);
        }
        const dv = dueView(task.due, d.roleOf(task.status) === "active" || d.roleOf(task.status) === "review", Date.now());
        if (dv)
            facts.push([
                "due",
                dv.date + (dv.overdue ? " (overdue)" : ""),
                dv.overdue ? "overdue" : "",
            ]);
        facts.push(["created", ago(task.created_at), ""]);
        facts.push(["updated", ago(task.updated_at), ""]);
        // Relative times (LIA-299); the absolute instants ride the tooltip.
        const abs = [];
        if (task.claim_expires_at)
            abs.push("claim " + task.claim_expires_at);
        if (task.due)
            abs.push("due " + task.due);
        abs.push("created " + task.created_at);
        abs.push("updated " + task.updated_at);
        const metaEl = d.el("div", null, "metarow");
        for (const [label, value, cls] of facts) {
            const seg = d.el("span", null, "metafact");
            seg.appendChild(d.el("span", label + " ", "metalabel"));
            seg.appendChild(d.el("span", value, "metavalue" + (cls ? " " + cls : "")));
            metaEl.appendChild(seg);
        }
        metaEl.title = abs.join("  ");
        body.appendChild(metaEl);
    }
    if (task.labels && task.labels.length)
        body.appendChild(d.el("div", task.labels.join(" · "), "lblrow"));
    if (task.paths && task.paths.length)
        body.appendChild(d.el("div", "scope: " + task.paths.join(" "), "dim"));
    for (const f of d.failPendingFacts(task.key)) {
        body.appendChild(d.el("div", "⚠ review FAIL pending fix (PR " + f.pr + ")", "fail"));
    }
    if (task.blocked_by && task.blocked_by.length)
        body.appendChild(d.el("div", "blocked by: " + task.blocked_by.join(", "), "blk"));
    if (task.blocked_reason)
        body.appendChild(d.el("div", "blocked: " + task.blocked_reason, "blk"));
    if (task.attention_reason)
        body.appendChild(d.el("div", "⚠ " + task.attention_reason, "att"));
    // description — rendered through the md subset (LIA-865): the raw
    // pre wall becomes a document. The renderer is escape-first by
    // construction (md.ts law): innerHTML only ever receives
    // renderer-built HTML — the same surface the artifact render route
    // uses. The edit textarea (amendable rows) is untouched.
    if (task.description) {
        body.appendChild(d.el("h3", "description", "sub"));
        const box = d.el("div", null, "desc-md");
        box.innerHTML = renderMarkdown(task.description);
        body.appendChild(box);
    }
    // checklist (the steps feature, PR 2): the task's steps as a list —
    // each with a done/cancelled toggle, an "add a step" affordance, and
    // an "n of m steps done" progress line. A task with no steps shows
    // the section collapsed (the add affordance only, no list, no
    // progress), so existing tasks are unaffected. Every edit posts the
    // WHOLE list through the task patch surface (PR 1's whole-replacement
    // law); the edit is a function of the current list, so a
    // VERSION_CONFLICT re-applies the SAME edit to a re-GET's list (one
    // retry, the setReviewer pattern), then a re-render.
    {
        const steps = task.steps || [];
        body.appendChild(d.el("h3", "checklist", "sub"));
        const cform = d.el("div", null, "edits");
        if (steps.length)
            cform.appendChild(d.el("div", stepsProgress(steps), "dim"));
        const postSteps = async (edit) => {
            const apply = async (version, cur) => {
                await d.state.client.patchTask(board, key, { version, steps: edit(cur) });
            };
            try {
                try {
                    await apply(task.version, steps);
                }
                catch (err) {
                    if (err instanceof LiaiselyError && err.code === "VERSION_CONFLICT") {
                        const fresh = await d.state.client.getTask(board, key);
                        await apply(fresh.version, fresh.steps || []); // the single retry
                    }
                    else {
                        throw err;
                    }
                }
                d.flash("checklist updated", false);
                openDetail(d, key); // re-render with the fresh row
            }
            catch (err) {
                d.flash(describeError(err)); // the engine's refusal, verbatim
                if (err instanceof LiaiselyError && err.code === "VERSION_CONFLICT") {
                    openDetail(d, key); // the row moved under us: re-read it
                }
            }
        };
        for (let i = 0; i < steps.length; i++) {
            const s = steps[i];
            const row = d.el("div", null, "moverow");
            const glyph = s.state === "done" ? "✓" : s.state === "cancelled" ? "⊘" : "○";
            row.appendChild(d.el("span", glyph, "dim"));
            row.appendChild(d.el("span", s.text, s.state === "pending" ? "" : "dim"));
            const doneBtn = d.el("button", "done", "btn" + (s.state === "done" ? " on" : ""));
            doneBtn.type = "button";
            doneBtn.onclick = () => postSteps((cur) => stepsToggled(cur, i, "done"));
            const cancelBtn = d.el("button", "cancel", "btn" + (s.state === "cancelled" ? " on" : ""));
            cancelBtn.type = "button";
            cancelBtn.onclick = () => postSteps((cur) => stepsToggled(cur, i, "cancelled"));
            row.appendChild(doneBtn);
            row.appendChild(cancelBtn);
            cform.appendChild(row);
        }
        // the "add a step" affordance (always present — for a no-steps task
        // this row alone is the collapsed form)
        const addInp = d.el("input");
        addInp.type = "text";
        addInp.placeholder = "add a step";
        addInp.maxLength = 500;
        const addBtn = d.el("button", "add step", "btn");
        addBtn.type = "button";
        const doAdd = () => {
            const text = addInp.value.trim();
            if (!text)
                return;
            postSteps((cur) => stepsAdded(cur, text));
        };
        addBtn.onclick = doAdd;
        addInp.onkeydown = (e) => {
            if (e.key === "Enter") {
                e.preventDefault();
                doAdd();
            }
        };
        const addRow = d.el("div", null, "moverow");
        addRow.appendChild(addInp);
        addRow.appendChild(addBtn);
        cform.appendChild(addRow);
        body.appendChild(cform);
    }
    // artifacts (M13, LIA-312): the renderable kinds show the deliverable
    // inline — plan/markdown as the render route's server-rendered HTML
    // (escape-first server-side, safe by construction), diff as the diff
    // text verbatim. The reference kinds (pr) stay the chip row on the
    // card. A 404 from the route (no render) renders the reason, not a
    // crash.
    const renderable = (task.artifacts || [])
        .map((a, i) => ({ a, i }))
        .filter(({ a }) => RENDERABLE_ARTIFACT_KINDS.has(a.kind));
    if (renderable.length) {
        body.appendChild(d.el("h3", "artifacts", "sub"));
        const arts = d.el("div", null, "arts");
        for (const { a, i } of renderable) {
            const head = d.el("div", a.kind + " · " + a.ref + (a.commit ? " @ " + a.commit : ""), "arthead");
            head.title = a.note || "";
            arts.appendChild(head);
            const box = d.el("div", null, a.kind === "diff" ? "artdiff" : "artmd");
            arts.appendChild(box);
            renderArtifact(d.token(), board, task.key, i)
                .then((r) => {
                if (a.kind === "diff")
                    box.textContent = r.text;
                else
                    box.innerHTML = r.text; // server-rendered (escape-first)
            })
                .catch((err) => {
                box.textContent = describeError(err);
            });
        }
        body.appendChild(arts);
    }
    // comments — the thread reads as cards (LIA-880): each comment is a
    // card whose head carries the author chip, the @mention badge, and
    // the relative time; the list flows inside the overlay panel's own
    // scroll (no nested scroller).
    body.appendChild(d.el("h3", "comments · " + comments.items.length, "sub"));
    const cl = d.el("div", null, "clist");
    for (const c of comments.items) {
        const row = d.el("div", null, "cmt");
        const head = d.el("div", null, "cmthead");
        head.appendChild(d.agentChip(c.author));
        if (c.at)
            head.appendChild(d.el("span", "@" + c.at, "cmtat"));
        const when = d.el("span", ago(c.created_at), "when");
        when.title = c.created_at; // absolute instant (LIA-299)
        head.appendChild(when);
        row.appendChild(head);
        row.appendChild(d.el("pre", c.body, "cmtbody"));
        cl.appendChild(row);
    }
    if (!comments.items.length)
        cl.appendChild(d.el("div", "no comments yet", "empty"));
    body.appendChild(cl);
    // comment composer (the @mention carries the board's wake law)
    const form = d.el("form", null, "composer");
    const inp = d.el("input");
    inp.type = "text";
    inp.placeholder = "comment — plain words";
    inp.maxLength = 4000;
    const sel = d.el("select");
    const none = d.el("option", "no mention");
    none.value = "";
    sel.appendChild(none);
    for (const n of mentionOptions(d.state.who)) {
        const o = d.el("option", "@" + n);
        o.value = n;
        sel.appendChild(o);
    }
    const btn = d.el("button", "comment", "btn");
    btn.type = "submit";
    form.appendChild(inp);
    form.appendChild(sel);
    form.appendChild(btn);
    form.onsubmit = async (e) => {
        e.preventDefault();
        const text = inp.value.trim();
        if (!text)
            return;
        btn.disabled = true;
        try {
            await d.state.client.addComment(board, key, text, sel.value || undefined);
            inp.value = "";
            d.flash("comment posted" + (sel.value ? " @" + sel.value : ""), false);
            openDetail(d, key); // re-render with the new comment
        }
        catch (err) {
            d.flash(describeError(err));
        }
        finally {
            btn.disabled = false;
        }
    };
    body.appendChild(form);
    // The progression node graph (the review-rules rollout, R1):
    // the row's current review decision beside the chronological chain of
    // the events that explain it — the visual twin of the activity list
    // below (the curated story vs. the raw log). A read-only composition
    // over the row's event log (client.decisionTrace — no new state).
    {
        body.appendChild(d.el("h3", "progression", "sub"));
        const whyBox = d.el("div", null, "whybox");
        body.appendChild(whyBox);
        renderWhy(whyBox, d.state.client, board, key);
    }
    // activity (the task's event history, newest first: the newest 50 via
    // the tail window, load more widens the window to pull older events)
    body.appendChild(d.el("h3", "activity", "sub"));
    const al = d.el("div", null, "alist");
    body.appendChild(al);
    const moreBtn = d.el("button", "load more", "btn");
    moreBtn.hidden = true;
    body.appendChild(moreBtn);
    const evList = [];
    let hasMore = false;
    const drawActivity = () => {
        al.replaceChildren();
        const newestFirst = [...evList].sort((a, b) => b.seq - a.seq);
        for (const e of newestFirst) {
            const row = d.el("div", null, "ev");
            // Relative time, the absolute instant in the tooltip (LIA-299).
            const ts = d.el("span", "#" + e.seq + " " + ago(e.at) + " ", "s");
            ts.title = e.at;
            row.appendChild(ts);
            const extra = evExtra(e);
            row.appendChild(d.el("span", e.kind + (extra ? " " + extra : "") + " " + e.actor, ""));
            al.appendChild(row);
        }
        if (!evList.length)
            al.appendChild(d.el("div", "no events yet", "empty"));
        moreBtn.hidden = !hasMore;
    };
    const loadPage = async () => {
        // The loaded window is the newest evList.length events; widening the
        // tail by 50 surfaces the next 50 older (the API's tail read returns
        // the window chronological, so merge by seq).
        const nextTail = evList.length + 50;
        const page = await d.state.client.events({ board, task: key, timeout: 0, tail: nextTail });
        const seen = new Set(evList.map((e) => e.seq));
        for (const e of page.items)
            if (!seen.has(e.seq))
                evList.push(e);
        hasMore = page.items.length === nextTail;
        drawActivity();
    };
    moreBtn.onclick = async () => {
        moreBtn.disabled = true;
        try {
            await loadPage();
        }
        catch (e) {
            d.flash(describeError(e));
        }
        finally {
            moreBtn.disabled = false;
        }
    };
    try {
        await loadPage();
    }
    catch (e) {
        d.flash(describeError(e));
    }
    // reviewer reassignment (M13, LIA-337): move the review gate off a
    // stuck reviewer from the page. Offered to every authenticated
    // viewer — the engine is the gate (the self-review law comes back
    // as the canonical refusal, rendered verbatim); a 409 re-GETs the
    // row and retries once with the fresh version.
    {
        body.appendChild(d.el("h3", "reviewer", "sub"));
        const rrow = d.el("div", null, "moverow");
        const rinp = d.el("input");
        rinp.type = "text";
        rinp.value = task.reviewer || "";
        rinp.placeholder = "(none) — empty clears";
        rinp.maxLength = 100;
        // The reviewer candidates (LIA-684): the board's roster, the same
        // pure derivation as the mention select (the page's state already
        // carries it — no extra fetch). The datalist is a convenience, not
        // a gate: a hand-typed name passes the engine's same laws; the
        // form offers, the engine judges.
        const rkinds = d.el("datalist");
        rkinds.id = "reviewer-kinds";
        for (const n of mentionOptions(d.state.who)) {
            const o = d.el("option");
            o.value = n;
            rkinds.appendChild(o);
        }
        rinp.setAttribute("list", "reviewer-kinds");
        const rsave = d.el("button", "save reviewer", "btn");
        rsave.type = "button";
        rrow.appendChild(rkinds);
        rrow.appendChild(rinp);
        rrow.appendChild(rsave);
        const apply = async (version) => {
            await d.state.client.setReviewer(board, key, rinp.value.trim(), version);
            d.flash("reviewer: " + (rinp.value.trim() || "(none)"), false);
            openDetail(d, key); // re-render with the new reviewer
        };
        rsave.onclick = async () => {
            rsave.disabled = true;
            try {
                try {
                    await apply(task.version);
                }
                catch (err) {
                    if (err instanceof LiaiselyError &&
                        err.code === "VERSION_CONFLICT") {
                        const fresh = await d.state.client.getTask(board, key);
                        await apply(fresh.version); // the single retry
                    }
                    else {
                        throw err;
                    }
                }
            }
            catch (err) {
                d.flash(describeError(err)); // the engine's refusal, verbatim
                if (err instanceof LiaiselyError &&
                    err.code === "VERSION_CONFLICT") {
                    openDetail(d, key); // the row moved under us: re-read it
                }
            }
            finally {
                rsave.disabled = false;
            }
        };
        body.appendChild(rrow);
    }
    // field edit (M13, LIA-375): priority, due, labels, paths — and title
    // / description ONLY while the row is unclaimed and artifact-free (the
    // amend verb, LIA-345). The engine is the gate: an amend the row
    // refuses comes back as AMEND_FORBIDDEN, rendered verbatim, and the
    // two text fields lock. The save follows the setReviewer pattern
    // (LIA-337): one VERSION_CONFLICT retry against a re-GET, then a
    // re-render. Only the fields the viewer changed are sent — an
    // unchanged title never rides the wire on a claimed row.
    {
        const amendable = !task.assignee && !(task.artifacts && task.artifacts.length);
        // LIA-896 (read-first): the edit group is COLLAPSED by default —
        // the owner's flow is to read the row, not edit it. One control
        // expands it; the state rides the page state, so a re-render after
        // a save (or a row that moved under us) keeps the group as the
        // viewer left it.
        const editHead = d.el("div", null, "edhead");
        editHead.appendChild(d.el("h3", "edit", "sub"));
        const editToggle = d.el("button", "", "btn");
        editToggle.type = "button";
        editHead.appendChild(editToggle);
        body.appendChild(editHead);
        const eform = d.el("div", null, "edits");
        const syncEdit = () => {
            eform.hidden = !d.state.detailEditOpen;
            editToggle.textContent = d.state.detailEditOpen
                ? "collapse edit fields"
                : "expand edit fields";
        };
        editToggle.onclick = () => {
            d.state.detailEditOpen = !d.state.detailEditOpen;
            syncEdit();
            // the description textarea grows on demand — its scrollHeight is
            // 0 while the group is hidden, so grow once on expand.
            if (d.state.detailEditOpen && descInp) {
                descInp.style.height = "auto";
                descInp.style.height = descInp.scrollHeight + "px";
            }
        };
        syncEdit();
        const prioSel = d.el("select");
        for (let p = 0; p <= 5; p++) {
            const o = d.el("option", "p" + p);
            o.value = String(p);
            if (p === task.priority)
                o.selected = true;
            prioSel.appendChild(o);
        }
        const prioRow = d.el("div", null, "moverow");
        prioRow.appendChild(d.el("label", "priority", "dim"));
        prioRow.appendChild(prioSel);
        eform.appendChild(prioRow);
        // due: a date input; the wire form is the RFC3339 instant at UTC
        // midnight (the engine's ParseDue law), the empty string clears.
        const dueInit = task.due ? task.due.slice(0, 10) : "";
        const dueInp = d.el("input");
        dueInp.type = "date";
        dueInp.value = dueInit;
        const dueRow = d.el("div", null, "moverow");
        dueRow.appendChild(d.el("label", "due", "dim"));
        dueRow.appendChild(dueInp);
        eform.appendChild(dueRow);
        const labelsInit = (task.labels || []).join(", ").trim();
        const labelsInp = d.el("input");
        labelsInp.type = "text";
        labelsInp.value = labelsInit;
        labelsInp.placeholder = "comma-separated";
        labelsInp.maxLength = 500;
        const labelsRow = d.el("div", null, "moverow");
        labelsRow.appendChild(d.el("label", "labels", "dim"));
        labelsRow.appendChild(labelsInp);
        eform.appendChild(labelsRow);
        const pathsInit = (task.paths || []).join(", ").trim();
        const pathsInp = d.el("input");
        pathsInp.type = "text";
        pathsInp.value = pathsInit;
        pathsInp.placeholder = "path globs, comma or space separated (empty = whole repo)";
        pathsInp.maxLength = 500;
        const pathsRow = d.el("div", null, "moverow");
        pathsRow.appendChild(d.el("label", "scope", "dim"));
        pathsRow.appendChild(pathsInp);
        eform.appendChild(pathsRow);
        // risk — the row's risk level (M13, LIA-575, agent-declared): high
        // forces human merge, medium requires a posted review verdict, low
        // (and absent) run the normal chain. Assignee-settable (the engine
        // is the gate: a non-assignee's save comes back NOT_ASSIGNEE,
        // rendered verbatim); empty clears back to absent (the low
        // behavior).
        const riskInit = task.risk || "";
        const riskSel = d.el("select");
        for (const r of ["", "low", "medium", "high"]) {
            const o = d.el("option", r === "" ? "(absent = low)" : r);
            o.value = r;
            if (r === riskInit)
                o.selected = true;
            riskSel.appendChild(o);
        }
        const riskRow = d.el("div", null, "moverow");
        riskRow.appendChild(d.el("label", "risk", "dim"));
        riskRow.appendChild(riskSel);
        eform.appendChild(riskRow);
        let titleInp = null;
        let descInp = null;
        if (amendable) {
            titleInp = d.el("input");
            titleInp.type = "text";
            titleInp.value = task.title;
            titleInp.maxLength = 200;
            const titleRow = d.el("div", null, "moverow");
            titleRow.appendChild(d.el("label", "title", "dim"));
            titleRow.appendChild(titleInp);
            eform.appendChild(titleRow);
            descInp = d.el("textarea");
            descInp.className = "autogrow";
            descInp.maxLength = 8000;
            descInp.value = task.description || "";
            // LIA-896: the textarea auto-grows to its content — the nested
            // scrollbar inside the scrolling panel is gone; the panel scrolls.
            descInp.addEventListener("input", () => {
                if (!descInp)
                    return;
                descInp.style.height = "auto";
                descInp.style.height = descInp.scrollHeight + "px";
            });
            const descRow = d.el("div", null, "moverow");
            descRow.appendChild(d.el("label", "description", "dim"));
            descRow.appendChild(descInp);
            eform.appendChild(descRow);
        }
        else {
            // The lock state as a visible badge (LIA-865), not faint prose:
            // the full reason rides the tooltip.
            const lock = d.el("span", "title/description locked", "lockbadge");
            lock.title =
                "the row is claimed or carries artifacts — the amend verb refuses title/description edits";
            eform.appendChild(lock);
        }
        const save = d.el("button", "save fields", "btn");
        save.type = "button";
        save.onclick = async () => {
            const p = { version: task.version };
            if (Number(prioSel.value) !== task.priority)
                p.priority = Number(prioSel.value);
            if (dueInp.value !== dueInit)
                p.due = dueInp.value ? dueInp.value + "T00:00:00Z" : "";
            if (labelsInp.value.trim() !== labelsInit)
                p.labels = labelsInp.value.split(",").map((s) => s.trim()).filter(Boolean);
            if (pathsInp.value.trim() !== pathsInit)
                p.paths = pathsInp.value.split(/[\s,]+/).filter(Boolean);
            if (riskSel.value !== riskInit)
                p.risk = riskSel.value;
            if (amendable && titleInp && titleInp.value.trim() !== task.title)
                p.title = titleInp.value.trim();
            if (amendable && descInp && descInp.value.trim() !== (task.description || ""))
                p.description = descInp.value.trim();
            if (Object.keys(p).length === 1) {
                d.flash("no changes", false);
                return;
            }
            save.disabled = true;
            try {
                try {
                    await d.state.client.patchTask(board, key, p);
                }
                catch (err) {
                    if (err instanceof LiaiselyError && err.code === "VERSION_CONFLICT") {
                        const fresh = await d.state.client.getTask(board, key);
                        p.version = fresh.version;
                        await d.state.client.patchTask(board, key, p); // the single retry
                    }
                    else {
                        throw err;
                    }
                }
                d.flash("saved", false);
                openDetail(d, key); // re-render with the fresh row
            }
            catch (err) {
                d.flash(describeError(err)); // the engine's refusal, verbatim
                if (err instanceof LiaiselyError && err.code === "AMEND_FORBIDDEN") {
                    // the text locked under us: lock the fields, keep the rest
                    if (titleInp)
                        titleInp.disabled = true;
                    if (descInp)
                        descInp.disabled = true;
                }
                if (err instanceof LiaiselyError && err.code === "VERSION_CONFLICT") {
                    openDetail(d, key); // the row moved under us: re-read it
                }
            }
            finally {
                save.disabled = false;
            }
        };
        eform.appendChild(save);
        body.appendChild(eform);
        // Review finding (LIA-919): a re-render while the group stays open
        // (save, VERSION_CONFLICT re-read) recreates the textarea at the
        // browser default height — clipped (overflow hidden, no scrollbar)
        // until the viewer types or re-toggles. The form is attached here,
        // so grow it once to its content when it shows.
        if (d.state.detailEditOpen && descInp) {
            descInp.style.height = "auto";
            descInp.style.height = descInp.scrollHeight + "px";
        }
    }
    // the move control (the workflow-legal move, including claim)
    const targets = moveTargets(task, d.state.workflow);
    if (targets.length) {
        body.appendChild(d.el("h3", "move", "sub"));
        const mrow = d.el("div", null, "moverow");
        const msel = d.el("select");
        const ph = d.el("option", "move to…");
        ph.value = "";
        msel.appendChild(ph);
        for (const tg of targets) {
            const o = d.el("option", tg.label);
            o.value = JSON.stringify(tg);
            msel.appendChild(o);
        }
        const note = d.el("input");
        note.type = "text";
        note.placeholder = "note (required when the target asks for one)";
        note.maxLength = 4000;
        note.id = "move-note"; // the card's done quick action focuses it (LIA-801)
        const go = d.el("button", "move", "btn");
        go.type = "button";
        mrow.appendChild(msel);
        mrow.appendChild(note);
        mrow.appendChild(go);
        go.onclick = async () => {
            const raw = msel.value;
            if (!raw)
                return;
            const tg = JSON.parse(raw);
            go.disabled = true;
            try {
                if (tg.kind === "claim") {
                    await d.state.client.claimTask(board, key);
                    d.flash(key + " → claimed", false);
                }
                else {
                    await d.state.client.moveTask(board, key, tg.to, note.value.trim(), task.version);
                    d.flash(key + " → " + tg.to, false);
                }
                d.closeOverlay();
                d.refreshTasks();
                d.refreshStats();
            }
            catch (err) {
                d.flash(describeError(err));
                if (err instanceof LiaiselyError && err.code === "VERSION_CONFLICT") {
                    // the row moved under us: re-read so the next attempt is fresh
                    openDetail(d, key);
                }
            }
            finally {
                go.disabled = false;
            }
        };
        body.appendChild(mrow);
    }
    // the release control (LIA-798): a held (active-role) row's voluntary
    // return to the ready pool. The page offers it on the active role; the
    // engine is the referee (holder-only, active-role-only) — a refusal
    // comes back as the canonical error, rendered verbatim.
    if (d.roleOf(task.status) === "active") {
        body.appendChild(d.el("h3", "release", "sub"));
        const rrow = d.el("div", null, "moverow");
        const rel = d.el("button", "release (back to ready)", "btn");
        rel.type = "button";
        rrow.appendChild(rel);
        rel.onclick = async () => {
            rel.disabled = true;
            try {
                await d.state.client.releaseTask(board, key);
                d.flash(key + " → released to ready", false);
                d.closeOverlay();
                d.refreshTasks();
                d.refreshStats();
            }
            catch (err) {
                d.flash(describeError(err));
                openDetail(d, key); // the row moved under us: re-read so the next attempt is fresh
            }
            finally {
                rel.disabled = false;
            }
        };
        body.appendChild(rrow);
    }
    // the unblock control (LIA-799): the blocked row's exit. The engine
    // re-arms the row at its stored blocked-from status (the caller never
    // names the target); the note is optional (the re-arm reason). A
    // refusal renders verbatim.
    if (d.roleOf(task.status) === "blocked") {
        body.appendChild(d.el("h3", "unblock", "sub"));
        const urow = d.el("div", null, "moverow");
        const unote = d.el("input");
        unote.type = "text";
        unote.placeholder = "note (optional — the re-arm reason)";
        unote.maxLength = 4000;
        const unb = d.el("button", "unblock (re-arm)", "btn");
        unb.type = "button";
        urow.appendChild(unote);
        urow.appendChild(unb);
        unb.onclick = async () => {
            unb.disabled = true;
            try {
                await d.state.client.unblockTask(board, key, unote.value.trim() || undefined);
                d.flash(key + " → unblocked (re-armed)", false);
                d.closeOverlay();
                d.refreshTasks();
                d.refreshStats();
            }
            catch (err) {
                d.flash(describeError(err));
                openDetail(d, key); // the row moved under us: re-read so the next attempt is fresh
            }
            finally {
                unb.disabled = false;
            }
        };
        body.appendChild(urow);
    }
    // review control (the reviewer's terminal actions, LIA-328): approve
    // and reject on a row sitting in a review-role status. The page offers
    // both to every viewer — the engine is the referee, the same law as the
    // move control above: a non-reviewer's attempt comes back as the
    // canonical NOT_ASSIGNEE refusal, rendered verbatim.
    if (d.roleOf(task.status) === "review") {
        body.appendChild(d.el("h3", "review", "sub"));
        const rrow = d.el("div", null, "moverow");
        const note = d.el("input");
        note.type = "text";
        note.placeholder = "note — the evidence (required to reject)";
        note.maxLength = 4000;
        const appr = d.el("button", "approve", "btn");
        appr.type = "button";
        const rej = d.el("button", "reject", "btn");
        rej.type = "button";
        rrow.appendChild(note);
        rrow.appendChild(appr);
        rrow.appendChild(rej);
        const act = async (kind) => {
            const n = note.value.trim();
            if (kind === "reject" && !n) {
                d.flash("reject needs a note");
                return;
            }
            appr.disabled = true;
            rej.disabled = true;
            try {
                if (kind === "approve") {
                    await d.state.client.approveTask(board, key, n, task.version);
                    d.flash(key + " approved", false);
                }
                else {
                    await d.state.client.rejectTask(board, key, n, task.version);
                    d.flash(key + " rejected", false);
                }
                d.closeOverlay();
                d.refreshTasks();
                d.refreshStats();
            }
            catch (err) {
                d.flash(describeError(err));
                if (err instanceof LiaiselyError && err.code === "VERSION_CONFLICT") {
                    openDetail(d, key); // the row moved under us: re-read so the next attempt is fresh
                }
            }
            finally {
                appr.disabled = false;
                rej.disabled = false;
            }
        };
        appr.onclick = () => act("approve");
        rej.onclick = () => act("reject");
        body.appendChild(rrow);
    }
    // The task delete (M13, LIA-392): offered on every row — the
    // engine's D5 law is the referee (only terminal or never-started
    // rows are deleted; anything with history gets the canonical
    // CONFLICT, rendered verbatim). The destructive verb sits behind a
    // typed-task-key confirm.
    {
        const drow = d.el("div", null, "moverow");
        drow.appendChild(d.el("span", "delete " + task.key + "? type the task key to confirm", "dim"));
        const dinp = d.el("input");
        dinp.type = "text";
        dinp.placeholder = task.key;
        dinp.maxLength = 40;
        drow.appendChild(dinp);
        const dgo = d.el("button", "delete task", "btn");
        dgo.type = "button";
        dgo.onclick = async () => {
            if (dinp.value.trim() !== task.key) {
                d.flash("type the exact task key to confirm");
                return;
            }
            dgo.disabled = true;
            try {
                await d.state.client.deleteTask(board, task.key);
                d.flash("deleted " + task.key, false);
                d.closeOverlay();
                d.refreshTasks();
                d.refreshStats();
            }
            catch (e) {
                d.flash(describeError(e)); // the engine's refusal, verbatim
                dgo.disabled = false;
            }
        };
        drow.appendChild(dgo);
        body.appendChild(drow);
    }
}
