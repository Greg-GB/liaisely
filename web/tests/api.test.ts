/**
 * Unit tests for the TS client over the contracted REST (M12, LIA-154):
 * the single request path (auth header, error envelope, the auth-failure
 * tag), the exact route/verb of every method (the write-surface pin: the
 * M12 minimal surface is create / comment / move / claim, extended by
 * the reviewer's terminal actions approve / reject (LIA-328) — nothing
 * else may carry a non-GET verb), and the query encoding. The fake fetcher
 * runs the SAME code the browser runs (dist/), against a recorded call
 * list instead of the network.
 *
 * The runtime imports point at the EMITTED dist/ — the exact bytes the
 * binary serves (npm run build first; CI builds and drift-checks the
 * same artifact): the tests pin the shipped client, not a source copy.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { Client, LiaiselyError, renderArtifact } from "../dist/api.js";

interface Call {
  method: string;
  url: string;
  headers: Record<string, string>;
  body?: unknown;
}

// A canned Response: the client reads only ok / status / json(); the
// module-level render fetch (M13, LIA-312) additionally reads text() and
// the Content-Type header.
function res(status: number, body?: unknown) {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => body,
    text: async () =>
      typeof body === "string" ? body : body === undefined ? "" : JSON.stringify(body),
    headers: {
      get: (_k: string) => "text/plain; charset=utf-8",
    },
  } as unknown as Response;
}

// The emitted dist/ carries no types, so tsc infers the Client's fetcher
// param from its default (the platform fetch) — the fake is typed to the
// same platform shape and only ever receives the string paths the client
// sends.
type PlatformFetch = typeof globalThis.fetch;

function fake(
  responder: (call: Call) => { status: number; body?: unknown },
): { fetch: PlatformFetch; calls: Call[] } {
  const calls: Call[] = [];
  const fetch: PlatformFetch = async (input, init) => {
    const call: Call = {
      method: init?.method || "GET",
      url: typeof input === "string" ? input : input.toString(),
      headers: ((init?.headers as Record<string, string>) || {}) as Record<string, string>,
    };
    if (init?.body !== undefined) call.body = JSON.parse(init.body as string);
    calls.push(call);
    const r = responder(call);
    return res(r.status, r.body);
  };
  return { fetch, calls };
}

const ok = () => ({ status: 200, body: {} });
const TOKEN = "test-token";

test("request: the auth header is the only option beyond method + body", () => {
  const { fetch, calls } = fake(ok);
  const c = new Client(TOKEN, fetch);
  return c.listBoards().then(() => {
    assert.equal(calls.length, 1);
    assert.equal(calls[0].method, "GET");
    assert.equal(calls[0].url, "/api/v1/boards");
    assert.deepEqual(calls[0].headers, {
      Authorization: "Bearer " + TOKEN,
    });
    assert.equal(calls[0].body, undefined);
  });
});

test("request: no token -> no Authorization header", () => {
  const { fetch, calls } = fake(ok);
  const c = new Client("", fetch);
  return c.who().then(() => {
    assert.deepEqual(calls[0].headers, {});
  });
});

test("create: the request carries the filled fields, no more (M13, LIA-377)", () => {
  const { fetch, calls } = fake(ok);
  const c = new Client(TOKEN, fetch);
  return c
    .createTask("b", {
      title: "file the row",
      description: "context",
      priority: 3,
      status: "ready",
      labels: ["ui", "admin"],
      due: "2026-11-16T00:00:00Z",
      parent: "LIA-9",
      blocked_by: ["LIA-1"],
    })
    .then(() => {
      assert.equal(calls.length, 1);
      assert.equal(
        calls[0].method + " " + calls[0].url,
        "POST /api/v1/boards/b/tasks",
      );
      assert.deepEqual(calls[0].body, {
        title: "file the row",
        description: "context",
        priority: 3,
        status: "ready",
        labels: ["ui", "admin"],
        due: "2026-11-16T00:00:00Z",
        parent: "LIA-9",
        blocked_by: ["LIA-1"],
      });
    });
});

test("create: a bare spec sends no optional fields at all (M13, LIA-377)", () => {
  const { fetch, calls } = fake(ok);
  const c = new Client(TOKEN, fetch);
  return c.createTask("b", { title: "bare", priority: 2 }).then(() => {
    assert.deepEqual(calls[0].body, { title: "bare", priority: 2 });
  });
});

test("setWorkflow: the body is the workflow wrapper the server's strict decoder demands (LIA-852)", () => {
  const { fetch, calls } = fake(ok);
  const c = new Client(TOKEN, fetch);
  const wf = { statuses: [{ key: "ready", role: "ready" }] };
  return c.setWorkflow("b", wf).then(() => {
    assert.equal(calls.length, 1);
    assert.equal(calls[0].method, "PUT");
    assert.equal(calls[0].url, "/api/v1/boards/b/workflow");
    assert.deepEqual(calls[0].body, { workflow: wf });
  });
});

test("error: the canonical envelope is typed (code, key, retryable)", () => {
  const { fetch } = fake(() => ({
    status: 409,
    body:
      {
        error: {
          code: "VERSION_CONFLICT",
          message: "task changed (version 3, got 2); re-read and retry",
          key: "LIA-9",
          retryable: false,
        },
      },
  }));
  const c = new Client(TOKEN, fetch);
  return c
    .moveTask("b", "LIA-9", "done", "note", 2)
    .then(
      () => assert.fail("should have refused"),
      (e: unknown) => {
        assert.ok(e instanceof LiaiselyError);
        assert.equal(e.code, "VERSION_CONFLICT");
        assert.equal(e.key, "LIA-9");
        assert.equal(e.retryable, false);
        assert.equal(e.status, 409);
        assert.equal(e.auth, false);
        assert.match(e.message, /task changed/);
      },
    );
});

test("error: 401/403 carry the auth tag (the token-rejected class)", async () => {
  const mk = (status: number, want: boolean) => {
    const { fetch } = fake(() => ({
      status,
      body: { error: { code: "AUTH_REQUIRED", message: "token required", retryable: false } },
    }));
    const c = new Client(TOKEN, fetch);
    return c
      .stats()
      .then(
        () => assert.fail("should have refused"),
        (e: unknown) => {
          assert.ok(e instanceof LiaiselyError);
          assert.equal(e.auth, want, "status " + status);
        },
      );
  };
  await Promise.all([mk(401, true), mk(403, true), mk(409, false)]);
});

test("error: a non-JSON error body falls back to the HTTP status", () => {
  // res() with an undefined body: json() rejects -> the fallback path.
  const { fetch } = fake(() => ({ status: 500 }));
  const c = new Client(TOKEN, fetch);
  return c
    .stats()
    .then(
      () => assert.fail("should have refused"),
      (e: unknown) => {
        assert.ok(e instanceof LiaiselyError);
        assert.equal(e.code, "ERROR");
        assert.match(e.message, /\/api\/v1\/stats -> HTTP 500/);
      },
    );
});

test("reads: the exact route of every read method", async () => {
  const { fetch, calls } = fake(ok);
  const c = new Client(TOKEN, fetch);
  await c.listBoards();
  await c.getBoard("board key");
  await c.listTasks("b", 50);
  await c.getTask("b", "LIA 7");
  await c.listComments("b", "LIA 7");
  await c.events({ board: "b", since: 42, timeout: 25 });
  await c.events({ board: "b", task: "LIA 7", tail: 30 });
  // The equality filters ride too (M12 LIA-245): a dropped param here is
  // a silently-unfiltered read (the LIA-448 queryOf drop).
  await c.events({ board: "b", actor: "go", kind: "claimed", limit: 10 });
  await c.who();
  await c.stats();
  await c.prFacts("b");
  await c.attention("b", "go"); // the attention view's read (LIA-563): actor-scoped
  await c.attention("b"); // the actor-independent reasons (ops block, merge gate) stand alone
  await c.ask("b", "what is hermes blocked on");
  const got = calls.map((x) => x.method + " " + x.url);
  assert.deepEqual(got, [
    "GET /api/v1/boards",
    "GET /api/v1/boards/board%20key",
    "GET /api/v1/boards/b/tasks?limit=50&include_terminal=true",
    "GET /api/v1/boards/b/tasks/LIA%207",
    "GET /api/v1/boards/b/tasks/LIA%207/comments",
    "GET /api/v1/events?board=b&since=42&timeout=25",
    "GET /api/v1/events?board=b&task=LIA%207&tail=30",
    "GET /api/v1/events?board=b&actor=go&kind=claimed&limit=10",
    "GET /api/v1/who",
    "GET /api/v1/stats",
    "GET /api/v1/boards/b/pr-facts",
    "GET /api/v1/boards/b/attention?limit=200&actor=go",
    "GET /api/v1/boards/b/attention?limit=200",
    "GET /api/v1/boards/b/ask?q=what%20is%20hermes%20blocked%20on",
  ]);
  // every read is a plain GET: no body, no content-type
  for (const x of calls) assert.equal(x.body, undefined);
});

test("writes: the M12 minimal surface, pinned verb by verb", async () => {
  const { fetch, calls } = fake(() => ({ status: 201, body: {} }));
  const c = new Client(TOKEN, fetch);
  await c.createTask("b", {
    title: "do the thing",
    description: "ctx",
    priority: 1,
    status: "ready",
  });
  await c.addComment("b", "LIA 7", "hello there", "hermes");
  await c.addComment("b", "LIA 7", "no mention");
  await c.moveTask("b", "LIA 7", "done", "evidence note", 3);
  await c.moveTask("b", "LIA 7", "blocked", "", 4);
  await c.claimTask("b", "LIA 7");
  await c.approveTask("b", "LIA 7", "looks right", 5);
  await c.rejectTask("b", "LIA 7", "needs work", 6);
  await c.setReviewer("b", "LIA 7", "hermes", 7);
  const got = calls.map((x) => x.method + " " + x.url);
  assert.deepEqual(got, [
    "POST /api/v1/boards/b/tasks",
    "POST /api/v1/boards/b/tasks/LIA%207/comments",
    "POST /api/v1/boards/b/tasks/LIA%207/comments",
    "PATCH /api/v1/boards/b/tasks/LIA%207",
    "PATCH /api/v1/boards/b/tasks/LIA%207",
    "POST /api/v1/boards/b/tasks/LIA%207/claim",
    "POST /api/v1/boards/b/tasks/LIA%207/approve",
    "POST /api/v1/boards/b/tasks/LIA%207/reject",
    "PATCH /api/v1/boards/b/tasks/LIA%207",
  ]);
  // the create body is the spec (no extra fields)
  assert.deepEqual(calls[0].body, {
    title: "do the thing",
    description: "ctx",
    priority: 1,
    status: "ready",
  });
  // the comment body carries the mention when given, omits it when not
  assert.deepEqual(calls[1].body, { body: "hello there", at: "hermes" });
  assert.deepEqual(calls[2].body, { body: "no mention" });
  // the move body: status + version always, the note only when non-empty
  assert.deepEqual(calls[3].body, { status: "done", note: "evidence note", version: 3 });
  assert.deepEqual(calls[4].body, { status: "blocked", version: 4 });
  // claim carries no body
  assert.equal(calls[5].body, undefined);
  // approve/reject: the action body (note + version), note omitted when empty
  assert.deepEqual(calls[6].body, { note: "looks right", version: 5 });
  assert.deepEqual(calls[7].body, { note: "needs work", version: 6 });
  // setReviewer: exactly reviewer + version (an empty reviewer is the
  // clear — the field is present, not omitted)
  assert.deepEqual(calls[8].body, { reviewer: "hermes", version: 7 });
  await c.setReviewer("b", "LIA 7", "", 8);
  assert.deepEqual(calls[9].body, { reviewer: "", version: 8 });
  // every write body that exists is JSON
  for (const x of calls)
    if (x.body !== undefined)
      assert.equal(x.headers["Content-Type"], "application/json");
});

test("writes: patchTask sends only the changed fields (nil = unchanged law)", async () => {
  const { fetch, calls } = fake(() => ({ status: 200, body: {} }));
  const c = new Client(TOKEN, fetch);
  // everything provided: the full field set
  await c.patchTask("b", "LIA 7", {
    version: 5,
    priority: 4,
    labels: ["ui", "docs"],
    paths: ["web/**"],
    due: "2026-12-01T00:00:00Z",
    title: "the new title",
    description: "the new description",
  });
  // nothing provided but the version: an empty patch is not a write —
  // the page guards it, and the wire shape must be version-only if it
  // ever rides (the engine refuses a no-op patch as BAD_REQUEST)
  await c.patchTask("b", "LIA 7", { version: 6 });
  // the clear: due present with the empty string is the schedule clear
  // (presence, not value, is the signal)
  await c.patchTask("b", "LIA 7", { version: 7, due: "" });
  assert.equal(calls.length, 3);
  for (const x of calls)
    assert.equal(x.method + " " + x.url, "PATCH /api/v1/boards/b/tasks/LIA%207");
  assert.deepEqual(calls[0].body, {
    version: 5,
    priority: 4,
    labels: ["ui", "docs"],
    paths: ["web/**"],
    due: "2026-12-01T00:00:00Z",
    title: "the new title",
    description: "the new description",
  });
  assert.deepEqual(calls[1].body, { version: 6 });
  assert.deepEqual(calls[2].body, { version: 7, due: "" });
});

test("the write surface is exactly create/comment/move/claim/approve/reject + the admin surface (M13, LIA-373)", () => {
  // The method table of the client itself: a future edit that adds a
  // write verb (delete, PUT, a second POST target) shows up here before
  // it ships. Every method is exercised through the fake fetcher.
  const { fetch, calls } = fake(ok);
  const c = new Client(TOKEN, fetch);
  const spec: Array<[string, (c: Client) => Promise<unknown>]> = [
    ["GET /api/v1/boards", (c) => c.listBoards()],
    ["GET /api/v1/boards/b", (c) => c.getBoard("b")],
    ["GET /api/v1/boards/b/tasks?limit=200&include_terminal=true", (c) => c.listTasks("b", 200)],
    ["GET /api/v1/boards/b/tasks/search?q=q&limit=200", (c) => c.searchTasks("b", "q")],
    ["GET /api/v1/boards/b/documents/search?q=q&limit=50", (c) => c.searchDocuments("b", "q")], // the doc search box (LIA-694)
    ["POST /api/v1/boards/b/documents", (c) => c.createDocument("b", { title: "t", body: "b" })],
    ["PATCH /api/v1/boards/b/documents/d1", (c) => c.updateDocument("b", "d1", { title: "t", body: "b" }, "n", 1)],
    ["POST /api/v1/boards/b/documents/d1/delete", (c) => c.deleteDocument("b", "d1", "n")],
    ["GET /api/v1/boards/b/tasks/k", (c) => c.getTask("b", "k")],
    ["GET /api/v1/boards/b/tasks/k/comments", (c) => c.listComments("b", "k")],
    ["GET /api/v1/boards/b/tasks/k/decision-trace", (c) => c.decisionTrace("b", "k")],
    ["GET /api/v1/events?board=b&since=0&timeout=25", (c) => c.events({ board: "b", since: 0, timeout: 25 })],
    ["GET /api/v1/who", (c) => c.who()],
    ["GET /api/v1/me", (c) => c.me()],
    ["GET /api/v1/stats", (c) => c.stats()],
    // The deterministic rollups (LIA-443): the snapshot + time-series
    // reads (absent since = full history, so no query string).
    ["GET /api/v1/boards/b/digest", (c) => c.digest("b")],
    ["GET /api/v1/boards/b/report", (c) => c.report("b")],
    ["GET /api/v1/boards/b/pr-facts", (c) => c.prFacts("b")],
    // The attention view's read (LIA-563): the per-actor pending-decision
    // window (M13, LIA-311) — GET only, the actor is a query param.
    ["GET /api/v1/boards/b/attention?limit=200&actor=go", (c) => c.attention("b", "go")],
    ["GET /api/v1/boards/b/attention?limit=200", (c) => c.attention("b")],
    // The read-only artifact render (M13, LIA-312): module-level fetch,
    // exercised through the same fake (the pin is the route/verb).
    ["GET /api/v1/boards/b/tasks/k/artifacts/0/render", () => renderArtifact(TOKEN, "b", "k", 0, fetch)],
    ["GET /api/v1/boards/b/ask?q=q", (c) => c.ask("b", "q")],
    ["POST /api/v1/boards/b/tasks", (c) => c.createTask("b", { title: "t" })],
    ["POST /api/v1/boards/b/tasks/k/comments", (c) => c.addComment("b", "k", "b")],
    ["PATCH /api/v1/boards/b/tasks/k", (c) => c.moveTask("b", "k", "s", "", 1)],
    ["PATCH /api/v1/boards/b/tasks/k", (c) => c.setReviewer("b", "k", "x", 1)],
    ["PATCH /api/v1/boards/b/tasks/k", (c) => c.patchTask("b", "k", { version: 1, priority: 4 })],
    ["POST /api/v1/boards/b/tasks/k/claim", (c) => c.claimTask("b", "k")],
    ["POST /api/v1/boards/b/tasks/k/release", (c) => c.releaseTask("b", "k")],
    ["POST /api/v1/boards/b/tasks/k/unblock", (c) => c.unblockTask("b", "k")],
    ["POST /api/v1/boards/b/tasks/k/approve", (c) => c.approveTask("b", "k", "n", 1)],
    ["POST /api/v1/boards/b/tasks/k/reject", (c) => c.rejectTask("b", "k", "n", 1)],
    // The admin surface (M13, LIA-373): the deployment read, the workflow
    // editor (PUT), the agent token inventory (mint POST / revoke DELETE),
    // and the mode-B account surface (create POST / revoke / delete).
    ["GET /api/v1/info", (c) => c.info()],
    ["PUT /api/v1/boards/b/workflow", (c) => c.setWorkflow("b", { statuses: [] })],
    // The board-level auto-merge bounds (M13, LIA-577): the live
    // override write (operator class only).
    ["PUT /api/v1/boards/b/automerge", (c) => c.setAutoMergeBounds("b", 12, 500)],
    // The board's GitHub repo binding: the operator-class setter (""
    // clears back to the server's configured repo).
    ["PUT /api/v1/boards/b/github-repo", (c) => c.setGitHubRepo("b", "acme/widgets")],
    ["GET /api/v1/agents/tokens?board=b", (c) => c.listAgentTokens("b")],
    ["POST /api/v1/agents/a/token?kind=agent&board=b", (c) => c.addAgentToken("a", "agent", "b")],
    ["DELETE /api/v1/agents/a/token?board=b", (c) => c.revokeAgentToken("a", "b")],
    // The agent's configuration (M7 D0, LIA-441 / LIA-691): the roster
    // editor's PATCH (capabilities always sent, roles the closed
    // vocabulary). The engine is the referee; the pin is the route/verb.
    ["PATCH /api/v1/agents/a", (c) => c.setAgentConfig("a", ["coding"], ["reviewer"])],
    ["GET /api/v1/accounts", (c) => c.listAccounts()],
    ["POST /api/v1/accounts", (c) => c.createAccount("a")],
    ["DELETE /api/v1/accounts/a/token", (c) => c.revokeAccountToken("a")],
    ["DELETE /api/v1/accounts/a", (c) => c.deleteAccount("a")],
    // The admin ops (M13, LIA-392): the board delete (with and without
    // the explicit force flag) and the task delete — the engine's D5
    // gates are the referee.
    ["DELETE /api/v1/boards/b?force=true", (c) => c.deleteBoard("b", true)],
    ["DELETE /api/v1/boards/b", (c) => c.deleteBoard("b", false)],
    ["DELETE /api/v1/boards/b/tasks/k", (c) => c.deleteTask("b", "k")],
    // Sessions (LIA-401): one-time token entry — the exchange POSTs the
    // caller's bearer for a session; the revoke DELETEs it by id.
    ["POST /api/v1/sessions", (c) => c.createSession()],
    ["DELETE /api/v1/sessions/sess_abcd", (c) => c.revokeSession("sess_abcd")],
  ];
  return Promise.all(spec.map(([want, run]) => run(c))).then(() => {
    assert.equal(calls.length, spec.length, "a method is missing from the table");
    for (let i = 0; i < spec.length; i++) {
      assert.equal(calls[i].method + " " + calls[i].url, spec[i][0]);
    }
    // and no method of the client is unaccounted for
    const methods = Object.getOwnPropertyNames(Client.prototype).filter(
      (m) => m !== "constructor",
    );
    const accounted = new Set(
      ["listBoards","getBoard","listTasks","searchTasks","documents","searchDocuments","getDocument","createDocument","updateDocument","deleteDocument","getTask","listComments","decisionTrace","events","who","me","stats","digest","report","prFacts","roster","attention","ask","createTask","addComment","moveTask","claimTask","releaseTask","unblockTask","setReviewer","patchTask","approveTask","rejectTask","info","setWorkflow","setAutoMergeBounds","setGitHubRepo","listAgentTokens","addAgentToken","revokeAgentToken","setAgentConfig","listAccounts","createAccount","revokeAccountToken","deleteAccount","deleteBoard","deleteTask","createSession","revokeSession"],
    );
    for (const m of methods) assert.ok(accounted.has(m), "unaccounted client method: " + m);
  });
});

// The render fetch (M13, LIA-312): success carries the raw text + the
// content type; a 404 (no render / out of range) throws the typed error
// with the engine's code, not a crash.
test("renderArtifact: text on success, the typed envelope on failure", async () => {
  const { fetch } = fake(() => ({ status: 200, body: "<h1>Plan</h1>\n" }));
  const r = await renderArtifact(TOKEN, "b", "k", 0, fetch);
  assert.equal(r.text, "<h1>Plan</h1>\n");
  assert.ok(r.contentType.includes("text/plain") || r.contentType.includes("text/html"));

  const { fetch: ff } = fake(() => ({
    status: 404,
    body: { error: { code: "NOT_FOUND", message: "artifact 9 of task LIA-1 (it carries 4) not found", key: "LIA-1" } },
  }));
  let threw: unknown;
  try {
    await renderArtifact(TOKEN, "b", "k", 9, ff);
  } catch (e) {
    threw = e;
  }
  assert.ok(threw instanceof LiaiselyError, "must throw the typed error");
  assert.equal((threw as LiaiselyError).code, "NOT_FOUND");
  assert.equal((threw as LiaiselyError).key, "LIA-1");
});
