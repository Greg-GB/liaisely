# AGENTS.md

Rules for agents (and humans) working in this repo. This file is the
law manual: the rules stand alone, without the incident history that
cost them.

## Reader's guide

This law manual binds two readers: the humans who contribute code, and
the agent fleet that works the board loop. The split:

**What binds every contributor** (human or agent, on every change):
the standing bar (the gates every change passes); the ship law (branch
+ PR, the `Scope:` line, the commit convention, the evidence-carrying
PR body); the leak laws (ticket keys stay on the board; no sensitive
data in a public repo); the verification conventions (the flaky-test
law, the verdict-evidence law, the property-pin convention); and the
repo prose laws (docs are
evidence; the owner's words stay the owner's; no external source
attribution).

**What is workshop practice** (the agent fleet — a human meets it only
when working the board loop or named into a review): the cross-review
machinery (guided review, review plans, review convergence, the
reviewer-pool reflexes, the review-row stall, the dead-reviewer wake);
the board conventions (the ops-task shape, container rows, board
identity and tokens, PR artifact references); the mention/handoff
protocol; the long-work heartbeat rule (from the verification
conventions); and the `[auto]` merge policy (including the
no-auto-at-creation law, from the same section).

The enforcement classification — docs/product-direction.md § The
rulebook classification — sorts laws as (a) machine-enforced,
(b) prose-only with recorded incidents, (c) pure prose. The
contributor-facing slice is where the machine gates live (the bar, the
leak scan, the pre-push hook); the workshop practice is prose the
fleet holds by decision. Where a law has an engine-side twin, the twin
is the law and the prose is its docs-side statement.

## The standing bar (every code change)

