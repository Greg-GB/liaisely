<!-- The PR-body law, as a form. AGENTS.md "How changes ship" + the
verification conventions are the contract — this template exists because
a squash-merge folds the PR body into the commit, so what lands here is
what lands in history. Delete the guidance comments as you fill it in. -->

## What

<!-- One paragraph: what the change does and why. -->

## Evidence

<!-- The verdict-evidence law: what was run, on which tree, what it
showed — a verdict is auditable without re-reading anyone's head. A bar
failure is not fixed by re-running until it passes: root-cause it, or
delete the flaky test with the reason recorded (AGENTS.md). -->

- [ ] Standing bar green on the head commit (`<sha>`): `gofmt -l .` (empty) · `go build ./...` · `go vet ./...` · `go mod verify` · `go test -race ./...`
- [ ] `liaisely scan` clean · `leak-check.sh range <base> <head>` clean — and `leak-check.sh pr <N>` again after opening (the body folds into history)
- [ ] hermes suite green, when `hermes/` is touched: `python -m pytest hermes/test_provider.py hermes/test_conformance.py hermes/test_receipts.py -v`
- [ ] Surface suites green, when those trees are touched: each integration directory's README names its suite

## Ship-law checklist

- [ ] Branch from a freshly-fetched `origin/main`; one topic per PR; `main` is never pushed
- [ ] No board ticket keys in the title, body, or comments — the repo is public and a key is unresolvable outside its board; the citation lives on the board (the task's thread, its `kind=pr` artifact)
- [ ] No `Co-authored-by` trailer — the author is the repo identity, and the squash folds the trailer into history
- [ ] No `@`-mentions in GitHub-facing text — a handle notifies a real GitHub user; name agents without the `@` (the board's own @-mention wake mechanism is not GitHub's)
- [ ] No verbatim owner quotes and no external source attribution in repo artifacts — describe the practice, cite the decision
- [ ] The `Scope:` line below matches the task's declared `paths` (a bare `Scope:` = the default scope); the sensitive trio (`go.mod`, `go.sum`, `openapi.json`) is never in a task scope
- [ ] Board-driven work: the review-request comment is posted (the @-mention wakes the reviewer) and a claimable `[review]` row exists carrying the `kind=pr` artifact — with the Review plan when the diff exceeds 200 changed lines
- [ ] `no-auto` label at creation when a review verdict must land before any merge (a label added after the first sweep is too late)

Scope:
