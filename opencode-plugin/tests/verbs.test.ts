/**
 * Unit tests for the mutating verbs and the one-retry VERSION_CONFLICT
 * policy (M13, LIA-349). A mock board (node:http) stands in for the
 * engine: it holds a version and a status, applies clean patches, and
 * refuses stale ones with the engine's exact 409 envelope — and it
 * COUNTS the wire calls, which is what pins the policy: a stale
 * mutation costs exactly one extra GET, a clean one costs none, and a
 * second conflict costs no third attempt.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { VerbError, getTask, isVersionConflict, taskMove, taskPatch, verbErrorText, type VerbClient } from "../verbs.ts";

type Call = { method: string; path: string; body: any };

type MockOpts = {
  version?: number; // the row's current version (the caller's stale read: lower)
  status?: string;
  conflictAlways?: boolean; // every patch conflicts (a concurrent writer to the row between re-read and re-apply)
  forbidPatch?: boolean; // a 409 with a NON-conflict code (the exact-code law)
};

// startMockBoard boots the mock on an ephemeral loopback port and hands
// back the client + the call log. The row state (version/status/labels)
// is exposed as getters so a test can assert the row actually moved.
async function startMockBoard(t: { after: (fn: () => void | Promise<void>) => void }, opts: MockOpts = {}) {
  let version = opts.version ?? 5;
  let status = opts.status ?? "ready";
  let labels: string[] = [];
  const calls: Call[] = [];
  const server: Server = createServer((req, res) => {
    let data = "";
    req.on("data", (chunk) => (data += chunk));
    req.on("end", () => {
      const body = data ? JSON.parse(data) : null;
      calls.push({ method: req.method ?? "", path: req.url ?? "", body });
      const send = (code: number, obj: unknown) => {
        res.writeHead(code, { "Content-Type": "application/json" });
        res.end(JSON.stringify(obj));
      };
      if (req.method === "GET") {
        send(200, { id: 1, key: "T-1", board: "b", status, version, labels });
        return;
      }
      if (req.method === "PATCH") {
        if (opts.forbidPatch) {
          send(409, { error: { code: "FORBIDDEN_TRANSITION", key: "T-1", message: "refused: FORBIDDEN_TRANSITION (review exit is reviewer-gated)" } });
          return;
        }
        if (opts.conflictAlways || body.version !== version) {
          // The engine's exact envelope: the row is UNCHANGED (no version bump).
          send(409, { error: { code: "VERSION_CONFLICT", key: "T-1", message: `task changed (version ${version}, got ${body.version}); re-read and retry` } });
          return;
        }
        if (typeof body.status === "string") status = body.status;
        if (Array.isArray(body.labels)) labels = body.labels;
        version += 1;
        send(200, { id: 1, key: "T-1", board: "b", status, version, labels });
        return;
      }
      send(404, { error: { code: "NOT_FOUND", message: "no route for " + (req.method ?? "?") } });
    });
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const port = (server.address() as AddressInfo).port;
  t.after(() => new Promise<void>((resolve) => server.close(() => resolve())));
  return {
    client: { url: `http://127.0.0.1:${port}`, token: "t", agent: "opencode", timeoutMs: 2000 } as VerbClient,
    calls,
    version: () => version,
    status: () => status,
    labels: () => labels,
  };
}

// --- the acceptance set ------------------------------------------------------

// A move issued against a stale version: the row still moves, the
// result carries retried=true, and exactly ONE extra GET hit the server.
test("stale move: the row moves, retried=true, exactly one extra GET", async (t) => {
  const mb = await startMockBoard(t); // the row is at version 5
  const res = await taskMove(mb.client, "b", "T-1", "in_progress", 4);

  assert.equal(mb.status(), "in_progress", "the row still moved");
  assert.equal(res.status, "in_progress");
  assert.equal(res.version, 6, "the row is one version ahead");
  assert.equal(res.retried, true, "the retry is transparent in the payload");
  // Wire: the stale PATCH, the re-GET, the fresh PATCH — one extra GET.
  assert.equal(mb.calls.length, 3);
  assert.deepEqual(mb.calls.map((c) => c.method), ["PATCH", "GET", "PATCH"]);
  assert.equal(mb.calls[0].body.version, 4, "first attempt carries the caller's (stale) version");
  assert.equal(mb.calls[2].body.version, 5, "the re-apply carries the fresh version from the re-GET");
  assert.equal(mb.calls[2].body.status, "in_progress", "the SAME mutation is re-applied");
});

// A second concurrent change between the re-GET and the re-apply: the
// error surfaces verbatim, no third attempt.
test("second conflict: surfaces verbatim, no third attempt", async (t) => {
  const mb = await startMockBoard(t, { conflictAlways: true }); // a writer to the row
  let err: unknown;
  try {
    await taskMove(mb.client, "b", "T-1", "review", 4);
  } catch (e) {
    err = e;
  }
  assert.ok(err instanceof VerbError, `want VerbError, got ${String(err)}`);
  assert.equal(err.status, 409);
  assert.equal(err.code, "VERSION_CONFLICT");
  // Verbatim: the message IS the server's raw error body.
  assert.equal(
    err.message,
    JSON.stringify({ error: { code: "VERSION_CONFLICT", key: "T-1", message: "task changed (version 5, got 5); re-read and retry" } }),
  );
  // Wire: attempt, re-GET, second attempt — and nothing after (no
  // third attempt, no second re-read).
  assert.equal(mb.calls.length, 3, JSON.stringify(mb.calls.map((c) => c.method)));
  assert.deepEqual(mb.calls.map((c) => c.method), ["PATCH", "GET", "PATCH"]);
  assert.equal(mb.status(), "ready", "the row is untouched by the refused move");
});

// A clean move (fresh version): no extra GET, retried absent.
test("clean move: no extra GET, retried absent", async (t) => {
  const mb = await startMockBoard(t);
  const res = await taskMove(mb.client, "b", "T-1", "in_progress", 5);
  assert.equal(res.status, "in_progress");
  assert.equal(res.retried, undefined);
  assert.ok(!("retried" in res), "the field is absent, not false");
  assert.equal(mb.calls.length, 1, "exactly one wire call");
  assert.equal(mb.calls[0].method, "PATCH");
  assert.equal(mb.calls[0].body.version, 5);
});

// The exact-code law: a 409 that is NOT carry VERSION_CONFLICT surfaces
// verbatim, untouched — no re-read, no retry.
test("non-conflict 409: verbatim, no retry", async (t) => {
  const mb = await startMockBoard(t, { forbidPatch: true });
  let err: unknown;
  try {
    await taskMove(mb.client, "b", "T-1", "done", 5, "evidence");
  } catch (e) {
    err = e;
  }
  assert.ok(err instanceof VerbError);
  assert.equal(err.code, "FORBIDDEN_TRANSITION");
  assert.equal(err.message, JSON.stringify({ error: { code: "FORBIDDEN_TRANSITION", key: "T-1", message: "refused: FORBIDDEN_TRANSITION (review exit is reviewer-gated)" } }));
  assert.equal(mb.calls.length, 1, "no re-read: a refused move is not a moved row");
  assert.equal(mb.status(), "ready");
});

// The patch-shaped call: the same policy on a fields patch.
test("stale patch: retried=true, the fields land, one extra GET", async (t) => {
  const mb = await startMockBoard(t);
  const res = await taskPatch(mb.client, "b", "T-1", { labels: ["x"] }, 4);
  assert.equal(res.retried, true);
  assert.deepEqual(res.labels, ["x"], "the fields landed on the retried apply");
  assert.equal(mb.calls.length, 3);
  assert.deepEqual(mb.calls.map((c) => c.method), ["PATCH", "GET", "PATCH"]);
  assert.deepEqual(mb.calls[2].body.labels, ["x"]);
  assert.deepEqual(mb.labels(), ["x"]);
});

test("clean patch: one wire call, retried absent", async (t) => {
  const mb = await startMockBoard(t);
  const res = await taskPatch(mb.client, "b", "T-1", { priority: 1 }, 5);
  assert.equal(res.retried, undefined);
  assert.ok(!("retried" in res));
  assert.equal(mb.calls.length, 1);
});

// --- the parts ---------------------------------------------------------------

// isVersionConflict: the exact code on the exact status; nothing else.
test("isVersionConflict: exact code, exact status", () => {
  assert.equal(isVersionConflict(new VerbError(409, "VERSION_CONFLICT", "x")), true);
  assert.equal(isVersionConflict(new VerbError(409, "FORBIDDEN_TRANSITION", "x")), false);
  assert.equal(isVersionConflict(new VerbError(400, "VERSION_CONFLICT", "x")), false);
  assert.equal(isVersionConflict(new Error("VERSION_CONFLICT")), false);
  assert.equal(isVersionConflict(new Error("boom")), false);
  assert.equal(isVersionConflict(undefined), false);
});

// getTask: the re-read returns the row (the policy's version source).
test("getTask: returns the row with its version", async (t) => {
  const mb = await startMockBoard(t);
  const row = await getTask(mb.client, "b", "T-1");
  assert.equal(row.key, "T-1");
  assert.equal(row.version, 5);
  assert.equal(mb.calls.length, 1);
  assert.equal(mb.calls[0].method, "GET");
});

// verbErrorText: the envelope verbatim for a VerbError, the string for
// anything else (a network failure surfaces its own text).
test("verbErrorText: verbatim envelope, plain string otherwise", () => {
  const body = JSON.stringify({ error: { code: "VERSION_CONFLICT", key: "T-1", message: "m" } });
  assert.equal(verbErrorText(new VerbError(409, "VERSION_CONFLICT", body)), body);
  assert.equal(verbErrorText(new Error("fetch failed")), "Error: fetch failed");
});