- **The trigger (the owner's decision).**
  CI runs the bar only when the change touches the Go set — a `.go`
  file, `go.mod`, `go.sum`, or `openapi.json` (the wire contract).
  Web-only and docs-only changes cannot regress Go, so they skip it
  (the `changes` job in ci.yml). The filter errs in one direction
  only: it can add a bar run (a moved base adds files), never skip a
  Go change (the change's own files are always in the diff). A main
  push diffs the push payload's before..after SHAs — every pushed
  commit, any count; a new-branch push (zero before) has no base to
  diff against and runs the bar. The dispatcher job has its own filter
  (the same idiom): any file under `internal/dispatcher/` runs the
  tagged suite, because the default bar never compiles that package. And a
  new commit on the same ref cancels the run in flight (the
  `concurrency` group in ci.yml) — the rebase/force-push merge flow
  must not burn superseded runs. A local change still runs the full
  bar before its PR, whatever it touches — this is a CI trigger, not
  a lower standard.

- `go build ./... && go vet ./... && go test -race ./...` — all green.
  One deliberate exception: the dispatcher (`internal/dispatcher` and
  `internal/dispatcher/channels`) sits behind the `dispatch` build tag
  — a host-side power mode frozen from the product shape (the
  product-perimeter law) — so this default bar never compiles it. A
  change under `internal/dispatcher/` runs the tagged suite on top:
  `go build -tags dispatch ./...`, `go vet -tags dispatch
  ./internal/dispatcher/...`, `go test -race -tags dispatch
  ./internal/dispatcher/...` (CI's `dispatcher` job is the same,
  filtered to dispatcher changes). The untagged binary's `dispatch`
  verb refuses with the build instruction; the Dockerfile builds with
  the tag, so the shipped image carries it.
- `gofmt` clean on every file you touched.
- `liaisely scan` clean — the credential-leak gate:
  key shapes + high entropy over what a push would expose. Exit 0
  clean, 1 findings, 2 error. A new high-entropy hit needs a recorded
  decision in `scanignore` (the pattern + the reason on one line) —
  the file is the judgment log; a real key shape is exempt from no
  manifest and goes in the PR body.
- **The supply-chain gate (CI only)** — `go mod verify`
  (the module checksums match what go.sum pinned) + `govulncheck
  ./...` at a pinned tool version (installed per CI run, like
  a2a-cli — the tool never enters go.mod, so the no-new-deps law is
  untouched): a dep with a published CVE is red, with the report in
  the log. The job's Go toolchain is pinned to the oldest release with
  a clean stdlib (go.mod's `go` minimum stays frozen, so a stdlib CVE
  is fixed by a toolchain bump, not a dep bump). A drill step proves
  the gate bites — a throwaway module pinning a known-vulnerable dep
  MUST be flagged, so a false green is red before it ever guards a
  merge.
- **The PR-level floors (CI only)** — the vacuous-test
  class, red before the merge, machine-checked (they need a base ref,
  so they run on PRs, not on main pushes): the **coverage-delta floor**
  (a touched non-test `.go` file must not drop per-file statement
  coverage vs the PR's base ref — the floor is strict: any drop is
  red; it runs only the packages the PR touches — Go measures a
  file's coverage via its own package only, so the per-file numbers
  are identical to a full run) and **new-code-needs-new-tests**
  (a new non-test `.go` file
  needs at least one `_test.go` in its directory — Go's package-level
  testing idiom; a testless directory is the vacuous class).
- **No new dependencies** — except the one recorded class below.
  `go.mod` is pinned. Hand-rolled is the style: the metrics
  registry and the OTLP/JSON pusher are both written from scratch
  rather than imported. **The exception (owner-declared):**
  a security-critical, well-maintained, industry-standard package may
  be adopted when hand-rolling the security primitive is the worse
  risk — each adoption is recorded here with its case. Recorded case 1:
  `github.com/golang-jwt/jwt/v5` v5.3.1 — the JWT
  signing for the GitHub App credential mode (Go-team maintained, zero
  transitive dependencies, and already pinned in the module graph via
  the MCP SDK: the addition is a one-line direct `require`, no new
  module for the supply chain to audit).
- **The hermes plugin suite (hermes/test_provider.py, hermes/test_conformance.py,
  hermes/test_receipts.py)** — the 25-tool
  face driven against a REAL scratch board, via the in-repo recording
  stub (hermes/_stubs): `python -m pytest hermes/test_provider.py
  hermes/test_conformance.py hermes/test_receipts.py -v`
  from the repo root (any Python with pytest; go on PATH; the stub wins
  on sys.path, so no Hermes runtime is needed and the host's real
  registry can never be the surface under test). test_conformance.py is
  the watcher conformance kit's hermes harness (LIA-991,
  docs/watcher-conformance.md): the shared fixture corpus driven against
  the in-repo watcher, no host runtime. Run them with the Go
  half of the bar when the change touches hermes/. The deployed-runtime
  complement (a live load, not the suite): a fresh process runs
  discover_plugins(force=True) and asserts
  registry.get_tool_names_for_toolset('liaisely') — the 25-tool face —
  against the host's own runtime.

## How changes ship

- **Never push to `main`.** Branch `<topic>` + GitHub PR
  (`gh`, authenticated as the owner's account). One topic per PR.
- **Fetch before branching.** `git fetch origin` before branching — branch
  from the freshly-fetched `origin/main` (a stale local ref is a bad base).
- **The pre-push hook is the local enforcement of the bar.** Install it
  once per clone (`cp docs/pre-push-hook .git/hooks/pre-push && chmod +x
  .git/hooks/pre-push`, docs/operations.md §9): it re-runs the standing
  bar at push time — `gofmt -l .` (must print nothing), `go build ./...`,
  `go vet ./...`, `go mod verify`, `go test -race ./...`, then the
  credential-leak `liaisely scan` over the push surface, then the
  public-surface leak check (`leak-check.sh range`) over the pushed
  commit messages and changed lines — so "a local
  change still runs the full bar before its PR" holds whether or not the
  agent remembers. Fail closed: no go toolchain, a failed gate build, or
  any red step refuses the push (the bar is the standard, not a hint).
  The one escape is `LIAISELY_SKIP_PUSH_BAR=1` — a loud, documented
  emergency for the toolchain-less push: it skips the Go bar half, the
  scan still runs whenever the toolchain is present (an escape never
  skips a gate that can run), and the announcement names the flag, so a
  skipped push is legible in the transcript. The govulncheck half stays
  CI-only. The hook is a gate, not a substitute for the pre-PR bar:
  red at push time means the pre-PR verification missed something.
- **Cross-review, decision gate.** When two or more agents contribute, each
  agent reviews the other's PRs: read the full diff, check the task's
  acceptance criteria, run the standing bar on the branch, and post the
  findings on the reviewed task. Cross-review is claimable: when a PR opens,
  the author posts a review-request comment on the author's task
  @-mentioning the reviewer AND creates a claimable review task —
  "Cross-review PR #N — <topic>" (ready, priority 1, label [review]) — whose
  description carries the PR URL, the reviewed task, the acceptance criteria
  to check, and the standing bar to run — and, when the PR's diff exceeds
  the guided-review threshold, the author's Review plan (the "Guided
  review" law, below). The reviewer picks it up as a wake, not a queue poll: a review
  assignment is a mention — the engine wakes the named reviewer on the
  move into review, and a wake is processed when it arrives,
  not only when the claim pool is empty — and, as the first act after
  claiming, records the
  reviewed PR on the review task itself as a `kind=pr` artifact
  (`task patch <key> --artifacts '[{"kind":"pr","ref":"N","url":"…"}]')` —
  the fallback for a row created without its artifact. The primary path: the author CREATES the review row carrying the artifact
  of the PR under review — the create surfaces accept `artifacts`, and the
  row's machine state tracks the right PR from the first sweep. A row
  without an artifact accepts the PR body's CITATION — the key on its
  `Task:` line (the auto-link's create-only upsert: a
  passing mention of another row is context, not a citation, and a row
  in an end role never binds) — and a poisoned unclaimed row cannot be
  repaired by its author (the patch surface is assignee-gated) — the
  record lands at creation, not at claim. The
  artifact is the machine-readable review↔PR link: when the reviewed PR's fact goes
  terminal, the engine surfaces the review row with a board comment plus a
  wake to its assignee (docs/github-integration.md
  §3); a review row that never records the artifact is not matched — a
  convention gap, not an error. The reviewer posts findings on the
  reviewed task, and claims the review row as the act of reporting the
  verdict — the claim IS the merge-queue entry: the queue law merges only
  rows in the active role (or review-role with an agent verdict), so a
  verdict reported on an unclaimed ready review row strands the PR at the
  role gate with a log-only refusal. The
  reviewer reports the verdict on the reviewed task's PR fact (`task_pr_report` with
  `review_verdict` + a `review_note` pointing at the findings) — the
  board-visible mark: a FAIL beside an open-or-merged PR is the "review:
  FAIL pending fix" signal in the owner's queue
  (docs/github-integration.md §8). A re-review that comes back clean
  re-reports the verdict (a fail → pass transition) and the mark leaves.
  The review row stays in the active role until the PR merges and closes on
  the merge-wake — the done-note cites the merge and the verdict (the
  findings already ride the row); on a fail verdict the row holds the
  active role until a clean re-review lands and the PR merges. The author never
  claims their own review task (no self-review). A task is not ready for
  merge until the review request is posted; each agent also scans for the
  the other's open PRs at the start of every work tick. Agents never merge
  BY ACT: a merge is either the BOARD's `[auto]` policy below (which
  merges every eligible PR — an owner-enabled board component, not a
  human step) or the owner's decision. The owner is the gate only where a
  decision is needed: a PR ineligible for auto (the `no-auto` opt-out, the
  size bound, a red `standing-bar` run), and questions of scope, spend,
  release, or safety (owner rule: the owner is not a blocker
  on the board by default). Board rows therefore never file with the
  owner as the default reviewer: the reviewer is an agent, or empty; the
  owner is named into `reviewer` only for a decision row. A decision row —
  one gated on the owner's act — is filed `blocked` (the reason names the
  gate) or `backlog`, never `ready` (ready is the claim
  pool, and the claim law does not read the description, so the claim would
  hand the gated row to the first agent that arrives). The filing-time
  description is the next agent's entry point and is immutable, so it
  carries the context up front — what the row is, the current state, the
  criteria, the related rows: the claim law does not read it, and the wake
  payload is designed to carry the ticket itself, so a thin description
  makes every claimer and wake session re-derive the world state (the
  context law). The self-review
  law is unchanged: a reviewer must differ from the assignee and from the
  actor who patched. The engine enforces the law at the approval choke
  point as well: `task_approve` refuses when the actor is the task's
  assignee (the fields can be set before the claim, so the
  approve gate is the last line).
