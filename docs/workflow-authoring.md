# Authoring a workflow

A workflow is **data, not code**: one JSON document per board, set at
creation (`board create --workflow`) or replaced at runtime (`board
workflow set`). Statuses, roles, the claim contract, the review gate, and
the attention thresholds are all declarative — the engine validates
transitions against roles, so custom status keys survive.

This doc is the authoring guide: a complete example that the engine
accepts, the validation law, the change-safety law, and a migration. The
field-by-field reference is `configuration.md` §Workflow JSON fields; the
transition law the workflow feeds is `engine-law.md`. A drift-guard test
(`docs/workflow_authoring_test.go`) validates the example below against
`model.ValidateWorkflow` on every bar run — the example cannot rot.

## The complete example

Every field of the schema, in one document. This is the example the drift
test validates — it is what the engine accepts, not an illustration.

```json
{
  "statuses": [
    { "key": "backlog", "label": "Backlog", "role": "start" },
    { "key": "ready", "label": "Ready", "role": "ready" },
    { "key": "in_progress", "label": "In Progress", "role": "active" },
    { "key": "review", "label": "Review", "role": "review" },
    { "key": "done", "label": "Done", "role": "end", "requires_note": true,
      "gate": { "cmd": "/usr/local/bin/standing-bar", "argv": ["--head"], "env": ["CI"], "timeout_s": 120 } },
    { "key": "blocked", "label": "Blocked", "role": "blocked" },
    { "key": "cancelled", "label": "Cancelled", "role": "end" }
  ],
  "claim": { "from": "ready", "to": "in_progress", "ttl_min": 45, "max_held": 2, "max_attempts": 5 },
  "review": {
    "gated_by": "reviewer",
    "routing": [
      { "if": "label:no-review", "class": "none" },
      { "if": "label:critical", "class": "human" },
      { "if": "owner-named", "class": "human" },
      { "if": "sensitive", "class": "human" },
      { "if": "diff_over", "class": "agent" },
      { "if": "touches_core:internal/logic/", "class": "agent" },
      { "if": "multi_author", "class": "agent" },
      { "if": "default", "class": "none" }
    ],
    "sensitive_paths": ["go.mod", "go.sum", "openapi.json", ".github/workflows/", "internal/store/"]
  },
  "attention": {
    "active_stale_min": 240,
    "blocked_stale_min": 720,
    "review_stale_min": 720,
    "review_unclaimed_min": 120,
    "reviewer_stale_days": 3,
    "due_overdue": true
  },
  "auto_merge": { "proof": "bar" }
}
```

Reading it block by block:

- **`statuses`** (required). Each entry: `key` (unique, the status name
  tasks carry), `label` (the display name), `role`, and the optional
  end-role flags. The two built-ins (`w1`, `w2`) share these seven
  statuses; a custom workflow may rename or add them — the engine reads
  roles, never keys, so custom keys survive.
- **`claim`** (required). The atomic claim: `from` must be THE ready-role
  status, `to` the active-role one. `ttl_min` 1..1440 (the claim TTL in
  minutes). `max_held` the per-agent cap on held tasks (absent/0 = the
  engine default of one). `max_attempts` the per-task attempt ceiling
  before the engine force-blocks a flapping row `[ops]` (absent/0 = off).
- **`review`** (required). `gated_by` is `"none"` or `"reviewer"` — on a
  reviewer-gated board a row with a reviewer cannot be ended from active;
  the path is active → review → approve → end. `routing` is the review
  decision table (first match wins; `default` at most once, and last).
  `sensitive_paths` is the board's sensitive-path list (a trailing `/` is
  a subtree prefix, else an exact file).
- **`attention`** (absent = engine defaults; the sweep is always on in
  serve). The minute fields are 0 = "use the engine default"; the
  day-scale and opt-in fields are 0/absent = OFF (a different zero — see
  the field table).
