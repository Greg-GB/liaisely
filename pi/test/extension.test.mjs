// The pi extension test suite — plain node, no framework.
//
// Three layers, mirroring the hermes suite's "real scratch board" pattern:
//   1. the config resolver (pure): fail-closed per missing key, the config
//      file, env-over-file precedence, bad JSON, unreadable token file
//   2. tool registration: all 21 tools, render smoke
//   3. the live work loop: a temp DB, `liaisely serve` on loopback with a
//      throwaway token — single-board auto-resolve, create -> ready ->
//      claim -> comment -> patch -> block -> unblock -> done -> verify,
//      comment-thread + board-doc reads (paging law + doc list/fetch),
//      who/wait/attention/summary, board + workflow reads, and the
//      multi-board ambiguity refusal
//
// Hygiene: loopback addresses and throwaway fixture values only.
import { spawn, spawnSync, execSync } from "node:child_process";
import { mkdtempSync, writeFileSync, rmSync, existsSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { createJiti } from "jiti";

const here = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(here, "../..");
const BIN = path.join(repoRoot, "dist", "liaisely");

let failures = 0;
function check(name, cond, detail = "") {
  if (cond) console.log(`ok   ${name}`);
  else {
    failures++;
    console.error(`FAIL ${name}${detail ? ` — ${detail}` : ""}`);
  }
}

/** Parse tool text as JSON, falling back to {} — a failed parse fails the check, never crashes the suite. */
function safeJson(text) {
  try {
    return JSON.parse(text ?? "");
  } catch {
    return {};
  }
}

/** Run one extension tool in a child process with a controlled env. */
function runDrive(env, tool, args) {
  const r = spawnSync(
    process.execPath,
    [path.join(here, "drive.mjs"), tool, args ? JSON.stringify(args) : ""],
    { env: { PATH: process.env.PATH, ...env }, encoding: "utf8", timeout: 60_000 },
  );
  let out = null;
  try {
    out = JSON.parse(r.stdout);
  } catch {
    /* fall through */
  }
  return { code: r.status, out, raw: (r.stdout || "") + (r.stderr || "") };
}

// ---------------------------------------------------------------------------
// 1. The config resolver (pure)
// ---------------------------------------------------------------------------
const jiti = createJiti(import.meta.url);
const { resolveConfig, parseWatchFlag, parseWakeFilter } = jiti(path.resolve(here, "../config.ts"));

{
  let msg = "";
  try {
    resolveConfig({});
  } catch (e) {
    msg = e.message;
  }
  check("config: no env -> fail-closed naming LIAISELY_URL", msg.includes("LIAISELY_URL"), msg);
}
{
  let msg = "";
  try {
    resolveConfig({ LIAISELY_URL: "http://127.0.0.1:8790" });
  } catch (e) {
    msg = e.message;
  }
  check("config: url without token -> fail-closed naming the token", /token/i.test(msg), msg);
}
{
  const c = resolveConfig({ LIAISELY_URL: "http://127.0.0.1:8790///", LIAISELY_TOKEN: "test-token" });
  check("config: url+token resolves, trailing slashes stripped", c.url === "http://127.0.0.1:8790" && c.token === "test-token", JSON.stringify(c));
}
{
  const tmp = mkdtempSync(path.join(tmpdir(), "liaisely-cfg-"));
  const tokenFile = path.join(tmp, "token");
  writeFileSync(tokenFile, "file-token\n");
  const cfgFile = path.join(tmp, "cfg.json");
  writeFileSync(cfgFile, JSON.stringify({ url: "http://127.0.0.1:8790", tokenFile }));
  const c = resolveConfig({ LIAISELY_CONFIG: cfgFile });
  check("config: config file supplies url + tokenFile", c.url === "http://127.0.0.1:8790" && c.token === "file-token", JSON.stringify(c));
  const c2 = resolveConfig({ LIAISELY_CONFIG: cfgFile, LIAISELY_URL: "http://127.0.0.1:9999" });
  check("config: env wins over the config file", c2.url === "http://127.0.0.1:9999", c2.url);
  writeFileSync(cfgFile, "{ not json");
  let msg = "";
  try {
    resolveConfig({ LIAISELY_CONFIG: cfgFile });
  } catch (e) {
    msg = e.message;
  }
  check("config: invalid JSON -> named refusal", msg.includes("not valid JSON"), msg);
  writeFileSync(cfgFile, JSON.stringify({ url: "http://127.0.0.1:8790", tokenFile: path.join(tmp, "missing") }));
  msg = "";
  try {
    resolveConfig({ LIAISELY_CONFIG: cfgFile });
  } catch (e) {
    msg = e.message;
  }
  check("config: unreadable token file -> named refusal", msg.includes("LIAISELY_TOKEN_FILE"), msg);
  rmSync(tmp, { recursive: true, force: true });
}

// boards (LIA-1243): the watcher's watch list — array, legacy fallback,
// env precedence, and fail-closed garbage.
{
  const tmp = mkdtempSync(path.join(tmpdir(), "liaisely-cfg-boards-"));
  const tokenFile = path.join(tmp, "token");
  writeFileSync(tokenFile, "file-token\n");
  const cfgFile = path.join(tmp, "cfg.json");
  const base = { url: "http://127.0.0.1:8790", tokenFile };

  writeFileSync(cfgFile, JSON.stringify({ ...base, boards: ["liaisely", "cursus"] }));
  const c = resolveConfig({ LIAISELY_CONFIG: cfgFile });
  check("config: boards array from file", JSON.stringify(c.boards) === '["liaisely","cursus"]', JSON.stringify(c.boards));

  writeFileSync(cfgFile, JSON.stringify({ ...base, board: "liaisely" }));
  const c1 = resolveConfig({ LIAISELY_CONFIG: cfgFile });
  check("config: legacy board maps to a one-element boards list", JSON.stringify(c1.boards) === '["liaisely"]', JSON.stringify(c1.boards));

  writeFileSync(cfgFile, JSON.stringify(base));
  const c0 = resolveConfig({ LIAISELY_CONFIG: cfgFile });
  check("config: no boards -> empty list (legacy no-board shape)", Array.isArray(c0.boards) && c0.boards.length === 0, JSON.stringify(c0.boards));

  const c2 = resolveConfig({ LIAISELY_CONFIG: cfgFile, LIAISELY_BOARDS: "alpha, beta ,alpha" });
  check("config: LIAISELY_BOARDS wins over the file (trimmed, deduped)", JSON.stringify(c2.boards) === '["alpha","beta"]', JSON.stringify(c2.boards));

  writeFileSync(cfgFile, JSON.stringify({ ...base, board: "solo", boards: ["multi-a", "multi-b"] }));
  const c3 = resolveConfig({ LIAISELY_CONFIG: cfgFile });
  check("config: boards wins over the legacy board key", JSON.stringify(c3.boards) === '["multi-a","multi-b"]', JSON.stringify(c3.boards));
  check("config: the legacy board key still resolves for the tool face", c3.board === "solo", c3.board);

  writeFileSync(cfgFile, JSON.stringify({ ...base, boards: "liaisely" }));
  let msg = "";
  try {
    resolveConfig({ LIAISELY_CONFIG: cfgFile });
  } catch (e) {
    msg = e.message;
  }
  check("config: boards as a string -> named refusal", msg.includes("must be an array"), msg);

  writeFileSync(cfgFile, JSON.stringify({ ...base, boards: ["ok", "  "] }));
  msg = "";
  try {
    resolveConfig({ LIAISELY_CONFIG: cfgFile });
  } catch (e) {
    msg = e.message;
  }
  check("config: blank boards entry -> named refusal", msg.includes("non-empty"), msg);

  writeFileSync(cfgFile, JSON.stringify({ ...base, boards: [] }));
  msg = "";
  try {
    resolveConfig({ LIAISELY_CONFIG: cfgFile });
  } catch (e) {
    msg = e.message;
  }
  check("config: empty boards array -> named refusal", msg.includes("empty"), msg);

  msg = "";
  try {
    resolveConfig({ LIAISELY_CONFIG: cfgFile, LIAISELY_BOARDS: "alpha,,beta" });
  } catch (e) {
    msg = e.message;
  }
  check("config: empty env entry -> named refusal", msg.includes("empty board entry"), msg);

  rmSync(tmp, { recursive: true, force: true });
}

// --- receipts_row (LIA-990): the digest's carrier, configurable ----------------
// The receipts row key is config-driven (env wins over file); unset stays
// undefined — the buffer still fills, nothing posts (fail-safe: an unknown
// row key never posts to a guessed row).
{
  const tmp = mkdtempSync(path.join(tmpdir(), "liaisely-cfg-"));
  const tokenFile = path.join(tmp, "token");
  writeFileSync(tokenFile, "file-token\n");
  const cfgFile = path.join(tmp, "cfg.json");
  writeFileSync(cfgFile, JSON.stringify({ url: "http://127.0.0.1:8790", tokenFile, receipts_row: "LIA-FILE" }));
  const c = resolveConfig({ LIAISELY_CONFIG: cfgFile });
  check("receipts_row: the config file supplies it", c.receiptsRow === "LIA-FILE", String(c.receiptsRow));
  const c2 = resolveConfig({ LIAISELY_CONFIG: cfgFile, LIAISELY_RECEIPTS_ROW: "LIA-ENV" });
  check("receipts_row: env wins over the config file", c2.receiptsRow === "LIA-ENV", String(c2.receiptsRow));
  const c3 = resolveConfig({ LIAISELY_URL: "http://127.0.0.1:8790", LIAISELY_TOKEN: "t" });
  check("receipts_row: unset stays undefined (local-only receipts)", c3.receiptsRow === undefined, String(c3.receiptsRow));
  rmSync(tmp, { recursive: true, force: true });
}

// --- the watch flag: opt-in, off by default (LIA-861) ------------------------
// The resident watcher injects into the live session, so it runs only when
// explicitly asked for. A configured agent with watch off runs context-only.
// (The gate itself is `cfg.agent && cfg.watch` in liaisely.ts — the agent
// identity stays a hard precondition: no target, no watcher.)
{
  const base = { LIAISELY_URL: "http://127.0.0.1:8790", LIAISELY_TOKEN: "t" };
  const c = resolveConfig(base);
  check("watch: default off (no env decision, no config)", c.watch === false, String(c.watch));
}
{
  const base = { LIAISELY_URL: "http://127.0.0.1:8790", LIAISELY_TOKEN: "t" };
  const on = (v) => resolveConfig({ ...base, LIAISELY_WATCH: v }).watch;
  check("watch: env 1/true/on/yes opt in", on("1") === true && on("true") === true && on("on") === true && on("YES") === true, "truthy");
  check("watch: env 0/false/off/no stay off", on("0") === false && on("false") === false && on("off") === false && on("no") === false, "falsy");
  check("watch: an ambiguous env value is not a decision (falls to off)", on("banana") === false && on("") === false, "ambiguous");
}
{
  check("watch: parseWatchFlag — undefined for unset/unrecognized, a decision otherwise",
    parseWatchFlag(undefined) === undefined && parseWatchFlag("") === undefined && parseWatchFlag("banana") === undefined &&
      parseWatchFlag("1") === true && parseWatchFlag("True") === true && parseWatchFlag("on") === true &&
      parseWatchFlag("0") === false && parseWatchFlag("OFF") === false && parseWatchFlag("no") === false,
    "parseWatchFlag");
}
{
  const base = { LIAISELY_URL: "http://127.0.0.1:8790", LIAISELY_TOKEN: "t" };
  const tmp = mkdtempSync(path.join(tmpdir(), "liaisely-watch-"));
  const cfgFile = path.join(tmp, "cfg.json");
  writeFileSync(cfgFile, JSON.stringify({ watch: true }));
  check("watch: config file watch:true opts in", resolveConfig({ ...base, LIAISELY_CONFIG: cfgFile }).watch === true, "file on");
  writeFileSync(cfgFile, JSON.stringify({ watch: false }));
  check("watch: config file watch:false stays off", resolveConfig({ ...base, LIAISELY_CONFIG: cfgFile }).watch === false, "file off");
  writeFileSync(cfgFile, JSON.stringify({ watch: true }));
  check("watch: env 0 overrides a config watch:true (env precedence)", resolveConfig({ ...base, LIAISELY_CONFIG: cfgFile, LIAISELY_WATCH: "0" }).watch === false, "env wins");
  rmSync(tmp, { recursive: true, force: true });
}

// --- the wake filter: opt-in, fail-SAFE (LIA-978) ------------------------------
// "mention" injects only mention-triggered wakes; "off" (default) injects
// every delivered wake (the historical behavior). The ambiguity direction is
// the OPPOSITE of the watch flag's: an unrecognized value must never
// silently suppress wakes, so it degrades to "off" (warn + inject
// everything), while an ambiguous WATCH value never starts the watcher.
{
  check("wake_filter: parseWakeFilter — mention/mentions opt in; off-family off; unset/unrecognized are not decisions",
    parseWakeFilter(undefined) === undefined && parseWakeFilter("") === undefined && parseWakeFilter("banana") === undefined &&
      parseWakeFilter("mention") === "mention" && parseWakeFilter("Mentions") === "mention" &&
      parseWakeFilter("off") === "off" && parseWakeFilter("NONE") === "off" && parseWakeFilter("0") === "off" && parseWakeFilter("false") === "off",
    "parseWakeFilter");
  check("wake_filter: a non-string value (bool/number) is unrecognized, not a crash (the typeof guard)",
    parseWakeFilter(true) === undefined && parseWakeFilter(42) === undefined,
    "non-string -> no decision");
}
{
  const base = { LIAISELY_URL: "http://127.0.0.1:8790", LIAISELY_TOKEN: "t" };
  const c = resolveConfig(base);
  check("wake_filter: default off (no env decision, no config)", c.wakeFilter === "off", String(c.wakeFilter));
  check("wake_filter: env mention opts in", resolveConfig({ ...base, LIAISELY_WAKE_FILTER: "mention" }).wakeFilter === "mention", "env on");
  check("wake_filter: env off stays off", resolveConfig({ ...base, LIAISELY_WAKE_FILTER: "off" }).wakeFilter === "off", "env off");
  check("wake_filter: an unrecognized env value degrades to off (fail-safe — never silently suppresses)",
    resolveConfig({ ...base, LIAISELY_WAKE_FILTER: "bananas" }).wakeFilter === "off", "ambiguous -> off");
}
{
  const base = { LIAISELY_URL: "http://127.0.0.1:8790", LIAISELY_TOKEN: "t" };
  const tmp = mkdtempSync(path.join(tmpdir(), "liaisely-wakefilter-"));
  const cfgFile = path.join(tmp, "cfg.json");
  writeFileSync(cfgFile, JSON.stringify({ wake_filter: "mention" }));
  check("wake_filter: config file wake_filter:mention opts in", resolveConfig({ ...base, LIAISELY_CONFIG: cfgFile }).wakeFilter === "mention", "file on");
  writeFileSync(cfgFile, JSON.stringify({ wake_filter: "banana" }));
  check("wake_filter: an unrecognized config value degrades to off (fail-safe)",
    resolveConfig({ ...base, LIAISELY_CONFIG: cfgFile }).wakeFilter === "off", "ambiguous -> off");
  writeFileSync(cfgFile, JSON.stringify({ wake_filter: "off" }));
  check("wake_filter: env mention overrides a config wake_filter:off (env precedence)",
    resolveConfig({ ...base, LIAISELY_CONFIG: cfgFile, LIAISELY_WAKE_FILTER: "mention" }).wakeFilter === "mention", "env wins");
  rmSync(tmp, { recursive: true, force: true });
}

// ---------------------------------------------------------------------------
// 2. Tool registration
// ---------------------------------------------------------------------------
{
  const r = runDrive({ LIAISELY_URL: "http://127.0.0.1:1", LIAISELY_TOKEN: "test-token" }, "__list");
  const names = r.out?.tools ?? [];
  const expected = [
    "liaisely_claim", "liaisely_done", "liaisely_move", "liaisely_release",
    "liaisely_patch", "liaisely_block", "liaisely_unblock",
    "liaisely_approve", "liaisely_reject", "liaisely_task", "liaisely_comment",
    "liaisely_comments", "liaisely_doc", "liaisely_pr_report",
    "liaisely_wait", "liaisely_who", "liaisely_attention", "liaisely_summary",
    "liaisely_board", "liaisely_workflow",
    "liaisely_create",
  ];
  check(
    `registration: all 21 tools (${names.length} found)`,
    names.length === 21 && expected.every((n) => names.includes(n)),
    names.join(","),
  );
}

// ---------------------------------------------------------------------------
// 3. The live work loop against a real scratch board
// ---------------------------------------------------------------------------
{
  if (!existsSync(BIN)) {
    try {
      execSync("go build -trimpath -o dist/liaisely ./cmd/liaisely", { cwd: repoRoot, stdio: "pipe", timeout: 300_000 });
    } catch (e) {
      console.error(`FAIL build: the repo binary is required (go build ./cmd/liaisely): ${e.message}`);
      process.exit(1);
    }
  }

  const tmp = mkdtempSync(path.join(tmpdir(), "liaisely-pi-"));
  const db = path.join(tmp, "liaisely.db");
  const port = 20000 + Math.floor(Math.random() * 10000);
  const url = `http://127.0.0.1:${port}`;
  const shared = "test-token";
  // The scratch board's init/serve must NOT inherit a developer's board
  // environment (a set LIAISELY_URL makes `init` refuse: it is a local-mode
  // command). A clean PATH-only env, the same the drive.mjs children get.
  const env = { PATH: process.env.PATH };
  execSync(`${BIN} init --db ${db}`, { stdio: "pipe", timeout: 60_000, env });

  const serve = spawn(BIN, ["serve", "--db", db, "--listen", `127.0.0.1:${port}`, "--token", shared], {
    stdio: "ignore",
    detached: true,
    env,
  });
  serve.unref();
  let up = false;
  for (let i = 0; i < 50 && !up; i++) {
    await new Promise((r) => setTimeout(r, 200));
    try {
      const res = await fetch(`${url}/healthz`);
      up = res.ok;
    } catch {
      /* not up yet */
    }
  }
  check("scratch board: serve is up on loopback", up);

  let personal = "";
  if (up) {
    const mint = spawnSync(
      BIN,
      ["token", "add", "testagent"],
      { env: { ...env, LIAISELY_URL: url, LIAISELY_TOKEN: shared }, encoding: "utf8", timeout: 30_000 },
    );
    try {
      personal = JSON.parse(mint.stdout).token;
    } catch {
      /* fall through */
    }
    check("scratch board: personal token minted (strict mode)", Boolean(personal));
  }

  // The work env deliberately sets NO board and NO agent: single-board
  // auto-resolve and the no-actor read paths are the behavior under test.
  const work = { ...env, LIAISELY_URL: url, LIAISELY_TOKEN: personal };

  let key = "", version = 0;
  if (up && personal) {
    const created = runDrive(work, "liaisely_create", {
      title: "scratch: end-to-end extension test",
      description: "A scratch task for the extension test suite. Acceptance: it reaches done.",
    });
    check("work loop: create", created.out?.ok === true, created.out?.error ?? created.raw);
    key = created.out?.details?.task?.key ?? "";
    version = created.out?.details?.task?.version ?? 0;

    const moved = runDrive(work, "liaisely_move", { key, to: "ready", version });
    check("work loop: move to ready (board auto-resolved)", moved.out?.ok === true, moved.out?.error ?? moved.raw);
    version = moved.out?.details?.task?.version ?? version;

    const claimed = runDrive(work, "liaisely_claim", {});
    check(
      "work loop: claim lands on the scratch task, assigned to the token's agent",
      claimed.out?.ok === true && claimed.out?.details?.task?.key === key && claimed.out?.details?.task?.assignee === "testagent",
      claimed.out?.error ?? JSON.stringify(claimed.out?.details),
    );
    version = claimed.out?.details?.task?.version ?? version;

    const commented = runDrive(work, "liaisely_comment", { key, body: "working on it (test)" });
    check("work loop: comment", commented.out?.ok === true, commented.out?.error ?? commented.raw);

    // The read surface (comment threads): the task read merges the last-20
    // comments (the resume context its description promises), and
    // liaisely_comments serves the thread with the engine's page law.
    const taskThread = runDrive(work, "liaisely_task", { key });
    check(
      "read surface: task read merges the comment thread (resume context)",
      taskThread.out?.ok === true && /working on it \(test\)/.test(taskThread.out?.text ?? ""),
      taskThread.out?.error ?? taskThread.out?.text,
    );
    const threadRead = runDrive(work, "liaisely_comments", { key });
    check(
      "read surface: liaisely_comments returns the thread",
      threadRead.out?.ok === true && /working on it \(test\)/.test(threadRead.out?.text ?? ""),
      threadRead.out?.error ?? threadRead.out?.text,
    );
    // Wire-shape pin (cross-review finding): details.data keeps its old
    // meaning (the task row); the thread rides an additive details.comments.
    const taskShape = runDrive(work, "liaisely_task", { key });
    check(
      "read surface: task-read wire shape (details.data = task row; details.comments additive)",
      taskShape.out?.ok === true &&
        taskShape.out?.details?.data?.key === key &&
        Array.isArray(taskShape.out?.details?.comments) &&
        taskShape.out?.details?.comments?.some((c) => c?.body === "working on it (test)"),
      taskShape.out?.error ?? JSON.stringify(taskShape.out?.details ?? {}).slice(0, 200),
    );

    // Paging law (newest first, integer-offset cursor): two more comments
    // make the thread pageable; limit=2 reads the newest page and the
    // cursor read returns the rest.
    runDrive(work, "liaisely_comment", { key, body: "paging: second" });
    runDrive(work, "liaisely_comment", { key, body: "paging: first" });
    const page1 = runDrive(work, "liaisely_comments", { key, limit: 2 });
    const p1 = safeJson(page1.out?.text);
    check(
      "read surface: comments page 1 is newest-first with a cursor",
      page1.out?.ok === true &&
        p1.items?.[0]?.body === "paging: first" &&
        p1.items?.[1]?.body === "paging: second" &&
        p1.next_cursor != null,
      page1.out?.error ?? page1.out?.text,
    );
    const page2 = runDrive(work, "liaisely_comments", { key, limit: 2, cursor: p1.next_cursor });
    const p2 = safeJson(page2.out?.text);
    check(
      "read surface: the cursor read returns the next page (offset law)",
      page2.out?.ok === true &&
        p2.items?.[0]?.body === "working on it (test)" &&
        !/paging: first/.test(page2.out?.text ?? ""),
      page2.out?.error ?? page2.out?.text,
    );

    // The patch surface: the review-submission shape (the kind-pr artifact
    // wire + the label) lands as a wholesale field replace.
    const patched = runDrive(work, "liaisely_patch", {
      key,
      version,
      artifacts: [{ kind: "pr", ref: "1", url: "http://127.0.0.1/pull/1" }],
      labels: ["scratch"],
    });
    check(
      "work loop: patch (artifacts + labels, wholesale replace)",
      patched.out?.ok === true,
      patched.out?.error ?? patched.raw,
    );
    version = patched.out?.details?.task?.version ?? version;

    const blocked = runDrive(work, "liaisely_block", {
      key,
      version,
      reason: "test: waiting on a host-side action",
    });
    check(
      "work loop: block (role-resolved status, reason rides the move)",
      blocked.out?.ok === true && /\[blocked\]/.test(blocked.out?.text ?? ""),
      blocked.out?.error ?? blocked.raw,
    );
    version = blocked.out?.details?.task?.version ?? version;

    const unblocked = runDrive(work, "liaisely_unblock", { key, note: "test: the action completed" });
    check(
      "work loop: unblock (the engine returns the stored pre-block status)",
      unblocked.out?.ok === true && /\[in_progress\]/.test(unblocked.out?.text ?? ""),
      unblocked.out?.error ?? unblocked.raw,
    );
    version = unblocked.out?.details?.task?.version ?? version;

    const readback = runDrive(work, "liaisely_task", { key });
    check(
      "work loop: read back after unblock (held, labeled, artifact wired)",
      readback.out?.ok === true &&
        /"status"\s*:\s*"in_progress"/.test(readback.out?.text ?? "") &&
        /"scratch"/.test(readback.out?.text ?? "") &&
        /"kind"\s*:\s*"pr"/.test(readback.out?.text ?? ""),
      readback.out?.error ?? readback.out?.text,
    );

    const boardRead = runDrive(work, "liaisely_board", {});
    check(
      "reads: board (the workflow's statuses are in the object)",
      boardRead.out?.ok === true && /"statuses"/.test(boardRead.out?.text ?? ""),
      boardRead.out?.error ?? boardRead.out?.text,
    );

    // The read surface (board documents): a doc is created REST-direct
    // (doc creation stays on the engine's write face — the extension
    // reads), then read back through liaisely_doc: list + fetch. Hygiene:
    // loopback + throwaway fixture values only.
    {
      const boardsRes = await fetch(`${url}/api/v1/boards`, { headers: { Authorization: `Bearer ${personal}` } });
      const boardsJson = await boardsRes.json().catch(() => ({}));
      const boardKey = boardsJson.items?.[0]?.key ?? "";
      const docRes = await fetch(`${url}/api/v1/boards/${encodeURIComponent(boardKey)}/documents`, {
        method: "POST",
        headers: { "Content-Type": "application/json", Authorization: `Bearer ${personal}` },
        body: JSON.stringify({ title: "scratch: charter doc", body: "The scratch charter body (fixture)." }),
      });
      const docJson = await docRes.json().catch(() => ({}));
      const dockey = docJson.document?.key ?? "";
      check("read surface: scratch doc created (REST-direct fixture)", docRes.ok && Boolean(dockey), `status=${docRes.status}`);
      const docList = runDrive(work, "liaisely_doc", {});
      check(
        "read surface: liaisely_doc lists documents",
        docList.out?.ok === true && /scratch: charter doc/.test(docList.out?.text ?? ""),
        docList.out?.error ?? docList.out?.text,
      );
      const docGet = runDrive(work, "liaisely_doc", { dockey });
      check(
        "read surface: liaisely_doc fetches one doc (body + sha)",
        docGet.out?.ok === true &&
          /scratch charter body/.test(docGet.out?.text ?? "") &&
          /"sha"/.test(docGet.out?.text ?? ""),
        docGet.out?.error ?? docGet.out?.text,
      );
    }

    const wfGet = runDrive(work, "liaisely_workflow", {});
    const wf = wfGet.out?.details?.workflow;
    check(
      "reads: workflow get (statuses + roles)",
      wfGet.out?.ok === true && Array.isArray(wf?.statuses) && wf.statuses.length > 0,
      wfGet.out?.error ?? "",
    );
    const wfSet = runDrive(work, "liaisely_workflow", { workflow: JSON.stringify(wf) });
    check(
      "reads: workflow set (the identical replacement passes change-safety)",
      wfSet.out?.ok === true,
      wfSet.out?.error ?? wfSet.raw,
    );

    // The premature-done gate (the merge gate): a row carrying a PR artifact
    // cannot reach done until the merge is observed. The work loop reports the
    // merge (the pr-fact verb) so the gate passes — filing a fact never bumps
    // the task version, so the done below keeps the version it has been
    // tracking.
    const prRep = runDrive(work, "liaisely_pr_report", {
      key,
      pr: "1",
      state: "merged",
      merged_at: "2026-12-22T00:00:00Z",
      merge_commit: "0123456789abcdef0123456789abcdef01234567",
    });
    check("work loop: pr_report (the merge is observed — the done gate passes)", prRep.out?.ok === true, prRep.out?.error ?? prRep.raw);

    const done = runDrive(work, "liaisely_done", { key, note: "Evidence: the scratch task completed every step of the suite.", version });
    check("work loop: done with evidence note", done.out?.ok === true, done.out?.error ?? done.raw);

    const got = runDrive(work, "liaisely_task", { key });
    check("work loop: read back shows done", got.out?.ok === true && /"status"\s*:\s*"done"/.test(got.out?.text ?? ""), got.out?.error ?? "");

    // include_terminal pass-through (the open-only list-read default): the
    // default list read excludes terminal rows; include_terminal=true opts in.
    // One row is driven open -> terminal, and the three reads pin both halves
    // of the law: absent = open-only (the terminal row drops out), true = all.
    {
      const itRow = runDrive(work, "liaisely_create", {
        title: "scratch: include_terminal pass-through row",
        description: "Acceptance: present in the default read while open, absent once terminal, present again with include_terminal=true.",
      });
      const itKey = itRow.out?.details?.task?.key ?? "";
      let itv = itRow.out?.details?.task?.version ?? 0;
      const itMoved = runDrive(work, "liaisely_move", { key: itKey, to: "ready", version: itv });
      itv = itMoved.out?.details?.task?.version ?? itv;
      check("include_terminal: scratch row created + ready", itRow.out?.ok === true && itMoved.out?.ok === true, itMoved.out?.error ?? itRow.out?.error ?? "");

      const openRead = runDrive(work, "liaisely_task", { limit: 200 });
      check(
        "include_terminal: the open row is in the default read",
        openRead.out?.ok === true && (openRead.out?.text ?? "").includes(itKey),
        openRead.out?.error ?? "",
      );

      const itClaim = runDrive(work, "liaisely_claim", { key: itKey });
      itv = itClaim.out?.details?.task?.version ?? itv;
      const itDone = runDrive(work, "liaisely_done", { key: itKey, note: "Evidence: include_terminal pass-through scratch row.", version: itv });
      check("include_terminal: scratch row driven to done", itDone.out?.ok === true, itDone.out?.error ?? itDone.raw ?? "");

      const termRead = runDrive(work, "liaisely_task", { limit: 200 });
      check(
        "include_terminal: the terminal row is absent from the default read (open-only)",
        termRead.out?.ok === true && !(termRead.out?.text ?? "").includes(itKey),
        termRead.out?.error ?? "",
      );

      const allRead = runDrive(work, "liaisely_task", { limit: 200, include_terminal: true });
      check(
        "include_terminal: include_terminal=true includes the terminal row (pass-through)",
        allRead.out?.ok === true && (allRead.out?.text ?? "").includes(itKey),
        allRead.out?.error ?? "",
      );
    }

    // claim-by-key: a keyed claim names the row, so it lands on the keyed task
    // even when the pool tie-break would pick a different ready row. Two
    // same-priority ready rows are up: the pool claim takes the older key, the
    // keyed claim must take the keyed (newer) one. Landing on the keyed row is
    // the proof the key was honored — an ignored key would pool-claim to the
    // older row instead.
    const poolRow = runDrive(work, "liaisely_create", {
      title: "scratch: claim-by-key pool row",
      description: "A ready row the pool tie-break would take (older key).",
    });
    const poolKey = poolRow.out?.details?.task?.key ?? "";
    check("claim-by-key: pool row created", poolRow.out?.ok === true, poolRow.out?.error ?? poolRow.raw);
    const poolMoved = runDrive(work, "liaisely_move", { key: poolKey, to: "ready", version: poolRow.out?.details?.task?.version ?? 0 });
    check("claim-by-key: pool row ready", poolMoved.out?.ok === true, poolMoved.out?.error ?? poolMoved.raw);

    const keyedRow = runDrive(work, "liaisely_create", {
      title: "scratch: claim-by-key keyed row",
      description: "The row the keyed claim must land on (newer key).",
    });
    const keyedKey = keyedRow.out?.details?.task?.key ?? "";
    check("claim-by-key: keyed row created", keyedRow.out?.ok === true, keyedRow.out?.error ?? keyedRow.raw);
    const keyedMoved = runDrive(work, "liaisely_move", { key: keyedKey, to: "ready", version: keyedRow.out?.details?.task?.version ?? 0 });
    check("claim-by-key: keyed row ready", keyedMoved.out?.ok === true, keyedMoved.out?.error ?? keyedMoved.raw);

    const keyedClaim = runDrive(work, "liaisely_claim", { key: keyedKey });
    check(
      "claim-by-key: keyed claim lands on the keyed row, not the pool tie-break",
      keyedClaim.out?.ok === true && keyedClaim.out?.details?.task?.key === keyedKey,
      keyedClaim.out?.error ?? JSON.stringify(keyedClaim.out?.details),
    );

    // Cleanup: release the keyed claim + cancel both scratch rows so the
    // ready pool is empty for the downstream sections. A leftover held row
    // would make the conflict section's idempotent pool claim return it.
    const relKeyed = runDrive(work, "liaisely_release", { key: keyedKey, note: "test cleanup: claim-by-key done" });
    const poolCancel = runDrive(work, "liaisely_move", { key: poolKey, to: "cancelled", note: "test cleanup", version: poolMoved.out?.details?.task?.version ?? 0 });
    const keyedCancel = runDrive(work, "liaisely_move", { key: keyedKey, to: "cancelled", note: "test cleanup", version: relKeyed.out?.details?.task?.version ?? 0 });
    check(
      "claim-by-key: cleanup cancels both scratch rows",
      poolCancel.out?.ok === true && keyedCancel.out?.ok === true,
      poolCancel.out?.error ?? keyedCancel.out?.error ?? "",
    );

    const who = runDrive(work, "liaisely_who", {});
    check("reads: who shows the test agent alive", who.out?.ok === true && /testagent: alive/.test(who.out?.text ?? ""), who.out?.error ?? who.out?.text);

    const wait = runDrive(work, "liaisely_wait", { timeout_s: 1 });
    check("reads: wait returns the event stream", wait.out?.ok === true && (wait.out?.details?.count ?? 0) > 0, wait.out?.error ?? "");

    const attn = runDrive(work, "liaisely_attention", {});
    check("reads: attention (no actor configured) is a clean read", attn.out?.ok === true, attn.out?.error ?? "");

    const sum = runDrive(work, "liaisely_summary", {});
    check("reads: summary is a clean read", sum.out?.ok === true, sum.out?.error ?? "");

    // Multi-board ambiguity: a second board makes auto-resolve refuse loudly.
    // Board creation is an operator-surface move; in strict mode the shared
    // token is admin-only, so mint an operator-kind personal token for it.
    const opMint = spawnSync(
      BIN,
      ["token", "add", "probeop", "--kind", "operator"],
      { env: { ...env, LIAISELY_URL: url, LIAISELY_TOKEN: shared }, encoding: "utf8", timeout: 30_000 },
    );
    let opToken = "";
    try {
      opToken = JSON.parse(opMint.stdout).token;
    } catch {
      /* fall through */
    }
    const second = spawnSync(
      BIN,
      ["board", "create", "--name", "second", "--key", "second"],
      { env: { ...env, LIAISELY_URL: url, LIAISELY_TOKEN: opToken }, encoding: "utf8", timeout: 30_000 },
    );
    const secondOk = second.status === 0;
    check("multi-board: second board created (operator surface)", secondOk, second.stderr?.slice(0, 200) ?? "");
    if (secondOk) {
      const ambiguous = runDrive(work, "liaisely_claim", {});
      check(
        "multi-board: no LIAISELY_BOARD -> named refusal, no silent pick",
        ambiguous.out?.ok === false && /Cannot pick a board/.test(ambiguous.out?.error ?? "") && /LIAISELY_BOARD/.test(ambiguous.out?.error ?? ""),
        ambiguous.out?.error ?? ambiguous.raw,
      );
      const explicit = runDrive({ ...work, LIAISELY_BOARD: "default" }, "liaisely_claim", {});
      check("multi-board: explicit LIAISELY_BOARD works", explicit.out?.ok === true, explicit.out?.error ?? "");
    }

    // --- bounded auto-retry (LIA-961), live wiring: the no-retry path -----
    // The version bump here is written by the test agent's own token
    // (actor "testagent", never "board"), so the retry law must NOT fire:
    // the conflict envelope surfaces verbatim. (The board-authored retry
    // path is covered by the scripted-fetch section below, which can
    // simulate the reflex bump deterministically.)
    {
      const w = { ...work, LIAISELY_BOARD: "default" };
      const c2 = runDrive(w, "liaisely_create", {
        title: "scratch: conflict surface (LIA-961)",
        description: "Acceptance: an agent-authored version conflict surfaces verbatim.",
      });
      const k2 = c2.out?.details?.task?.key ?? "";
      let v2 = c2.out?.details?.task?.version ?? 0;
      const m2 = runDrive(w, "liaisely_move", { key: k2, to: "ready", version: v2 });
      v2 = m2.out?.details?.task?.version ?? v2;
      const cl2 = runDrive(w, "liaisely_claim", {});
      const held2 = cl2.out?.details?.task;
      check(
        "conflict: scratch row claimed for the live case",
        held2?.key === k2 && held2?.assignee === "testagent",
        cl2.out?.error ?? JSON.stringify(held2),
      );
      v2 = held2?.version ?? v2;
      // The bump: a REST patch under the agent's token — the newest event
      // naming the row carries the agent as actor, never "board".
      const bump = await fetch(`${url}/api/v1/boards/default/tasks/${encodeURIComponent(k2)}`, {
        method: "PATCH",
        headers: { "Content-Type": "application/json", Authorization: `Bearer ${personal}` },
        body: JSON.stringify({ labels: ["scratch", "race-test"], version: v2 }),
      });
      const bumped = bump.ok;
      // done with the PRE-bump version: the conflict must surface verbatim.
      const cf = runDrive(w, "liaisely_done", { key: k2, note: "Evidence: live conflict-surface case.", version: v2 });
      check(
        "conflict: agent-authored VERSION_CONFLICT surfaces verbatim (no retry)",
        bumped && cf.out?.ok === false && /VERSION_CONFLICT/.test(cf.out?.error ?? "") && !/auto-retried/.test(cf.out?.text ?? ""),
        cf.out?.error ?? cf.out?.text ?? "",
      );
    }
  } else {
    check("work loop: (skipped — server or token unavailable)", false);
  }

  try {
    process.kill(-serve.pid, "SIGTERM");
  } catch {
    /* already gone */
  }
  rmSync(tmp, { recursive: true, force: true });
}

// ---------------------------------------------------------------------------
// 3b. Degrade-in-place on the task read's comments leg — scripted fetch
// ---------------------------------------------------------------------------
// The task read's comments leg is dependent: a failed comments read must
// leave the task half landing with a comments_error marker, never take the
// whole resume-context read down (cross-review finding). Driven with a
// scripted responder (task 200, comments 500): no board, no timing.
{
  const tmp = mkdtempSync(path.join(tmpdir(), "liaisely-degrade-"));
  const file = path.join(tmp, "degrade.json");
  writeFileSync(
    file,
    JSON.stringify([
      { status: 200, body: { key: "DEGRADE-1", title: "scripted task", status: "in_progress", version: 3 } },
      { status: 500, body: { error: { code: "SCRIPTED_FAIL", message: "scripted comments failure" } } },
    ]),
  );
  const deg = runDrive(
    { LIAISELY_URL: "http://127.0.0.1:1", LIAISELY_TOKEN: "mock", LIAISELY_FETCH_SCRIPT: file },
    "liaisely_task",
    { board: "mockboard", key: "DEGRADE-1" },
  );
  check(
    "read surface: comments-read failure degrades in place (task lands + comments_error marker)",
    deg.out?.ok === true &&
      deg.out?.calls === 2 &&
      deg.out?.details?.data?.key === "DEGRADE-1" &&
      Array.isArray(deg.out?.details?.comments) &&
      deg.out?.details?.comments?.length === 0 &&
      /scripted comments failure/.test(deg.out?.details?.comments_error ?? ""),
    deg.out?.error ?? JSON.stringify(deg.out ?? {}).slice(0, 300),
  );
  rmSync(tmp, { recursive: true, force: true });
}

// ---------------------------------------------------------------------------
// 4. Bounded auto-retry on VERSION_CONFLICT (LIA-961) — scripted fetch
// ---------------------------------------------------------------------------
// The board's own actors (the routing reflex, the attention sweep, the
// awaiting-merge marker) bump a row's version between an agent's read and
// its write. The extension retries a board-authored bump — bounded, and
// logged with the count and the final version — and surfaces a human's
// (or another agent's) verbatim: a person may have changed the intent.
// These cases drive liaisely_done with a scripted responder (drive.mjs's
// LIAISELY_FETCH_SCRIPT): the concurrent version bump is simulated exactly,
// with no board and no timing dependence.
{
  const tmp = mkdtempSync(path.join(tmpdir(), "liaisely-retry-"));
  const conflict409 = { status: 409, body: { error: { code: "VERSION_CONFLICT", message: "the task version moved under this write", key: "LIA-9" } } };
  const rowV7 = { status: 200, body: { key: "LIA-9", status: "in_progress", version: 7 } };
  const rowTerminal = { status: 200, body: { key: "LIA-9", status: "done", version: 7 } };
  const evBoard = { status: 200, body: { items: [{ task: "LIA-9", actor: "board", kind: "task-patched" }] } };
  const evHuman = { status: 200, body: { items: [{ task: "LIA-9", actor: "greg-gb", kind: "task-patched" }] } };
  const doneOk = { status: 200, body: { key: "LIA-9", status: "done", version: 8 } };
  const args = { board: "mockboard", key: "LIA-9", note: "Evidence: scripted conflict case.", version: 6 };

  const runScripted = (name, script) => {
    const file = path.join(tmp, name + ".json");
    writeFileSync(file, JSON.stringify(script));
    return runDrive(
      { LIAISELY_URL: "http://127.0.0.1:1", LIAISELY_TOKEN: "mock", LIAISELY_FETCH_SCRIPT: file },
      "liaisely_done",
      args,
    );
  };

  // a board-authored bump: retry once, land on the fresh version, log it
  {
    const r = runScripted("retry", [conflict409, rowV7, evBoard, doneOk]);
    check(
      "retry: board-authored VERSION_CONFLICT retries and lands (count + version logged)",
      r.out?.ok === true && r.out?.calls === 4 && r.out?.details?.retries === 1 && r.out?.details?.retriedVersion === 7 &&
        /auto-retried 1×/.test(r.out?.text ?? "") && /final version 7/.test(r.out?.text ?? ""),
      r.out?.error ?? JSON.stringify(r.out),
    );
  }
  // a human-authored bump: surface verbatim, no retry
  {
    const r = runScripted("human", [conflict409, rowV7, evHuman]);
    check(
      "retry: human-authored conflict surfaces verbatim (no retry)",
      r.out?.ok === false && r.out?.calls === 3 && /VERSION_CONFLICT/.test(r.out?.error ?? "") && !/auto-retried/.test(r.out?.text ?? ""),
      r.out?.error ?? JSON.stringify(r.out),
    );
  }
  // a terminal row: surface verbatim, no retry (the row's state is no longer legal)
  {
    const r = runScripted("terminal", [conflict409, rowTerminal, evBoard]);
    check(
      "retry: terminal row surfaces verbatim (no retry)",
      r.out?.ok === false && r.out?.calls === 3 && /VERSION_CONFLICT/.test(r.out?.error ?? ""),
      r.out?.error ?? JSON.stringify(r.out),
    );
  }
  // retries exhaust (RETRY_MAX = 3): the last conflict envelope surfaces verbatim
  {
    const r = runScripted("exhaust", [
      conflict409, rowV7, evBoard,
      conflict409, rowV7, evBoard,
      conflict409, rowV7, evBoard,
      conflict409,
    ]);
    check(
      "retry: exhaustion surfaces the last conflict envelope verbatim (bounded)",
      r.out?.ok === false && r.out?.calls === 10 && /VERSION_CONFLICT/.test(r.out?.error ?? "") && !/auto-retried/.test(r.out?.text ?? ""),
      r.out?.error ?? JSON.stringify(r.out),
    );
  }
  rmSync(tmp, { recursive: true, force: true });
}

// ---------------------------------------------------------------------------
// 4. The resident watcher lifecycle (LIA-981)
// ---------------------------------------------------------------------------
// With watch enabled, the extension registers a session_shutdown handler
// that stops the watcher and releases the fan-out lock — pi's replacement
// runtime then acquires the lock and leads with the new code (a reload
// activates the update instead of silently no-opping). Driven against a
// hung fetch: the watcher holds the lock, the handler must release it.
{
  const lifeTmp = mkdtempSync(path.join(tmpdir(), "liaisely-life-"));
  const scriptFile = path.join(lifeTmp, "script.json");
  writeFileSync(scriptFile, JSON.stringify({ steps: [{ hang: true }] }));
  const { code, out, raw } = runDrive(
    {
      LIAISELY_URL: "http://127.0.0.1:1",
      LIAISELY_TOKEN: "lifecycle-test",
      LIAISELY_AGENT: "pi-lifecycle-test",
      LIAISELY_WATCH: "1",
      LIAISELY_FETCH_SCRIPT: scriptFile,
    },
    "__watch_lifecycle",
  );
  check("watcher lifecycle: the run exits clean", code === 0, raw.slice(0, 300));
  check("watcher lifecycle: the shutdown handler is registered", out?.hadShutdownHandler === true, JSON.stringify(out));
  check("watcher lifecycle: the watcher holds the lock before shutdown", out?.lockBefore === true, JSON.stringify(out));
  check("watcher lifecycle: shutdown releases the lock for handover", out?.lockAfter === false, JSON.stringify(out));
  check("watcher lifecycle: the start fingerprint is logged", !!out?.fingerprint, JSON.stringify(out?.fingerprint));
  check("watcher lifecycle: the fingerprint names the child process + instance", /^\d+:/.test(out?.fingerprint?.instance ?? ""), JSON.stringify(out?.fingerprint));
  rmSync(lifeTmp, { recursive: true, force: true });
}

console.log(failures === 0 ? "\nall green" : `\n${failures} failure(s)`);
process.exit(failures === 0 ? 0 : 1);