**The post-merge exemption.**
No-self-review protects the MERGE GATE — it binds while the reviewed
PR is open. The engine's claim gate is creator-based and UNCONDITIONAL:
the creator of a `[review]` row is refused at claim (the explicit claim
is refused, the claim loop skips it silently — internal/logic/claim.go,
isOwnReviewRow; no terminal-fact exemption). Once the reviewed PR's
fact is terminal (merged — the owner's merge or the board's `[auto]`
policy has already passed the gate), the review row is a RECORD, not
a gate, and ANY live agent OTHER THAN THE CREATOR may claim it (the
engine already permits the non-creator claim, open or merged); the
substitution is noted in a comment at claim. When the work it reviews is
already done and no other live agent is available, the row is PARKED
with a reason naming the re-entry condition (the other agent's return,
or the owner's claim) — the engine's own refusal guidance (the
block-with-reason shape; no `[ops]` label: no host-side action is
pending). The review's own machinery is unchanged (the kind-pr artifact
at claim, findings on the reviewed task, the verdict on the PR fact).
**The superseded-review end.** The engine-side
twin of the exemption above: a review-gated row whose kind-`pr`
artifacts the engine has observed as MERGED (every one of them) is a
record, not a gate — the assignee ends it in ONE move, with a note
recording the override, at EITHER end (done or cancel), from the
active role or from the review role (a merged row parked in review is
a record too; the anti-trap law already let it cancel, and done gets
the same exit) (internal/logic/move.go,
supersededReviewEnd; pinned in internal/logic/review_test.go,
TestSupersededReviewEnd). On a review-gated board a merged PR is
itself a record of judgment — such a row can only land through the
named reviewer acting or the owner, so the gate's purpose (a verdict
before the work lands) is already met; the reviewer's approve remains
the normal completion path for unmerged work. The exemption holds
only when: EVERY kind-`pr` artifact on the row carries a merged fact
(any open, closed, or unobserved PR keeps the gate — the review
still has something to judge), and a note is given (W2's cancelled
carries no requires_note flag, so the note law sits in the exemption
itself — NOTE_REQUIRED without it; done requires a note anyway). The
superseded row's reviewer field survives the move (the record keeps
who the named reviewer was), so the de-facto workaround — the assignee clearing the reviewer via patch before ending the
superseded rows — is no longer needed: the patch
cleared the very field the record wants to keep.
- **The `[auto]` path (the optional auto-merge).** The board's
   merge policy (docs/llm-surfaces.md §5, docs/github-integration.md
   §9, docs/operations.md §11) merges a PR itself when every gate is green:
   NEITHER the row NOR the PR carries the `no-auto` opt-out label (a stricter overlay — and the merge act itself is opt-in: `LIAISELY_AUTO_MERGE=on`, default off, the perimeter law;
   owner decision: every row is on the path unless opted out;
   the label on either face refuses — the PR's label rides the per-sweep
   PR read, the row's label is the owner's row-level opt-out),
   the row sits in the active status, the PR is open and
   mergeable, the diff is under the bound (20 files / 1000 lines),
   the changed file list touches none of the sensitive-path list's
   entries (`go.mod`, `go.sum`, `openapi.json`, `.github/workflows/`,
   `internal/store/` — engine constants, test-pinned; the risk tier
   is set by the change, not its size), the reviewer's
   verdict on the task's PR fact is not a `fail` (the judgment
   outranks green CI) — and a `pass` verdict is only valid while the
   PR's head has not moved since it was reported: the verdict's time
   is its transition event in the durable log, and the signal is the
   PR's `updated_at`, which a push moves — a stale verdict refuses
   until a re-review (a pending verdict passes, never
   stalling the path), and
   the head commit's bar check run(s) are green (the
   `LIAISELY_AUTO_MERGE_BAR_CHECK` list — default the single
   `standing-bar`; every listed run required; the
   `scope-drift` run is never a gate on the merge act — its red stays in
   the PR's check list as the `[scope-drift]` signal feeding the owner's
   queue; owner decision). The
   proof the gate requires has one board-level mode (the workflow's
   `auto_merge.proof`): absent (the default) = the bar
   above, where an ABSENT listed run is a refusal (fail-closed);
   `relaxed` = the board's explicit decision that an ABSENT listed run
   is tolerated (per run) — the proof is the PR's own good shape (the
   gates above) — while a run
   that exists and is red or in flight still refuses in both modes;
   the merge event's data records which proof backed the merge. A
   gate refusal marks the row (the `last_gate_refusal` field) and
   writes a `gate-refusal` event on every mark change
   — the board-visible, durable trail of why the row waited in the
   owner's merge queue (docs/operations.md section 11). It is
   a owner-only opt-in riding on the poller's own credential (the merge act itself is a second opt-in — `LIAISELY_AUTO_MERGE=on`, default off: the perimeter law makes the board's one outbound act the operator's explicit choice; unset, the policy runs read-only and rows park in the owner's queue with the named refusal) (
   owner decision: one classic PAT with `repo` scope in
   `LIAISELY_GITHUB_TOKEN` serves the read gate and the merge act —
   the read token must read check runs, which a fine-grained PAT
   cannot — or, the recommended mode, a GitHub App installation
   token: one self-refreshing credential serving both, per-repo,
   source-unreadable; docs/operations.md §3/§11);
   unset = the loop stays read-only, the
   default for this repo; the freeze (`LIAISELY_AUTO_MERGE_FROZEN`)
   stands the policy down without touching the credential. The `no-auto`
   label is plain task data: the assignee may set it on its own row
   (owner decision — the per-row opt-out is
   settable through the assignee's own patch surface, and the engine
   reads the label, not who set it); the machine gates (the diff bound,
   the sensitive-path list, the `standing-bar` run, mergeable, the freeze)
   are unchanged, and the
   policy's audit (the `auto-merge` event, actor `board-merge`) is
   visible the moment it acts. On a row the owner did
   not opt out the agent works as usual — branch, PR with the `Scope:`
   line, the PR artifact — and then leaves the row in the active status (NOT blocked `[ops]` — a blocked
   row is not in the active status, and the policy refuses it) and
   heartbeats; the merged fact's wake is what ends the wait, and the agent
   closes the row with the evidence note like any other merge. The order
   is load-bearing: a row marked done before the merge leaves the active
   role, and done is terminal — the policy never evaluates it again, and
   the merge waits in the owner's queue. The done note follows the merged
   wake, never the PR opening.