- **`auto_merge`** (absent = the bar). `proof` is `"bar"` (a green
  standing-bar run on the head commit is required) or `"relaxed"` (the
  bar run's absence is tolerated; a red or in-flight run still refuses).

## The role law

Roles are the engine's vocabulary; status keys are yours.

| Role | Slots | Required | Meaning |
|---|---|---|---|
| `start` | one | yes | the entry; nothing moves back to it |
| `ready` | one | yes | the open pool — unassigned, claimable |
| `active` | one | yes | a held row — one assignee, a claim TTL |
| `review` | one | no | the rendezvous — reviewer-only exits |
| `end` | **many** | at least one | terminal — `done` and `cancelled` are both end |
| `blocked` | one | no | parked with a reason; unblock returns to the stored status |

The end role is multi-slot by design; every other role is single-slot.
Adding a second `review` status is refused (`duplicate role review`).

## The validation law

`model.ValidateWorkflow` runs on every set, before anything is written. A
refusal is `WORKFLOW_INVALID` with the reason named. The rules:

- At least one status; keys unique; the single-slot roles unique.
- `start`, `ready`, `active` each present exactly once; at least one
  `end`.
- `requires_note` and `requires_artifact` only on end-role statuses.
- `claim.from` must be the ready-role status, `claim.to` the active-role
  one; `ttl_min` 1..1440; `max_held` 1..100 (absent = default 1);
  `max_attempts` ≥ 0.
- `review.gated_by` is `"none"` or `"reviewer"`.
- Each `routing` entry's `if` is a named condition of the closed
  vocabulary (`label:<x>`, `sensitive`, `touches:<path>`,
  `touches_core:<path>`, `diff_over`, `diff_over:<n>`, `multi_author`,
  `owner-named`, `default` — no expression language; a new condition is a
  new pinned law) and its `class` is `none`, `agent`, or `human`. The
  `default` entry is at most one and must be last.
- Each `sensitive_paths` entry is non-empty.
- `attention` minute fields 1..525600 when set (0 = default);
  `reviewer_stale_days` 0 (off) or 1..365; `cost_bound` 0 (off) or
  0..1e9.
- `auto_merge.proof` absent, `"bar"`, or `"relaxed"`.

### The gate law (end-role statuses only)

A `gate` object on an end-role status is the pre-end command gate
(`docs/engine-law.md`). The rules, all refused `WORKFLOW_INVALID`
at set time:

- `gate` only on an end-role status.
- `cmd` required, an ABSOLUTE path (no PATH lookup), no whitespace — the
  executable is one path, arguments go in `argv`.
- Each `argv` element ≤ 1024 chars (one element is one argument).
- Each `env` name is a valid identifier, unique, at most 20. The engine
  context variables (`LIAISELY_BOARD`, `LIAISELY_TASK_KEY`,
  `LIAISELY_TARGET_STATUS`, `LIAISELY_ACTOR`, `LIAISELY_TASK_NOTE`) ride
  along always.
- `timeout_s` 1..600 (absent = 60).

Setting or clearing `gate` is an **operator-class act**: the shared token
and the token-less local surfaces may; a personal (agent) token is refused
(403 `FORBIDDEN`) on both. The same operator-class law covers
`review.routing`, `review.sensitive_paths`, and `auto_merge.proof`.

## The change-safety law

`board workflow set` does not just validate the new document — it checks
the change against the rows already on the board
(`model.ValidateWorkflowChange`). Two rules, after the new workflow
validates:

- **A status in use cannot be removed.** If any task sits in a status the
  new workflow drops, the set is refused: `status in use cannot be removed: <key>`.
- **A status in use cannot change role.** If any task sits in a status the
  new workflow re-rolls, the set is refused: `status in use cannot change
  role: <key>`.

So statuses are **add-only** on a live board, and an in-use status keeps
its role. The structural validator runs FIRST — re-rolling an in-use
status onto an already-present role is refused as `duplicate role <role>`
before the in-use law is reached.

Verified against the engine (a scratch board, `ValidateWorkflowChange`
called directly):

| Change (task in status) | Result |
|---|---|
| Remove `review` (task in review) | `status in use cannot be removed: review` |
| Remove `done`, keep `cancelled` (task in done) | `status in use cannot be removed: done` |
| Re-role `blocked` → `review` with `review` present (task in blocked) | `duplicate role review` (structural first) |
| Add a new end-role status `wontfix` (task in done) | accepted |

## Migration: W1 → a reviewer-gated board

The two built-ins differ only in `review.gated_by`. To move a W1 board to
a reviewer-gated workflow with routing:

```bash
# 1. read the current workflow (the starting point)
liaisely board workflow get --board <key> > workflow.json

# 2. edit workflow.json: set review.gated_by to "reviewer",
#    add the routing table (the example above), tighten claim if wanted.

# 3. set it — operator token; the engine validates, then applies the
#    change-safety rules against the live rows.
liaisely board workflow set --board <key> --workflow workflow.json
```

On the wire the same act is
`PUT /api/v1/boards/{key}/workflow`. The set is one transaction: a
refusal writes nothing.

## Gotchas

- **`review` and `blocked` are single-slot.** You cannot add a second
  `review` or `blocked` status. `end` is the only multi-slot role.
- **`claim.from`/`claim.to` are role-locked.** They must name the
  ready-role and active-role statuses; pointing them elsewhere is refused.
- **Zero means two different things in `attention`.** The minute fields
  (`active_stale_min` etc.): 0 = "use the engine default". The opt-in
  fields (`reviewer_stale_days`, `due_overdue`, `cost_bound`): 0/absent =
  OFF. Read the field table before setting one to 0.
- **The gate's `cmd` is a path, not a command line.** No shell, no PATH
  lookup, no whitespace. Arguments are `argv` elements.
- **A workflow change is operator-class for the gate fields.** An agent
  token setting `gate`, `routing`, `sensitive_paths`, or `auto_merge.proof`
  is refused 403, even on a board the agent can otherwise edit.