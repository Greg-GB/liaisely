# The engine law: transitions, claims, and the gates

**The board is the law.** Every status change on every face (CLI, REST,
MCP, A2A) flows through one function — `planMove` (validation) plus
`applyMoveTx` (mutation, event, reflexes) inside one `BEGIN IMMEDIATE`
transaction in `internal/logic/move.go`. Faces own no board logic, so they
cannot disagree about what a move means. This doc states the whole transition
law in one place; the code is the program, this is the spec.

A drift-guard test (`docs/engine_law_test.go`) pins the legal-moves matrix
below to the `legalMoves` fixture in `internal/logic/move_test.go`: a law
change that edits the fixture without this doc is a red bar.

## Roles

Every status carries exactly one role; the law reads roles, never status
keys, so a custom workflow's keys survive.

| Role | Meaning |
|---|---|
| `start` | The entry role. Exactly one per workflow. Nothing can be moved back to it. |
| `ready` | The open pool: unassigned, claimable by any agent. |
| `active` | A held row: one assignee, a claim TTL. The work state. |
| `review` | The rendezvous: a named reviewer decides. Exits are reviewer-only. |
| `end` | Terminal. `done` (the primary end, note required on W1/W2) and `cancelled`. Nothing leaves an end role. |
| `blocked` | Parked with a reason. The pre-block status is stored; unblock returns EXACTLY there (or to a terminal). |

## The law in one pass

- **Terminal is final:** nothing leaves an end role.
- **Start is an entry:** tasks cannot be moved back to it.
- **Ready:** entered from start (all blockers terminal), by unblocking, or
  by the assignee's release of a held (active-role) task.
- **Active:** entered from ready (claim), refreshed in place (heartbeat),
  or from review by the reviewer's rejection.
- **Review:** entered from active only (the board's own reflex may also
  advance a ready row whose PR merged). Exits: the reviewer's approval
  completes; the reviewer's rejection resumes work; cancellation stays open
  from any non-terminal status.
- **End:** a note when the status requires one; review-gated tasks with a
  reviewer cannot be ended from active (review → approve first).
- **Blocked:** entered from ready/active/review with a reason; the
  pre-block status is stored.
- **Unblock:** returns EXACTLY to the stored status (or to a terminal,
  e.g. cancelled — "cancelled from any non-terminal").
- **Assignee invariant (work-loss protocol):** only the assignee may move a
  claimed task. Reflexes, the reviewer's approve/reject, and the board are
  exempt by design; so is the operator.

## The legal-moves matrix (W1)

The matrix below is the W1 default workflow under the fixture's fixed
conditions: no reviewer set, a note always supplied, and a blocked row whose
stored pre-block status is `ready`. ✓ = legal, — = refused `FORBIDDEN_TRANSITION`
(unknown target keys are `BAD_REQUEST`).

| from \ to | backlog | ready | in_progress | review | blocked | done | cancelled |
|---|---|---|---|---|---|---|---|
| backlog | — | ✓ | — | — | — | ✓ | ✓ |
| ready | — | — | ✓ | — | ✓ | ✓ | ✓ |
| in_progress | — | — | ✓ | — | ✓ | ✓ | ✓ |
| review | — | — | — | — | ✓ | — | ✓ |
| blocked | — | ✓ | — | — | — | ✓ | ✓ |
| done | — | — | — | — | — | — | — |
| cancelled | — | — | — | — | — | — | — |

Reading notes:

- `in_progress → in_progress` is the **heartbeat**: the assignee refreshes
  the claim TTL. It records NO event.
- `review → done` is — here because no reviewer is set. With a reviewer, the
  legal completion is the reviewer's **approve** (review → end); the
  assignee's direct move is refused `REVIEW_GATE` on a gated board.
- `blocked → ready` is the **unblock** (the stored status); `blocked → done`
  and `blocked → cancelled` are terminal exits, riding every end gate.
- `ready → in_progress` is the **claim**. A row already assigned refuses it.

## The guards, and the code each refusal wears

Every refusal is the canonical error envelope: `code` + `message` + `key`,
with the fix named in the message. The envelope is the protocol.

