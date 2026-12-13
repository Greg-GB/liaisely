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
import { readFileSync } from "node:fs";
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
init({ registerTool: (def) => { tools[def.name] = def; } });

const [name, argsJson] = process.argv.slice(2);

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
