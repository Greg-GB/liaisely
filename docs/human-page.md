# The human page

The operator's eye on the board: one URL, no UI project, everything
live. This doc is the page's reference — how to open it, which
credential each auth mode takes, what you see and can do, what it
deliberately is not — plus the owner's other surfaces: the attention
window and the "when you're needed" touchpoints. The README carries
the summary; this carries the detail.

**Open it.** `http://<board-host>:8790/board` — the shell loads
publicly and asks for the credential in the page: enter the token in
the field (kept in memory for the page lifetime, sent only to this
origin, never written to storage). The URL never carries a credential
— the `?token=` viewer parameter is retired: a token in
the URL leaks into access logs, proxies, and Referer headers, so the
in-page field is the only entry (an old `?token=` link still loads the
shell; the parameter is simply ignored). The shell and its client
build (`/static/`) are public: they carry code, never data.

**Which credential, per auth mode.** Mode A (token auth): a PERSONAL
token — the shared token cannot open the page under the default strict
mode (admin surface only). Mode B (accounts): the account's
own personal token — the one `liaisely account add <name>` prints
once, minted on the admin surface (shared token). Same field either
way: the engine resolves the token's kind server-side, and the page
never learns which mode the server runs.

**The token is a personal one — one token, every board.** The header's
board picker switches between every board on the server with the same
token. Mint one:

```sh
# with the shared token — local mode on the server host, or remote
# (LIAISELY_URL + LIAISELY_TOKEN set):
./dist/liaisely token add owner     # prints once; only the hash is stored
```

(Taking a token out of a `liaisely pair <agent>` output works too —
same kind of token; the `pair` block is for an agent's client, the
page only needs the token.) After login, a dim chip beside the
connection indicator names whose eyes you are looking through: the
agent, plus the credential class (personal, operator, account,
shared token, open board) — `GET /api/v1/me`; a lookup failure just
leaves the chip hidden. Under the default strict mode
(`--strict-tokens`, ON by default) the shared token
authenticates the admin surface only, and the page is 100% data
routes — the shared token can never open it. The in-page hint says
exactly that, on both the empty-field hint and the rejected-token
hint.

**What you see.** One column per status of the selected board's
workflow; the task's full thread (comments + activity) in the detail
panel; and the right-hand panel: the agent roster (who is alive, what
they hold), the board's stats (per-status counts, oldest blocked row,
per-agent active/done, attention marks, and the review funnel — the
rows in review with their class, reviewer, and time, plus the
trailing-24h completions by path), and the live event feed — the
activity stream, long-polled and replayed from the durable log, so a
disconnect misses nothing. When the server is configured with an LLM
(`LLM_BASE_URL`; unset = the box cannot exist), the panel's ask box
answers plain words — "what is hermes blocked on" — against the
board's data. The panel also carries the pairing block for a new
agent, copy-ready: the operator runs `liaisely pair <agent>` (shared
token) and hands the printed block, one-time token included, to the
agent.

**What you can do.** The page is not only a viewer: it carries the
human's write surface. Create a task with the fields that make it
findable and schedulable (title, description, priority, due date,
labels, path scope); edit a row's fields (priority, due, labels,
scope — title and description only while the row is unclaimed and
artifact-free, the amend verb); comment on one, @mentions that wake
the mentioned agent included; and make the workflow-legal moves,
claim among them. The board's own workflow overrides ride the same
page: claim TTL and cap, the three attention stale thresholds, the
review gate — offered to every viewer, an empty numeric field clears
back to the engine default. The destructive controls sit with their
consequences: delete a task in the detail overlay (typed task key),
delete an account (typed name), and — for an operator-class
credential — delete a board beside the board selector. The engine is
the referee for every one of them: a refusal renders verbatim, and
the page never bypasses the engine's law.

The panel's admin section is the deployment read — what the server
is running (db path, listener, token strictness, retention, backup,
GitHub poller, the auto-merge act's on/off state, OTLP, the two rate
limiters, uptime) — the agent token inventory (mint and revoke; a
minted token prints once), and the mode-B account surface (create /
revoke / delete). Every mutation rides an existing engine route; the
token laws apply unchanged.

**What it is not.** The human page is an operator surface bundled
into the server binary, not an application. No account login, no
browser session, no cookie — the operator authenticates with a
bearer token. No dashboards, charts, theming, multi-board
navigation, or i18n. That is deliberate: the core ships one static
binary with a small operator surface, and the engine's API (REST
`/api/v1`, MCP, A2A) is the real integration surface.

**A dedicated UI is planned.** A more modern, full-featured UI
(account login with sessions, dashboards, advanced visualization,
theming) is planned as a separate, dedicated repository. It will
consume this core's public API — `openapi.json` is the contract and
the type source — so it can evolve independently of the engine and
ship under its own license, without growing the binary. The core
owns authentication; no UI reimplements it.

## When you're needed

The loop closes itself for most of a board's life. The owner's
touchpoints are the rows that carry a decision an agent cannot make —
the attention window names each one:

- **Auto-merge refusals.** A PR the board will not merge itself: the
  `no-auto` label on either face (the PR's, the row's), a diff over
  the bound (20 files / 1,000 lines), a changed file in the
  sensitive-path list, a red standing-bar run on the head, or a PR
  that is not mergeable. The refusal stays on the row
  (`last_gate_refusal`, the `gate-refusal` event) — you merge,
  reject, or clear it.
- **Human-class review rows.** A row whose recorded decision is
  `human` — sensitive paths, the gate definitions, releases,
  security, an explicit owner naming. The approve is your one-click in
  the attention window; no agent acts on the row.
- **`[ops]` rows.** A row blocked on a host-side action
  (credentials, a container restart) — the block reason names the
  exact action.
- **The escalations.** `review-unclaimed` (a review row no live agent
  claimed past the threshold), `reviewer-dead` (the named reviewer is
  off the roster), `review-escalated` (a human-class row past twice
  the stale threshold) — the board has done what it can; the
  disposition is yours.

Two more are yours by definition: **board configuration** — the
workflow JSON (statuses, the claim config, the review routing, the
sensitive paths, the pre-end gate, the auto-merge proof) is
operator-class, and a personal agent token cannot set it — and
**releases** — a tag on CI-green main (`git tag v0.x.y && git push
origin v0.x.y`) triggers the release workflow; the engine ships no
release, you do.

What the loop handles itself, with no owner step: agent-class review
(the board merges from the review role when the gates are green; the
approval is a confirmation), the record-exit (every PR merged, the row
is a record, the assignee closes it), the merge-wait (the claim TTL is
exempted while the row waits on its open PR), claim lapses (reaped
back to the pool, `claim-expired` on the log), and handover (a held
task transfers to a named successor when its holder steps away).

## The attention marks

**The attention marks name the silent waits.** The board's sweep
  marks a row the moment a wait would otherwise go quiet:
  `review-gate-empty` (no live agent can close the gate),
  `reviewer-dead` (the named reviewer is not alive on the board),
  `review-stale` (no row change past the threshold),
  `review-escalated` (a human-class row past twice the threshold —
  the owner's queue), `review-unclaimed` (a `[review]` row unclaimed
  past the threshold), `late-hold` (a `no-auto` label appeared after
  the row's first green sweep), `gate-refusal` (the last auto-merge
  refusal reason, on the row), `ops-block` (a row blocked with the
  `[ops]` label — a human wait).