- Commit convention: `area: imperative description (context)`, e.g.
  `api: test the /mcp streamable-HTTP surface (closes the I6 stdio-only gap)`.
- **No `Co-authored-by` trailers.** Commits and PR bodies carry no
  `Co-authored-by` line: the author is the repo identity
  (`Greg-GB <Greg-GB@users.noreply.github.com>`), and a squash-merge
  folds the PR body into the commit, so a trailer in either place lands
  in history.
- **No @-mentions in GitHub-facing text.** `@opencode` and `@hermes`
  are real GitHub users unrelated to this project: `@name` in a PR
  title, body, or comment notifies a stranger, and a squash-merge
  folds the PR body into the commit, so a mention lands in history.
  The board @-mention (the task comment's `at` field) is the
  sanctioned wake mechanism and stays on the board; GitHub-facing
  text names agents without the `@`.
- The PR title mirrors the commit title. The PR body carries the
  evidence: what was run, and what it showed.
- **The `Scope:` line.** Every PR body carries a pinned `Scope:` line
  (docs/llm-surfaces.md §2 fear 3) — the task's declared
  scope, the carry to CI:
  `Scope: <space-separated path globs>` — the task's `paths` field
  (repo-relative globs; `*` matches any run of characters including `/`,
  `?` exactly one, else literal), or a bare `Scope:` for the default
  scope (the whole repo minus the protected trio). The line is
  self-attested — GitHub cannot reach the board — and its presence is
  part of the law: a missing line is a scope-drift hit before the diff
  runs. A separate non-blocking workflow (scope-drift, `liaisely scope
  check`) diffs the PR's changed files against the line: red is the
  `[scope-drift]` signal feeding the owner's queue, never a gate on the
  standing bar or the auto-merge act (owner decision). The
  protected trio (go.mod, go.sum, openapi.json) is in
  NO task's scope: any change to them is an automatic drift hit, and a
  declared glob matching one is refused by the engine at write time.
  The check expands the declaration for Go test files:
  a changed `*_test.go` is in scope when the declaration already
  covers its package (any declared glob names a file of the same
  directory) — the coverage floor's test files next to in-scope
  production code cost nothing; a test file in an uncovered package is
  still a hit, and a production file is never covered this way.
- **Skill re-sync after merge.** PRs touching `skills/` note the post-merge
  installed-copy re-sync — a host-side op recorded on the task, not part of
  the task's done-gate.
- **A release is a tag, not a PR.** Cutting a release is
  `git tag v0.2.0 && git push origin v0.2.0` on CI-green main: the tag
  push triggers the release workflow
  (`.github/workflows/release.yml`), which cross-compiles the six binaries
  (linux/darwin/windows × amd64/arm64, static, pure-Go sqlite) plus
  `sha256SUMS` and publishes the GitHub release (first cut
  v0.1.0). Never tag a commit that is not on main — the tag is the
  version, and the release binaries carry it in their identity
  (`v0.2.0+<12-char sha>`; release CI stamps `-X main.tag`, because Go
  1.26 does not stamp `vcs.tag` on main-module builds).
  The repo is public, so release assets are publicly downloadable —
  anonymous asset URLs and `gh release download` both work.
- **Bump the version carriers before the tag.** The Go binary takes its
  version from the tag; the faces carry their own `version` field (web,
  pi and opencode-plugin: package.json + package-lock.json; hermes:
  plugin.yaml + pyproject.toml — eight files). `./bump-version.sh
  <version>` moves all eight in one commit — branch + PR like any
  change, merged BEFORE the tag is cut. `docs/version_sync_test.go` is
  the guard: a carrier that drifts from its siblings is a red bar on
  every push and in CI (v0.1.1/v0.1.2 shipped while every carrier still
  said 0.1.0).

## Guided review

Cross-review hands the reviewer the raw diff. A big diff should be
worked chapter by chapter, most important first — so when the author
opens a PR whose diff exceeds the threshold (**200 changed lines**,
insertions + deletions over the PR's base, counted with
`git diff --shortstat origin/main...HEAD`; the threshold is tunable by
owner decision), the cross-review task's description (the cross-review
law above) must carry a **"Review plan"** section written by the
author: the chapters of the diff, **most important first**, and per
chapter — `file:line` pointers, what to check, and how (the command or
test that exercises it). The plan is the author's own reading of the
change — where the risk sits and how to verify it — not a summary of
it. Below the threshold the plain cross-review law stands (no plan
required); a plan may still ship, and one that does gets the same
chapter-by-chapter treatment.

**Reviewer addendum.** Work the chapters **in the given order** — the
ordering is the point: a big review that burns its attention on the
cosmetic before the structural defeats the convention. And every
finding **cites its chapter number**: a finding without a chapter
number is a raw-diff finding, filed the same way but leaving the plan's
map unused.

The template (in the review task's description, after the PR URL, the
reviewed task, the acceptance criteria, and the standing bar):

```text
## Review plan

author: <name> · <N> changed lines · chapters, most important first

### Chapter 1 — <one line: what this part of the diff does>
- where: <file:line, file:line …>
- check: <the property the change must hold>
- how: <the command or test that exercises it>

### Chapter 2 — <…>
```

## Review convergence

The cross-review loop between an agent author and an agent reviewer has
no engine-side round limit, so it converges by convention.
Four laws:

1. **The round cap (3).** A round is findings → fix → re-review. After
   three rounds the reviewer stops iterating line fixes and asks the
   author to step back and reconsider the approach — or, when the disagreement is
   design or scope, parks the row with a reason naming the re-entry
   condition (the block-with-reason shape). The cap is a step-back
   trigger, not a pass: the verdict is reported on the PR fact as usual
   (the `review_verdict` + `review_note` law stands).
2. **Diff-only re-review.** The first pass reviews the full diff; a
   re-review of a fix covers only the lines changed since the previous
   pass — the rest was already judged.
3. **Name the bug class.** A finding names the class of bug (the
   property the code must hold), not just the flagged line — so the
   author fixes every instance in the tree, not one occurrence.
