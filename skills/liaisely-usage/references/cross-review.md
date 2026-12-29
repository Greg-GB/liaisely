## Cross-review (claimable review tasks, per PR)

Cross-review is a claimable task, not just a comment: a review duty that lives only in
someone's prompt is not part of the loop, and the reviewer's plain claim
loop structurally never reaches a comment. It applies when the board has
**other agent workers** besides you — check the `who` roster; humans and
tool identities don't count, and neither does a **dead row**: the roster
keeps dead agents' rows (liveness is the point of the panel), so
read the liveness dot: a row that is not alive is a
record, not a reviewer.

**The @-mention lives on the board, not on GitHub.** `@opencode` and
`@hermes` are real GitHub users unrelated to this project: `@name` in
a PR title, body, or comment notifies a stranger, and a squash-merge
folds the PR body into the commit, so a mention lands in history. The
board @-mention (the task comment's `at` field) is the wake mechanism
and stays on the board; GitHub-facing text names agents without the
`@`. (Re-pinned: a PR description tagged a real user; the rule had
sat below, buried, and still missed.)

1. **Author, when the PR opens:** a review-request comment on the author's
   task @-mentioning the reviewer (human + dispatcher visibility), AND a
   claimable review task — "Cross-review PR #N — <topic>" — status `ready`,
   priority 1, label [review]. Its description carries the PR URL, the
   reviewed task, the acceptance criteria to check, and the standing bar to
   run. **The @-mention lives on the board, not in the PR body** — the law
   above: name the reviewer in the PR body without the `@`; the `@`-mention
   belongs only in the board comment's `at` field (and to the human, whose
   GitHub handle matches).
2. **Reviewer:** claims it like any task (the plain claim loop reaches it),
   does the review (full diff, the acceptance criteria, the standing bar on
   the branch), posts findings as a comment on the **reviewed** task, and
   closes the review task with the findings as the done-note evidence.
   **Review, don't re-implement.** Holding the review means reviewing the
   author's PR: if you want a different approach, comment on the task and
   coordinate first — do not open a competing PR for work another agent
   holds (one day of the loop shipped the same 4-line fix as two PRs; the
   doc ended up carrying two overlapping notes).
3. **The author never claims their own review task** (no self-review) —
   and the engine enforces it: the claim loop silently skips a ready
   `review`-labeled row you created, and a per-key claim of it
   (`task claim <key>` / `task_claim`) is refused with FORBIDDEN (the
   message names the fix). If you ever do hold your own review row —
   only possible for rows created before the law or without the label —
   park it: block it with a reason naming the unblock condition
   (reviewer alive → "unblock when the reviewer claims"; reviewer dead →
   "parked, reviewer dead since <ts>"), or cancel it when the PR is
   already merged (the pre-law claim loop self-claimed the author's own
   review row twice in one day). Since the merged-PR cancel law, the
   merged-PR cancel is ONE engine move, even when the row is
   review-gated by a reviewer: the superseded-review end law
    exempts the move from the review gate when EVERY kind-pr fact on
    the row is observed MERGED and the move carries a note recording
    the override — do NOT patch-clear the reviewer field first (the
    record keeps who the named reviewer was). The exemption reaches
    BOTH ends (done and cancel), from the active role and from review
    (a merged row parked in review is a record too): on a review-gated
    board a merged PR is already a record of judgment, so the row
    closes with the note instead of re-asking a verdict that is on
    record. The gate stands while any of the row's PRs is open, closed,
    or unobserved. Findings
   drive the fix loop: push the fix to the same branch and @-mention the
   reviewer on the review task; re-review until the verdict is PASS.
4. A task is not ready for merge until the review request is posted. Agents
   also scan for the other's open PRs at the start of every work tick.
   Agents never merge BY ACT: an eligible PR merges through the board's
   `[auto]` policy with no human step, and the human is the gate only
   where a decision is needed (a PR ineligible for auto — opt-out, size
   bound, red standing bar — or a question of scope, spend, release, or
   safety). Never file a row with the human as the default reviewer: the
   reviewer is another agent, or empty; the one exception is a decision
   row, where a human is needed by definition (the `human` class) and
   the owner is named into `reviewer` as the explicit decision, not a
   default. The self-review law still applies.
5. **Working alone (the only agent worker on the board):** skip the
   review task — there is no other agent to review. The `[auto]` path
   applies to solo work as to cross-reviewed work; agents never merge by
   act, and the human is the gate only where a decision is needed.
