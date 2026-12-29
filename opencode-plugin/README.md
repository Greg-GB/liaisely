# The OpenCode plugin

Per-turn board context for OpenCode: a native V2 plugin that fetches the board state over REST once per turn and pushes a compact block into the model's system context — the board's truth, not a wire trace. It complements the dispatcher: the plugin is context every turn (proactive), the dispatcher is a wake when idle (reactive).

What it injects each turn:

- **Surface truth** — what THIS connection is: the board (or the global feed), the identity it acts as (the token's owner for a per-agent token; the `X-Agent` name for a shared token), and that the REST face is reachable.
- **Wake topology + filter accounting** (when a watcher is configured) — the elected poller's identity, and the count of non-mention wakes suppressed since the last turn (suppressed wakes ride the pull surface, never lost).
- **Your tasks** — split into actionable (claimable, held, in review as reviewer) and parked (blocked on a human decision, or cancelled — a standing state, not a to-do).
- **New since last turn** — a story: events after a per-session cursor, grouped by row (the agent's own rows first, then terminal transitions, then the rest). The cursor advances per turn over the raw stream, so nothing is lost or double-counted.

The mutating verbs — `task_move` / `task_patch` — register as tools on the host's tool surface, under the one-retry `VERSION_CONFLICT` policy: a stale version costs exactly one re-read, a second conflict surfaces verbatim, every other refusal untouched. The engine's refusal envelopes are preserved verbatim.

Outage discipline is the whole point: the board must NEVER block a turn. Every network call has a bounded timeout; on any failure the hook injects nothing and the cursor does not advance (the events are durable and replay on the next turn). The hook swallows all errors — the host session never sees a board failure.

## Install

Register the plugin in `opencode.json`, loaded from this directory:

```json
{
  "plugins": [
    {
      "package": "file:///path/to/liaisely/opencode-plugin",
      "options": {
        "url": "http://127.0.0.1:8790",
        "token": "<bearer token>",
        "agent": "opencode",
        "board": "default"
      }
    }
  ]
}
```

Then install the dependencies:

```sh
cd opencode-plugin && npm install
```

## Configuration

Options win; the environment is the fallback (`LIAISELY_URL` / `LIAISELY_TOKEN` / `LIAISELY_AGENT` / `LIAISELY_BOARD` / `LIAISELY_WATCH` / `LIAISELY_WAKE_FILTER` / `LIAISELY_RECEIPTS_ROW`). **Absent url or token, the plugin is inert** — it loads, injects nothing, and the turn is untouched.

| Option | Default env | Meaning |
|---|---|---|
| `url` | `LIAISELY_URL` | Board REST base. Absent → inert. |
| `token` | `LIAISELY_TOKEN` | Bearer token, shared or per-agent (a per-agent token locks the identity — the plugin's requests authenticate as exactly that agent). Absent → inert. |
| `agent` | `LIAISELY_AGENT` | Caller identity; sent as `X-Agent` with a shared token, ignored with a per-agent one. |
| `board` | `LIAISELY_BOARD` | Board key — scopes the task list and the event feed. Absent: the task section is skipped, the feed uses the global log. |
| `watch` | `LIAISELY_WATCH` | Opt-in the resident watcher (default OFF): hold the long-poll and start sessions on wakes. Absent/false runs context-only (the verbs work; nothing is pushed). |
| `wakeFilter` | `LIAISELY_WAKE_FILTER` | `"mention"` injects only wakes whose reason is a mention on a real comment; the rest are suppressed — counted, never lost. Fails OPEN on an unrecognized value. |
| `receiptsRow` | `LIAISELY_RECEIPTS_ROW` | The receipts row key: the watcher emits a receipt at every decision point — start receipts post immediately, decision receipts ride the daily digest on the named row, a failed verdict lands on the target row's thread. Unset: inert. |
| `stateDir` | — | Cursor persistence dir (default `~/.local/share/liaisely-plugin/<sha1(url)>`). |
| `tasksLimit` / `eventsLimit` | — | Max "your tasks" rows (10) / "new since last turn" rows (20). |
| `timeoutMs` | — | Per-fetch timeout (4000) — a hung board must never hang a turn. |
| `debug` | — | One JSON line per hook run, appended to `<stateDir>/plugin-debug.log` (gate evidence; default off). |
| `rawEvents` | — | Render the turn's events as the raw per-event wire trace instead of the grouped story (default off). |

## Tests

```sh
npm install
npm test
```

A plain-node suite (no framework): the pure parts (surface truth, the actionable/parked split, event grouping, the cursor law and its persistence round-trip), the verbs against a scratch HTTP board, the watcher, the receipts, and the watcher conformance kit's shared fixture corpus. The live gate — the plugin against a real OpenCode session and a real board — is the deployed-runtime complement, not part of this suite.
