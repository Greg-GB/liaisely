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

The `pull_request` CI triggers are currently PAUSED (the Actions
budget; the re-enable is an uncomment in the workflow files). While
paused the local run above is the only gate on a PR — run it and say
in the PR body that it was green. When the triggers come back, CI
re-runs the bar on changes that touch Go code (a `.go` file, `go.mod`,
`go.sum`, or `openapi.json`) and adds the floors: a touched non-test
`.go` file must not drop per-file statement coverage vs the base, and
a new non-test `.go` file needs a `_test.go` in its directory. Web
changes run the TypeScript job (`tsc`, tests, build). The
credential-leak scan (`liaisely scan`) and the supply-chain gates run
on every Go change. The public-surface leak check (`leak-check.sh` —
board ticket keys + the local denylist over a PR's body, commit
messages, and diff) runs at push time via the pre-push hook and is the
contributor's law before a PR opens (AGENTS.md). The `scope-drift` and
`trailer` workflows stay disabled while the budget is paused — the
convention is no CI behavior change: the triggers simply stay off.

## The docs bar

- A new or changed `docs/*.md` gets its `docs/INDEX.md` row in the
  same PR — a doc without a row is not done.
- Docs are pinned by tests (the `docs/` embed pin, the INDEX row
  guard, the architecture package-map guard): a docs change that
  breaks a pin is a red bar, so run `go test ./...` even for
  docs-only changes.
- Public artifacts carry no internal traces — no dates, ticket keys,
  milestones, or personal names (AGENTS.md is the law: internal
  references live on the board's task thread, not in the repo).

## Getting started

- `docs/quickstart.md` — the tools and the claim/work/done loop.
- `docs/agent-quickstart.md` — bring up a board server locally.
- `docs/architecture.md` — the package map; read it before touching
  code.
- `SECURITY.md` — if you think you found a hole.

## Public surfaces — no internal traces

Comments and docs in the public surfaces carry the engineering record —
what the code does and why — never the project's internal bookkeeping.
Third-party-facing documents (README, AGENTS.md, CONTRIBUTING, SECURITY.md,
the skill files, the docker files, the workflow files, docs/) carry no
internal dates, task keys, milestones, plan sections, PR numbers, CI run
ids, or commit SHAs. Internal references live on the board's task thread,
not in the repo. When a comment could carry both, the engineering lesson
wins and the citation goes.

## Good first places

The board page (`web/`, TypeScript) and the docs have no special
barrier. Small, scoped PRs beat large ones: the bar is strict about
coverage drops, so a narrow change is the one that ships.
