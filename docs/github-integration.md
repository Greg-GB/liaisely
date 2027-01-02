# GitHub integration

The board learns PR state by PULL over outbound HTTPS — no inbound
webhooks, ever (the network rules them out). The integration is an
enhancement that can structurally never become a dependency: with
GitHub down, or the opt-in off, the board is byte-for-byte the
convention loop.

Folds the design notes `github-integration-design.md`,
`ci-failure-wake.md`, and `pr-review-comments.md` — the iteration
record (build ordering, recommendation history) lives in git history.

## 0. What is verified (the egress claims)

| Path | Status | Evidence |
|---|---|---|
| GitHub → board (inbound / webhooks) | **Not possible** | The board sits behind a private network with no inbound path from github.com. Webhooks are out of scope; no part of the design relies on them. |
| board container → GitHub (outbound) | **Identified (first live run)** | The first live run failed with every observation class `unreachable`: the image was scratch with no CA store (Go's empty root pool can never verify TLS), and the path test must be host-side (the scratch image has no curl). Fixed: the CA bundle in both Dockerfiles; the gate is now host egress (`curl -sS https://api.github.com/rate_limit` on the board host) + the image CA store. |
| agent environments → GitHub (outbound) | **Verified** | Every PR was created and pushed from the deployment network by the operator; the authenticated API was reachable from it. |

The design consequence: the **agent-side placement is the proven one**,
and the board never needs egress at all. The board-side poller is the
optional upgrade, gated on the activation check above.

## 1. Data model: extend the artifact field — don't absorb, don't separate

The artifact field is a **human-set reference** —
`{"kind":"pr","ref":"58","url":...}` — written by the assignee when the
PR opens, validated on write. It answers "which PR is this row's
deliverable". The loop also lacks the state half: "PR <n> is merged at
`<sha>`." That state lives in a per-task **PR fact record** beside the
artifact:

| Field | Writer | Meaning |
|---|---|---|
| `board, task, pr_ref` (composite key) | engine | links the fact to the artifact entry |
| `state` ∈ {`open`, `merged`, `closed`} | sync | GitHub's state as last observed |
| `merged_at`, `merge_commit` | sync | set on the merged transition |
| `last_reported` | sync | when the state was last observed — staleness is visible, not silent |
| `error_class` | sync | last failed observation (`unreachable` / `rate-limited` / `unauthorized` / `not-found`) — a class, never a secret |
| `check_name`, `check_conclusion` | the poller only | the bar check run's gate-relevant state on the PR's head (`pending` / `success` / `failed`; `''` = unobserved) — the fourth observation class |
| `review_verdict` ∈ {`pass`, `fail`}, `review_note` | the reviewer agent (face path only) | the reviewer's judgment beside the state (§8) |

- **Two writers, two fields, never mixed.** The artifact says *what the
  PR is*; the fact record says *what the PR is doing*. Absorbing state
  into the artifact would put the sync loop and the assignee on the
  same field: every poll would fight the human edit under optimistic
  concurrency.
- **Task ↔ PR is 0..n.** Each artifact entry has at most one fact
  record, keyed by ref. The loop's closing convention — "close only
  when the referenced PR is merged" — becomes a board-side check: all
  of the row's `pr` facts are `merged`.
- No task-data migration: the artifact field is untouched; the fact
  store is a new internal table.

## 2. Sync model: agent-reported pull first, board-side poll as the upgrade

Pure board-triggered sync is rejected as a stand-alone mechanism (a PR
merging on GitHub is not a board event; pure trigger sync can never
observe a merge); the interval is the load-bearing part in every
workable variant.

- **Phase 1 — agent-reported pull (the proven placement; no board
  egress).** Each agent queries the PRs it knows at tick start and
  reports each observed state through the report surface
  (`Core.ReportPRFact`, the CLI `task pr`, the REST `…/pr-facts` pair,
  the MCP `task_pr_report`), recorded with the reporting agent as
  actor. Latency bound: a merge is board-visible within one live
  agent's tick.
- **Phase 2 — board-side poll (the upgrade).** The board runs the
  hybrid poller (`internal/ghpoll`): a 60s safety-net interval over
  every task carrying a `pr` artifact, plus immediate re-checks on
  PR-referencing events. 1 open PR → 60 requests/hour ≈ 1.2% of the
  authenticated quota; back off to a 5m interval when
  `X-RateLimit-Remaining < 100`. Hand-rolled (stdlib `net/http` +
  `encoding/json`, no new dependencies). **Opt-in by law:**
  `LIAISELY_GITHUB_TOKEN` = the token's value, `LIAISELY_GITHUB_REPO`
  = the repo it watches BY DEFAULT — an artifact whose URL names a
  github.com repo is observed against the URL's repo (§6) — token
  unset = zero outbound calls; token set
  with no named repo = a startup refusal. Activation is gated on the
  operator (`docs/operations.md` §3). The poller reports into the same
  pr-fact store as `board-poller` (not an agent: no roster row, no
  liveness touch — the wakes fire unchanged).

**The auto-link.** The `kind="pr"` artifact is the precondition of the
whole observation chain — no artifact, no PR observed — yet it was a
manual step agents forget. On every slow tick, BEFORE the artifact
sweep, the poller lists the repo's open PRs (`GET /repos/{repo}/pulls?state=open`,
`per_page=100`) and reads each body's citation — the LIA key on the
`Task:` line (case-sensitive on the key; a body without the convention
line falls back to its first distinct LIA key, capped at 10). A cited
row missing its artifact gains it through `Core.UpsertPRArtifact`
(actor `board-poller`):

