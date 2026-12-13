# Review rules — the one-pager

The owner's surface for the board's review workflow: what the engine
decides, what it does when a row stalls, and how to read "why did this
happen". This is the page to read instead of the design doc
(`docs/review-rules.md` — the full rationale and history) or the
AGENTS.md review prose (agent behavior). **The table below is the
engine's law** — the engine enforces it; the prose explains it.

## The three classes

Every row carries a **recorded review decision** — written by the board
(never by an agent or a CLI; the field is board-written), with a class:

| class | who acts | when |
|---|---|---|
| `none` | no one | no review is required — the row merges / completes through the normal path |
| `agent` | a live reviewer-role agent (not the assignee) | a second machine mind should read the diff: it is large, it touches the engine core, or two agents' hands are on it |
| `human` | the owner, one-click in the attention window | the change carries weight an agent should not bless alone: sensitive paths, the gate definitions, releases, security, an explicit owner decision |

A row with **no recorded decision is uncomputed** — it behaves exactly
as it did before the routing existed: no auto-merge admission, no review
owed. The routing is the only writer of decisions.

## The decision table (first match wins)

The board's `workflow.review.routing` is an ordered list of
`{if: <condition>, class: <class>}` — the engine evaluates it top-down
and the **first match decides**. The conditions are a **closed
vocabulary** (a new condition is a new pinned law — there is no
expression language): `label:<x>` · `sensitive` · `touches:<path>` ·
`touches_core:<path>` · `diff_over[<n>]` · `multi_author` ·
`owner-named` · `default` (last, if present). The engine's default
table:

| # | condition | class |
|---|---|---|
| 1 | the row carries the `no-review` label (explicit opt-out) | `none` |
| 2 | the `critical` label, or the owner named the row a decision | `human` |
| 3 | the PR's changed files touch a **sensitive path** (the board's `review.sensitive_paths` — one list, two readers: the auto-merge gate and this condition read the same field; absent = the engine constant) | `human` |
| 4 | the PR's diff exceeds the auto-merge bound (20 files / 1,000 lines) | `agent` |
| 5 | the PR touches the engine core (`internal/logic/`) | `agent` |
| 6 | the PR is multi-author | `agent` |
| 7 | default | `none` |

A board that configures **no routing** computes **no classes** — every
row is uncomputed and the pre-routing behavior stands byte-for-byte.

## How a row exits review

- **Agent class — merge-then-approve.** The auto-merge acts **in
  parallel with the review**, not in series behind it: all the
  gates green (no-auto, the PR open and mergeable, the diff bound, the
  sensitive paths, the proof mode, the verdict law), the board merges,
  and the reviewer's approval becomes a **confirmation** — a `fail`
  verdict blocks, a stale verdict (the head moved after the pass)
  requires a re-review, a pending verdict never stalls. The audit
  records the role the merge came from. The row then completes: the
  all-PRs-merged state is a **record**, and the assignee closes it with
  the evidence note (the record-exit law). The reviewer's approval
  remains the normal path for work that does **not** merge.
- **Human class — the one-click.** The row sits in the attention window
  named as a human-class row; the owner's approve is the decision (the
  human merge). No agent acts on a human-class row.
- **None class — no review.** The row completes through the normal path
  (the done gate, the evidence note).
- **Rejection.** The reviewer's reject sends the row back to the active
  role; the reason rides the row.
- **The record-exit.** Any review row whose PR artifacts are **all
  merged** is a record, not a gate — the assignee closes it to done
  with the evidence note. The gate's purpose (a verdict before
  landing) is already met: a merged PR on a review-gated board is
  itself the verdict.

## The four stall shapes, and the engine's reaction

No row sits in review on a dead end silently. Every stall shape has a
named engine reaction (the board's sweep is the actor — it marks, it
re-picks, it pings; it never approves on anyone's behalf):

| stall | the engine's reaction |
|---|---|
| **Dead reviewer** — the named reviewer is not alive on this board | the agent class **re-picks** a live qualified agent (one `task-patched` + a ping to the new reviewer); the human class takes the escalation mark; with no candidate, the `reviewer-dead` mark stands and the assignee is woken (today's behavior) |
| **Stale review** — no row change past **2×** the board's `review_stale` threshold | the agent class re-picks a *different* live agent (the row's clock resets) or re-pings the named one (one per episode); the human class takes the **`review-escalated`** mark in the owner's queue |
| **Absent human** — a human-class row waiting on the owner | the **`review-escalated`** mark: the one-glance "this needs a human" in the attention window |
| **Unmergeable PR** — the checks red, the branch not mergeable, the verdict `fail` | the gates refuse **with the named reason on the row** (`last_gate_refusal`): no merge, no move — the row shows exactly why the merge waits |

The marks are board metadata: they persist tick over tick, they clear
when the condition clears, and a mark's own write never disturbs the
clock it reads (the flicker is fixed).

## Reading "why did this happen"

- **`liaisely task why <key>`** — the **decision trace**: the row's
  recorded decision (class, reviewer, reason, the rule that fired) plus
  the decision-relevant event chain in order. One read, the whole story.
- **The row's mark** — the attention reason on the row (`review-escalated`,
  `reviewer-dead`, `review-stale`, …): the one-liner for *why it is
  stuck right now*.
- **The attention window** — the rows that need *your* click, each with
  its class (the human-class row names its one-click) and its reasons.
- **The funnel** — in the board stats: the rows currently in review
  (class, reviewer, time in review, the firing mark) and the
  trailing-24h completions by path (auto-merged by proof,
  agent-approved, human-approved, rejected) — the board's own answer to
  "what happened since yesterday".
- **The event log** — `task events <key>`: the full, ordered record
  (moves, decisions, merges, refusals, pings). The log is the ground
  truth; everything above is a view over it.
