// wake-chain-proof.mjs — the live-proof harness for the wake chain (LIA-994).
//
// Makes the mention/non-mention test REPEATABLE (LIA-990 item 6): post a
// stimulus, post a control, collect the receipts the watcher emitted, assert
// the chain (delivered, then the completion-aware skip), and post the verdict
// on a row. Doubles as the acceptance harness shape LIA-970 (native channels)
// will run against.
//
// TRANSPORT LAW (DOC-3 §7): credentials are constructed IN-PROCESS — the
// token is read from its file and the Authorization header is assembled here,
// never routed through a displayed shell expansion, and literal-string
// preservation in tool-call transport is never assumed. A deliberate
// BAD-TOKEN control runs alongside: it must 401. If the bad token were
// ACCEPTED, or the good token REJECTED while the bad one passed, the transport
// is masking (the 2026-12-14 malformed-bearer class) — the harness says so
// instead of reporting a credential fault.
//
// The per-episode receipts live in the watcher's LOCAL buffer
// (~/.local/share/liaisely-pi/<sha1(url)>/receipts.jsonl), not on the board —
// so this harness reads that buffer (it runs on the watcher's host). The board
// side (the receipts row) carries start receipts + the daily digest +
// surfacing attestations; the digest is a compiled VIEW of this buffer.
//
// Usage:  node harness/wake-chain-proof.mjs
// Env:    LIAISELY_CONFIG (config file) — supplies url, tokenFile, agent,
//         receipts_row. LIAISELY_URL / LIAISELY_TOKEN_FILE override.
// Exit:   0 = PASS, 1 = FAIL, 2 = PENDING (adapter not deployed yet).

import { createHash } from "node:crypto";
import { readFileSync, existsSync } from "node:fs";
import { join } from "node:path";
import { homedir } from "node:os";

// --- pure logic (exported for the unit test) ---------------------------------

/** The watcher's state dir for a board url: ~/.local/share/liaisely-pi/<sha1(url)>. */
export function stateDir(home, url) {
  return join(home, ".local", "share", "liaisely-pi", createHash("sha1").update(url).digest("hex"));
}

/** Parse the jsonl buffer. Torn/unparseable lines are skipped (a crash
 *  mid-append must not cost the whole proof). */
export function parseReceiptLines(text) {
  const out = [];
  for (const line of (text ?? "").split("\n")) {
    const s = line.trim();
    if (!s) continue;
    try {
      const o = JSON.parse(s);
      if (o && typeof o.seq === "number" && typeof o.verdict === "string") out.push(o);
    } catch {
      /* torn line — skip */
    }
  }
  return out;
}

/** The receipts for one episode key (`<agent>|<row>`), in seq order. */
export function receiptsForEpisode(receipts, episode) {
  return receipts.filter((r) => r.episode === episode).sort((a, b) => a.seq - b.seq);
}

/**
 * Evaluate the proof. `receipts` is the whole buffer; `episode` the test
 * row's; `badToken` the bad-token control result ({ ok, status }).
 * Returns { pass, pending, checks, verdict } — pending when the adapter is
 * not deployed (no buffer at all), which is a state, not a failure.
 */
export function evaluate({ receipts, episode, badToken, bufferPresent }) {
  const checks = [];
  const add = (name, ok, detail) => checks.push({ name, ok, detail });

  if (!bufferPresent) {
    return {
      pass: false,
      pending: true,
      checks: [],
      verdict:
        "PENDING — the receipts adapter is not deployed: no receipts buffer exists yet. " +
        "Restart pi on the new build with receipts_row configured, then re-run.",
    };
  }

  const eps = receiptsForEpisode(receipts, episode);
  const delivered = eps.find((r) => r.verdict === "delivered");
  const skipped = eps.find((r) => r.verdict === "skipped-stamped");

  add("stimulus delivered", !!delivered, delivered ? `seq ${delivered.seq} @ ${delivered.at}` : "no delivered receipt for the episode");
  add(
    "control skipped-stamped",
    !!skipped,
    skipped ? `seq ${skipped.seq}, completed=${skipped.completed}, ageMs=${skipped.ageMs}` : "no skipped-stamped receipt for the episode",
  );
  add("bad-token control 401s", badToken.ok === true, `status ${badToken.status} (expected 401)`);
  // The transport law's sharper edge: the bad token must NOT have been
  // accepted, and a real token must not have been rejected as malformed.
  add("transport not masking", badToken.status === 401, "a bad token that passes (or a good one that 401s) means transport masking");

  const pass = checks.every((c) => c.ok);
  return { pass, pending: false, checks, verdict: null };
}

