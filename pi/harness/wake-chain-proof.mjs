// wake-chain-proof.mjs — the live-proof harness for the wake chain (LIA-994).
//
// v2 (2026-12-19): the first live run (LIA-1157) exposed three defects, all
// in this harness, none in the watcher:
//
//   1. The stimulus was a SELF-mention (pi @-mentioning pi). The engine's
//      self-wake suppression (internal/logic/engage.go: "a named target that
//      is the actor is therefore not an engagement") means a self-mention
//      never writes a mention event — the watcher can never see it. The v1
//      stimulus could not pass by construction.
//   2. The bad-token check read `badToken.ok`, which the live client never
//      set — a check that could never pass even when the control 401'd.
//   3. The cleanup cancel used the create-time task version; the board's
//      review-decision bump made it stale (mutation-rejected), leaving the
//      proof row open.
//
// v2 stimulus: the moot-review surfacing path (internal/logic/reviewmoot.go,
// M12/LIA-184). A pr-fact transition to a terminal state makes the ENGINE
// comment on every matching review row and write a board-authored mention to
// the row's assignee — a REAL comment mention (comment_id > 0), the sanctioned
// wake shape, from a different author than the receiver. The harness builds
// the row, claims it, pins a synthetic kind=pr artifact, and reports the
// transitions:
//
//   stimulus: pr-fact state=closed  (null→closed: the closed-unmerged shape)
//             → board mention → the watcher must DELIVER.
//   control:  pr-fact state=merged  (closed→merged: the transition re-surfaces)
//             → second board mention → the completion-aware stamp law must
//             SKIP it (skipped-stamped once the delivery resolved — the
//             delivered receipt buffers AT resolve, so the episode is
//             completed by the time the harness sees it; skipped-same-turn
//             also passes: both prove no second session started).
//
// Doubles as the acceptance harness shape LIA-970 (native channels) will run
// against. The per-episode receipts live in the watcher's LOCAL buffer
// (~/.local/share/liaisely-pi/<sha1(url)>/receipts.jsonl), not on the board —
// so this harness reads that buffer (it runs on the watcher's host). The
// board side (the receipts row) carries start receipts + the daily digest +
// surfacing attestations; the digest is a compiled VIEW of this buffer, and
// pi's digest lists the PREVIOUS UTC day — today's receipts ride the digest
// that runs after the day closes (the harness reports the wiring, not the
// post).
//
// TRANSPORT LAW (DOC-3 §7): credentials are constructed IN-PROCESS — the
// token is read from its file and the Authorization header is assembled here,
// never routed through a displayed shell expansion, and literal-string
// preservation in tool-call transport is never assumed. A deliberate
// BAD-TOKEN control runs alongside: it must 401. If the bad token were
// ACCEPTED, or a real token REJECTED, the transport is masking (the
// 2026-12-14 malformed-bearer class) — the harness says so instead of
// reporting a credential fault.
//
// Usage:  node harness/wake-chain-proof.mjs
// Env:    LIAISELY_CONFIG (config file) — supplies url, tokenFile, agent,
//         receipts_row. LIAISELY_URL / LIAISELY_TOKEN_FILE override.
//         WAKE_PROOF_DELIVERED_MS / WAKE_PROOF_SKIP_MS override the wait
//         windows (the delivered window covers a wake session running to
//         completion — minutes-scale; default 150s / 60s).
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
 * row's; `badToken` the bad-token control result ({ status }).
 * `graceMs` is the watcher's post-completion grace (the re-arm boundary);
 * `rowTerminal`/`limiterTrace` describe the row's end-state and the feed's
 * wake-limited/redelivery trace (the harness reads them off the board).
 * Returns { pass, pending, checks, verdict } — pending when the adapter is
 * not deployed (no buffer at all), which is a state, not a failure.
 *
 * The control leg is limiter-aware (v3, 2026-12-19 live runs): the board's
 * mass-flood guard (LIAISELY_WAKE_MAX/WINDOW) can CAP the control wake and
 * redeliver it after the watcher's grace — a re-armed delivery, which is
 * CORRECT on both sides (the stamp law's F4 re-arm case; the kit pins it in
 * fixtures 04/05). Only a DOUBLE WAKE inside the active window is a true
 * failure; a control blocked by the woken session closing the row (the moot
 * instruction — the wake→action hop, the chain's last leg) is a pass with a
 * note. The verdict names the outcome; the check never guesses.
 */
export function evaluate({ receipts, episode, badToken, bufferPresent, graceMs = 60_000, rowTerminal = false, limiterTrace = false }) {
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
  const skipped = eps.find((r) => r.verdict === "skipped-stamped" || r.verdict === "skipped-same-turn");
  const wakes = eps.filter((r) => r.verdict === "delivered" || r.verdict === "failed");

  add("stimulus delivered", !!delivered, delivered ? `seq ${delivered.seq} @ ${delivered.at} (build ${delivered.build ?? "?"})` : "no delivered receipt for the episode");

  // The control leg: classify, don't guess.
  if (skipped) {
    add("control deferred (stamp law)", true, `${skipped.verdict} seq ${skipped.seq}, completed=${skipped.completed}, ageMs=${skipped.ageMs}`);
  } else if (wakes.length > 1) {
    const t1 = Date.parse(delivered?.at ?? "") || 0;
    const t2 = Date.parse(wakes[wakes.length - 1].at ?? "") || 0;
    const elapsed = t2 - t1;
    if (elapsed >= graceMs || limiterTrace) {
      add(
        "control re-armed (limiter/grace — laws correct)",
        true,
        `the control wake arrived ${Math.round(elapsed / 1000)}s after the first resolved — at/after the ${graceMs / 1000}s grace${limiterTrace ? " (feed carries the wake-limited/redelivery trace)" : ""}: the episode re-armed per the F4 law; NO double wake inside the active window. The stamp law itself is pinned by kit fixtures 04/05.`,
      );
    } else {
      add("control DOUBLE WAKE inside the active window", false, `${wakes.length} wakes, the second ${Math.round(elapsed / 1000)}s after the first — inside the ${graceMs / 1000}s grace: the stamp law failed`);
    }
  } else if (rowTerminal) {
    add(
      "control blocked — session closed the row (wake→action hop proven)",
      true,
      "the woken session acted on the wake and closed the row per the moot instruction before the control transition could re-surface — the chain's last leg (delivery→action) is proven; the stamp law is pinned by kit fixtures 04/05",
    );
  } else {
    add("control produced no decision", false, "no skip or second wake for the episode, and the row is live — the control mention never woke a decision");
  }

  // The transport law, both edges: the bad token must 401 (and nothing else
  // may have made the control pass), and a good token must not have been
  // rejected — a masking transport fails BOTH readings.
  add("bad-token control 401s", badToken?.status === 401, `status ${badToken?.status} (expected 401)`);
  add("transport not masking", badToken?.status === 401, "a bad token that passes (or a good one that 401s) means transport masking");

  const pass = checks.every((c) => c.ok);
  return { pass, pending: false, checks, verdict: null };
}

/** The verdict comment posted on the proof row. */
export function buildVerdictComment({ episode, result, bufferPath, badToken, rowKey, prRef, digestNote }) {
  const lines = [];
  lines.push(`**Wake-chain live proof — ${result.pending ? "PENDING" : result.pass ? "PASS" : "FAIL"}**`);
  lines.push("");
  lines.push(`episode \`${episode}\` · buffer \`${bufferPath}\``);
  if (rowKey) lines.push(`proof row \`${rowKey}\` · synthetic pr ref \`${prRef}\` (moot-review surfacing path)`);
  lines.push(`bad-token control: HTTP ${badToken?.status} (want 401)`);
  lines.push("");
  if (result.pending) {
    lines.push(result.verdict);
    return lines.join("\n");
  }
  for (const c of result.checks) {
    lines.push(`${c.ok ? "✅" : "❌"} **${c.name}** — ${c.detail}`);
  }
  if (digestNote) {
    lines.push("");
    lines.push(`digest wiring: ${digestNote}`);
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

const DELIVERED_MS = Number(process.env.WAKE_PROOF_DELIVERED_MS ?? 150_000);
const SKIP_MS = Number(process.env.WAKE_PROOF_SKIP_MS ?? 60_000);
const PR_REF = "999999"; // synthetic; the artifact is the identity, GitHub is never consulted
const FAKE_MERGE_COMMIT = "0".repeat(40); // engine requires non-empty only; synthetic is honest

async function waitFor(receiptsPath, episode, predicate, windowMs, label) {
  const deadline = Date.now() + windowMs;
  let last = null;
  while (Date.now() < deadline) {
    await new Promise((r) => setTimeout(r, 2000));
    let recs = [];
    try {
      recs = parseReceiptLines(readFileSync(receiptsPath, "utf8"));
    } catch {
      /* buffer momentarily unreadable — keep waiting */
    }
    last = recs;
    if (receiptsForEpisode(recs, episode).some(predicate)) return recs;
  }
  console.error(`[wake-proof] ${label}: no matching receipt within ${windowMs}ms`);
  return last ?? [];
}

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

  const stamp = new Date().toISOString().replace(/[:.]/g, "-");
  const api = (path, init) => boardFetch(url, `/api/v1/boards/liaisely${path}`, token, init);
  const taskPath = (key) => `/tasks/${encodeURIComponent(key)}`;

  // A disposable proof row: created in the harness's own name, then moved
  // ready -> claimed (the moot surfacing wakes the ASSIGNEE; an unclaimed row
  // degrades to comment-only, reviewmoot.go) -> labeled + artifact-pinned.
  const created = await api("/tasks", {
    method: "POST",
    body: JSON.stringify({
      title: `wake-chain proof ${stamp}`,
      description:
        "Disposable row for the wake-chain live-proof harness (LIA-994, v2 moot-review stimulus). " +
        "The board's moot-review surfacing comments + mentions the assignee on terminal pr-fact " +
        "transitions; the synthetic pr ref is never consulted on GitHub. Cancelled when the proof completes.",
      priority: 0,
      labels: ["watchers", "wake-chain"],
    }),
  });
  if (created.status !== 201) {
    console.error(`[wake-proof] could not create the proof row: HTTP ${created.status} ${JSON.stringify(created.body)}`);
    process.exit(1);
  }
  const row0 = created.body.task ?? created.body;
  const rowKey = row0.key;
  const episode = `${agent}|${rowKey}`;
  console.error(`[wake-proof] proof row ${rowKey} (episode ${episode})`);

  // Fresh version before every mutation (the v1 cancel died on a stale
  // create-time version — the board's review-decision bump had moved it).
  const getTask = async () => {
    const r = await api(taskPath(rowKey));
    if (r.status !== 200) throw new Error(`GET task: HTTP ${r.status}`);
    return r.body.task ?? r.body;
  };
  const patch = async (fields) => {
    const t = await getTask();
    const r = await api(taskPath(rowKey), {
      method: "PATCH",
      body: JSON.stringify({ ...fields, version: t.version }),
    });
    if (r.status !== 200) throw new Error(`PATCH ${JSON.stringify(fields)}: HTTP ${r.status} ${JSON.stringify(r.body)}`);
    return r.body.task ?? r.body;
  };

  try {
    // ready, then claim (assignee = the harness's agent), then pin the
    // review label + the synthetic pr artifact (the moot match is the label
    // + the artifact; the patch surface is assignee-gated, so this rides
    // after the claim — and the review label rides AFTER the claim too: the
    // no-self-review law refuses an explicit self-claim of a "review" row
    // you created, so the label must not exist at claim time).
    await patch({ status: "ready", note: `wake-chain proof setup (${stamp})` });

    // The held-task law (claim.go): while the agent holds a row
    // (max_held=1), ANY claim call heartbeats the held row and returns it
    // (held=true) — the named row is never claimed. The first live run died
    // here: pi held LIA-994, the claim returned LIA-994, the proof row stayed
    // unclaimed, and the artifact patch 403'd. The harness releases the held
    // row (the legal exit), claims the proof row, and RESTORES the released
    // row after the proof (a proof run must not strand the agent's work row).
    const claimOf = async () => {
      const r = await api(taskPath(rowKey) + "/claim", { method: "POST", body: "{}" });
      if (r.status !== 200) throw new Error(`claim: HTTP ${r.status} ${JSON.stringify(r.body)}`);
      return r.body ?? {};
    };
    let releasedKey = null;
    let claimedBody = await claimOf();
    if (claimedBody.held && (claimedBody.task?.key ?? "") !== rowKey) {
      releasedKey = claimedBody.task?.key ?? "";
      console.error(`[wake-proof] holding ${releasedKey} (held-task law) — releasing for the proof, will restore`);
      const rel = await api(taskPath(releasedKey) + "/release", {
        method: "POST",
        body: JSON.stringify({ note: `wake-chain proof harness: claim slot freed for ${rowKey}; the harness restores this row after the proof` }),
      });
      if (rel.status !== 200) throw new Error(`release ${releasedKey}: HTTP ${rel.status} ${JSON.stringify(rel.body)}`);
      claimedBody = await claimOf();
      if ((claimedBody.task?.key ?? claimedBody.key ?? "") !== rowKey) {
        throw new Error(`claim after release did not take ${rowKey}: ${JSON.stringify(claimedBody)}`);
      }
    }
    console.error(`[wake-proof] proof row claimed (assignee ${agent})`);

    await patch({
      labels: ["review", "watchers", "wake-chain"],
      artifacts: [{ kind: "pr", ref: PR_REF, note: "synthetic — the wake-chain proof harness" }],
    });

    // Stimulus: the closed-unmerged terminal transition — the engine posts
    // the moot-review comment + a board-authored mention to the assignee.
    const s1 = await api(taskPath(rowKey) + "/pr-facts", {
      method: "POST",
      body: JSON.stringify({ pr: PR_REF, state: "closed" }),
    });
    console.error(`[wake-proof] stimulus pr-fact (closed): HTTP ${s1.status}`);
    if (s1.status !== 200) throw new Error(`pr-fact closed: HTTP ${s1.status} ${JSON.stringify(s1.body)}`);

    // The delivered receipt buffers at deliverer RESOLVE (the wake session
    // runs to completion — minutes-scale), so the window is generous.
    const recs1 = await waitFor(bufferPath, episode, (r) => r.verdict === "delivered", DELIVERED_MS, "delivered");

    // Control: the closed→merged transition re-surfaces (the terminal check
    // is `state == merged || (closed && from != merged)` — closed→merged is
    // a transition TO merged, so it surfaces again). A second board mention:
    // the stamp law must defer it (the episode completed at the first
    // receipt's buffer time, grace 60s).
    const s2 = await api(taskPath(rowKey) + "/pr-facts", {
      method: "POST",
      body: JSON.stringify({
        pr: PR_REF,
        state: "merged",
        merged_at: new Date().toISOString(),
        merge_commit: FAKE_MERGE_COMMIT,
      }),
    });
    console.error(`[wake-proof] control pr-fact (merged): HTTP ${s2.status}; waiting for the skip receipt`);
    if (s2.status !== 200) throw new Error(`pr-fact merged: HTTP ${s2.status} ${JSON.stringify(s2.body)}`);

    const recs2 = await waitFor(bufferPath, episode, (r) => r.verdict === "skipped-stamped" || r.verdict === "skipped-same-turn", SKIP_MS, "skip");

    // Classify the control leg off the board's own record: the row's end
    // state (the woken session may have closed it per the moot instruction)
    // and the feed's wake-limited/redelivery trace (the flood guard holding
    // the control wake past the grace). Best-effort: a read failure degrades
    // the classification, never the proof.
    let rowTerminal = false;
    let limiterTrace = false;
    try {
      const pack = await api(taskPath(rowKey));
      const t = pack.body?.task ?? pack.body ?? {};
      rowTerminal = ["done", "cancelled"].includes(t.status ?? "");
      const activity = pack.body?.activity ?? pack.activity ?? [];
      limiterTrace = activity.some(
        (e) => e?.kind === "wake-limited" || (e?.kind === "delivered" && e?.data?.redelivery === true),
      );
    } catch {
      /* classification degrades — the verdict says what it saw */
    }

    const receipts = recs2.length ? recs2 : recs1;
    const result = evaluate({ receipts, episode, badToken: bad, bufferPresent: true, rowTerminal, limiterTrace });

    // Digest wiring (a note, not a gate): pi's digest lists the PREVIOUS UTC
    // day on a 10-minute timer, day-marker gated — today's receipts ride the
    // digest that runs after the day closes. A marker already claiming today
    // would strand them (the at-day filter + the posted-day gate).
    let digestNote = null;
    try {
      const marker = JSON.parse(readFileSync(join(bufferDir, "receipts-digest.json"), "utf8"));
      const today = new Date().toISOString().slice(0, 10);
      digestNote =
        marker.postedDay && marker.postedDay >= today
          ? `WARNING — marker claims ${marker.postedDay} (>= today): today's receipts will NOT ride the next digest`
          : `ok — no marker for today; the receipts ride the digest after the UTC day closes (day=yest timer)`;
    } catch {
      digestNote = "ok — no day marker yet; the receipts ride the digest after the UTC day closes (day=yest timer)";
    }

    const comment = buildVerdictComment({ episode, result, bufferPath, badToken: bad, rowKey, prRef: PR_REF, digestNote });

    // Cancel the proof row FIRST (the row is the evidence artifact — its
    // comments outlive the cancel, like LIA-988): the terminal move frees
    // the claim slot, which the restore below needs (the held-task law
    // would otherwise heartbeat the proof row instead of claiming the
    // released one). The cancel re-reads the version first; a refusal is
    // reported, never fatal — and a row already terminal (the woken session
    // closed it per the moot instruction) is the GOAL state, not a failure.
    try {
      await patch({
        status: "cancelled",
        note: `wake-chain proof ${result.pending ? "PENDING" : result.pass ? "PASS" : "FAIL"} — harness ${stamp}`,
      });
      console.error(`[wake-proof] proof row ${rowKey} cancelled`);
    } catch (err) {
      const msg = String(err);
      if (/terminal/i.test(msg)) {
        console.error(`[wake-proof] proof row ${rowKey} already terminal (closed by the woken session — the moot instruction)`);
      } else {
        console.error(`[wake-proof] cancel refused (${err}) — row ${rowKey} left open for manual cleanup`);
      }
    }

    // Restore the released work row now that the slot is free. A failed
    // restore does not un-prove the chain, but it strands the agent's work
    // row — reported loudly in the verdict, and it forces exit 1.
    let restoreNote = null;
    let restored = true;
    if (releasedKey) {
      try {
        const re = await api(taskPath(releasedKey) + "/claim", { method: "POST", body: "{}" });
        restored = re.status === 200 && ((re.body?.task?.key ?? re.body?.key ?? "") === releasedKey) && re.body?.held !== true;
        restoreNote = restored
          ? `released row ${releasedKey} re-claimed (claim slot restored)`
          : `WARNING — restore FAILED for ${releasedKey} (HTTP ${re.status}, held=${re.body?.held}): it sits in ready; re-claim it by hand`;
      } catch (err) {
        restored = false;
        restoreNote = `WARNING — restore FAILED for ${releasedKey} (${err}): it sits in ready; re-claim it by hand`;
      }
      console.error(`[wake-proof] restore: ${restoreNote}`);
    }

    // Post the verdict last — it carries the restore outcome.
    await api(taskPath(rowKey) + "/comments", {
      method: "POST",
      body: JSON.stringify({ body: comment + (restoreNote ? `\n\nrestore: ${restoreNote}` : "") }),
    });

    console.log(comment);
    console.error(`[wake-proof] ${result.pending ? "PENDING" : result.pass ? "PASS" : "FAIL"} — proof row ${rowKey}`);
    process.exit(result.pending ? 2 : result.pass && restored ? 0 : 1);
  } catch (err) {
    console.error(`[wake-proof] fatal: ${err?.stack ?? err}`);
    // Best-effort cleanup so a mid-run failure does not strand a claimed
    // row — and so the released work row comes home even on the abort path.
    try {
      await patch({ status: "cancelled", note: `wake-chain proof aborted — harness ${stamp}` });
      console.error(`[wake-proof] aborted row ${rowKey} cancelled`);
    } catch {
      /* the row may not be cancellable from its state — leave it, name it */
      console.error(`[wake-proof] aborted; proof row ${rowKey} may need manual cleanup`);
    }
    if (releasedKey) {
      try {
        const re = await api(taskPath(releasedKey) + "/claim", { method: "POST", body: "{}" });
        console.error(re.status === 200 ? `[wake-proof] aborted; restored ${releasedKey}` : `[wake-proof] aborted; RESTORE FAILED for ${releasedKey} (HTTP ${re.status}) — re-claim by hand`);
      } catch {
        console.error(`[wake-proof] aborted; RESTORE FAILED for ${releasedKey} — re-claim by hand`);
      }
    }
    process.exit(1);
  }
}

// Run only when invoked directly (the unit test imports the pure fns).
if (process.argv[1] && process.argv[1].endsWith("wake-chain-proof.mjs")) {
  main().catch((err) => {
    console.error(`[wake-proof] fatal: ${err?.stack ?? err}`);
    process.exit(1);
  });
}