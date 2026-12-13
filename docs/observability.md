# Observability

Two surfaces:

1. **Domain observability IS the activity log**: every mutation is an
   event with `seq + actor + payload`. `log --follow` tails it live. It is
   simultaneously the audit trail, the debugging source, and the resume
   context. The board has no trace spans — the activity log *is* the
   decision trace.
2. **Operational signals**: `GET /healthz`, `GET /metrics` (Prometheus
   text), and structured JSON logs on stdout.

## 1. Built-in signals (always on, nowhere sent)

### `GET /healthz`

Liveness probe (process + DB readable): `{"ok":true,"version":…,"seq":…,"uptime_s":…}`.
`version` carries the build identity — the source commit, `-dirty`
suffixed when the build was dirty — so the probe doubles as
the answer to "which binary is this container running?"; `liaisely
health` is the same readout as a CLI command.
Public by design: the probe must work pre-auth, and the
response carries no board data; `seq` is the durable activity position.

### `GET /api/v1/manifest`

The public tool manifest:
`{"server":…,"tools":[…]}` — the server's build identity (the same
value `/healthz` reports as `version`) plus the registered MCP tool
names, in registration order (derived from the registration,
`internal/mcp`).
Public by design, like `/healthz`: tool names are not secrets, and a
client that cannot reach the board's data (a fresh pairing, a revoked
token) still runs `liaisely doctor` against it. No board data in the
payload. It is the diff source for the doctor verb's toolset drift
gate: a client surface's installed tool list against the server's
live surface (exit 0 in sync, 1 on drift).

### `GET /metrics` — Prometheus text format

**Token-gated.** The ops surface is not public: a
scrape that can see board keys, agent names and task counts is a
recon map for the rest of the API, so the scrape carries the board
token like any other read (`Authorization: Bearer <token>`). The
choice was a token, not a second loopback listener — one port, one
auth model. `/metrics` is an admin route: in `--strict-tokens` mode
the operator's shared token scrapes it (a per-agent token works too,
but the scrape should not borrow an agent's identity — a tokenless
read stamps no liveness). On a tokenless server — loopback-only by the
startup rule — the check is a no-op and a local scrape is
unchanged.

No external dependency: a hand-rolled registry (the dependency list is
pinned), rendered in the standard text exposition format.

| type | metric | labels | meaning |
|---|---|---|---|
| counter | `lia_http_requests_total` | `method`, `path` (route pattern), `code` | HTTP traffic |
| counter | `lia_claims_total` | `agent` | claims granted (heartbeats excluded) |
| counter | `lia_transitions_total` | `agent`, `from`, `to` | status transitions |
| counter | `lia_events_total` | `kind` | activity-log events |
| counter | `lia_mentions_total` | `agent` | mentions, credited to the mentioned agent |
| gauge | `lia_tasks_by_status` | `board`, `status` | fresh per scrape |
| gauge | `lia_tasks_done_by_agent` | `board`, `agent` | done tasks by completing agent |
| gauge | `lia_review_age_seconds` | `board`, `agent` | oldest task in review, per reviewing agent |
| gauge | `lia_attention_rows` | `board` | rows carrying a needs-attention mark (autonomy §4b) |
| gauge | `lia_agents_alive` | — | alive within the liveness window |
| gauge | `lia_activity_seq` | — | durable activity position |
| gauge | `lia_db_bytes` | — | on-disk DB size |
| histogram | `lia_http_duration_seconds` | `path` | request latency |
| histogram | `lia_claim_duration_seconds` | `path` | claim operation |
| histogram | `lia_longpoll_wait_seconds` | `path` | long-poll wait |

Label cardinality is bounded: `path` is the normalized route pattern
(`POST /api/v1/boards/{key}/tasks/{taskkey}/claim`), never a raw path.

### Logs (stdout, JSON via `log/slog`)

Every HTTP request: `request_id`, `agent`, `method`, `path`, `code`,
`duration_ms`. Every mutation: task key, kind, actor, seq. Push failures
(only when `LIAISELY_OTEL` is set) are warnings on the same stream. `--log-level`
selects the floor (default `info`). No secrets are ever logged (the token
never appears; comment bodies at debug level only, truncated).

## 2. Pushing to an LGTM stack (opt-in): `LIAISELY_OTEL`