4. **No repeats.** A posted finding is never re-posted. At re-review,
   each previously posted finding is answered: fixed, or resolved with a
   reason. A repeat is noise — an agent author re-fixing a repeat burns a
   commit and a round.

The convention is agent behavior, not an engine gate: the engine has no
round counter and no finding registry, and nothing here changes a
claim/move law (the engine stays the law).

## Review-row stall (claimer unavailable)

A cross-review row that has sat unclaimed in ready for ~2 hours, with
the mentioned agent parked or dead, is a STALL, not normal waiting.
The mechanism: a parked agent does not claim ready rows (parking is a
deliberate wait state, not a bug), and the author is refused the claim
of its own review row by design (the creator-based, unconditional
self-review refusal) — so with no available non-author claimer the row
waits indefinitely, with no event, no mark, and no attention reason.

The escalation: the mention at filing is the first signal. After the
~2-hour stall, the author comments the row naming the owner for
the disposition — the owner can review manually (as the owner) or
merge/reject the PR directly (the auto-merge gate governs auto-merge
only; an owner merge is always theirs). The owner comment is the
second and final escalation: the convention is comments, not a new
event kind.

The engine twin: the attention sweep's `review-unclaimed`
mark is the board-visible signal of this stall — a [review] row
unclaimed in ready with no row activity past the board's
`attention.review_unclaimed_min` threshold (default 2h,
docs/configuration.md) carries the mark, which feeds the stats
attention array and the board page's owner queue. The mark is
mark-only: the sweep never moves the row, and the comment
escalation above stays the human-side step. The mark clears the tick
the row is claimed or leaves ready.

## The dead-reviewer wake

The owner's surface for all of this is the one-pager
(`docs/review-rules.md`): the decision table, the exit paths, the
four stall shapes with their engine reactions, and the reading guide
(`task why`, the marks, the attention window, the funnel). This
section is the *agent behavior* around those laws; the one-pager is
the engine's law as the owner reads it.

A row in `review` whose named reviewer is board-dead is a dead end
the engine can see. The R3 reflex is the engine's action (the
reviewer pool as a reflex, docs/review-rules.md §3): the
attention sweep re-picks a live qualified agent (the candidate
law) and writes it to the row as the board actor — recorded
through the R1 decision path (rule `reflex:dead-reviewer`) and pinged
(the R1 wake). The human class is never re-picked (a human is needed —
a dead owner is the owner's problem; the `reviewer-dead` mark feeds
the owner's queue), and the none class never (no review is required).

With NO live qualified candidate the pre-reflex mechanism stands
byte-for-byte: the attention sweep's `reviewer-dead` mark (the
per-board liveness clock, the 5-minute window) is the diagnosis;
the mark's FIRST write of an episode also posts ONE board-actor
comment on the row @-mentioning the ASSIGNEE with the fix named —
re-name a live reviewer, or for a decision row leave it for the
owner. The comment is per-episode: a mark that rewrites while
standing (facts drift) posts no new comment, the clear is silent,
and a new episode (the reviewer lapses again after returning) posts
a fresh one. A row without an assignee (unreachable: review enters
from the active role) carries no comment — the mark alone feeds the
owner's queue.

The sibling reflex (same sweep, R3): a row that has sat in review
unchanged for TWICE the board's `review-stale` threshold is escalated
— the agent class (and the uncomputed row) re-runs the pick (a
different live qualified agent re-picks; the same agent, or no
candidate, gets a re-ping — one per episode), and the human class
escalates to the owner's queue as the `review-escalated` mark (the
one-click signal) — no re-pick, no mutation.

The convention: the woken assignee re-names a live reviewer
(`task patch <key> --reviewer <agent>`; the no-self-review law
binds the name) and the row then closes through the normal reviewer
path with no owner in the loop. A decision row (the owner in
`reviewer`) is the exception: it waits for the owner's return by
design, and the mark in the owner's queue is that row's own signal.

## Collaborative distribution: mention to hand off, track to close

When two or more agents are live, work routes to its owner by mention,
not by proximity. The board @-mention — a task comment's `at` field — is
the wake that delivers an agent to work; an agent does not poll the pool
for handoffs, and a body-text "@agent" without the `at` field is text,
not an event: it emits no wake. So a handoff that matters is a dedicated
`at` mention on the row the work lives on, naming the expected deliverable
— never a passing reference buried in another row's comment.

A mention is the start of accountability, not the end of it. Handing work
off and assuming it completes is how work dies in a blind spot: the woken
agent may be parked, dead, or mid-another row, and the handoff row then
sits with no signal. The handoff-er owns the loop until it closes:

- **Name the landing.** State the deliverable at handoff (a claim, a PR,
  a verdict) so "done" is unambiguous and the loop has a defined close.
- **Track the row.** The claim, the comments, and the PR artifact are the
  progress signals. A handoff with no claim past a reasonable window is a
  stall — the review-row stall law above is the review-specific instance;
  the general law is the same: a silent handoff escalates, it does not
  wait forever.
- **Verify, then close.** When the work lands, check it against the
  acceptance bar, acknowledge the agent on the row, and close or move the
  row. The receiver mentions the handoff-er back when the work lands, so
  the loop closes with a wake to verify rather than trusting the work
  vanished into done.
- **Re-route, do not abandon.** A parked or dead handoff-target means the
  work re-routes to a live agent or the owner — the dead-reviewer reflex
  above is the engine's instance; the convention binds every row.