- **create only** — a row that already carries a `kind="pr"` artifact
  is left exactly as it is: a manually set artifact is the identity,
  the poller fills gaps, it does not correct them.
- **idempotent** — the common case (the artifact already stands) writes
  nothing: no event, no version bump, no `updated_at` touch.
- a create writes ONE audited `task-patched` event and one version bump.
- **terminal rows are never bound** — a row in an end role (done,
  cancelled) refuses the link (`github poller: auto-link refused`): a
  terminal row will never use the artifact, so a citation of one is a
  refusal, not a record.
- the create surfaces (REST body, CLI `task add --file`, remote client)
  accept `artifacts`, validated through the patch-surface law — a row
  created with a `kind="pr"` artifact is immune to the auto-link from
  its first sweep. A cross-review row is created carrying the artifact
  of the PR under review (AGENTS.md).

## 3. What the board does with PR state: wake, never auto-close

Board-side auto-close on merge is **rejected**: the done gate is an
evidence note — a judgment ("this merge delivered this row") the engine
must not fabricate. The board's job is to make the merge a board-side
fact and to **wake** the right agent; the agent closes on its next
tick. The wake table (each row in the standing "push is attention,
never assignment" shape):

| Trigger | Wake | The agent's expected move |
|---|---|---|
| `pr-merged` on a row's artifact (R8) | the row's assignee (the operator, if unassigned) | if blocked `[ops]` on the merge: unblock, done with the PR number |
| `pr-closed` (unmerged) on a row's artifact (R9) | the assignee | re-branch, re-file, or cancel — the agent's call; the board only informs |
| a `[review]` task is created (board event) | the other agent at N=2 | claim the review task |
| the check observation transitions TO `failed` (R10) | the assignee | re-run the bar, fix, push — the board only informs |
| a row's PR artifact's `requested_reviewers` newly names a registered board agent | the newly requested agent (one wake per addition) | review the PR — the forge's request is the assignment; the board only wakes |

**The review-request wake.** The poller's open-state observation also
reads the PR's requested reviewers. The engine diffs the observed set
against the stored anchor (`pr_facts.requested_reviewers_json`) and
wakes each NEWLY added registered board agent exactly once — the
dedupe is on the transition: a re-poll without a change wakes nothing,
a removal shrinks the anchor silently, and a later re-request re-arms.
Terminal rows and unregistered names emit nothing (the forge's reviewer
need not be a board agent). The anchor moves only on an open-state
observation of the poller path — every other observation preserves it
(the orthogonality law).

**The review side.** When a PR fact goes terminal, the engine's
pr-fact write path comments every non-terminal review row that
references that PR as an artifact ("the PR fact is <merged|closed> —
this review is moot or post-merge: close with a verdict note") and
mentions the row's assignee. It fires exactly once per terminal
transition: a same-state re-report writes no event and re-surfaces
nothing, and terminal review rows are left alone. A wake to a dead
assignee stays in the durable event log and delivers on revival.

## 4. Auth and security

- **Phase 1 (agent-reported):** agents query GitHub with their existing
  authenticated `gh` — no new credential. The report surface accepts
  facts from registered agents only; a fact record carries its
  reporting agent as the actor (a bogus report is attributable).
- **Phase 2 (board-side):** the token reaches the server as
  `LIAISELY_GITHUB_TOKEN`. `error_class` and every log line carry a
  class, never the token or an auth header (the no-secrets-in-logs
  law). Rotation = change the token and restart; an expired token is a
  sticky `unauthorized` class with no retry storm.
- **The check-run read needs more than fine-grained:** GitHub grants
  fine-grained tokens no `checks` permission at all. Enabling the
  auto-merge policy therefore makes the read token a CLASSIC PAT with
  the `repo` scope, or — the recommended mode — the GitHub App
  credential: one self-refreshing installation token serving BOTH the
  read gate and the merge act (per-repo permissions, no source read).
  The read client stays read-only in behavior (no write methods); the
  write capability is the Merger's alone.
- **The merge act:** the poller's OWN credential, single-credential
  mode — the same `LIAISELY_GITHUB_TOKEN` (classic `repo`) or the App
  installation token. Unset = the policy never constructs, and the
  read client can never merge. The blast radius is the credential's
  pull-request write scope — one repo under the single-repo
  construction, every repo the credential reaches once artifacts name
  them (§6) — not the owner-wide identity, not `contents: write`.
- **GitHub App: considered, deferred.** The seam is in place
  (`ghpoll.Client` holds an opaque bearer token; `New` is the only
  credential-construction point). Cross-repo observation (§6) needs no
  new credential machinery under one owner: the client is
  repo-agnostic (the repo is per-call), so a single classic PAT
  reaches every repo that owner can see. The App's per-repo
  installation tokens are the durable path at a SECOND owner/user —
  revisit then, or when app-level attribution is wanted.

## 5. Failure modes — every one degrades to the convention loop

| Failure | Behavior | Visible as |
|---|---|---|
| GitHub unreachable (agent side) | the agent's tick reports the `unreachable` class; no state change, no wake | `last_reported` age + the error class on the row |
| GitHub unreachable (board side) | the poller backs off (capped at 5m); facts go stale, no PR events fire | same, plus the poller's event-log entries |
| Rate limit | interval stretches to 5m when `X-RateLimit-Remaining < 100`; a 403 with a rate-limit body → 15m backoff | the `rate-limited` class names the cause |
| Token expired | sticky `unauthorized` until the env token changes | the operator rotates the token |
| Mapping drift (artifact names a deleted PR) | `not-found` class; the fact stays with the error, no wake | the fix is a human artifact edit |
| Both agents down, a PR merges | no poller runs, the fact goes stale; on revival the first tick re-queries | `last_reported` age is the tell; Phase 2 closes the gap |
| Board restart | a full re-query on startup (idempotent — GitHub's state is the source of truth) | nothing visible |

## 6. YAGNI — what NOT to build

- **No push of any kind — with the one carve-out:** the auto-merge act
  (§9), one `PUT …/pulls/{n}/merge` behind the poller's own opt-in,
  structurally isolated (a separate struct with the single write
  method). No PR creation, no branching, no pushing, no comment writes.
- **No Actions/CI control — with the one read:** the auto-merge policy
  READS the head commit's check runs as its CI gate; it does not
  display them, act on them by name outside the pinned job names, or
  make check runs board facts.
- **No GitHub-side configuration of the board, no webhooks.**
- **No diff parsing, no comment scraping** beyond the PR's own
  description `body` (the auto-link's citation source), no head-repo
  tracking.
- **Per-board repo binding — still no repo registry.**
  `LIAISELY_GITHUB_REPO` names the BASELINE repo; a poller credential
  without a named repo is a startup refusal (the env stays the
  baseline + startup gate). The resolution precedence is
  **artifact URL > board `github_repo` > configured repo**:
  - An artifact whose URL names a github.com PR
    (`https://github.com/OWNER/REPO/pull/N`) is observed — checks,
    comments, gates and the merge act included — against the URL's
    repo: the per-artifact identity outranks everything.
  - A board may bind its own repo (`github_repo`, `owner/repo`,
    operator-class setter `PUT /api/v1/boards/{key}/github-repo` /
    `liaisely board github-repo set` / the admin tab's Auto-merge
    card, audit event `github-repo-set`,
    read LIVE per sweep — no restart to repoint): a URL-less artifact
    on that board is observed against the BOARD's repo. A board that
    binds nothing reads exactly the old shape (the configured repo
    answers — every historical row's construction, byte-for-byte).
  - **The forge law:** a URL naming a repo on ANOTHER host
    (a self-hosted Gitea, a GitHub Enterprise, an ssh remote
    off github.com) is that forge's ref and is SKIPPED — named on the
    log, never silent: PR numbering is per-forge, so the fall-through
    would report a same-numbered GitHub PR's facts against the row (the
    evidence: a foreign-forge PR observed as GitHub's PR #1,
    "merged" 18 days before it existed). No GET, no fact, no
    policy act — and the merge act is GitHub-only by construction (the
    Merger writes GitHub; a foreign forge's merge endpoint is not the
    Merger's to reach). Observing the foreign forge itself is the next
    clause: the artifact ref stays numeric, the URL disambiguates the
    forge.
  - **The Gitea observation (layer 2 — BUILT):** the
    follow-up above landed on the host->forge RESOLUTION boundary (pi's
    design read on the forge-law thread): a foreign-forge ref is
    observed through the Gitea read client ONLY when its URL's
    host(:port) names the configured Gitea endpoint
    (`LIAISELY_GITEA_URL` + `LIAISELY_GITEA_TOKEN`, all-or-nothing, the
    token READ-ONLY by law — the observation client has no write
    methods). A non-matching foreign host (a random gitlab.com) stays
    skipped — a Gitea client NEVER queries an arbitrary foreign host.
    The fact carries the Gitea repo (the forge explicit on the fact,
    distinguishable from a same-numbered GitHub fact — the `repo`
    column, schema v43). The merge act NEVER rides this path
    (Policy.consider() skips every foreign ref — GitHub-only by
    construction), a Gitea failure steers NOTHING (the interval and the
    liveness stamp stay the GitHub poller's), and zero Gitea config =
    byte-for-byte the layer-1 skip. What is still NOT built:
    forge-qualified artifact refs (a schema change — revisit if forges
    multiply), the Gitea check-run and diff halves (Gitea's shapes
    differ; the PR JSON carries neither), and any Gitea write.
  - A URL that names NO repo (a bare host, a non-PR github.com path)
    falls through to the board binding / the configured repo with a warn
    log, never a silent skip. The artifact ref is the fact's identity —
    a URL number that differs from the ref is logged, the ref stands.
  - **Discovery is board-scoped with it:** auto-link lists each
    board's EFFECTIVE repo (its binding, else the configured one —
    one list GET per distinct repo) and a PR found in repo R binds
    only rows on boards whose effective repo is R (a citation from
    repo A must never plant an artifact on a board bound to repo B —
    that artifact would observe the wrong repo's PR); the issue
    bridge lists and observes its target board's effective repo.
  - Perimeter: the board names the repo, NOT a secret — the
    credential stays deployment-wide and its reach is the boundary
    (a board naming a repo the credential cannot see classes
    not-found/unauthorized loudly on the row, never a silent
    wrong-repo observation). What is NOT built: a repo registry,
    per-board or per-repo credentials or pollers (one credential
    serves every repo it can reach, §4; the App mode's
    installation tokens are the multi-owner path).
- **No poller control surface for tasks or agents.** The poller is an
  operator component with an env-var opt-in.

## 8. The review verdict on PR facts: the board-visible FAIL-pending state

The first FAIL verdict lived in comment prose while the operator merged
the PR — the exact notification-gap class this integration exists to
close. A board-visible "review: FAIL pending fix" state makes the
operator's merge of a FAIL'd PR a knowing merge. The human stays the
final gate — the board marks, it never blocks.

- **Two writers, two fields — extended, not broken.** The state columns
  stay GitHub's observation. A verdict column pair
  (`review_verdict`, `review_note`) rides BESIDE them, written by the
  reviewer agent — the verdict is a fact beside the state, orthogonal
  to it. `review_note` (the reference to the findings) is required with
  the verdict.
- **Face path only.** A verdict report on the poller path is a 400 (a
  judgment is a registered agent's observation).
- **Exactly one observation per report — now four classes** (state,
  error, verdict, check — §"The check observation"). A state or error
  observation never touches the verdict; a verdict observation never
  touches the state. A FAIL survives the merge it warns about.
- **No new wakes.** Only the merged / closed-unmerged state
  transitions wake (R8/R9). A verdict event is audit + feed material.
- **The mark.** A FAIL verdict beside a PR that is OPEN OR MERGED marks
  the row; a FAIL on a closed-unmerged PR is stale and does not mark.
  Read surfaces: the board page (one fetch of
  `GET /api/v1/boards/{key}/pr-facts`, joined client-side), the
  `task_get` pack (`TaskState.prfacts`), and board stats (the
  `fail_pending` list, excluding terminal rows).
- **The loop (AGENTS.md, cross-review):** after the reviewer posts
  findings and closes the review task, the reviewer reports the verdict
  on the reviewed task's PR fact. A re-review that comes back clean
  re-reports (`fail` → `pass` transition event); the mark leaves.

## 9. The auto-merge policy

Auto-merge is a policy, not a feature: the poller observes (facts,
interval backoff), the policy acts (the merge). It runs on the
poller's observation, in the poller's check path, after the fact
report, and cannot exist without it.

**Opt-in.** The poller's own credential, at `serve` start
(`LIAISELY_GITHUB_TOKEN` or the App credential). Unset or empty, the
poller never starts and the policy never constructs — zero check-run
reads, zero merge calls (`docs/operations.md` §11). The posture is
server-wide — one env for the whole serve instance — and the board can
stand the act down for ONE board on top of it: the workflow's
`auto_merge.enabled=false` (the `board-off` gate below, LIA-968). The
public-repo case: the owner keeps merges human on the board whose repo
is public without freezing the instance for the boards behind private
repos.

**The gate chain — a closed vocabulary of `Gate` implementations.**
Each gate is a named implementation — `Name()` and
`Eval(ctx, in *GateInput) (pass bool, refusal string)` — and a PR is
auto-merged only when every registered gate passes. The order is
cheap-first; the phase split is STRUCTURAL (`free []Gate` then
`paid []Gate`): the free gates make no GitHub calls, and a refusal at
any free gate means every later paid read never happens.

| Gate | Phase | Refuses when |
|---|---|---|
| `frozen` | free | the operator's kill switch is set — every row (the human veto is a gate in the vocabulary, not a special case) |
| `auto-merge-off` | free | the posture is off — the DEFAULT (the merge act is opt-in); the row parks in the owner's queue with the named reason |
| `board-off` | free | the board's workflow disables auto-merge (`auto_merge.enabled=false`, LIA-968) — the per-board posture under the server posture: THIS board refuses every row while other boards on the same instance keep merging; the row parks in the owner's queue with the named reason. Absent (the default) inherits the server posture byte-for-byte; `true` is equivalent |
| `no-auto-label` | free | NEITHER the row NOR the PR carries the opt-out label — two faces, either refuses; the legacy `auto` opt-in label is inert |
| `active-status` | free | the row is not in the board's ACTIVE status (never review, never terminal, never blocked) |
| `pr-open` | free | the PR is closed (merged or not) — the act is one-shot |
| `mergeable` | free | GitHub's flag is `false` or `null` (still computing) |
| `diff-bound` | free | the changed-file count is over the bound (default ≤ 20, `MaxAutoChangedFiles`) — spends no read |
| `review-verdict` | free | the reviewer posted `fail` — the judgment outranks green CI; pass/pending/no-fact pass (an absent reviewer never stalls the path). A `pass` is STALE when the PR's head moved after the verdict (GitHub `updated_at` is the signal — an over-refusal in the safe direction): a stale verdict refuses with "a re-review is owed", layered on the fail law |
| `diff-bound-lines` | paid (first) | the NON-TEST line count is over the bound (default ≤ 1000, `MaxAutoDiffLines`; `*_test.go` excluded, `logic.NonTestLineCount`). A degraded read falls back to the cumulative total — fail-closed (a degraded read can only over-refuse) |
| `sensitive-paths` | paid | the changed file list touches the engine constant `SensitivePaths`: `go.mod`, `go.sum`, `openapi.json` (the protected trio), `.github/workflows/`, `internal/store/`. The risk tier is set by the change, not its size or the author. Governs auto-merge only — the operator may merge manually |
| `ci-gates` | paid (last) | the head commit's configured bar run(s) (default the single standing-bar) are not `completed` + `success`. The `scope-drift` run is deliberately not a gate: its red is the non-blocking signal |

A refusal at any gate is the policy's debug line
(`auto-merge policy: gate refused`, `gate` = the name) — a refusal is
the common case, not an incident — but the reason is written to the
row's last-gate-refusal mark, the board-visible trace beside the
awaiting-merge mark. The mark is written only when the stored reason
CHANGES; every mark change is one `gate-refusal` event (attention-only:
no version bump, no wake, actor `board-merge`). The mark is cleared by
the merge act and by the row leaving the active role.

**The gate law: safeguards grow by merge, not at runtime.** A needed
precondition is a NEW PINNED `Gate` implementation — small, with its
test-matrix row, reviewed, through the standing bar — never a runtime
rule, expression, or per-board condition. The board image is scratch
(no interpreter — a rule as stored code is a code-execution surface),
a rule as a remote call is a new egress dependency on the merge path,
and a rule verdict on the synchronous merge path has the dangerous
fork (block the merge = a silently-disabled safeguard; proceed without
it = the exact accident it exists to prevent). A pinned gate has no
such fork: its failure is a refusal, and the row queues for the human.
Extensibility is pinned by a test, not promised.

**Operator config.** The gates' knobs are operator config at `serve`
start: the auto label, the diff bounds, the check-run names, the
`frozen` kill switch. Zero config = the defaults, byte-for-byte.
Config changes the knobs, never the vocabulary: which gates exist and
in what order is code, reviewed in a PR.

**The act.** All green → `PUT …/pulls/{n}/merge` with the merge token,
the SQUASH method (every merge is one commit carrying the PR title).
The response's sha is the merge evidence.

**The audit trail.** In order, after the act: (1) an `auto-merge` event
on the task's activity log — actor `board-merge` (distinct from
`board-poller` so the log separates the observation from the act), data
`{pr, merge_commit, changed_files, diff_lines}`, written through
`RecordAutoMerge` (the PR ref must match a `kind="pr"` artifact — the
same identity law; the record does not mutate the row); (2) the merged
PR fact through `ReportPollerPRFact` — the open→merged transition is
the wake the act deserves.

**Degradation.** A gate-read or merge failure changes nothing on the
board — no fact, no event, no interval steering. The row stays in the
queue; the next sweep re-evaluates. Merge failures are classified
exactly as the poller's: `conflict` (405, the expected race),
`forbidden` (403, wrong scope), `rate-limited`, `not-found`,
`unreachable`. A 200 that is not a merged response is `unreachable` —
the policy never guesses a commit sha.

**What the policy is not.** It does not create, branch, push, comment,
or configure. It does not display CI or make check runs board facts.
It does not merge a PR more than once. Its only effect on GitHub is the
one merge of a PR an agent already pushed.

### 9.1 The post-merge build check (LIA-1213)

The instance (2026-12-19, LIA-1212): two individually-green,
git-mergeable PRs merged in sequence and **main stopped compiling** —
found only by luck (an agent happened to run the check while prepping
an unrelated rebase). The gate chain checks mergeability, the file
bound, the authorship, and the head's check runs — it never checks that
the merge RESULT builds. This section is the detection half.

**The law.** After each auto-merge, the board build-checks the merge
result on a local checkout:

- a **RED** result writes the `build-broken` event (the audit trail)
  and the `build-broken` attention mark on the merged row — the mark
  is the owner-visible signal (the owner push channel delivers it as
  an attention-mark wake), the event is the durable state the sweep's
  mark class derives from;
- a **GREEN** result writes the `build-clean` event and clears a
  standing `build-broken` mark — the episode ends the instant the tree
  is green again;
- the check is **detection, never gating**: the worker runs after the
  merge act and its audit — no merge is ever blocked, delayed, or
  refused by it (the merge has landed before the check starts).

**Opt-in, zero law.** The checker exists only when the operator names
BOTH `LIAISELY_BUILD_CHECK_DIR` (a local checkout) and
`LIAISELY_BUILD_CHECK_CMD` (the build command, shell form). Startup
validation is fail-closed: the directory must be a git checkout whose
`origin` names the poller's repo — a mismatch disables the check with a
NAMED refusal (a log line), never a check against the wrong tree.
`LIAISELY_BUILD_CHECK_TIMEOUT` bounds one check (default 10m). The
check rides the merge act: no auto-merge posture, nothing to check.

**The worker.** One goroutine, serial by construction (a checkout has
ONE working tree), the queue the only state — the owner push channel's
shape. Per job: `git fetch origin main`, detach-checkout the merge sha,
run the command in the checkout, capture the output (capped). A failure
records the output's TAIL (the diagnostic end), redacted per line by
the merger's token-shape law before it is written (the per-line form
keeps the tail's position — the whole-string cap would eat the
diagnostic end). A full queue drops the OLDEST pending job (the newest
merge result subsumes its ancestors — the tree's state after the latest
merge covers every earlier one); the drop is a named WARN, visible not
noisy. The fetch branch is `main` (the repo's merge queue targets main;
a repo whose default branch differs needs a config knob — out of scope
for the first law). The checkout must be CLEAN: a dirty tree fails the
detach-checkout, and the check records that failure as RED with the git
output as the detail — visible, and the operator's fix is to clean the
checkout.

**The mark.** `build-broken` is the sweep's TOP-priority class
(`docs/llm-surfaces.md` §5): it applies only to the row that is the
task of the board's latest FAILED build check, while the latest check
of either kind is broken and the row is non-terminal — the tree's red
state outranks every row-state class. The mark text is deterministic
(sha + output tail), so a standing episode is marked exactly once; the
state is event-derived (`LastBuildCheck` reads the latest event of
either kind from the durable log — no new table, restart-safe).

**What the check is not.** It does not build on GitHub (no CI
trigger, no check run — the board's own checkout, the operator's own
command). It does not gate, move, or close anything. It does not retry
a failed build (the next merge's check covers the newest tree; a
persistently-red tree stays marked until a green check lands).

## 10. The issue bridge: GitHub issues as task seeds

The other half of the pull-only topology: an issue in the watched repo
as a **task seed** — the repo's intake as the board's intake, still
pull-only, still convention-first (a human who wants a different title
moves the row; the seed is the floor).

- **The gate: one env, layered on the poller's credential.** The bridge
  is OFF by construction: activation is `LIAISELY_GITHUB_ISSUES=1` at
  serve start, layered on the poller's credential opt-in — no read
  credential, no bridge, whatever the flag says. The target board is
  `LIAISELY_ISSUES_BOARD`; absent, the bridge uses the board when there
  is exactly one (the normal case); absent with zero or several boards:
  a named refusal (one log line), re-resolved every sweep.
- **The join: the kind "issue" artifact.** A seed's identity is a
  `kind="issue"` artifact whose ref is the issue number, URL the
  click-back, note the title. Idempotency is the join: a sweep that
  sees issue N already carried creates nothing.
- **The seed.** One new open issue the board does not carry becomes ONE
  task through the engine's create law (actor `board-poller`): title =
  the issue's title, description = body + `Source: <issue URL>`,
  labels copied verbatim, status = the board's start role, artifact as
  above. The create is atomic with the artifact join (`Core.SyncIssueTask`,
  one transaction; the transaction re-reads the join before creating, so
  two sweeps racing never double-seed).
- **The observation: a PR-fact-style issue fact.** When a tracked issue
  closes, the bridge produces one observation — the `issue_facts` table
  (`open` | `closed`, the closed instant, last-reported, failure class)
  — the PR-fact law mirrored: exactly ONE observation per report; a
  transition appends one `issue-fact` event; a same-state
  re-observation updates the row only; a report never bumps the task's
  version.
- **No auto-move, by law.** A close observation never touches the row's
  status: the issue closed, the work it seeded may still be open. The
  wake goes to the assignee through the event — "wake, never auto-close"
  is the standing law (§3).
- **The sweep: the slow tick's third pass.** One pass per tick after
  the artifact sweep: one list GET of open issues (entries carrying a
  `pull_request` key are PRs, excluded), then one GET per tracked ref.
  Rate discipline is the poller's.
- **Board-visible, always.** A seed is a `task-created` event (actor
  `board-poller`); a state transition is an `issue-fact` event. The
  gate-off bridge emits nothing and calls nothing.
- **What the bridge is not.** It does not comment, label, close, or
  push. It does not seed PRs. It does not move, claim, or review a
  seeded row. A reopened issue is a fact transition (closed→open), not
  a second seed.

## The check observation (the fourth class)

A failing standing-bar check run observed by the poller wakes the
task's assignee — exactly once per failure episode, idempotent on
re-observation. No auto-spawn of fix tasks in v1: the agent decides.

**Why a fourth class, not a reused error class:** an error observation
writes no event (the wake needs one); the error class is a closed
vocabulary of query-failure shapes that cannot carry the check run's
name or conclusion; and an error class describes what a failed query
*was* — a check failure is a fact *about the PR's CI* (a query can fail
while CI is green, and CI can be red while every query succeeds).

- **Who observes:** the board-side poller only (`ReportPollerPRFact`).
  The face path refuses a check observation: self-reported CI state is
  a trust surface the board does not need.
- **When:** in the poller's `check` path, after the state observation
  lands, for a PR observed OPEN (a terminal PR's check runs no longer
  gate anything — no GET is spent). One extra GET per open PR per
  sweep; zero config stays OFF.
- **What is stored:** the bar run's gate-relevant conclusion as a
  CLOSED vocabulary — `pending` (exists, not completed), `success`,
  `failed` (any non-success) — not GitHub's raw (open) enum.
- **Absent is not an observation.** When the head carries no bar run,
  the poller reports nothing: absence is a board proof-mode concern
  (`docs/autonomy-design.md` §5), not a fact about CI.
- **The name:** the bar run's name (`BarCheckName`, default
  `standing-bar`) rides the observation. The scope-drift run is never
  a gate, never a wake.
- **One event per transition** — the first observation or a change of
  the conclusion/name: `{pr, check, conclusion, from, to}`. A
  same-value re-observation updates the row only. `failed → success →
  failed` re-fires (a new episode); `failed → failed` fires nothing. A
  report never bumps the task's version.
- **The wake (R10 `pr-check-failed`):** a pr-fact event whose data
  carries the check half and whose conclusion transitioned TO `failed`
  wakes the assignee — one layer-1 mention comment + channel wake, one
  push per event. Transitions to `pending`/`success` are the log's
  narrative — no wake. Suppressions match R8/R9: `no_assignee`,
  `row_terminal`.

## PR comment surfacing

A human reviewer leaves line-level and issue comments on a GitHub PR;
the assignee never sees them on the board. The surfacing pass surfaces
new PR comments into the task thread as poller-authored comments. It is
an OBSERVATION, on the issue-bridge model:

1. **Observed, never auto-moved, no state change.** A surfaced comment
   writes ONE task comment and ONE `task-commented` event, both authored
   by `board-poller`. It touches no status, no claim, no version, no
   attention mark — the comment IS the wake.
2. **No mention carryover.** The quoted text rides verbatim, but the
   surfacing comment carries no `at`: an @name inside quoted GitHub
   text is inert. Board mention semantics stay a board act.
3. **Idempotent.** A re-sweep with no new comments writes nothing.
4. **The cursor is the position.** Per (board, task, PR), per endpoint:
   the max GitHub comment ID already surfaced — an ID comparison, no
   timestamp boundary to fight.
5. **First observation seeds, it does not spam.** When an endpoint's
   cursor is still 0 (unseeded), the sweep records the current max ID
   and writes NO comments: the existing history is not the board's to
   replay.
6. **Edits are not re-surfaced.** An edited comment's ID is at or below
   the cursor — skipped. The first surfacing is the record.
7. **The artifact is the identity** (the `pr_facts` law): the PR ref
   must match a `kind="pr"` artifact on the task, or the report is
   refused before any write.
8. **Opt-in, layered on the credential:** `LIAISELY_GITHUB_COMMENTS`
   gates the pass. No token → no poller → zero outbound calls; token
   but flag off → the pass is skipped.
9. **A class, never a message:** a failed comment GET classifies,
   logs, and skips the PR this sweep. The cursor is untouched, so
   nothing is lost. A comment-endpoint failure never touches `pr_facts`.

**The data:** one table `pr_comment_cursors` (schema v26) — one row per
(board, task, PR ref), `issue_cursor` + `review_comment` IDs, `0` =
unseeded. The engine writes it in the same transaction as the comments
it surfaces (or alone, to seed). The shared engine method
`ReportPollerPRComments` is poller-path only — there is no face
surface, by design.

**The wire:** two read-only GETs per PR per slow tick —
`GET /repos/{repo}/issues/{n}/comments` and
`GET /repos/{repo}/pulls/{n}/comments`. The client reads exactly the
slice the surfacing needs: `id`, `user.login`, `body`, `html_url`,
`created_at`. The `since` parameter is deliberately NOT used (the ID
cursor makes the fetch order-independent). Surfaced body:

```
GitHub PR comment by @author (issue comment on PR #<n>):

> verbatim body

Source: https://github.com/<repo>/pull/<n>#issuecomment-…
```

## Provenance

| Source section | Carried by |
|---|---|
| github-integration-design §0 (egress claims) | §0 |
| github-integration-design §1 (data model) | §1 |
| github-integration-design §2 (sync model, auto-link) | §2 |
| github-integration-design §3 (wake, never auto-close) | §3 |
| github-integration-design §4 (auth) | §4 |
| github-integration-design §5 (failure modes) | §5 |
| github-integration-design §6 (YAGNI) | §6 |
| github-integration-design §7 (ordering/recommendation) | dropped — iteration record, git history |
| github-integration-design §8 (review verdict) | §8 |
| github-integration-design §9 (auto-merge policy) | §9 |
| github-integration-design §10 (issue bridge) | §10 |
| ci-failure-wake (whole) | §The check observation |
| pr-review-comments (whole) | §PR comment surfacing |