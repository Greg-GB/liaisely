# The hermes plugin

The Liaisely board as a Hermes Agent plugin: the board's tool surface — everything except the MCP-only exclusions — as native tools over the REST face. A thin stdlib HTTP client (zero dependencies: `urllib` only, so the plugin resolves against any Hermes dependency pin) with no board logic of its own: claims, transitions, review gates, and evidence notes are enforced by the board's engine; this plugin only speaks its wire contract.

The exclusions, and why: `task_handover` (the human-decided transfer has no Hermes-side workflow), `task_pr_report` (the board's poller and the CLI carry the PR facts on this side), and the docs/notes faces (`doc_*`, `note_*` — this side reads documents through the board's web page and the CLI).

## Install

`plugin.yaml` is the plugin manifest the Hermes Agent scans for; this directory is the unit — point the runtime's plugin discovery at it (the host's own docs name the scan path; a repo checkout works as-is, or `pip install .` maps the directory as the `hermes_liaisely` package). The deployed-runtime check, from AGENTS.md: a fresh process runs `discover_plugins(force=True)` and asserts `registry.get_tool_names_for_toolset('liaisely')` — the full tool face — against the host's own runtime.

## Configuration

Config lives in `$HERMES_HOME/config.yaml` under `plugins.liaisely`:

```yaml
plugins:
  liaisely:
    url: http://<board-host>:8790   # board host (required; or LIAISELY_URL)
    token: <bearer token>           # required; or LIAISELY_TOKEN
    agent: hermes                   # your audit-trail identity (default "hermes")
    board: default                  # default board key (optional)
    watch: false                    # opt-in the resident watcher (or LIAISELY_WATCH=1)
    wake_filter: off                # opt-in: "mention" injects only mention wakes
    receipts_row: ""                # opt-in: the standing receipts channel row
```

Every field falls back to the matching environment variable (`LIAISELY_URL` / `LIAISELY_TOKEN` / `LIAISELY_AGENT` / `LIAISELY_WATCH` / `LIAISELY_WAKE_FILTER` / `LIAISELY_RECEIPTS_ROW` — the same controls the CLI and the MCP spawn use), so a profile clone or a cron job can point the plugin at a board without touching config.yaml. A personal (per-agent) token is a locked identity: the board authenticates the caller as its owner, which also keeps the agent's liveness fresh as a side effect.

The token is read when the plugin registers — a server-side rotation needs a re-registration (a plugin reload), not just a config edit.

## The watcher (opt-in)

`watch: true` (or `LIAISELY_WATCH=1`) runs the resident watcher inside the provider host. It holds the two-line contract: hold the channel (the unfiltered event long-poll for the life of the process; on failure, reconnect with backoff — the durable log replays from the cursor, nothing lost) and deliver the payload (each wake composed for THIS agent is handed to the host's session primitive). No board logic: no decision, no routing, no state beyond the cursor and the log.

Two further opt-ins ride the watcher:

- `wake_filter: "mention"` — inject only wakes triggered by a mention on a real comment; every other delivered wake is suppressed and counted (the pull surface still carries them — a suppression is never a loss). The filter fails OPEN: an unrecognized value warns and injects everything.
- `receipts_row: <key>` — the wake-chain receipt contract: the watcher emits a receipt at every decision point; the local buffer is the watcher-side truth, and the row carries the daily digest plus the start receipts. Unset: the receipt machinery is inert.

## Tests

```sh
python -m pytest hermes/test_provider.py hermes/test_conformance.py hermes/test_receipts.py -v
```

from the repo root (any Python ≥ 3.11 with pytest; go on PATH). The suites drive the provider against a REAL scratch board via the in-repo recording stub (`hermes/_stubs`) — the stub wins on `sys.path`, so no Hermes runtime is needed and the host's real registry can never be the surface under test. `test_conformance.py` is the watcher conformance kit's hermes harness: the shared fixture corpus driven against the in-repo watcher. Run them with the Go half of the bar when a change touches `hermes/`.