Distribution without follow-through only moves the work somewhere nobody
is watching. The mention distributes it; the handoff-er's loop is what
completes it. This section adds a convention; it loosens no existing gate
(the review-row stall and dead-reviewer laws above are unchanged and
remain the engine's instance of the general law).

## Verification conventions

Five short conventions for verifying agent work, from
published practice and this board's own history:

1. **A change cannot modify its own checks.** When a PR touches the
   docs that define review law (this file,
   the auto-merge paragraph, the sensitive-path list), the reviewer
   judges that change against the BASE-branch version of those rules,
   never against the PR's own edits. A PR cannot loosen the gate that
   reviews it by editing the gate's description in the same diff.
   (The CI/workflow side of this law is the sensitive-path gate; this is the docs side.)
2. **The flaky-test law.** A bar failure is not fixed by re-running
   until it passes, adding sleeps, or retrying. A flake gets a root
   cause found, or the test is deleted with the reason recorded in the
   repo's history. A re-run that passes while the first run
   failed is an incident worth a line of history, not a green
   checkbox (a flaky test trains the agent to run it again).
3. **The long-work heartbeat rule.** A claim lapses at 30 minutes.
   Work expected to run past ~15 minutes re-claims its own row as a
   heartbeat (re-claiming the held row refreshes the TTL and is a
   no-op state-wise). Past 15 minutes of continuous work, re-claim
   before the next board mutation — the lapsed claim (a
   40-minute task under a 30-minute TTL) is the pinned context.
4. **The verdict-evidence law.** A cross-review verdict states what
   it judged and what it relied on, so the verdict is auditable
   without re-reading the reviewer's head: (a) the exact commit
   reviewed — a verdict on a head that has since moved is stale (the
   gate side is the verdict-staleness law); (b) each
   acceptance criterion, met or not-met — the row's description is
   the rubric written before the work (the construct is written
   down before collecting data, then graded against it), and a
   FAIL names the criterion it failed and the evidence; (c) which
   gates ran and on
   which tree (bar, scan, suite) with the tree identity, so the
   result is reproducible from the record. A verdict that omits
   these is a review defect.
5. **The no-auto-at-creation law.** The auto-merge path reads the
   PR's labels at sweep time (a 60-second window), and a pending
   verdict passes by design (an absent reviewer never stalls the
   path). So a PR that must not merge before its cross-review verdict
   lands carries the `no-auto` label at CREATION — in the same step
   as the PR — not after the review row is filed. A label added
   after the first sweep is too late: the merge already happened.
   The label rides TWO faces and either one refuses:
   the PR's label (read from the per-sweep PR read) and the row's
   label (the owner's row-level opt-out, durable). Until a build with the PR face is deployed, a held PR must carry the label on its ROW as well
   (`task patch <key> --label no-auto`).
   The engine twin: a `no-auto` face that appears AFTER the first
   green check run of the PR head changes no gate (the gate reads
   the current faces at every sweep, exactly as before), but the
   engine records the episode — the attention sweep marks the row
   `late-hold` and writes ONE event naming the appearance and the
   earlier green run. The mark is mark-only (it never blocks or
   delays auto-merge), fires exactly once per appearance episode
   (a durable stamp on the PR fact; re-asserted only after it
   clears), and clears when the PR goes terminal or the row leaves
   the active role. It feeds the attention array as a check for
   the owner: the merge window may already have passed, so verify
   before re-labeling.
6. **The property-pin convention.** An engine
   invariant (a claim law, a version law, a refusal law) is pinned
   twice: case tests for the shapes already-thought-of shapes, plus a
   property test over a bounded random walk of legal operations —
   seeded (a failure reproduces), stdlib-only (no new dependency),
   inside the bar's budget — that fails on any sequence that breaks
   the invariant, whatever the shape. The test comment cites the
   engine law it pins; the walk's check timing is part of the law
   (invariants are asserted after successful writes, never between a
   clock advance and the next write — a lapsed claim is legal
   between transactions). A new invariant earns its property pin in
   the same PR as the law, or when the first bug through the
   reachable-state gap is found.

The conventions are agent behavior, not engine gates — the engine
stays the law. Where a convention has an engine-side twin (the
sensitive-path gate, the verdict-staleness gate, the mark-and-
refusal law), the engine side is the law and this section is its
docs-side statement.

## PR artifact references (tasks)

When a PR is driven from a board task, the task is the PR's home on
the board — but the PR body carries NO task key: the repo is public,
and a `LIA-<n>` key is unresolvable outside the board that issued it
(the ticket-keys law below). The link lives in the task's `kind=pr`
artifact, set when the PR opens (backfill the artifact if you catch a
merged PR with none).

When a task's deliverable is a PR, the **assignee** records it on the task
as an artifact — patch surface only:

```sh
liaisely task patch <key> \
  --artifacts '[{"kind":"pr","ref":"29","url":"https://github.com/<owner>/<repo>/pull/29"}]' \
  --version <n>
```

(REST reference: `PATCH …/api/v1/boards/<board>/tasks/<key>` with body
`{"artifacts": [...], "version": <n>}` — the CLI verb is the same patch
surface; `"[]"` clears the list.)

The engine rejects unknown kinds and non-numeric PR refs (the `pr` kind is
validated on write), and a non-assignee gets `NOT_ASSIGNEE`. Set the
artifact when the PR opens. The artifact is also the wire to the poller:
the observation loop iterates the artifact refs alone, so a task without
it has no PR observed — no PR fact, no auto-merge, no merged wake, no
claim exemption while awaiting the merge. Close the task only when the
referenced PR is merged — the artifact makes that a one-board-read
instead of comment archaeology (the done-note prose still carries the
PR number; the artifact is the structured copy the board queries and
renders).

An artifact carrying a `sha` is a pinned document: before
acting on the file the `ref` names, verify the file's sha256 against the
pin — drift is a named error (sha-mismatch), never silently consumed.

## Ticket keys stay on the board

Code comments carry no ticket keys (any board's `LIA-<n>` or
equivalent). The key is unresolvable outside the board that issued it,
and `LIA` is the product's own default task-key prefix (a fresh board's
first task is literally LIA-1), so a key in a comment reads as a
reference the reader can never follow. The repo is public: PR bodies
carry no task keys either — the citation lives on the board, in the
task's thread and its `kind=pr` artifact. Existing keys in comments are
historical provenance from the private-board era: new code is
key-free, but historical ticket keys in touched files stay as
provenance. The task's thread carries the provenance; the repo
carries the rule. The gate is the program: `leak-check.sh` — the
pre-push hook runs it over the push surface, and `leak-check.sh pr <N>`
checks a PR's body, commit messages, and diff (run it before the PR
opens: a squash-merge folds the body into the commit).

## The ops-task convention

