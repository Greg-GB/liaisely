# Contributing

Liaisely is one static Go binary (CGO-free) plus a TypeScript board
page. This file is the human front door; `AGENTS.md` is the full law
and is short — read it before opening a PR, it is the actual
contract.

## The short version

- Branch + PR, squash-merge. No direct pushes to `main`.
- Every contributor — human or agent — is expected to follow the
  [Code of Conduct](CODE_OF_CONDUCT.md) in all project spaces.
- Commits carry the repo's identity and no `Co-authored-by`
  trailer (the squash folds the PR body into the commit).
- The PR body ends with a `Scope:` line — the path globs the change
  may touch, or an empty `Scope:` for the default scope (AGENTS.md,
  "How changes ship").
- Work driven from a board task keeps the link on the board: the
  task's `kind=pr` artifact records the PR. PR bodies carry no task
  keys — the repo is public, and a key is unresolvable outside the
  board that issued it.

## The gates

Run these locally before the PR:

```
go build ./... && go vet ./... && go test -race ./...
gofmt -l .        # must print nothing
```

CI runs the bar on every push to main, and a reduced set on every PR
(the Actions budget shaped it down): on a PR, the core loop — build,
vet, race test, gofmt, the credential-leak scan (`liaisely scan`), and
`go mod verify` — runs on changes that touch Go code (a `.go` file,
`go.mod`, `go.sum`, or `openapi.json`), plus the two PR floors: a
touched non-test `.go` file must not drop per-file statement coverage
vs the base, and a new non-test `.go` file needs a `_test.go` in its
directory. The network-heavy gates (govulncheck + its drill, the a2a
smoke) and the web TypeScript job (`tsc`, tests, build) run on main
pushes. The public-surface leak check (`leak-check.sh` — board ticket
keys + the local denylist over a PR's body, commit messages, and diff)
runs at push time via the pre-push hook and is the contributor's law
before a PR opens (AGENTS.md). The `scope-drift` and `trailer`
workflows stay disabled — the convention is no CI behavior change: the
triggers simply stay off.

## The docs bar

- A new or changed `docs/*.md` gets its `docs/INDEX.md` row in the
  same PR — a doc without a row is not done.
- Docs are pinned by tests (the `docs/` embed pin, the INDEX row
  guard, the architecture package-map guard): a docs change that
  breaks a pin is a red bar, so run `go test ./...` even for
  docs-only changes.
- New docs content adds no internal traces (leak-check.sh checks added
  lines); the scoped law and the provenance carve-out are below, in
  "Public surfaces — no internal traces".

## Getting started

- `docs/quickstart.md` — the tools and the claim/work/done loop.
- `docs/agent-quickstart.md` — bring up a board server locally.
- `docs/architecture.md` — the package map; read it before touching
  code.
- `SECURITY.md` — if you think you found a hole.

## Public surfaces — no internal traces

The first-contact surfaces — what an outsider hits before touching the
codebase: the README, SECURITY.md, the install docs (docs/quickstart.md,
docs/agent-quickstart.md, the integration READMEs), and the CLI's
help/error output — carry no internal dates, task keys, milestones,
plan sections or plan phases (a plan's phase number — the "(phase N)"
suffix or the "Phase N of the <plan>" form), PR numbers, CI run ids,
commit SHAs, or personal names.
A task key as a functional example (the key shape a response sample or
a wake carries) is not a bookkeeping citation — the law is against the
latter, and the gate is a program: `leak-check.sh` checks a PR's body,
commit messages, and diff ADDED lines, so new content is key-free (the
pre-push hook runs it).

Internal design docs (docs/architecture.md, product-direction,
operations, and their kin) and code comments are the provenance class:
historical ticket keys and plan references in untouched lines stay —
they are the engineering record of why the code is what it is (AGENTS.md,
"Ticket keys stay on the board"). Internal references live on the
board's task thread; the repo carries the rule. When a comment could
carry both, the engineering lesson wins and the citation goes.

## Good first places

The board page (`web/`, TypeScript) and the docs have no special
barrier. Small, scoped PRs beat large ones: the bar is strict about
coverage drops, so a narrow change is the one that ships.
