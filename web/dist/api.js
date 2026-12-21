// api.ts — the TS client over the contracted REST (M12, LIA-154):
// openapi.json as the type source (hand-mirrored here, no runtime
// dependencies), one fetch call site (request), an injectable fetcher
// (the tests run the same code against a fake).
//
// The wire contract law this file carries (pinned by web/tests and by
// internal/api/board_test.go over the emitted dist/):
//   * every data call is a call to request() below — the page has no
//     second channel to the network;
//   * the only routes reachable from the page are the ones in the
//     method bodies below: the board's GET routes plus the M12 minimal
//     write surface (create, comment, move, claim), extended by the
//     admin surface (M13, LIA-373: the deployment read, the workflow
//     editor, the token and account management — every one of them an
//     existing engine route, no law bypassed);
//   * the bearer token arrives from the page (the in-page field or the
//     remember surface — the URL carries no credential since M13,
//     LIA-319) and lives in memory only: never persisted, sent only to
//     this origin, as the Authorization header of every request.
// LiaiselyError — the canonical error envelope, typed. An auth failure
// (401/403) is tagged so the page can tell a rejected token apart from a
// network failure (the two classes get different hints).
export class LiaiselyError extends Error {
    code;
    key;
    retryable;
    status;
    auth;
    constructor(code, message, key, retryable, status) {
        super(message);
        this.name = "LiaiselyError";
        this.code = code;
        this.key = key;
        this.retryable = retryable;
        this.status = status;
        this.auth = status === 401 || status === 403;
    }
}
// request — the SINGLE network call site in the client. Every data call
// goes through here: the auth header is the only option beyond the
// method and the JSON body, and the error envelope is parsed once, here.
// The default fetcher is the platform's fetch — the only reference to
// the network primitive in the shipped dist/ (board_test.go pins it).
// It calls THROUGH the global, not through a stored copy: the platform
// fetch brand-checks its receiver, and an unbound copy stored on the
// client (called as `this.fetchImpl(...)`) throws "Illegal invocation" in the browser —
// the live-check law the unit tests cannot see (a fake fetcher is a
// plain function with no receiver check). The call below keeps
// `globalThis` as the receiver.
//
// No parameter properties: node's type stripping (the test runner)
// rejects them, and the browser build keeps the plain shape.
const defaultFetcher = (url, init) => globalThis.fetch(url, init);
class Core {
    token;
    fetchImpl;
    constructor(token, fetchImpl = defaultFetcher) {
        this.token = token;
        this.fetchImpl = fetchImpl;
    }
    async request(method, path, body) {
        const headers = {};
        if (this.token)
            headers["Authorization"] = "Bearer " + this.token;
        const init = { method, headers };
        if (body !== undefined) {
            headers["Content-Type"] = "application/json";
            init.body = JSON.stringify(body);
        }
        const r = await this.fetchImpl(path, init);
        if (!r.ok) {
            let code = "ERROR";
            let message = path + " -> HTTP " + r.status;
            let key = "";
            let retryable = false;
            try {
                const env = (await r.json());
                if (env.error) {
                    code = env.error.code ?? code;
                    message = env.error.message || message;
                    key = env.error.key ?? "";
                    retryable = env.error.retryable ?? false;
                }
            }
            catch {
                // a non-JSON error body: keep the HTTP-status message
            }
            throw new LiaiselyError(code, message, key, retryable, r.status);
        }
        // The body decode: the revokes (the token and account deletes,
        // M13, LIA-373) answer 204 with an empty body, so an empty body
        // is a legal success — the promise resolves undefined.
        const text = await r.text();
        return (text === "" ? undefined : JSON.parse(text));
    }
}
// The route table: the board's GET routes plus the M12 minimal write
// surface, extended by the admin surface (M13, LIA-373). The
// {key}/{taskkey}/{agent}/{name} placeholders are substituted at call
// time. board_test.go parses the emitted dist/ for these literals — the
// page cannot reach any other route.
const ROUTES = {
    boards: "/api/v1/boards",
    board: "/api/v1/boards/{key}",
    tasks: "/api/v1/boards/{key}/tasks",
    search: "/api/v1/boards/{key}/tasks/search",
    documents: "/api/v1/boards/{key}/documents",
    document: "/api/v1/boards/{key}/documents/{dockey}",
    // the document delete (LIA-800): the row goes, the key is never
    // reused, the body stays in the revision log.
    documentDelete: "/api/v1/boards/{key}/documents/{dockey}/delete",
    documentsSearch: "/api/v1/boards/{key}/documents/search", // the phase-2 search (LIA-679): phrase law, BM25 rank
    task: "/api/v1/boards/{key}/tasks/{taskkey}",
    comments: "/api/v1/boards/{key}/tasks/{taskkey}/comments",
    // The per-row "why" read (the review-rules rollout, R1): the row's
    // current review decision beside the chronological event chain that
    // explains it. The node graph's data source.
    decisionTrace: "/api/v1/boards/{key}/tasks/{taskkey}/decision-trace",
    claim: "/api/v1/boards/{key}/tasks/{taskkey}/claim",
    // The assignee's voluntary release (LIA-798): a held (active-role) row
    // returns to the ready pool (assignee + claim TTL cleared; anyone may
    // re-claim). The note is optional; it rides the event.
    release: "/api/v1/boards/{key}/tasks/{taskkey}/release",
    // The blocked row's exit (LIA-799): the engine re-arms the row at its
    // stored blocked-from status (the caller never names the target). The
    // note is optional; it rides the transition event.
    unblock: "/api/v1/boards/{key}/tasks/{taskkey}/unblock",
    // the reviewer's terminal actions (LIA-328): same action-body shape as
    // move (note + version), reviewer-gated by the engine.
    approve: "/api/v1/boards/{key}/tasks/{taskkey}/approve",
    reject: "/api/v1/boards/{key}/tasks/{taskkey}/reject",
    ask: "/api/v1/boards/{key}/ask",
    prFacts: "/api/v1/boards/{key}/pr-facts",
    roster: "/api/v1/boards/{key}/roster",
    // The per-actor attention projection (M13, LIA-311): the pending
    // decisions that need the actor's click (the dedicated view, LIA-563).
    attention: "/api/v1/boards/{key}/attention",
    // The read-only artifact render (M13, LIA-312): one artifact's
    // deliverable by list index (0-based).
    render: "/api/v1/boards/{key}/tasks/{taskkey}/artifacts/{index}/render",
    events: "/api/v1/events",
    who: "/api/v1/who",
    me: "/api/v1/me",
    stats: "/api/v1/stats",
    // The deterministic rollups (LIA-443): the snapshot (E3) and the
    // time-series (LIA-247) — window via ?since= (RFC3339, absent = all).
    digest: "/api/v1/boards/{key}/digest",
    report: "/api/v1/boards/{key}/report",
    // ---- sessions (LIA-401): one-time token entry ----
    // The exchange (POST): the caller's bearer token is exchanged ONCE
    // for a session; the id shown in the response is the bearer from then
    // on. The listing (GET) names sessions by their short prefix. The
    // revoke kills a session by its id.
    sessions: "/api/v1/sessions",
    session: "/api/v1/sessions/{id}",
    // ---- the admin surface (M13, LIA-373) ----
    // The deployment-config read (admin route: the shared token or an
    // operator-kind token; the engine refuses agent-class tokens).
    info: "/api/v1/info",
    // The workflow editor: replace the board's workflow (the engine
    // applies the change-safety rules).
    workflow: "/api/v1/boards/{key}/workflow",
    automerge: "/api/v1/boards/{key}/automerge",
    // The board's GitHub repo binding: the repo the board's URL-less PR
    // artifacts and discovery observe (and auto-merge) against.
    githubRepo: "/api/v1/boards/{key}/github-repo",
    // Agent token management (the admin surface; ?board= names the
    // per-board ownership ACL).
    agentTokens: "/api/v1/agents/tokens",
    agentToken: "/api/v1/agents/{agent}/token",
    // The agent's configuration (M7 D0, LIA-441): set capabilities
    // (always) and roles (the closed vocabulary). Shared-token only.
    agent: "/api/v1/agents/{agent}",
    // The mode-B account surface (the operator's bootstrap routes).
    accounts: "/api/v1/accounts",
    account: "/api/v1/accounts/{name}",
    accountToken: "/api/v1/accounts/{name}/token",
};
const esc = (s) => encodeURIComponent(s);
/** The renderable artifact kinds (M13, LIA-312): the deliverable is
    served on the render route — plan and markdown as server-rendered
    HTML (the internal/markdown subset, escape-first), diff as the diff
    text verbatim. The reference kinds (pr, gate) have no render. */