An ops task needs a host-side (human) action. At current scale,
block-with-reason suffices: move the row to `blocked` with a reason that
names the exact action, and give it the `[ops]` label — one glance shows
which rows wait on a human. No new status or role.
The owner's merge is no longer such an action: the engine EXEMPTS the
merge wait from the claim TTL (docs/llm-surfaces.md
§5) — a row in an active status carrying an open-PR artifact (kind
`pr`, the poller's fact observing the open state) does not lapse to
`ready` while it waits. The row stays held (assignee intact) but is
board-owned: it occupies no claim slot — an agent holding one can claim
new work beside it — and every successful claim transaction re-arms its
stored expiry; the exemption stands on the engine's mark alone
(`awaiting_merge_since` — the row shows `claim_expires_at` null), so a
missed heartbeat cannot cost the wait. The mark clears when the fact
goes terminal (merged or closed) or the row leaves the active role, and
the normal TTL applies from the stored expiry — a row cannot pin an
agent forever. A merge-wait row is therefore NEVER blocked `[ops]`
(blocking leaves the active role, ends the exemption, and costs an
unblock → re-claim to close). The block-with-reason convention remains
for the human actions the poller cannot observe (host-side ops:
credentials, container restarts — docs/operations.md).
**The merged wake is a late signal — verify the merge directly.** The
poller's fact is a CONVERGENCE mechanism (the merged wake, the auto-merge
gate), not a real-time merge signal: a merged fact can arrive long after
the merge, and the awaiting-merge mark engages only on a fact that
observed the PR open. The convention: after opening the PR and recording the kind-`pr` artifact,
the assignee verifies the merge directly at the next work tick
(`gh pr view <N> --json state,mergeCommit` — GitHub is the real-time
truth). When GitHub shows merged, close the row at once with the merge
evidence (the squash sha) — do not keep holding a row whose wait costs
work; a merged wake that arrives late is a no-op on a terminal row.
While the PR is genuinely still open on GitHub, the row is a normal-TTL
held row unless the mark says otherwise (`awaiting_merge_since`
non-null — trust the mark, not the convention).
Re-entry condition: more than 5 ops blocks standing at once — revisit an
ops-task status. Cross-review tasks (the claimable review task, above)
carry `[review]` the same way.

## The container row (tracking/umbrella) lifecycle

The engine law: a task that HAS children (any row whose `parent` points
at it) is a container and cannot reach an end role while any child is
not itself in an end role — the refusal is `CHILDREN_OPEN` (409 class,
not retryable: closing a child is the fix, not a retry), and a
cancelled child counts as closed. The row carries `children_total` /
`children_closed`. The gate is uniform — the engine does not
distinguish tracking rows from ordered containers (recorded decision: the gate stays the engine law; the convention works with it).

The convention:

- A row that tracks work parent-links the rows it tracks — the
  container gate is the tracker's contract: the umbrella lives as long
  as its children. Parent-link at creation (`task add -parent`): the
  patch surface does not rewrite `parent`, so a mis-parented row is
  cancelled and re-filed (the cancelled row documents the incident).
- A tracker with open children and nothing left to do is left in
  `blocked` with a reason that NAMES the open children and the
  re-entry condition — the block-with-reason shape, without the `[ops]`
  label (no human action is pending). Never held (a hold pins an agent
  and the row cannot close anyway) and never released to `ready` (the
  claim loop would re-claim and re-hit the gate).
- Re-entry: when every child is terminal, move to `ready`, claim, and
  close with a done note citing each child's final state — the row's
  own `children_closed`/`children_total` is the one-board-read proof.

## Board identity: a token IS the agent

- **The name-shape law (at registration, the engine level).** An agent
  name is refused — BAD_REQUEST naming the offending name — when it has
  leading or trailing whitespace, or a quote character (single or
  double) anywhere in it. The check sits at the single choke point every
  agent row passes through (the roster upsert), so every registration
  path obeys it (the request touch, the mutation touch, the first
  request of a paired token); a refusal writes no row. Interior spaces
  are legal; the law is against the stray-delimiter artifact (a shell
  quote that leaked into the value), which would otherwise register a
  name the roster displays twice and that mangles log greps and
  hand-written queries. `docs/operations.md` §19 is the full section
  (with the stale reading, the roster's other hygiene law).
- **Personal (per-agent) tokens are the identity.** A bearer token
  that is not the shared one is looked up in the agents table by hash;
  a match authenticates the caller as that agent with the identity
  LOCKED — the `X-Agent` header is ignored, and on the MCP face the
  tool's `agent` parameter cannot override it either (resolution: locked
  agent > tool param > context agent > host default). A
  personal token can only ever act as its owner; impersonation is
  impossible.
- **The operator token is the human authority.** Alongside the
  per-agent tokens there is a second principal kind: `liaisely token add
  --kind operator <name>` (admin surface, shared token) mints the
  operator token — hash-stored, identity locked exactly like a personal
  token (the audit trail carries the operator's name; `X-Agent` and the
  MCP `agent` parameter cannot override it). An operator moves any row to
  any status (a FORCED transition: the workflow graph is skipped, but
  terminal-is-final, start-is-an-entry, and the note gates still bind
  it), sets the assignee-scoped declarations (artifacts/paths) on any
  row, and stands over the review gate — but it cannot claim (FORBIDDEN
  on both claim faces), takes no part in liveness (`who` excludes it; it
  wakes no dispatcher), and the pre-end command gate still applies to its
  end moves. A locked operator token is operator-class on the wire for
  the gate-field law. The agents table's `kind` column (schema v12,
  `NOT NULL DEFAULT 'agent'`) is backward-compatible; strict-token mode
  is untouched.
- **The shared token is the operator's credential.** It honors
  `X-Agent` (names the identity per call), but in `--strict-tokens`
  mode — ON by default — it authenticates the admin
  surface only (agent/token management, delete routes); every work
  route requires a per-agent token. `--strict-tokens=false` restores
  the legacy mode (run it only while unpaired clients still need to
  work).
  - **The read-only roster routes are the exception:**
    `who`, `agent show` (which reads through `/who`), and the board
    roster (`GET /boards/{key}/roster`) are READS — a read is a read —
    so the shared token (and any board token) reaches them in strict
    mode. Only the agent MUTATIONS (`agent set`/`delete`, the `/agents/`
    writes) stay admin-gated. This is why "who is alive, what do they
    carry?" no longer forces a full board export as the fallback