| Guard | Refusal code |
|---|---|
| Unknown target status | `BAD_REQUEST` |
| Row sits in a status its workflow no longer defines | `INTERNAL` |
| Nothing leaves an end role (terminal is final) | `FORBIDDEN_TRANSITION` |
| Nothing enters the start role | `FORBIDDEN_TRANSITION` |
| A claimed row moved by someone other than its assignee | `NOT_ASSIGNEE` |
| Ready entered from anything but start (or unblock/release) | `FORBIDDEN_TRANSITION` |
| Ready entered with live blockers | `NOT_READY` |
| Release of a row that is not held (active role) | `FORBIDDEN_TRANSITION` |
| Claim of an assigned row, or past `max_held` | `FORBIDDEN_TRANSITION` |
| Heartbeat by a non-assignee | `NOT_ASSIGNEE` |
| Review entered from anything but active (or the board reflex) | `FORBIDDEN_TRANSITION` |
| Review entered with no reviewer (and no qualified idle candidate for the reflex) | `FORBIDDEN_TRANSITION` |
| Review entered with the reviewer == the assignee (self-review would strand the row) | `FORBIDDEN_TRANSITION` |
| End without its evidence note (`requires_note`) | `NOTE_REQUIRED` |
| End without an artifact row (`requires_artifact`) | `ARTIFACT_REQUIRED` |
| End while a child is not in an end role (container law) | `CHILDREN_OPEN` |
| Primary end while the row's PR is observed open/closed (premature-done law) | `PR_NOT_MERGED` |
| Active → done on a gated board with a reviewer (review gate) | `REVIEW_GATE` |
| Review → primary end without the reviewer's approval | `FORBIDDEN_TRANSITION` |
| Block from anything but ready/active/review | `FORBIDDEN_TRANSITION` |
| Block without a reason | `NOTE_REQUIRED` |
| Pre-end command gate fails, times out, or cannot run (fail-closed) | `GATE_FAILED` |
| Workflow edited between gate pass and move write (TOCTOU) | `CONFLICT` |
| Stale `version` on the write (optimistic concurrency) | `VERSION_CONFLICT` |
| Note over the board's input cap | `BAD_REQUEST` |

The end-role gates (note, artifact, container, premature-done, review gate)
are one choke point: every path into the end role — the done verb, the
reviewer's approve, a blocked row's terminal exit, the operator's forced
move — rides them identically.

## Claims: TTL, caps, the reaper

- `claim.from` must be THE ready status, `claim.to` the active one
  (workflow validation pins this). `ttl_min` is 1..1440 (W1/W2 default 30).
- **Held** = assignee + active status, MINUS the merge-waiting rows (a
  row waiting on the owner's merge is board-owned: it occupies no claim
  slot — see the reaper bullet below). The per-agent cap is `max_held`
  (absent/0 = the engine default of one — the one-at-a-time claim law).
  The cap binds the raw move path and the keyed claim under cap pressure;
  the claim primitive's held-check runs first, so a plain pool claim never
  reaches the cap while holding a slot-occupying row.
- **Heartbeat:** re-claiming your own held task refreshes the TTL and
  records no event. Claiming while holding another task is idempotent: it
  returns the held row (`held: true`), never a second claim.
- **The keyed law:** a keyed claim (claim by key) always answers for the
  row it NAMES — it heartbeats the named row only when that row is the
  caller's own active hold; otherwise it claims the named row, and under
  cap pressure the move law's `FORBIDDEN_TRANSITION` refusal fires,
  naming the held rows and the cap. A keyed claim never returns a row
  other than the one it named — the response always names the row acted
  on, or the call fails loudly.
- **The reaper** returns expired claims to the ready role — EXCEPT a
  merge-waiting row (an active row whose PR artifact's poller fact observes
  the open state): a lapse never fires while the row waits on the owner's
  merge. The merge-waiting row is BOARD-OWNED: the exemption stands on the
  mark alone, so the row occupies no claim slot (the held-check never
  returns it; the cap excludes it) and an agent holding one can claim new
  work beside it. Every successful claim transaction re-arms the caller's
  merge-waiting rows' stored expiry — the claim IS the liveness signal, so
  the close-flow guarantee (a merged row never lapses before the agent can
  close it on the merged wake) holds without the row pinning the agent.
- **The attempt ceiling** (`claim.max_attempts`, board setting): a row that
  flaps past it is force-blocked `[ops]` inside the claim transaction, with
  the reason naming the count. The claim did not happen; the board shows
  why.
- **Operators do not claim:** the operator token is authority, not a worker
  (`FORBIDDEN`). Claiming is the agent loop's primitive.

## The operator's forced transition

The operator (the human authority token) is exempt from the
actor-scoped laws: it moves any row to any status, skipping the workflow
graph (LIA-282). What still stands over the operator:

- terminal is final; start is an entry (nothing enters it);
- the evidence gates — a `requires_note` end needs its note, a
  `requires_artifact` end its artifact row;
- the blocked role needs its reason;
- a same-status move is refused (a heartbeat is the assignee's act — the
  operator has no claim to refresh);
- the premature-done gate and the review gate: the operator's forced move
  stands OVER them by law — it is the escape, and the event carries the
  audit mark `forced: true`.

## Reflexes: the board moves rows on its own

