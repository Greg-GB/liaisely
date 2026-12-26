/**
 * Unit tests for the pure parts of the liaisely per-turn plugin:
 * the surface-truth header, the actionable/parked task split, the
 * story-over-wire-trace event grouping (group lines + the board-wide
 * tail), the raw event form, the cursor law, and the cursor persistence
 * round-trip. The live gate covers the plugin against a real OpenCode
 * session and a real board.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, writeFileSync, rmSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import plugin, {
  renderBlock,
  taskLine,
  eventLine,
  nextCursor,
  loadCursors,
  saveCursors,
  stateFileFor,
  resolveWatchOpt,
  resolveWakeFilter,
  pollerLineFor,
} from "../index.ts";

// --- the opt-in watch decision (LIA-861): off by default, explicit opt-in ---
test("resolveWatchOpt: the option wins when set; absent falls to the env; default off", () => {
  // the option wins: true on, false off — the env is not consulted
  assert.equal(resolveWatchOpt(true, "0"), true);
  assert.equal(resolveWatchOpt(false, "1"), false);
  // absent option: the env decides
  assert.equal(resolveWatchOpt(undefined, "1"), true);
  assert.equal(resolveWatchOpt(undefined, "true"), true);
  assert.equal(resolveWatchOpt(undefined, "ON"), true);
  assert.equal(resolveWatchOpt(undefined, "yes"), true);
  assert.equal(resolveWatchOpt(undefined, "0"), false);
  assert.equal(resolveWatchOpt(undefined, "off"), false);
  // default off: no option, no env (or ambiguous) never runs the watcher
  assert.equal(resolveWatchOpt(undefined, undefined), false);
  assert.equal(resolveWatchOpt(undefined, ""), false);
  assert.equal(resolveWatchOpt(undefined, "banana"), false);
});

// --- the opt-in wake filter (LIA-978): mention-only, FAILS OPEN ------------

test("resolveWakeFilter: only 'mention' enables the filter; the option wins; anything else is no filter (fail-open)", () => {
  // the option wins when set — the env is not consulted
  assert.equal(resolveWakeFilter("mention", undefined), "mention");
  assert.equal(resolveWakeFilter("mention", "banana"), "mention");
  // absent option: the env decides (trimmed, case-insensitive)
  assert.equal(resolveWakeFilter(undefined, "mention"), "mention");
  assert.equal(resolveWakeFilter(undefined, " MENTION "), "mention");
  // the "mentions" alias mirrors the pi adapter's settled parse
  assert.equal(resolveWakeFilter("mentions", undefined), "mention");
  assert.equal(resolveWakeFilter(undefined, "MENTIONS"), "mention");
  // absent everywhere: no filter (the status quo)
  assert.equal(resolveWakeFilter(undefined, undefined), undefined);
  // fail-open: any other value is NO filter — an ambiguous value must never
  // silently swallow wakes (the inverse of watch's fail-closed)
  assert.equal(resolveWakeFilter(undefined, "all"), undefined);
  assert.equal(resolveWakeFilter(undefined, "1"), undefined);
  assert.equal(resolveWakeFilter(undefined, ""), undefined);
  assert.equal(resolveWakeFilter(undefined, "banana"), undefined);
  // a set-but-invalid option wins over the env (the precedence law) — and
  // never falls through to it: an invalid option resolves to no filter
  assert.equal(resolveWakeFilter("all", "mention"), undefined);
  assert.equal(resolveWakeFilter(true, "mention"), undefined);
});

test("renderBlock: the wake-filter count and the poller line render; they alone justify a block", () => {
  const b = renderBlock("m6", "opencode", [], [], 10, 20, {
    suppressedWakes: 3,
    pollerLine: "[liaisely] push wakes: elected poller pid 42, instance 1:abc — beat 2s ago",
  });
  assert.ok(b);
  assert.ok(b.includes("3 non-mention wakes suppressed since last turn"));
  assert.ok(b.includes("elected poller pid 42"));
  // the count alone, singular: still a block (the count is never swallowed)
  const b1 = renderBlock(undefined, "", [], [], 10, 20, { suppressedWakes: 1 });
  assert.ok(b1);
  assert.ok(b1.includes("1 non-mention wake suppressed since last turn"));
  // neither, nothing else: no block (the status quo)
  assert.equal(renderBlock("m6", "opencode", [], [], 10, 20, {}), null);
});

test("pollerLineFor: the leader names itself; a follower names the poller (pid, instance, beat age); watch-off + no lock says nothing", () => {
  const owner = { pid: 42, instance: "1:w3wdmvph", at: 1000 };
  // this session holds the lock
  const leader = pollerLineFor({ isLeader: () => true }, owner, true, 3000);
  assert.ok(leader?.includes("this session holds the poller lock"));
  // a follower session: the elected poller's identity + beat age + the idle note
  const follower = pollerLineFor({ isLeader: () => false }, owner, true, 3000);
  assert.ok(follower?.includes("pid 42"));
  assert.ok(follower?.includes("instance 1:w3wdmvph"));
  assert.ok(follower?.includes("beat 2s ago"));
  assert.ok(follower?.includes("idles by design"));
  // watch off, another workspace's poller exists: named, no idle note
  const off = pollerLineFor(null, owner, false, 3000);
  assert.ok(off?.includes("pid 42"));
  assert.ok(!off?.includes("idles"));
  // watch off, no lock anywhere: nothing to say
  assert.equal(pollerLineFor(null, null, false, 3000), null);
  // watch on, no lock: the watcher is acquiring or failed — said
  assert.ok(
    pollerLineFor({ isLeader: () => false }, null, true, 3000)?.includes("no poller elected"),
  );
});

const T = (over: Partial<Record<string, any>> = {}) => ({
  id: 1,
  key: "LIA-1",
  board: "m6",
  title: "do the thing",
  status: "in_progress",
  assignee: "opencode",
  reviewer: "",
  version: 3,
  ...over,
});
const E = (over: Partial<Record<string, any>> = {}) => ({
  seq: 1,
  at: "2026-11-01T03:27:30.975Z",
  board: "m6",
  task: "LIA-1",
  kind: "task-moved",
  actor: "opencode",
  data: {},
  ...over,
});

// --- surface truth --------------------------------------------------------

test("surface truth: the header names the board, the identity, and the REST shape", () => {
  const b = renderBlock("m6", "opencode", [T()], [], 10, 20);
  assert.ok(b);
  assert.ok(
    b!.startsWith("[liaisely] board m6 — per-turn context, acting as opencode over REST (reachable this turn)"),
  );
  // No instruction the connection cannot honor (no CLI assumption).
  assert.ok(!b!.includes("use the liaisely CLI"));
});

test("surface truth: the global feed (no board) names the identity", () => {
  const b = renderBlock(undefined, "hermes", [], [E({ task: null })], 10, 20);
  assert.ok(b);
  assert.ok(
    b!.startsWith(
      "[liaisely] boards (global feed) — per-turn context, acting as hermes over REST (reachable this turn)",
    ),
  );
});

test("surface truth: no agent configured → the bearer token (both token classes render an identity)", () => {
  // A per-agent token locks the identity to the token's owner; a shared
  // token honors X-Agent. When no agent is configured the line falls back
  // to the bearer token — it names an identity, never a CLI.
  const b = renderBlock("m6", "", [], [E({ task: null })], 10, 20);
  assert.ok(b);
  assert.ok(
    b!.startsWith(
      "[liaisely] board m6 — per-turn context, acting as the bearer token over REST (reachable this turn)",
    ),
  );
  assert.ok(!b!.includes("CLI"));
});

test("outage: an unreachable board (no tasks, no events) injects nothing", () => {
  assert.equal(renderBlock("m6", "opencode", [], [], 10, 20), null);
});

// --- actionable vs parked --------------------------------------------------

test("your tasks: split into actionable and parked; a parked row carries its reason", () => {
  const b = renderBlock(
    "m6",
    "opencode",
    [
      T({ key: "LIA-1", status: "in_progress", assignee: "opencode" }), // actionable (held)
      T({ key: "LIA-2", status: "ready", assignee: "hermes", reviewer: "opencode" }), // actionable (in review)
      T({
        key: "LIA-3",
        status: "blocked",
        assignee: "opencode",
        labels: ["ops"],
        blocked_reason: "owner merge of PR #7",
      }), // parked (human decision)
      T({ key: "LIA-4", status: "cancelled", assignee: "opencode" }), // parked
      T({ key: "LIA-5", status: "in_progress", assignee: "hermes" }), // not the agent's
    ],
    [],
    10,
    20,
  );
  assert.ok(b);
  const lines = b!.split("\n");
  assert.ok(lines.includes("actionable:"));
  assert.ok(lines.includes("- LIA-1 [in_progress] (yours) — do the thing"));
  assert.ok(lines.includes("- LIA-2 [ready] (you review) — do the thing"));
  assert.ok(lines.includes("parked:"));
  assert.ok(lines.includes("- LIA-3 [blocked] (yours) [ops] (waiting: owner merge of PR #7) — do the thing"));
  assert.ok(lines.includes("- LIA-4 [cancelled] (yours) — do the thing"));
  // The non-agent row is not rendered.
  assert.ok(!lines.some((l) => l.startsWith("- LIA-5 ")));
  // The parked group sits after the actionable group.
  assert.ok(lines.indexOf("actionable:") < lines.indexOf("parked:"));
});

test("your tasks: a parked row is a standing state, not a to-do (parked only, no actionable)", () => {
  const b = renderBlock(
    "m6",
    "opencode",
    [T({ key: "LIA-1", status: "blocked", assignee: "opencode", blocked_reason: "a dependency is open" })],
    [],
    10,
    20,
  );
  assert.ok(b);
  const lines = b!.split("\n");
  assert.ok(!lines.includes("actionable:")); // nothing actionable
  assert.ok(lines.includes("parked:"));
  assert.ok(lines.includes("- LIA-1 [blocked] (yours) (waiting: a dependency is open) — do the thing"));
});

// --- story over wire trace -------------------------------------------------

test("story: one group line per touched row + a board-wide tail, ordered own → terminal → rest", () => {
  const tasks = [T({ key: "LIA-1", status: "review", assignee: "opencode" })];
  const events = [
    E({ seq: 1, task: "LIA-1", kind: "task-created" }),
    E({ seq: 2, task: "LIA-1", kind: "claimed" }),
    E({ seq: 3, task: "LIA-1", kind: "task-patched" }), // churn
    E({ seq: 4, task: "LIA-1", kind: "commented" }), // churn
    E({ seq: 5, task: "LIA-1", kind: "task-moved", data: { from: "in_progress", to: "review" } }),
    E({ seq: 6, task: "LIA-6", kind: "pr-fact", data: { from: null, to: "merged" } }),
    E({ seq: 7, task: "LIA-6", kind: "gate-refusal", data: { pr: 7, reason: "no-auto" } }),
    E({ seq: 8, task: "LIA-7", kind: "task-patched" }), // churn
    E({ seq: 9, task: "LIA-7", kind: "commented" }), // churn
    E({ seq: 10, task: null, kind: "board-created" }),
  ];
  const b = renderBlock("m6", "opencode", tasks, events, 10, 20);
  assert.ok(b);
  const lines = b!.split("\n");
  // One group line per touched row, in the law's order (the agent's own
  // rows first, then other rows with a terminal transition, then the
  // rest), then the board-wide tail.
  assert.ok(lines.includes("LIA-1: created, claimed, to review"));
  assert.ok(lines.includes("LIA-6: pr merged, gate refusal"));
  assert.ok(lines.includes("LIA-7: 2 events"));
  assert.ok(lines.includes("board-wide: 1 created, 1 moved, 1 merged, 1 gate-refusals"));
  const i1 = lines.findIndex((l) => l.startsWith("LIA-1:"));
  const i6 = lines.findIndex((l) => l.startsWith("LIA-6:"));
  const i7 = lines.findIndex((l) => l.startsWith("LIA-7:"));
  const it = lines.findIndex((l) => l.startsWith("board-wide:"));
  assert.ok(i1 < i6 && i6 < i7 && i7 < it, `ordering violated: ${i1},${i6},${i7},${it}`);
  // The churn (patched/commented) is folded, not dumped as raw lines.
  assert.ok(!lines.some((l) => l.startsWith("#")));
});

test("story: repeats collapse (×N); a pure-churn row names its count", () => {
  const events = [
    E({ seq: 1, task: "LIA-1", kind: "gate-refusal" }),
    E({ seq: 2, task: "LIA-1", kind: "gate-refusal" }),
    E({ seq: 3, task: "LIA-1", kind: "gate-refusal" }),
    E({ seq: 4, task: "LIA-2", kind: "task-patched" }),
    E({ seq: 5, task: "LIA-2", kind: "commented" }),
  ];
  const b = renderBlock("m6", "opencode", [], events, 10, 20);
  assert.ok(b);
  const lines = b!.split("\n");
  assert.ok(lines.includes("LIA-1: gate refusal ×3"));
  assert.ok(lines.includes("LIA-2: 2 events"));
});

test("raw form: opts.rawEvents renders the per-event wire trace (available, not the default)", () => {
  const events = [E({ seq: 1, task: "LIA-1" }), E({ seq: 2, task: "LIA-1", kind: "commented", actor: "dispatcher" })];
  const grouped = renderBlock("m6", "opencode", [], events, 10, 20);
  const raw = renderBlock("m6", "opencode", [], events, 10, 20, { rawEvents: true });
  assert.ok(grouped);
  assert.ok(raw);
  // The grouped form has no raw "#seq" lines; the raw form does.
  assert.ok(!grouped!.split("\n").some((l) => l.startsWith("#")));
  assert.ok(raw!.split("\n").some((l) => l.startsWith("#1 ")));
  assert.ok(raw!.split("\n").some((l) => l.startsWith("#2 ")));
});

test("the newest events win: a backlog past eventsLimit shows its tail, grouped", () => {
  const many = Array.from({ length: 30 }, (_, i) => E({ seq: i + 1, task: "LIA-1" }));
  const b = renderBlock("m6", "opencode", [], many, 10, 20);
  assert.ok(b);
  const lines = b!.split("\n");
  const header = lines.find((l) => l.startsWith("new since last turn"));
  assert.equal(header, "new since last turn (20):"); // the tail of the backlog
  // All 20 kept events are the same row's churn → one group line.
  assert.ok(lines.includes("LIA-1: 20 events"));
});

// --- the cursor law --------------------------------------------------------

test("cursor: advances over the raw stream's head, independent of grouping", () => {
  // nextCursor depends only on lastSeq and the seqs — never on how the
  // events are later grouped. A grouping change cannot lose or
  // double-count an event.
  const events = [E({ seq: 5 }), E({ seq: 9 }), E({ seq: 7 })];
  assert.equal(nextCursor(0, null, events), 9); // the max seq
  assert.equal(nextCursor(0, 12, events), 12); // the durable head wins
  assert.equal(nextCursor(20, 12, events), 20); // never backward
});

// --- property: the lossy projection never drops a terminal or a refusal -----

function mulberry32(seed: number) {
  let a = seed >>> 0;
  return () => {
    a |= 0;
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

const P_KINDS = [
  "task-created",
  "claimed",
  "claim-expired",
  "task-moved",
  "pr-fact",
  "issue-fact",
  "gate-refusal",
  "task-patched",
  "commented",
  "mentioned",
  "review-decision",
];
const P_TO = ["done", "cancelled", "review", "blocked", "in_progress", "merged", "closed", "open"];

function randomEvents(rand: () => number, n: number) {
  const tasks = [null, "LIA-1", "LIA-2", "LIA-3"];
  const out: any[] = [];
  for (let i = 0; i < n; i++) {
    const kind = P_KINDS[Math.floor(rand() * P_KINDS.length)];
    const task = tasks[Math.floor(rand() * tasks.length)];
    const data: Record<string, unknown> = {};
    if (kind === "task-moved") {
      data.from = P_TO[Math.floor(rand() * P_TO.length)];
      data.to = P_TO[Math.floor(rand() * P_TO.length)];
    } else if (kind === "pr-fact") {
      data.from = rand() < 0.3 ? null : "open";
      data.to = P_TO[Math.floor(rand() * P_TO.length)];
    } else if (kind === "issue-fact") {
      data.to = rand() < 0.5 ? "closed" : "open";
    }
    out.push({ seq: i + 1, at: "2026-11-01T03:27:30.975Z", board: "m6", task, kind, actor: "opencode", data });
  }
  return out;
}

test("property: every terminal transition and gate-refusal is named (50 seeds)", () => {
  const terminal = new Set(["done", "cancelled"]);
  for (let seed = 1; seed <= 50; seed++) {
    const events = randomEvents(mulberry32(seed), 30);
    const b = renderBlock("m6", "opencode", [], events, 10, 100);
    if (!b) continue;
    const lines = b.split("\n");
    for (const e of events) {
      const d = e.data ?? {};
      const isTerm =
        (e.kind === "task-moved" && typeof d.to === "string" && terminal.has(d.to)) ||
        (e.kind === "pr-fact" && (d.to === "merged" || d.to === "closed")) ||
        (e.kind === "issue-fact" && d.to === "closed") ||
        e.kind === "gate-refusal";
      if (!isTerm) continue;
      if (e.task) {
        // Named in the row's group line (the phrase, collapsed as ×N if
        // repeated).
        const phrase =
          e.kind === "gate-refusal"
            ? "gate refusal"
            : e.kind === "pr-fact"
              ? d.to === "merged"
                ? "pr merged"
                : "pr closed"
              : e.kind === "issue-fact"
                ? "issue closed"
                : d.to; // "done" / "cancelled"
        const line = lines.find((l) => l.startsWith(e.task + ":"));
        assert.ok(line, `seed ${seed}: no group line for ${e.task}`);
        assert.ok(line.includes(phrase), `seed ${seed}: "${e.task}" line "${line}" is missing "${phrase}"`);
      } else {
        // No row of its own: the board-wide tail carries it (the tail's
        // own wording for each terminal class).
        const tailPhrase =
          e.kind === "gate-refusal"
            ? "gate-refusals"
            : e.kind === "pr-fact"
              ? d.to === "merged"
                ? "merged"
                : "pr-closed"
              : e.kind === "issue-fact"
                ? "issue-closed"
                : d.to; // task-moved → "done" / "cancelled" (the tail's wording)
        const tail = lines.find((l) => l.startsWith("board-wide:"));
        assert.ok(tail, `seed ${seed}: no board-wide tail for a task-less ${e.kind}`);
        assert.ok(
          tail.includes(tailPhrase),
          `seed ${seed}: tail "${tail}" is missing "${tailPhrase}" for a task-less ${e.kind}`,
        );
      }
    }
  }
});

test("property: the cursor advances identically before and after the grouping change (50 seeds)", () => {
  for (let seed = 1; seed <= 50; seed++) {
    const events = randomEvents(mulberry32(seed), 30);
    const lastSeq = events.length ? (events[events.length - 1].seq as number) : null;
    const c = nextCursor(0, lastSeq, events);
    const maxSeq = events.reduce((m, e) => Math.max(m, e.seq as number), 0);
    assert.equal(
      c,
      Math.max(lastSeq ?? 0, maxSeq),
      `seed ${seed}: cursor ${c} != ${Math.max(lastSeq ?? 0, maxSeq)}`,
    );
  }
});

// --- the unchanged parts (raw line, task line, cursors, state file) ---------

test("eventLine: kind-specific extras stay terse", () => {
  assert.equal(
    eventLine(E({ data: { from: "in_progress", to: "review" } })),
    "#1 03:27:30Z task-moved LIA-1 (opencode) in_progress→review",
  );
  assert.equal(eventLine(E({ kind: "mentioned", data: { at: "greg", comment_id: 4 } })), "#1 03:27:30Z mentioned LIA-1 (opencode) @greg");
  assert.equal(eventLine(E({ task: null, kind: "board-created", data: { name: "m6" } })), "#1 03:27:30Z board-created m6 (opencode)");
  // A pathological title cannot blow up the line (120-char cap, clipped).
  const long = eventLine(E({ kind: "task-created", data: { title: "x".repeat(300) } }));
  assert.ok(long.length <= 120);
  assert.ok(long.endsWith("…"));
});

test("taskLine: roles marked, title clipped", () => {
  assert.equal(taskLine(T(), "opencode"), "- LIA-1 [in_progress] (yours) — do the thing");
  assert.equal(
    taskLine(T({ assignee: "opencode", reviewer: "greg" }), "opencode"),
    "- LIA-1 [in_progress] (yours) — do the thing",
  );
  assert.equal(
    taskLine(T({ assignee: "opencode", reviewer: "opencode" }), "opencode"),
    "- LIA-1 [in_progress] (yours; you review) — do the thing",
  );
});

test("taskLine: labels ride the row; a blocked row carries its reason", () => {
  assert.equal(
    taskLine(T({ labels: ["audit", "tier-2"] }), "opencode"),
    "- LIA-1 [in_progress] (yours) [audit; tier-2] — do the thing",
  );
  // The reason comes before the title: the title is clip-worthy, the
  // reason is not (a long title must not eat what the row waits on).
  assert.equal(
    taskLine(
      T({ status: "blocked", labels: ["ops"], blocked_status: "in_progress", blocked_reason: "owner merge of PR #7" }),
      "opencode",
    ),
    "- LIA-1 [blocked] (yours) [ops] (waiting: owner merge of PR #7) — do the thing",
  );
  // A blocked row with a very long title keeps its reason (the title clips).
  const long = taskLine(
    T({ status: "blocked", labels: ["ops"], blocked_reason: "owner merge of PR #7", title: "x".repeat(200) }),
    "opencode",
  );
  assert.ok(long.includes("(waiting: owner merge of PR #7)"));
  assert.ok(long.length <= 120);
});

test("cursors: round-trip, corrupt file, missing file", () => {
  const dir = mkdtempSync(join(tmpdir(), "lia-plug-"));
  const path = join(dir, "sessions.json");
  const m = new Map<string, number>([
    ["ses_a", 42],
    ["ses_b", 7],
  ]);
  saveCursors(path, m);
  const m2 = loadCursors(path);
  assert.equal(m2.get("ses_a"), 42);
  assert.equal(m2.get("ses_b"), 7);
  // A later save replaces (cursor only ever advances).
  m2.set("ses_a", 99);
  saveCursors(path, m2);
  assert.equal(loadCursors(path).get("ses_a"), 99);
  // Corrupt file → empty map (first-run behavior), never a throw.
  writeFileSync(path, "{ not json");
  assert.equal(loadCursors(path).size, 0);
  // Missing file → empty map.
  assert.equal(loadCursors(join(dir, "nope.json")).size, 0);
  rmSync(dir, { recursive: true, force: true });
});

test("stateFileFor: deterministic per url, honors stateDir", () => {
  const a = stateFileFor(undefined, "http://127.0.0.1:8790");
  const b = stateFileFor(undefined, "http://127.0.0.1:8790");
  const c = stateFileFor(undefined, "http://127.0.0.1:8791");
  assert.equal(a, b);
  assert.notEqual(a, c);
  assert.ok(a.endsWith("sessions.json"));
  assert.equal(stateFileFor("/tmp/x", "http://u"), join("/tmp/x", "sessions.json"));
  // The file content round-trips through the helper's dir.
  const p = stateFileFor(join(tmpdir(), "lia-plug-d", "s1"), "http://u");
  saveCursors(p, new Map([["s", 1]]));
  assert.ok(readFileSync(p, "utf8").includes('"s":1'));
});

// --- the PROMISE-entry tool contract (LIA-1323): execute is a Promise ---
// The host's @opencode/plugin PROMISE entry adapter wraps a plugin tool's
// execute with Promise.resolve + Effect.tryPromise. An Effect returned from
// execute is NOT thenable (effect v4), so it passes through UNEXECUTED and
// the host reads the Effect object as the tool result: both verb tools
// answered "undefined" through the bridge and the board was never called
// (observed live 2026-12-24). The fix mirrors portcullis PR #3: execute is a
// plain async function resolving to the Tool.Result content shape
// ({ content }); a failure throws the engine's envelope verbatim (the
// adapter's catch surfaces the message). This hermetic wiring test pins the
// contract — the old shape (an Effect) would fail it loudly.
test("tool execute is a plain promise resolving to { content } — the PROMISE-entry contract", async () => {
  // A hermetic board: a PATCH on a task path answers the engine's envelopes.
  const server = createServer((req, res) => {
    const url = req.url ?? "";
    if (url.includes("LIA-999999")) {
      res.writeHead(404, { "content-type": "application/json" });
      res.end(JSON.stringify({ error: { code: "NOT_FOUND", message: "task LIA-999999 not found on board test" } }));
      return;
    }
    res.writeHead(200, { "content-type": "application/json" });
    res.end(JSON.stringify({ version: 2, status: "in_progress" }));
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const base = `http://127.0.0.1:${(server.address() as { port: number }).port}`;

  const added: Array<{ name: string; execute: (input: unknown, ctx: unknown) => Promise<unknown> }> = [];
  let disposed = false;
  const ctx = {
    options: { url: base, token: "test-token", agent: "pi", board: "test" },
    session: { hook: (_name: string, _fn: unknown) => void 0 },
    tool: {
      transform: async (fn: (tool: { add: (t: (typeof added)[number]) => void }) => void) => {
        fn({ add: (t) => added.push(t) });
        return { dispose: () => void (disposed = true) };
      },
    },
  };
  const cleanup = await (plugin as unknown as { setup: (c: unknown) => Promise<() => void> }).setup(ctx);
  try {
    assert.deepEqual(added.map((t) => t.name), ["task_move", "task_patch"]);

    // A nonexistent key: the board's error envelope rides the throw (the
    // adapter's catch surfaces it) — never "undefined", never a silent pass.
    const patch = added.find((t) => t.name === "task_patch")!;
    await assert.rejects(
      () => patch.execute({ board: "test", key: "LIA-999999", version: 1 }, {}),
      /NOT_FOUND|not found/,
    );

    // A real patch round-trips: the result rides the Tool.Result content
    // shape ({ content }) — the host reads it, not an Effect object.
    const out = (await patch.execute({ board: "test", key: "LIA-1", version: 1 }, {})) as { content: string };
    assert.equal(typeof out.content, "string");
    assert.match(out.content, /"version":\s*2/);
  } finally {
    cleanup();
    server.close();
  }
  assert.ok(disposed);
});