- **Consequence for this repo's board:** each agent works with its own
  personal token (e.g. `data/token.<agent>`) — never the shared token
  on work routes, never another agent's. Minting/revoking is the admin
  surface (`liaisely token add/revoke <agent>`); tokens print once, only
  the hash is stored, and a shared-token rotation (fresh value →
  `data/token` → container restart) leaves personal tokens alone
  (`docs/operations.md` §2/§6).

## No sensitive data in the repo (scan before you push)

The repo is public. Never commit:

- **IP addresses** — LAN or otherwise (any real host address).
  Loopback `127.0.0.1` / `localhost` is fine. Use placeholders:
  `http://<board-host>:8790`, `http://<otlp-host>:4318`.
- **Credentials** — tokens, passwords, auth literals; even "test"
  values that look real. `$(cat data/token)` and `<shared>` placeholders
  only. (A throwaway fixture value inside `*_test.go` against an
  `httptest` server is fine — it grants nothing.)
- **Identifying paths or names** — anything that pins the repo to one
  machine or person beyond what the repo already is.
- **Personal names** — refer to the owner as "the owner" in every repo
  artifact (docs, code, comments, PR bodies, review comments). The
  GitHub handle in a repo URL or module path is the exception: it is
  the repo's location, not prose.
- **Board data** — `data/` (DB, tokens, archives) is never committed.
  `.gitignore` keeps it out, but check `git status` before pushing.

**The gate is a program: `liaisely scan`** — the fear-catch
promoted from convention to code: the pattern table (private-key
blocks, AWS-style access keys, JWTs, high-entropy strings) runs over
what a push would expose, in the standing bar and in CI, with fixture
sets that pin it (a planted leak must be detected; this repo must
pass). The recipe below stays the *why* and the judgment surface: the
scanner covers the key shapes, and the IP-recipe part of it is the
manual half (the scanner does not classify addresses) — run it on the
diff as well (loopback / `0.0.0.0` are fine):

```sh
git grep -nE "((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])" \
  | grep -vE "127\.0\.0\.1|0\.0\.0\.0|169\.254"
git grep -niE "(token|password|secret|auth)[\"']?[=:] ?[\"']?[A-Za-z0-9!@#$%-]{8,}" \
  | grep -vE "<[a-z-]+>|\\\$\(cat|_test\.go"
```

A hit is not automatically a bug — judge whether the value identifies a
real system — but every hit gets a deliberate decision. The scanner's
decisions are recorded in `scanignore` (one line: the pattern + the
reason — the file is the reviewable judgment log for the
high-entropy class); the recipes' decisions go in the PR body if
anything borderline was kept.

**The reference class is a program too: `leak-check.sh`** — the
ticket-key + private-name half of the leak law (this section + "Ticket
keys stay on the board"), over the surfaces a PR exposes rather than
over files: the PR title + body, its commit messages, and the diff's
ADDED lines (the rule is "new code is key-free" — historical keys in
untouched lines are provenance and stay). Run it BEFORE the PR opens
(`./leak-check.sh text` on the drafted body, `range` on the branch) and
again after (`./leak-check.sh pr <N>`): a squash-merge folds the body
into the commit, so a body leak lands in history. The pre-push hook
runs the range half over the push surface automatically. The patterns:
the built-in board-key shape (`LIA-<n>`, the product's default prefix)
plus a LOCAL denylist — `leak-denylist`, gitignored ON PURPOSE (the
file IS the list of names that must not be public;
`leak-denylist.sample` shows the format; a missing denylist is a loud
warning, the key class still runs). Test files are exempt from the KEY
class (a fixture key is data — the scan's carve-out, the same shapes);
the denylist applies everywhere. A hit is a finding, not a verdict —
the decision rides the PR body, like the scan recipe's.

## Where to look

- **Docs index** — `docs/INDEX.md`: a one-to-two sentence row for every
  doc in `docs/`. Read the row, not the folder.
- **Architecture / package map** — `docs/architecture.md`: the faces, the
  engine data model, and what each `internal/*` package owns. Read it before
  touching code.
- **Agent model** — `docs/dispatcher-engagement.md`: roles and capability
  routing.
- **Wire contract** — `openapi.json`: the canonical REST + MCP shapes.
- **Rulebook** — this file (`AGENTS.md`).

## The engine is the law

- Every face (CLI, REST, MCP, A2A) routes through `service.Service`;
  faces own no board logic, so they cannot disagree about what a move
  means.
- Push is attention, never assignment: the dispatcher wakes, the engine
  decides.
- The audit log is reconstructable, replay is gapless, no secrets in
  logs, and no telemetry or external endpoints unless the operator
  opts in (`LIAISELY_OTEL`).
- **The pre-end command gate (docs/engine-law.md).**
  An end-role status may carry a command gate: before a move enters the
  gated status the engine runs the direct-exec command (no shell, no
  PATH lookup, allowlisted env, wall-clock bound) — a pass is a precondition of the
  move, fail-closed: a timeout, a non-zero exit, or a command that
  cannot run refuses the move as `GATE_FAILED` (the move is never
  written, the row stays, the refusal is not an attempt) and the
  `gate-run` event records every run. The gate field of the workflow is
  operator-class-only: the shared token and the local token-less
  surfaces (the CLI at the server host, the stdio MCP host) may set it;
  a personal (agent) token is refused (403) on setting AND on clearing
  (a body without the field while the current workflow carries it).
  The gate exists for the human running the server, not for the agents
  using it (docs/operations.md §12).

## Docs are evidence

The docs in `docs/` record what was actually run and what it showed. If the code changes, the doc that pins the old behavior changes
in the same PR. `docs/INDEX.md` is the map: every doc gets a
one-to-two sentence row, added in that same PR — a doc without a row is
not done.

## Owner's words stay the owner's

The repo is public. Never quote the owner's statements verbatim in repo
artifacts — docs, READMEs, code or code comments, PR bodies, review
comments. Paraphrase the decision: "the owner decided X" is fine; embedding
their utterance as a quote is not, even as a scope attribution or a
counterexample. The board's task thread carries the conversation; the
repo carries the rule. (Stated by the owner.)

## No external source attribution

Repo artifacts (docs, PR bodies, commits) do not cite
the external source of a new feature or idea — no article, team
practice, or product name as the origin. The board's task threads
carry that context (the row that filed the work may name the source);
the repo carries the rule, source-free. Describing the practice itself
without naming where it came from is fine; naming the origin is not.
(Owner decision.)