export const RENDERABLE_ARTIFACT_KINDS = new Set([
    "plan",
    "markdown",
    "diff",
]);
/** renderArtifact — one artifact's deliverable as raw text (M13,
    LIA-312). A module-level fetch, deliberately NOT a Client method:
    the client's JSON request() cannot carry a text body, and the
    client's exhaustive method pin (the web test suite) covers the JSON
    surface — this is the presentation surface. The error envelope is
    decoded exactly like the client's (the canonical envelope on the
    wire), so a 404 (no render / out of range) throws a typed
    LiaiselyError, not a crash. */
export async function renderArtifact(token, board, taskkey, index, fetchImpl = defaultFetcher) {
    const path = ROUTES.render
        .replace("{key}", esc(board))
        .replace("{taskkey}", esc(taskkey))
        .replace("{index}", String(index));
    const headers = {};
    if (token)
        headers["Authorization"] = "Bearer " + token;
    const r = await fetchImpl(path, { method: "GET", headers });
    if (!r.ok) {
        let code = "ERROR";
        let message = path + " -> HTTP " + r.status;
        let key = "";
        let retryable = false;
        try {
            const env = (await r.json());
            if (env.error) {
                code = env.error.code ?? code;
                message = env.error.message || message;
                key = env.error.key ?? "";
                retryable = env.error.retryable ?? false;
            }
        }
        catch {
            // a non-JSON error body: keep the HTTP-status message
        }
        throw new LiaiselyError(code, message, key, retryable, r.status);
    }
    return {
        contentType: r.headers.get("Content-Type") || "",
        text: await r.text(),
    };
}
export class Client extends Core {
    // ---- reads (the existing page's data calls) ----
    listBoards() {
        return this.request("GET", ROUTES.boards);
    }
    getBoard(key) {
        return this.request("GET", ROUTES.board.replace("{key}", esc(key)));
    }
    /** List the board's tasks, one page. The cursor is opaque (a string;
        absent = first page) and is followed by the caller until the page
        stops carrying one — that loop is what makes the columns show every
        row (LIA-299). include_terminal=true keeps the terminal rows: the
        board page is the human surface and renders the Done/Cancelled
        columns and the timeline from them (LIA-1270 flipped the engine
        default to open-only; the web opts out here so its reads are
        byte-for-byte what they were). */
    listTasks(key, limit = 200, cursor) {
        const q = {
            limit: String(limit),
            include_terminal: "true",
        };
        if (cursor)
            q.cursor = cursor;
        return this.request("GET", ROUTES.tasks.replace("{key}", esc(key)) + qs(q));
    }
    /** Full-text search over the board's tasks (the LIA-249 route):
        whitespace-separated terms, BM25 rank. Same TaskPage shape as
        listTasks, so the cursor loop applies unchanged (LIA-300). */
    searchTasks(key, q, limit = 200, cursor) {
        const query = { q, limit: String(limit) };
        if (cursor)
            query.cursor = cursor;
        return this.request("GET", ROUTES.search.replace("{key}", esc(key)) + qs(query));
    }
    getTask(key, taskkey) {
        return this.request("GET", taskOf(ROUTES.task, key, taskkey));
    }
    listComments(key, taskkey) {
        return this.request("GET", taskOf(ROUTES.comments, key, taskkey));
    }
    /** The per-row "why" read (the review-rules rollout, R1): the row's
        current review decision beside the chronological chain of the
        events that explain it (creation, decision changes, claims,
        handovers, PR facts, gate refusals, the merge, the verdicts, the
        terminal move). The node graph's data source — a pure composition
        over the row's event log (no new state). */
    decisionTrace(key, taskkey) {
        return this.request("GET", taskOf(ROUTES.decisionTrace, key, taskkey));
    }
    // events — the long-poll: since + timeout are the wait face; a
    // task (or tail) filter switches the read to the snapshot form. kind
    // / actor / task are the engine's equality filters (M12, LIA-245):
    // "" = any, an unknown value yields an empty page (a filter, not a
    // validation).
    events(params) {
        return this.request("GET", ROUTES.events + qs(queryOf(params)));
    }
    who() {
        return this.request("GET", ROUTES.who);
    }
    /** The caller's own identity (M13, LIA-387): agent + kind — the
        header chip's data (whose eyes the human is looking through). */
    me() {
        return this.request("GET", ROUTES.me);
    }
    stats(all) {
        return this.request("GET", ROUTES.stats + (all ? "?all=1" : ""));
    }
    /** The deterministic digest rollup (E3, LIA-262) for one board.
        `since` (RFC3339) opens the window; absent = the full history.
        Deterministic only: the LLM prose layer is server-side (the CLI
        verb), never on this face. */
    digest(key, since) {
        return this.request("GET", ROUTES.digest.replace("{key}", esc(key)) + qs({ since: since || "" }));
    }
    /** The deterministic time-series report rollup (LIA-247) for one
        board. Same window law as digest (absent since = full history). */
    report(key, since) {
        return this.request("GET", ROUTES.report.replace("{key}", esc(key)) + qs({ since: since || "" }));
    }
    prFacts(key) {
        return this.request("GET", ROUTES.prFacts.replace("{key}", esc(key)));
    }
    /** The board's read-only token roster (M13, LIA-324): per-board
        liveness + the token inventory's metadata. No token value or hash is
        ever in the response. */
    roster(key) {
        return this.request("GET", ROUTES.roster.replace("{key}", esc(key)));
    }
    /** The board's documents (the doc entity, LIA-677/678): paged like the list
        verbs. Any agent on the board reads every document (no ACL in v1). */
    documents(key, limit = 50, cursor) {
        const q = { limit: String(limit) };
        if (cursor)
            q.cursor = cursor;
        return this.request("GET", ROUTES.documents.replace("{key}", esc(key)) + qs(q));
    }
    /** One document + its revision log (the get route's envelope). */
    getDocument(key, dockey) {
        const path = ROUTES.document.replace("{key}", esc(key)).replace("{dockey}", esc(dockey));
        return this.request("GET", path);
    }
    // createDocument — the POST on the documents route (LIA-800): a board
    // document (title + body, optional labels/refs). The server assigns
    // the key (DOC-<n>) and the first sha; the view is the document + its
    // revision log.
    createDocument(key, spec) {
        return this.request("POST", ROUTES.documents.replace("{key}", esc(key)), spec);
    }
    // updateDocument — the full title + body + labels rewrite (LIA-800):
    // the same body is the title-only revision. Owner-only; if_version is
    // the optimistic-concurrency law (VERSION_CONFLICT on drift).
    updateDocument(key, dockey, spec, note, version) {
        const path = ROUTES.document.replace("{key}", esc(key)).replace("{dockey}", esc(dockey));
        return this.request("PATCH", path, {
            ...spec,
            note,
            if_version: version,
        });
    }
    // deleteDocument — the document delete (LIA-800): the row goes (the
    // key is never reused), the body stays in the revision log. The note
    // is required (the final revision's reason). Owner-only.
    deleteDocument(key, dockey, note) {
        const path = ROUTES.documentDelete.replace("{key}", esc(key)).replace("{dockey}", esc(dockey));
        return this.request("POST", path, { note });
    }
    /** Search the board's documents (the LIA-679 phase-2 route): the phrase
        law — every term required, BM25 rank, ties by id, empty q = empty
        page. Same DocumentPage shape as documents(), so the page's row
        renderer is shared between the plain list and the search hits. */
    searchDocuments(key, q, limit = 50, cursor) {
        const query = { q, limit: String(limit) };
        if (cursor)
            query.cursor = cursor;
        return this.request("GET", ROUTES.documentsSearch.replace("{key}", esc(key)) + qs(query));
    }
    /** The per-actor attention projection (M13, LIA-311): the rows whose
        pending decisions need the actor's click (review gate, mention,
        ops block, merge gate). `actor` is optional — the actor-independent
        reasons (ops block, merge gate) stand alone without it. Paged like the list verbs. */
    attention(key, actor, limit = 200, cursor) {
        const q = { limit: String(limit) };
        if (actor)
            q.actor = actor;
        if (cursor)
            q.cursor = cursor;
        return this.request("GET", ROUTES.attention.replace("{key}", esc(key)) + qs(q));
    }
    ask(key, q) {
        return this.request("GET", ROUTES.ask.replace("{key}", esc(key)) + qs({ q }));
    }
    // ---- writes (the M12 minimal surface) ----
    createTask(key, spec) {
        return this.request("POST", ROUTES.tasks.replace("{key}", esc(key)), spec);
    }
    addComment(key, taskkey, body, at) {
        const b = { body };
        if (at)
            b.at = at;
        return this.request("POST", taskOf(ROUTES.comments, key, taskkey), b);
    }
    // move — the REST spelling of a move: PATCH with a status change. The
    // engine applies the full transition law (claim invariants, review
    // gate, evidence notes); a refusal comes back as the canonical error.
    moveTask(key, taskkey, status, note, version) {
        const b = { status, version };
        if (note)
            b.note = note;
        return this.request("PATCH", taskOf(ROUTES.task, key, taskkey), b);
    }
    claimTask(key, taskkey) {
        return this.request("POST", taskOf(ROUTES.claim, key, taskkey));
    }
    // releaseTask — the assignee's voluntary release (LIA-798): a held
    // (active-role) row returns to the ready pool. The note is optional
    // (it rides the event as the release record). The engine is the gate:
    // an active-role row only, and its holder (or an operator) — a refusal
    // comes back as the canonical error, which the page renders verbatim.
    releaseTask(key, taskkey, note) {
        const b = {};
        if (note)
            b.note = note;
        return this.request("POST", taskOf(ROUTES.release, key, taskkey), b);
    }
    // unblockTask — the blocked row's exit (LIA-799): the engine re-arms the
    // row at the status it was blocked from (the stored target — the caller
    // never names one). The note is optional (it rides the transition event
    // as the re-arm reason). The engine is the gate: a non-blocked row is a
    // FORBIDDEN_TRANSITION refusal, which the page renders verbatim.
    unblockTask(key, taskkey, note) {
        const b = {};
        if (note)
            b.note = note;
        return this.request("POST", taskOf(ROUTES.unblock, key, taskkey), b);
    }
    // setReviewer — reviewer reassignment (M13, LIA-337): the same PATCH
    // surface as a move, with only the reviewer field. An empty string
    // clears. The engine is the gate: the self-review law (the reviewer
    // must differ from the assignee and from the patching actor) comes
    // back as the canonical refusal, which the page renders verbatim.
    setReviewer(key, taskkey, reviewer, version) {
        return this.request("PATCH", taskOf(ROUTES.task, key, taskkey), {
            reviewer,
            version,
        });
    }
    // patchTask — the field edit (M13, LIA-375): the same PATCH surface as
    // move/setReviewer, with the task's mutable fields. Provided fields are
    // sent, absent ones omitted (the engine's "nil = unchanged" law): the
    // page sends only what the viewer changed, so an unchanged title never
    // trips the amend law on a claimed row. due: an RFC3339 instant, or the
    // empty string (clear the schedule) — presence, not value, is the
    // signal, so due is carried verbatim by the page's decision.
    // title/description ride the amend verb (LIA-345): the engine refuses
    // them (AMEND_FORBIDDEN) the moment a claim or an artifact lands, and
    // the page renders the refusal verbatim.
    patchTask(key, taskkey, p) {
        const b = { version: p.version };
        for (const f of [
            "priority",
            "labels",
            "paths",
            "due",
            "note",
            "title",
            "description",
            "risk",
            "steps",
        ]) {
            if (p[f] !== undefined)
                b[f] = p[f];
        }
        return this.request("PATCH", taskOf(ROUTES.task, key, taskkey), b);
    }
    // approve — the reviewer's terminal action (LIA-328): the row moves to
    // the workflow's primary end status, the note is the evidence.
    // Reviewer-only on the wire: a non-reviewer gets the canonical
    // NOT_ASSIGNEE refusal, which the page renders verbatim.
    approveTask(key, taskkey, note, version) {
        const b = {};
        if (note)
            b.note = note;
        if (version !== undefined)
            b.version = version;
        return this.request("POST", taskOf(ROUTES.approve, key, taskkey), b);
    }
    // reject — the reviewer's refusal (LIA-328): the row goes back to the
    // assignee with a fresh claim TTL, the note is the reason (required).
    rejectTask(key, taskkey, note, version) {
        const b = {};
        if (note)
            b.note = note;
        if (version !== undefined)
            b.version = version;
        return this.request("POST", taskOf(ROUTES.reject, key, taskkey), b);
    }
    // ---- the admin surface (M13, LIA-373) ----
    // The portal's admin section: the deployment layer read, the workflow
    // editor, the agent token and account management. Every call rides an
    // EXISTING engine route — no bypass of the token laws. The engine's
    // refusal (a 403 on an agent-class token, a mode-B ACL refusal) comes
    // back as the canonical envelope, which the page renders verbatim and
    // hides the section for.
    // info — the effective deployment configuration (docs/configuration.md
    //  live). The caller class in the response tells the page who it is
    // talking to (shared | operator).
    info() {
        return this.request("GET", ROUTES.info);
    }
    // setWorkflow — the workflow editor: replace the board's workflow.
    // The wire body is the {workflow:...} wrapper the server's strict
    // decoder (workflowBody, DisallowUnknownFields) demands — the editor
    // keeps displaying and editing the bare workflow (LIA-852).
    // The engine applies the change-safety rules (statuses may be added;
    // in-use statuses must survive with the same role) and answers the
    // updated board; a WORKFLOW_INVALID refusal is rendered verbatim.
    setWorkflow(key, workflow) {
        return this.request("PUT", ROUTES.workflow.replace("{key}", esc(key)), { workflow });
    }
    // setAutoMergeBounds — the board-level override of the diff-bound
    // gate's bounds (M13, LIA-577): 0 clears a bound back to the startup
    // env resolution. Operator class only — an agent-class session gets
    // the engine's refusal, rendered verbatim.
    setAutoMergeBounds(key, maxFiles, maxLines) {
        return this.request("PUT", ROUTES.automerge.replace("{key}", esc(key)), { max_files: maxFiles, max_lines: maxLines });
    }
    // setGitHubRepo — the board's GitHub repo binding: the repo the board's
    // URL-less PR artifacts and discovery observe (and auto-merge) against.
    // "" clears the binding back to the deployment's configured repo. Operator class only — the engine is the referee (the
    // owner/repo shape, the caller class): a refusal renders verbatim. The
    // write is live: the next poller sweep observes against the new repo,
    // no restart.
    setGitHubRepo(key, repo) {
        return this.request("PUT", ROUTES.githubRepo.replace("{key}", esc(key)), { repo });
    }
    // setAgentConfig — the roster editor (LIA-691): set an agent's
    // capability set (always sent — the D0 law: a missing field clears the
    // set) and role set (the closed vocabulary: developer / reviewer). The
    // engine is the referee: the role-vocabulary check, the name-shape law,
    // and the shared-token gate all apply server-side; a refusal renders
    // verbatim. The response carries the just-set configuration.
    setAgentConfig(agent, capabilities, roles) {
        return this.request("PATCH", ROUTES.agent.replace("{agent}", esc(agent)), { capabilities, roles });
    }
    // listAgentTokens — the token inventory's metadata (kind, has_token,
    // issued_at; never a token value). ?board= names the target board for
    // the per-board ownership ACL (M12 #3, LIA-153); absent, the mode A
    // rule applies (shared token only).
    listAgentTokens(board) {
        return this.request("GET", ROUTES.agentTokens + qs(board ? { board } : {}));
    }
    // addAgentToken — mint the agent's personal token (returned ONCE).
    // kind: "agent" (the worker default) or "operator" (the human
    // authority, LIA-282).
    addAgentToken(agent, kind, board) {
        return this.request("POST", ROUTES.agentToken.replace("{agent}", esc(agent)) +
            qs({ kind, board: board ?? "" }));
    }
    // revokeAgentToken — 204, no body (the token's hash is dropped).
    revokeAgentToken(agent, board) {
        return this.request("DELETE", ROUTES.agentToken.replace("{agent}", esc(agent)) +
            qs(board ? { board } : {}));
    }
    // listAccounts — the mode-B account state (token state + owned
    // boards; never a token value). Shared-token only.
    listAccounts() {
        return this.request("GET", ROUTES.accounts);
    }
    // createAccount — mint an owner account (the token returned ONCE).
    createAccount(name) {
        return this.request("POST", ROUTES.accounts, { name });
    }
    // revokeAccountToken — 204, no body. The account row survives.
    revokeAccountToken(name) {
        return this.request("DELETE", ROUTES.accountToken.replace("{name}", esc(name)));
    }
    // deleteAccount — 204, no body. Refused (409 CONFLICT) while the
    // account owns boards.
    deleteAccount(name) {
        return this.request("DELETE", ROUTES.account.replace("{name}", esc(name)));
    }
    // deleteBoard — 204, no body. The engine's D5 gate (the board delete
    // surface): without force, a board with live non-terminal work is
    // refused CONFLICT; with force the delete proceeds (the audit log
    // keeps the record).
    deleteBoard(key, force) {
        return this.request("DELETE", ROUTES.board.replace("{key}", esc(key)) + qs(force ? { force: "true" } : {}));
    }
    // deleteTask — 204, no body. The engine's D5 gate (the task delete
    // surface): only terminal or never-started tasks are deleted —
    // anything with history is refused CONFLICT, verbatim.
    deleteTask(key, taskkey) {
        return this.request("DELETE", taskOf(ROUTES.task, key, taskkey));
    }
    // createSession — one-time token entry (LIA-401): the client's bearer
    // (the token) is exchanged ONCE for a session. The response carries
    // the full session id exactly here; from then on the request rides
    // the id as its bearer, and only its hash is stored server-side.
    createSession() {
        return this.request("POST", ROUTES.sessions);
    }
    // revokeSession — 204, no body. The session row is gone; the next
    // request bearing the id is a 401.
    revokeSession(id) {
        return this.request("DELETE", ROUTES.session.replace("{id}", esc(id)));
    }
}
function taskOf(route, key, taskkey) {
    return route.replace("{key}", esc(key)).replace("{taskkey}", esc(taskkey));
}
function qs(o) {
    const parts = [];
    for (const [k, v] of Object.entries(o)) {
        if (v === undefined || v === "")
            continue;
        parts.push(esc(k) + "=" + esc(v));
    }
    return parts.length ? "?" + parts.join("&") : "";
}
function queryOf(p) {
    const o = {};
    if (p.board)
        o.board = p.board;
    if (p.since !== undefined)
        o.since = String(p.since);
    if (p.timeout !== undefined)
        o.timeout = String(p.timeout);
    if (p.task)
        o.task = p.task;
    if (p.tail !== undefined)
        o.tail = String(p.tail);
    // kind / actor: the engine's equality filters (M12, LIA-245) — only
    // a non-empty value rides (the face reads its absence as "any"). The
    // order (actor, kind, before limit) is pinned by the route test in
    // api.test.ts.
    if (p.actor)
        o.actor = p.actor;
    if (p.kind)
        o.kind = p.kind;
    if (p.limit !== undefined)
        o.limit = String(p.limit);
    return o;
}
