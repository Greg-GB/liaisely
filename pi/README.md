# The pi extension

First-class [pi coding-agent](https://www.npmjs.com/package/@earendil-works/pi-coding-agent) tools for the Liaisely board — the dogfood work loop as native tools instead of curl, codemode scripts, or an MCP sidecar. One file (`liaisely.ts`) plus its config resolver (`config.ts`); the board's REST face is the only dependency surface.

The board is the law: claims are atomic, `done` requires an evidence note, the review gate is enforced in the engine, and every refusal arrives as a canonical error envelope (`code` + `message`) that the tools surface verbatim.

## Install

The pi agent discovers extensions in `~/.pi/agent/extensions/` (one level deep). Two shapes work:

1. **Symlink this directory's file** (one source of truth — the recommended shape for a deployment that also has a repo checkout):

   ```sh
   ln -s /path/to/liaisely/pi/liaisely.ts ~/.pi/agent/extensions/liaisely.ts
   cd /path/to/liaisely/pi && npm install   # typebox resolves from here
   ```

2. **Copy the directory** (standalone, no repo checkout):

   ```sh
   mkdir -p ~/.pi/agent/extensions/liaisely
   cp liaisely.ts config.ts package.json ~/.pi/agent/extensions/liaisely/
   cd ~/.pi/agent/extensions/liaisely && npm install
   ```

   (A subdirectory needs an `index.ts`/`index.js` entry, or a `package.json` with a `pi.extensions` field naming it — rename `liaisely.ts` to `index.ts` for shape 2.)

3. **Deployment wrapper** (for a host where the extension dir and the repo live on different mounts, and per-deployment values must stay out of both the repo and the environment): a three-line file in the extensions dir that points `LIAISELY_CONFIG` at a config file on the deployment's own mount and re-exports the repo module unchanged:

   ```ts
   // ~/.pi/agent/extensions/liaisely.ts
   import init from "/path/to/liaisely/pi/liaisely.js";
   process.env.LIAISELY_CONFIG ??= "/path/to/config.json";
   export default init;
   ```

   The import hoists first, but the repo module only reads its config when pi calls the init function — so the env var set in the wrapper body is in time. The config file (e.g. `{"url", "boards", "board", "agent", "tokenFile"}`, mode 600) is where a deployment's values live; the `??=` keeps an explicitly-set env var winning.

A new pi session loads the extension at start; `/reload` picks it up mid-session.

## Configuration

**Env-only. There are no defaults and no hardcoded values** — every value comes from the environment (or an optional JSON config file), and a missing value is a fail-closed error that names the key.

| Variable | Required | Meaning |
|---|---|---|
| `LIAISELY_URL` | yes | Board server base URL, e.g. `http://<board-host>:8790` |
| `LIAISELY_TOKEN` | one of the three | The personal (locked-identity) token, as a value |
| `LIAISELY_TOKEN_FILE` | one of the three | Path to a file containing the token (the recommended secret home) |
| `LIAISELY_BOARD` | if >1 board | Default board key for the tools. Optional on a single-board server — it auto-resolves (the MCP face's convention) |
| `LIAISELY_BOARDS` | no | The watcher's watch list: comma-separated board keys, e.g. `liaisely,cursus` — one feed + channel per board under one lock. Defaults to `LIAISELY_BOARD` when unset |
| `LIAISELY_AGENT` | no | Agent identity; scopes the `actor` on `attention`/`summary` reads |
| `LIAISELY_CONFIG` | no | Path to a JSON file: `{"url", "boards", "board", "agent", "token", "tokenFile"}` — supplies any of the above; env wins per key |

A personal token is a locked identity: the board authenticates the caller as its owner, so no separate identity header is sent.

## The resident watcher

The extension also holds the board's long-poll for the life of the pi process (`watcher.ts`) — the engagement model's pi half (docs/dispatcher-engagement.md §8). On a wake addressed to the agent, the payload is injected into the live session (`pi.sendUserMessage`) and the agent acts on it in its next turn. It carries no board logic: the cursor law, the episode window (one session per wake episode), the restart law (a fresh watcher baselines past the board's history), and the fan-out lock (one poller per state dir — several pi sessions against one board deliver through exactly one) are all in the watcher, with their own suite (`test/watcher.test.mjs`).

The watcher serves MULTIPLE boards: `LIAISELY_BOARDS` (comma-separated) or `boards` in the config file is a list — one feed per board (its own cursor, baseline, and backoff), each registering its own (board, agent) channel, all polled concurrently under the ONE leader lock. The legacy single `board`/`LIAISELY_BOARD` still works (it becomes the one-element list); the legacy single-cursor file migrates: its position seeds every board's feed once (events at or below it are history, not wakes), then it is renamed aside. This matters because the board-scoped feed and the per-board channel registry make wakes on an unwatched board structurally unreachable — a workstream that moves boards must move its watch list, or pushes die silently: a real failure mode had the work move boards
while the watcher still served the old one, and every mention on the
new board landed not-reached.

The watcher starts only when `LIAISELY_AGENT` is set: without an agent identity it would hold a channel that matches no wake target — a hollow reachability proof — so it does not start. Set `LIAISELY_AGENT` to receive wakes.

The watcher also carries the opt-in wake filter (docs/dispatcher-engagement.md §8): `LIAISELY_WAKE_FILTER=mention` (or `wake_filter` in the config file) injects only wakes triggered by a mention on a real comment — carrier mentions (review assignment) and every other decision-law rung are suppressed at the session boundary, counted, and pull-visible. The `before_agent_start` hook renders the suppression count and the elected poller's identity each turn. An unrecognized value fails open: it warns and injects everything.

## The tools

Work loop:

| Tool | What it does |
|---|---|
| `liaisely_claim` | Claim the best ready task — or, with `key`, that specific task (the engine's per-task claim; `label`/`caps` are pool filters and do not apply). Idempotent: while you hold a task it returns that one and refreshes its TTL — your heartbeat. `task: null` = nothing ready |
| `liaisely_done` | Finish a held task with the evidence note (required) |
| `liaisely_move` | Move a task through the workflow law (`version` required; e.g. into `review`) |
| `liaisely_release` | Release a held row back to the ready pool (the mis-claim exit) |
| `liaisely_patch` | Amend a held row's fields without moving it: artifacts (the PR wire), priority, reviewer, labels, paths, due, title, description, risk (`version` required; lists are replaced wholesale). The review-submission shape |
| `liaisely_block` | Block a task with a reason (the status key is resolved from the board's workflow role — you never guess it) |
| `liaisely_unblock` | Unblock: the engine returns the row to its stored pre-block status (an optional note rides the event; no version) |

Review gate:

| Tool | What it does |
|---|---|
| `liaisely_approve` | Reviewer approves a task in review (`review -> done`; note required; self-approval refused) |
| `liaisely_reject` | Reviewer sends a task back to `in_progress` (note required) |
| `liaisely_pr_report` | Report the observed state of a task's referenced PR (the PR-fact verb): a state (`open`/`merged`/`closed`), a query-failure class, or your cross-review verdict (`pass`/`fail` + note). `pr` must match a `kind=pr` artifact; report exactly one observation. A merged/closed-unmerged transition wakes the assignee — the board never auto-closes the row |

Reads:

| Tool | What it does |
|---|---|
| `liaisely_task` | Read one task (text = merged `{task, comments}` pack — the resume context; `details.data` stays the task row, `details.comments` the thread additively; a failed comments read degrades in place with `details.comments_error`; the full thread pages through `liaisely_comments`) or list (status/assignee/label filters, cursor pagination) |
| `liaisely_comment` | Comment on a task thread; `at` emits a mention wake. Your own comments on a held task refresh its claim TTL |
| `liaisely_comments` | Read a comment thread: one page, newest first (the latest comment leads); default 50 / max 200, integer-offset cursor from `next_cursor` |
| `liaisely_doc` | Read board documents: list (creation order, newest last) or fetch one by `dockey` (title, body, sha, labels, revisions) — no wake carrying the body needed |
| `liaisely_wait` | Long-poll the activity log (`since`, `timeout_s` ≤ 55, kind/actor/task filters) — **how you wait for work; never poll in a loop** |
| `liaisely_who` | The roster: who is alive, what they hold. Any authenticated call refreshes your `last_seen` |
| `liaisely_attention` | The pending-decision window (review-gate, mention, `[ops]`-block, merge-gate) |
| `liaisely_summary` | The one-call board read: your active rows, the attention window, the roster, the counts |
| `liaisely_board` | The board object: name, key, the full workflow (statuses/roles, claim, review, auto-merge), counters |
| `liaisely_workflow` | Get the board's workflow, or replace it with a full workflow JSON (the engine's change-safety rules apply; agent-class edits to routing/sensitive-paths/auto-merge are refused) |

Filing:

| Tool | What it does |
|---|---|
| `liaisely_create` | Create a task (title + description with acceptance criteria; optional priority, labels, reviewer, parent) |

The work loop, the whole agent side:

```
liaisely_wait (for work)
  -> liaisely_claim           # heartbeat during long work (re-claim ~every 15 min)
  -> do the work
  -> liaisely_done (note)     # evidence: what proves the work is done
```

## Relationship to the MCP face

The board serves a 37-tool MCP face (streamable HTTP on the server, or `liaisely mcp` as a stdio bridge) for generic MCP clients. This extension is the curated subset an agent-in-a-loop actually needs, registered as native pi tools with prompt guidance baked in — no codemode indirection, no separate MCP client process. The long tail (`ask`, `task_handover`, `task_subtree_move`, `board_export`, `doc_*`, `note_*`, ...) stays on the CLI and the MCP face; add a tool here only when the loop needs it. `task_pr_report` was promoted here so a cross-review verdict or PR-state change is a first-class tool call, not a raw REST fallback.

## Tests

```sh
npm install
npm test
```

`test/extension.test.mjs` is a plain-node suite (no framework) that runs the hermes-suite pattern against a **real scratch board**: a temp DB, `liaisely serve` on loopback with a throwaway token. It covers the config resolver (fail-closed per missing key, config file, env precedence, bad JSON, unreadable token file), tool registration (all 21, render smoke), the single-board auto-resolve, the multi-board ambiguity refusal, and the full work loop end to end (create → ready → claim → comment → patch → block → unblock → done → verify, the comment-thread read with its paging law, the board-doc list + fetch, plus the board and workflow reads). It needs the repo binary (`dist/liaisely`); it builds one if Go is on PATH.