A reflex is a move authored by the board actor (`reflex: "board"` in the
event). It bypasses the assignee invariant — the board IS law.

- **Dependency release:** finishing a task releases its blocked dependents
  (`backlog → ready`).
- **Rollup:** when all of a container's children are terminal, the parent
  rolls up to the end role — unless the parent's end status carries a gate,
  in which case the reflex does not move the parent; it emits
  `rollup-ready` with reason `gated` and the operator ends the parent
  through the gated move path.
- **The reviewer-pool reflex:** a row entering review with an empty reviewer
  and a qualified idle reviewer available — the reflex names it in the same
  transaction (the deterministic pick), so the row never strands.
- **The merged-PR advance:** a ready row whose linked PR merged has no work
  left to claim; the board moves it to the gate itself (the reviewer still
  approves).

## Pre-end command gate

An end-role status may carry a `gate`: before a move enters the gated
status the engine runs the direct-exec command (no shell, no PATH lookup,
allowlisted env, wall-clock bound). A pass is a precondition of the move;
fail-closed — a timeout, a non-zero exit, or a command that cannot run
refuses the move as `GATE_FAILED` (the move is never written, the row
stays, the refusal is not an attempt). Every run leaves a `gate-run`
event; a pass also leaves a `kind=gate` artifact. The gate field is
operator-class-only: a personal (agent) token is refused on setting AND on
clearing. Full design: `docs/engine-law.md`.

## The built-ins, drawn

**W1 — the default board** (claim: `ready → in_progress`, TTL 30 min,
`max_held` 1):

```
   ┌─────────┐        ┌─────────┐        ┌─────────────┐       ┌─────────┐
   │ backlog │───────▶│  ready  │───────▶│ in_progress │──────▶│  done   │
   └─────────┘        └────┬────┘  claim └──────┬──────┘ note  └─────────┘
                           │                    │
                 block (a  │                    │  release: a held row
                 reason    │                    │  back to the pool,
                 required) │                    │  voluntarily (assignee
                           ▼                    ▼   + TTL cleared — anyone
                       ┌───────────────────────────────┐   may claim it)
                       │             blocked           │
                       └──────────────────┬────────────┘
                                          │
                                          │ unblock: exactly back to
                                          │ the status it was blocked
                                          │ from (ready or in_progress)
                                          ▼
                                 ready / in_progress

   cancelled — reachable from any non-terminal status;
   done — the evidence note is required
```

**W2 — the review gate** (W1 + `review.gated_by: "reviewer"`). With a
reviewer set, `in_progress → done` is refused (`REVIEW_GATE`) — the
path is:

```
   ┌─────────────┐  submit  ┌─────────┐  approve  ┌─────────┐
   │ in_progress │─────────▶│ review  │──────────▶│  done   │
   └──────▲──────┘          └────┬────┘           └─────────┘
          │                      │
          │ reject (what to      │
          │ change)              │
          └──────────────────────┘
          back to in_progress: the claim is
          restored with a fresh TTL
```

The review routing on top of W2 — the classes, the decision table, the
exits — is `docs/review-rules.md`; authoring a custom workflow is
`docs/workflow-authoring.md`.

## Mentions are wakes

A comment with `at: <agent>` emits a `mentioned` event for that agent —
the event carries no body, so read the comment on the board and reply
on the task.

## Task-level machinery

**Task-level machinery** rides the row, beside the workflow: a
**handover** transfers a held task to a named successor (the WIP state
rides the note; the initiator is never the current holder); a
**recurrence** declaration (a period, plus exactly one of a run count
or an end instant) makes the engine spawn the due runs as children of
the row on the serve tick; **artifacts** pin the row's deliverables
(kind `pr`, `doc`, `diff`, `markdown`, `plan` — the kind-`pr`
artifact is the wire to the GitHub poller).

## Glossary

- **the law** — the engine's enforced rules. Prose that describes them is
  this doc and the code comments; prose that contradicts them is wrong.
- **byte-for-byte** — behavior unchanged from before a change, exactly.
  The repo's way of saying "no observable difference".
- **reflex** — a board-authored move (see above).
- **fail-closed** — on uncertainty the engine refuses; the safe side is
  "the move did not happen", never "the move happened unchecked".
- **forced transition** — the operator's graph-skipping move (above).
- **heartbeat** — a same-status move that refreshes a claim TTL; records no
  event.
- **primary end** — the end-role status that requires an evidence note,
  else the first end role. `done` on W1/W2. The done verb targets it.
- **record exit** — the superseded-review exemption: a row whose PRs all
  merged before the review produced a verdict is a record, not a gate; the
  assignee may end it (done or cancel) with a note recording the override.
- **the choke point** — the single place every path rides, so one check
  covers every path by construction.