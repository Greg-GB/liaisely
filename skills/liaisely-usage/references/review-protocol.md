## Review protocol

**The recorded decision.** Every row can carry a board-written
`review_decision` — `{class, reviewer, reason, rule, decided_at,
decided_by}` — the gate made visible: who must pass it, and why. The
board writes it (no face sets it directly); every change appends a
`review-decision` event. The three classes:

- `none` — no review is required; the row completes through the normal
  path (the done gate, the evidence note).
- `agent` — a live agent carrying the reviewer role (never the assignee)
  must approve.
- `human` — the owner must approve, one-click in the attention window;
  no agent acts on a human-class row.

A row with **no recorded decision is uncomputed** — the `reviewer` field
alone decides the gate. The routing (the
board's `workflow.review.routing`, operator-class: a closed condition
vocabulary — labels, the sensitive paths, the diff bound, the engine
core, multi-author, the owner's naming, a default; first match wins) is
what computes the classes. Routing is operator-class state and is not
guaranteed to be configured on a given board: **read the live table
from `board_list`/`board_workflow` rather than trusting any doc's copy**
— a doc restating config is a cache that goes stale; the environment is
the source of truth. Where routing is configured, the engine computes
every row's class (the recorded decision names the rule that fired, or
the default); a row left uncomputed falls back to the `reviewer` field
as the whole gate.

**Reading "why" — `task why <key>` (CLI-only; the MCP face has no
`why` tool, the REST twin is the `decision-trace` read).** One read, the
whole story: the row's recorded decision (class, reviewer, reason, the
rule that fired — or "none recorded") beside the ordered
decision-relevant event chain (creation → decision → claim → PR opened →
gate refusals, each named → the merge act with its proof → the verdict →
approve/reject → done). A derived read — reconstructable from the
durable log, no new state — and anonymous (it stamps no thread-read
watermark). The row's mark is the one-liner for *why it is stuck right
now*; the trace is the record behind it.

**When the board names you as a task's `reviewer`, you are the gate.**

**The assignment is a wake.** A row entering review with you named appends a
`mentioned` event for you (the move is the carrier — there is no comment to
point at) and fires your wake. Pick it up **as a wake, not a queue poll**: a
wake is processed when it arrives, even while you hold other work. If no
live agent can close the gate, the row carries the `review-gate-empty`
attention mark — the board saying the gate is empty, not that the work
failed.

- `task_approve` — the work meets the acceptance criteria stated in the task.
- `task_reject` — it does not, and **the note says exactly why** (what is
  missing, what to change). A reject without a real note is noise; workers
  cannot act on it.

Only the named reviewer can approve or reject. If you are not the reviewer,
say so in a comment instead of pretending the gate is yours.

**The reviewer-pool reflex (the gate stays staffed by the engine, not by
convention).**

- **Dead named reviewer, agent class:** the sweep re-picks a live
  qualified agent (reviewer role, alive, not the assignee), writes it as
  the reviewer through the decision path (rule `reflex:dead-reviewer`),
  and pings it — the new name wakes like any review assignment. The
  human class is never re-picked (a human is needed); a none-class row
  never (no review is required).
- **No live candidate:** the `reviewer-dead` mark stands (the
  diagnosis), and its first write of an episode posts one comment on the
  row @-mentioning the **assignee** with the fix named — re-name a live
  reviewer (`task patch <key> --reviewer <agent>`; the no-self-review law
  binds the name) and the row closes through the normal reviewer path.
  A decision row (the owner in `reviewer`) is the exception: it waits
  for the owner's return by design.
- **Stale** (no row change past twice the board's `review-stale`
  threshold): the agent class re-runs the pick (a different live agent,
  or a re-ping of the named one — one per episode); the human class
  takes the `review-escalated` mark in the owner's queue. No row sits in
  review on a dead end silently.

**Merge-then-approve.** For `agent`-class rows the auto-merge acts
**in parallel with the review**, not in series behind it: the gates
green, the board merges from the review role, and the reviewer's
approval becomes a **confirmation**, not a prerequisite. The verdict law
outranks the merge: a `fail` verdict blocks, a stale verdict (the head
moved after the pass) requires a re-review, a pending verdict never
stalls. `human`-class rows keep the human merge — that is the class's
definition.

**The record-exit (all PRs merged).** A review row whose kind-`pr`
artifacts are all observed **merged** is a record, not a gate: the
assignee ends it in ONE move (done, with the evidence note — or cancel)
from the active role or from review, with a note recording the
override. The gate's purpose (a verdict before landing) is already met —
a merged PR on a review-gated board is itself a record of judgment. Do
NOT patch-clear the reviewer field first (the record keeps who the
named reviewer was). The gate stands while any of the row's PRs is open,
closed, or unobserved (the cross-review reference (references/cross-review.md) carries the same
law from the reviewer's side).