> **Invariants — amendment.** The board ships with *no telemetry
> and no external endpoints*. The env pair below is an **explicit operator
> opt-in**: until the operator sets it, nothing leaves the process. This is
> the only sanctioned exception to the invariants and it is what the
> LGTM gate asked for.

```bash
export LIAISELY_OTEL=true            # "true" or "1" (default: off)
export LIAISELY_OTEL_ENDPOINT=http://<otlp-host>:4318
liaisely serve --db data/liaisely.db --listen :8790 --token "$(cat data/token)"
```

`LIAISELY_OTEL` without `LIAISELY_OTEL_ENDPOINT` is a startup error —
the board refuses to start rather than run half-configured.

What it does (no sidecar collector, no new dependency — hand-rolled
OTLP/JSON, same spirit as the hand-rolled metrics registry):

- **Logs**: every record the serve logger writes is *teed* to the OTLP
  endpoint (the stdout copy is unchanged) in batches of ≤500 or every 5 s,
  with the resource `service.name=liaisely` (+ `service.version`). Each
  record's body is ONE JSON string — `{"level":"INFO","msg":"request",
  "agent":"owner","method":"GET","path":"/api/v1/boards","code":200,
  "ms":3}` — because Loki keeps only the body as the log line and drops
  record attributes (verified: attributes-only lines arrived
  as the bare word `request`). Attributes also ride on the record itself
  (harmless; usable by any collector pipeline that maps them).
- **Metrics**: the registry snapshot plus the fresh per-scrape gauges,
  pushed every 30 s (counters as cumulative monotonic sums, `_total`
  stripped per the OTLP convention).
- **Traces**: not in v1 — the engine has no spans (see above).
- **Failure semantics**: push never blocks or fails the board. A full
  buffer (4096 records) drops records and counts them; failed exports are
  counted and logged as warnings. A down LGTM stack must never stop the
  board.

### The board's narrative: the event log stream

Besides the request logs, the pusher carries the board's **activity log**
(the same narrative `board events` shows) as structured log records on the
same `/v1/logs` stream. Every committed event — all 13 kinds — becomes one
record:

```json
{"level":"INFO","msg":"TASK-1 task-moved in_progress→done","kind":"task-moved","actor":"opencode","board":"liaisely","task":"TASK-1","from":"in_progress","to":"done","note":"PR #<n> merged","seq":311}
```

- **Hook**: the engine's post-commit `EventSink`. The record is read back
  from the events table *after* the mutation commits — the durable source,
  never a pre-commit copy — so a rolled-back mutation leaves no log line.
  Delivery is non-blocking (the pusher drops and counts, as above). Local
  CLI runs install no sink: no sink, no events.
- **Body**: the human-readable line, `<task|board> <kind> [from→to]` —
  what the Grafana Logs tab shows. **Attributes**: `kind`, `actor`,
  `board`, `seq` on every record; `task` (task-level events only),
  `from`/`to` (transition kinds: `task-moved`, `claimed`; on
  `task-handover` they are the outgoing and successor **agents**), `note`
  (when the event carries one). Like request logs, the JSON line is the
  record body — Loki keeps only that — so the structure survives.
- **Kinds**: `board-created`, `workflow-set`, `task-created`,
  `task-moved`, `claimed`, `claim-expired`, `commented`, `mentioned`,
  `approved`, `rejected`, `rollup-ready`, `task-patched`, `task-handover`.
- **Note bound**: the engine never truncates the activity log; the log
  *attribute* is capped at 200 runes + `…` (consumer-side bound — it limits
  blast radius, it does not redact; the board's own history keeps the full
  note).
- **Label policy**: `kind` and `actor` are the
  low-cardinality, queryable fields — promote them to Loki labels (Loki ≥ 2.9
  `| json` stage, or a collector pipeline) so you can select
  `kind="task-moved"` / `actor="hermes"`. `task`/`from`/`to`/`note` stay
  data: untrusted board text and/or unbounded, never labels.
- **No secrets**: the note is board-authored text; the bound above is the
  only guard. The engine's standing rule (no secrets in logs) still holds —
  the token never reaches the stream, and the event payload carries no
  auth material.

### Reading it back on the LGTM stack

The stack's OTLP pipeline applies the standard OTel→Prometheus name
convention on ingest. Names *as ingested* (query these in
Grafana/Mimir):

| emitted by Liaisely | as ingested (this stack) |
|---|---|
| `lia_claims_total` (and all counters) | `lia_claims_total` — `_total` re-added |
| `lia_http_duration_seconds` (histograms) | `lia_http_duration_seconds_bucket` / `_sum` / `_count` |
| `lia_db_bytes` (gauge, unit `By`) | `lia_db_bytes` |
| `lia_review_age_seconds` (gauge, unit `s`) | `lia_review_age_seconds` |
| `lia_activity_seq` (gauge, unit `1`) | `lia_activity_seq_ratio` |
| `lia_agents_alive` (gauge, unit `1`) | `lia_agents_alive_ratio` |
| `lia_tasks_by_status` (gauge, unit `1`) | `lia_tasks_by_status_ratio` |
| `lia_tasks_done_by_agent` (gauge, unit `1`) | `lia_tasks_done_by_agent_ratio` |
| `lia_attention_rows` (gauge, unit `1`) | `lia_attention_rows_ratio` |

Labels: `service.name` arrives as the label `service_name`, plus
`service_version` and `job=<service.name>`. If your stack does *not*
rename unit-`1` gauges, drop the `_ratio` suffix.

Loki: the stable stream selector is `{service_name="liaisely"}`. Each log
*line* is the record's JSON body, so the whole structure rides in the
line (the stack's OTLP→Loki path drops record attributes — attribute-only bodies arrived as the bare
word `request`). In Grafana, select the **JSON** log format on the logs
panel and every field (`level`, `msg`, `agent`, `method`, `path`, `code`,
`ms`, …) is detected, filterable and sortable. LogQL filters work on the
line content, e.g. `{service_name="liaisely"} |~ "msg\":\"request"` or
`|~ "\"level\":\"ERROR"`; on Loki ≥ 2.9 the `| json` stage extracts
fields into labels for exact-match filters.

### Dashboard

Import `grafana/liaisely-dashboard.json` (Grafana → Dashboards → Import).
Imported live at `/d/liaisely-board`. Panels: activity seq,
agents alive, DB size, oldest review age, HTTP rate by code, latency
p50/p95, long-poll wait p95, tasks by status, claims/transitions per
agent (1 h), done tasks per agent, review age per agent, and the Loki log
panel. Metric expressions use the ingested names of this stack (see the
`_ratio` note in the dashboard description).

### Alternative: collector-side scrape

If the board cannot reach the stack's OTLP port (or you prefer pull),
point an OTel collector agent (or any Prometheus scrape) at the board:
`/metrics` carries the full metric set, and stdout logs are what Docker
captures. The data is identical — `LIAISELY_OTEL` is just the embedded pusher
that removes the sidecar. The scrape endpoint is token-gated: the scrape config carries the board token as a bearer
header (`Authorization: Bearer <token>` — Prometheus `basic_auth`-style
headers or an OTel collector `bearer_token` auth extension; use the
operator's shared token, not an agent token).

## 3. Agent-side signals

`who` (roster: first/last seen, alive, held task), `board stats` (flow,
blocked age, idle agents), `metrics --board KEY [--agent N]` (per-agent
flow). These read the same engine state as the gauges above.

## 4. The deterministic report

The time-series half of the board's rollup (`internal/report`): the trend
behind the snapshot stats — how long tasks wait, how fast agents clear
in_progress, whether throughput is moving. A pure function of board state
(one O(n) pass over the gapless event log), no LLM by law — the report is
the numbers, not a prose layer.

- **Surface** — `liaisely report [--db PATH] [--board KEY] [--since DUR]
  [--json]` and `GET /api/v1/boards/{key}/report?since=&until=`: the same
  pure Compose behind both faces. `--since` defaults to 0 (all history —
  the duration percentiles need the samples); the route's `since`/`until`
  are RFC3339, omitted = from the start / now.
- **Per done task** — lead (created → done) and cycle (first active →
  done; the claim's `claimed` event is the active landing, a distinct kind
  from `task-moved`).
- **Per board and per agent** — credited by the done event's actor (on a
  review-gated board the approver): p50/p90 of both (nearest-rank over the
  sorted values, hours, two decimals), done count per UTC day
  (throughput), the oldest still-waiting row (the open task that has
  existed longest, age at the window's end).
- **The window selects which completions count** (inclusive both ends);
  each counted task's times are measured against its FULL history —
  created/first-active before the window are honored.
- **Cancellations** — a landing on an end status other than the primary
  end is excluded from the time stats (lead/cycle, percentiles,
  throughput) and counted separately in `cancelled` (the documented choice
  for the task's "excluded or a separate count" clause).