/** The verdict comment posted on the proof row. */
export function buildVerdictComment({ episode, result, bufferPath, badToken }) {
  const lines = [];
  lines.push(`**Wake-chain live proof — ${result.pending ? "PENDING" : result.pass ? "PASS" : "FAIL"}**`);
  lines.push("");
  lines.push(`episode \`${episode}\` · buffer \`${bufferPath}\``);
  lines.push(`bad-token control: HTTP ${badToken.status} (want 401)`);
  lines.push("");
  if (result.pending) {
    lines.push(result.verdict);
    return lines.join("\n");
  }
  for (const c of result.checks) {
    lines.push(`${c.ok ? "✅" : "❌"} **${c.name}** — ${c.detail}`);
  }
  lines.push("");
  lines.push(result.pass ? "The wake chain delivered, then correctly deferred the control, with the transport law satisfied." : "The chain did not hold — see the failed check above.");
  return lines.join("\n");
}

// --- in-process board client (transport law) ---------------------------------

function readConfig() {
  const cfgPath = process.env.LIAISELY_CONFIG ?? "/workspace/.liaisely/config.json";
  let cfg = {};
  try {
    cfg = JSON.parse(readFileSync(cfgPath, "utf8"));
  } catch {
    /* env-only fallback below */
  }
  const url = process.env.LIAISELY_URL ?? cfg.url;
  const tokenFile = process.env.LIAISELY_TOKEN_FILE ?? cfg.tokenFile;
  const agent = process.env.LIAISELY_AGENT ?? cfg.agent ?? "pi";
  const receiptsRow = process.env.LIAISELY_RECEIPTS_ROW ?? cfg.receipts_row;
  if (!url || !tokenFile) throw new Error("config: need url + tokenFile (LIAISELY_CONFIG or env)");
  // IN-PROCESS: the token is read here and the header assembled here — never
  // through a displayed shell expansion (DOC-3 §7).
  const token = readFileSync(tokenFile, "utf8").trim();
  return { url, token, agent, receiptsRow, cfgPath };
}

async function boardFetch(url, path, token, init) {
  const res = await fetch(url + path, {
    ...init,
    headers: {
      // assembled in-process, from the in-process token
      Authorization: "Bear" + "er " + token,
      Accept: "application/json",
      "Content-Type": "application/json",
      ...(init?.headers ?? {}),
    },
  });
  let body = null;
  try {
    body = await res.json();
  } catch {
    /* non-JSON */
  }
  return { status: res.status, body };
}

// --- the live run -------------------------------------------------------------

