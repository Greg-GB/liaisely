// Drives one extension tool in a child process with a controlled environment.
//
// Usage: node drive.mjs <tool> [json-args]    (env: the LIAISELY_* vars)
// Special tool: "__list" prints the registered tool names.
//
// Output is a single JSON line: {ok, text?, details?, error?, calls?}.
// A child-process boundary per call keeps the module-level config fresh —
// the extension resolves its environment at load, like a real pi session.
//
// LIAISELY_FETCH_SCRIPT=<file> patches globalThis.fetch with a scripted
// responder (the LIA-961 conflict-retry tests drive a tool without a
// board). The file is an ordered list of {status, body} responses consumed
// one per fetch; an unexpected extra call fails loudly. The output's
// `calls` counts the fetches, so a test can assert no retry happened.
import path from "node:path";
import { fileURLToPath } from "node:url";
import { readFileSync, existsSync, rmSync, writeFileSync } from "node:fs";
import { createJiti } from "jiti";

const here = path.dirname(fileURLToPath(import.meta.url));
const jiti = createJiti(import.meta.url, { interopDefault: true });

let calls = 0;
const scriptPath = process.env.LIAISELY_FETCH_SCRIPT;
if (scriptPath) {
  const script = JSON.parse(readFileSync(scriptPath, "utf8"));
  globalThis.fetch = async () => {
    const step = script[calls];
    calls++;
    if (!step) throw new Error("fetch script exhausted — unexpected extra call");
    if (step.hang) return new Promise(() => {}); // a held long-poll: never resolves
    const body = JSON.stringify(step.body ?? {});
    return {
      ok: step.status >= 200 && step.status < 300,
      status: step.status,
      text: async () => body,
    };
  };
}

const ext = jiti(path.resolve(here, "../liaisely.ts"));
const init = ext.default ?? ext;

const tools = {};
const handlers = {};
const sent = [];
init({
  registerTool: (def) => { tools[def.name] = def; },
  on: (ev, h) => { handlers[ev] = h; },
  sendUserMessage: (msg) => { sent.push(msg); },
});

const [name, argsJson] = process.argv.slice(2);

if (name === "__watch_lifecycle") {
  // LIA-981: with watch enabled, the extension registers a
  // session_shutdown handler that stops the resident watcher and releases
  // the fan-out lock — pi's replacement runtime then acquires the lock and
  // leads with the new code (a reload activates the update instead of
  // silently no-opping). Driven against a hung fetch (a held long-poll):
  // the watcher acquires the lock, blocks in onePoll, and the shutdown
  // handler must release it. The start fingerprint in the debug log is the
  // proof surface a reload handover leaves behind.
  const { resolveConfig } = jiti(path.resolve(here, "../config.ts"));
  const { stateDirFor } = jiti(path.resolve(here, "../watcher.ts"));
  const cfg = resolveConfig(process.env);
  const stateDir = stateDirFor(undefined, cfg.url);
  const lockDir = path.join(stateDir, "watcher.lock");
  await new Promise((r) => setTimeout(r, 80)); // let the first loop iteration run
  const lockBefore = existsSync(lockDir);
  let fingerprint = null;
  try {
    const log = readFileSync(path.join(stateDir, "watcher-debug.log"), "utf8");
    for (const line of log.split("\n")) {
      if (!line) continue;
      const e = JSON.parse(line);
      if (e.start) fingerprint = e.start;
    }
  } catch {
    /* no log yet */
  }
  const hadShutdownHandler = typeof handlers.session_shutdown === "function";
  if (hadShutdownHandler) await handlers.session_shutdown({ reason: "reload" });
  await new Promise((r) => setTimeout(r, 30));
  const lockAfter = existsSync(lockDir);
  rmSync(stateDir, { recursive: true, force: true });
  console.log(JSON.stringify({
    ok: lockBefore && !lockAfter && hadShutdownHandler && !!fingerprint,
    lockBefore,
    lockAfter,
    hadShutdownHandler,
    fingerprint,
    handlers: Object.keys(handlers),
    calls,
  }));
  process.exit(0);
}

if (name === "__list") {
  console.log(JSON.stringify({ ok: true, tools: Object.keys(tools), calls }));
  process.exit(0);
}

const tool = tools[name];
if (!tool) {
  console.log(JSON.stringify({ ok: false, error: `no such tool: ${name}`, calls }));
  process.exit(2);
}

try {
  const r = await tool.execute("drive", argsJson ? JSON.parse(argsJson) : {}, undefined);
  console.log(JSON.stringify({ ok: true, text: r.content[0].text, details: r.details ?? null, calls }));
} catch (e) {
  console.log(JSON.stringify({ ok: false, error: e.message, calls }));
  process.exit(1);
}