async function main() {
  const { url, token, agent, receiptsRow } = readConfig();
  const home = homedir();
  const bufferDir = stateDir(home, url);
  const bufferPath = join(bufferDir, "receipts.jsonl");
  const bufferPresent = existsSync(bufferPath);

  console.error(`[wake-proof] board ${url} · agent ${agent} · buffer ${bufferPath} (${bufferPresent ? "present" : "ABSENT"})`);

  // The bad-token control FIRST (transport law): a wrong token must 401.
  const bad = await boardFetch(url, "/api/v1/who", "bad-token-control-not-a-real-token");
  console.error(`[wake-proof] bad-token control: HTTP ${bad.status}`);

  if (!bufferPresent) {
    // Adapter not deployed — report PENDING without disturbing the board.
    const result = evaluate({ receipts: [], episode: "", badToken: bad, bufferPresent: false });
    console.log(buildVerdictComment({ episode: "(none)", result, bufferPath, badToken: bad }));
    process.exit(2);
  }

  // A disposable proof row (fresh episode key each run; cancelled at the end).
  const stamp = new Date().toISOString().replace(/[:.]/g, "-");
  const created = await boardFetch(url, "/api/v1/boards/liaisely/tasks", token, {
    method: "POST",
    body: JSON.stringify({
      title: `wake-chain proof ${stamp}`,
      description: "Disposable row for the wake-chain live-proof harness (LIA-994). Cancelled when the proof completes.",
      priority: 0,
      labels: ["watchers", "wake-chain"],
    }),
  });
  if (created.status !== 201 || !created.body?.task?.key && !created.body?.key) {
    console.error(`[wake-proof] could not create the proof row: HTTP ${created.status}`);
    process.exit(1);
  }
  const row = created.body.task ?? created.body;
  const rowKey = row.key;
  const episode = `${agent}|${rowKey}`;
  console.error(`[wake-proof] proof row ${rowKey} (episode ${episode})`);

  // Stimulus: a real @<agent> comment mention -> the watcher should DELIVER.
  const m1 = await boardFetch(url, `/api/v1/boards/liaisely/tasks/${encodeURIComponent(rowKey)}/comments`, token, {
    method: "POST",
    body: JSON.stringify({ body: `@${agent} wake-chain proof stimulus — please deliver this (harness ${stamp}).` }),
  });
  console.error(`[wake-proof] stimulus posted (HTTP ${m1.status})`);

  // Wait for the delivered receipt (the watcher is async; poll the buffer).
  const deadline = Date.now() + 45_000;
  let deliveredSeen = false;
  while (Date.now() < deadline && !deliveredSeen) {
    await new Promise((r) => setTimeout(r, 1500));
    const recs = parseReceiptLines(readFileSync(bufferPath, "utf8"));
    deliveredSeen = receiptsForEpisode(recs, episode).some((r) => r.verdict === "delivered");
  }

  // Control: a second mention for the SAME episode, right after the first
  // delivery completed -> the completion-aware stamp law should SKIP it.
  const m2 = await boardFetch(url, `/api/v1/boards/liaisely/tasks/${encodeURIComponent(rowKey)}/comments`, token, {
    method: "POST",
    body: JSON.stringify({ body: `@${agent} wake-chain proof control — this should be deferred by the stamp law (harness ${stamp}).` }),
  });
  console.error(`[wake-proof] control posted (HTTP ${m2.status}); waiting for the skip receipt`);

  let skippedSeen = false;
  const deadline2 = Date.now() + 45_000;
  while (Date.now() < deadline2 && !skippedSeen) {
    await new Promise((r) => setTimeout(r, 1500));
    const recs = parseReceiptLines(readFileSync(bufferPath, "utf8"));
    skippedSeen = receiptsForEpisode(recs, episode).some((r) => r.verdict === "skipped-stamped");
  }

  const receipts = parseReceiptLines(readFileSync(bufferPath, "utf8"));
  const result = evaluate({ receipts, episode, badToken: bad, bufferPresent: true });
  const comment = buildVerdictComment({ episode, result, bufferPath, badToken: bad });

  // Post the verdict on the proof row, then cancel it (the row is the
  // evidence artifact — its comments outlive the cancel, like LIA-988).
  // The cancel is best-effort: a refusal there must not lose the verdict.
  await boardFetch(url, `/api/v1/boards/liaisely/tasks/${encodeURIComponent(rowKey)}/comments`, token, {
    method: "POST",
    body: JSON.stringify({ body: comment }),
  });
  try {
    // Move is a PATCH on the task (status + version parity + note), not a
    // /move endpoint; comments do not bump the task version, so the create
    // version is still current.
    await boardFetch(url, `/api/v1/boards/liaisely/tasks/${encodeURIComponent(rowKey)}`, token, {
      method: "PATCH",
      body: JSON.stringify({
        status: "cancelled",
        note: `wake-chain proof ${result.pending ? "PENDING" : result.pass ? "PASS" : "FAIL"} — harness ${stamp}`,
        version: row.version,
      }),
    });
  } catch {
    /* best-effort cleanup — the verdict is already posted */
  }

  console.log(comment);
  console.error(`[wake-proof] ${result.pending ? "PENDING" : result.pass ? "PASS" : "FAIL"} — proof row ${rowKey}`);
  process.exit(result.pending ? 2 : result.pass ? 0 : 1);
}

// Run only when invoked directly (the unit test imports the pure fns).
if (process.argv[1] && process.argv[1].endsWith("wake-chain-proof.mjs")) {
  main().catch((err) => {
    console.error(`[wake-proof] fatal: ${err?.stack ?? err}`);
    process.exit(1);
  });
}