#!/usr/bin/env bash
# promote.sh — automate promoting a set of commits to the public remote.
#
# Cherry-picks the given commits (which live on the source remote) onto a
# fresh branch off the public remote's base branch, runs the standing bar,
# and opens a pull request. Both remote names are supplied on the command
# line; this script hardcodes neither a remote name nor a URL and carries
# no internal-usage wording, so it is safe to carry in the tree.
#
# Usage:
#   ./promote.sh --public-remote NAME --source-remote NAME --title TEXT \
#       [--body-file FILE] [--base-ref main] [--branch NAME] [--dry-run] \
#       <commit-or-range>...
#
#   <commit-or-range>: one or more SHAs or A..B ranges, cherry-picked in the
#   order given (a range expands to its commits, oldest first).
#
#   --public-remote NAME    the public remote               (required)
#   --source-remote NAME    the remote the commits come from (required)
#   --title TEXT            the pull-request title           (required)
#   --body-file FILE        the pull-request body            (default: a stub)
#   --base-ref NAME         base branch on the public remote (default: main)
#   --branch NAME           promotion branch name           (default: sync/<utc>)
#   --dry-run               build + verify; do not push or open a PR
#
# Bar: gofmt, build, vet, mod verify, scan, leak-check, and the test suite
# run here. The pre-push hook re-runs the full bar (including -race) at push
# time, so this script does not duplicate -race.
#
# A cherry-pick conflict or a red bar step restores the original branch and
# deletes the promotion branch — it never leaves a half-picked tree.
#
# Exit law: 0 ok, 1 bar red or a conflict, 2 usage/operational error.

set -uo pipefail

die() { echo "promote: $1" >&2; exit "${2:-1}"; }

usage() { sed -n '2,33p' "$0" | sed 's/^#\s\{0,1\}//'; }

PUBLIC_REMOTE="" SOURCE_REMOTE="" TITLE="" BODY_FILE=""
BASE_REF="main" BRANCH="" DRY_RUN=0
COMMITS=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    --public-remote)  [[ $# -ge 2 ]] || die "missing value for $1" 2; PUBLIC_REMOTE="$2"; shift 2 ;;
    --source-remote)  [[ $# -ge 2 ]] || die "missing value for $1" 2; SOURCE_REMOTE="$2"; shift 2 ;;
    --title)          [[ $# -ge 2 ]] || die "missing value for $1" 2; TITLE="$2"; shift 2 ;;
    --body-file)      [[ $# -ge 2 ]] || die "missing value for $1" 2; BODY_FILE="$2"; shift 2 ;;
    --base-ref)       [[ $# -ge 2 ]] || die "missing value for $1" 2; BASE_REF="$2"; shift 2 ;;
    --branch)         [[ $# -ge 2 ]] || die "missing value for $1" 2; BRANCH="$2"; shift 2 ;;
    --dry-run)        DRY_RUN=1;               shift ;;
    -h|--help)        usage; exit 0 ;;
    -*)               die "unknown option: $1" 2 ;;
    *)                COMMITS+=("$1"); shift ;;
  esac
done

[[ -n "$PUBLIC_REMOTE" ]]   || die "--public-remote is required" 2
[[ -n "$SOURCE_REMOTE" ]]   || die "--source-remote is required" 2
[[ -n "$TITLE" ]]           || die "--title is required" 2
[[ ${#COMMITS[@]} -gt 0 ]]  || die "at least one commit or range is required" 2

git rev-parse --git-dir >/dev/null 2>&1 || die "not in a git repository" 2
git diff --quiet && git diff --cached --quiet || die "the working tree is dirty — commit or stash first" 2

ORIG_BRANCH=$(git rev-parse --abbrev-ref HEAD) || die "cannot resolve the current branch" 2
# A detached HEAD has no branch to restore to (the restore path would
# leave the operator on the promotion branch) — refuse up front.
[[ "$ORIG_BRANCH" != "HEAD" ]] || die "detached HEAD — check out a branch first" 2

# Fetch both remotes.
git fetch --quiet "$PUBLIC_REMOTE" "$BASE_REF" || die "fetch of $PUBLIC_REMOTE/$BASE_REF failed" 2
git fetch --quiet "$SOURCE_REMOTE"             || die "fetch of $SOURCE_REMOTE failed" 2

# Resolve the picks: expand ranges (oldest first), verify bare SHAs exist.
PICK=()
for arg in "${COMMITS[@]}"; do
  if [[ "$arg" == *..* ]]; then
    # Capture FIRST, then iterate: a `|| die` on the process substitution's
    # while loop binds to the LOOP, not to rev-list — a bad range would
    # silently promote fewer commits than requested (the contract says
    # fail-clean). A range that expands to zero commits is also an error.
    range_out=$(git rev-list --reverse "$arg") || die "cannot expand range $arg" 2
    [[ -n "$range_out" ]] || die "range $arg expands to zero commits" 2
    while read -r sha; do PICK+=("$sha"); done <<< "$range_out"
  else
    git rev-parse --verify --quiet "${arg}^{commit}" >/dev/null || die "not a commit: $arg" 2
    PICK+=("$arg")
  fi
done
[[ ${#PICK[@]} -gt 0 ]] || die "no commits resolved from the arguments" 2

PUBLIC_BASE="$PUBLIC_REMOTE/$BASE_REF"
git rev-parse --verify --quiet "$PUBLIC_BASE" >/dev/null || die "public base $PUBLIC_BASE not found" 2
[[ -n "$BRANCH" ]] || BRANCH="sync/$(date -u +%Y%m%d-%H%M%S)"

restore() {
  git checkout --force "$ORIG_BRANCH" >/dev/null 2>&1 || true
  git branch  --delete --force "$BRANCH" >/dev/null 2>&1 || true
}

git checkout --quiet -b "$BRANCH" "$PUBLIC_BASE" || die "cannot create branch $BRANCH" 2

# Cherry-pick each commit; on conflict, abort and restore — never leave a mess.
for sha in "${PICK[@]}"; do
  if ! git cherry-pick "$sha" >/dev/null 2>&1; then
    echo "promote: cherry-pick conflict or empty at $sha (already applied?) — aborting, restoring $ORIG_BRANCH" >&2
    git cherry-pick --abort >/dev/null 2>&1 || true
    restore
    exit 1
  fi
done

# The standing bar (fast half). -race is the pre-push hook's job at push time.
bar_fail=0
step() { echo "promote: bar: $*"; "$@" || bar_fail=1; }

gofmt_out=$(gofmt -l . 2>&1)
if [[ -n "$gofmt_out" ]]; then
  echo "promote: bar RED at gofmt — unformatted files:" >&2
  printf '%s\n' "$gofmt_out" >&2
  bar_fail=1
fi

[[ "$bar_fail" = 0 ]] && step go build ./...
[[ "$bar_fail" = 0 ]] && step go vet ./...
[[ "$bar_fail" = 0 ]] && step go mod verify

if [[ "$bar_fail" = 0 ]]; then
  bin=$(mktemp "${TMPDIR:-/tmp}/promote-liaisely.XXXXXX")
  if go build -o "$bin" ./cmd/liaisely; then
    step "$bin" scan --root .
  else
    echo "promote: bar RED — the scan gate build failed" >&2
    bar_fail=1
  fi
  rm -f "$bin"
fi

[[ "$bar_fail" = 0 ]] && step ./leak-check.sh range "$PUBLIC_BASE" HEAD
[[ "$bar_fail" = 0 ]] && step go test ./...

if [[ "$bar_fail" != 0 ]]; then
  echo "promote: bar RED — restoring $ORIG_BRANCH" >&2
  restore
  exit 1
fi

HEAD_SHA=$(git rev-parse --short HEAD)

if [[ "$DRY_RUN" = "1" ]]; then
  echo "promote: dry-run — bar green at $HEAD_SHA (${#PICK[@]} commit(s)); not pushing"
  restore
  exit 0
fi

git push --quiet --set-upstream "$PUBLIC_REMOTE" "$BRANCH" || { echo "promote: push failed" >&2; restore; exit 1; }

if [[ -n "$BODY_FILE" ]]; then
  gh pr create --base "$BASE_REF" --head "$BRANCH" --title "$TITLE" --body-file "$BODY_FILE" \
    || { echo "promote: pr create failed — branch $BRANCH is on $PUBLIC_REMOTE (no PR opened); restoring $ORIG_BRANCH" >&2; restore; exit 1; }
else
  # The ship law requires a Scope: line on every PR body. The default body
  # derives it from the promotion's own diff — a promotion's scope is
  # exactly the files its commits touch (an empty diff leaves the bare,
  # default-scope form).
  scope_files=$(git diff --name-only "$PUBLIC_BASE" HEAD | tr '\n' ' ')
  scope_files="${scope_files% }"
  gh pr create --base "$BASE_REF" --head "$BRANCH" --title "$TITLE" \
    --body "Promotes the listed commits. Bar green at $HEAD_SHA.

Scope: ${scope_files}" \
    || { echo "promote: pr create failed — branch $BRANCH is on $PUBLIC_REMOTE (no PR opened); restoring $ORIG_BRANCH" >&2; restore; exit 1; }
fi

# Leave the operator where they started; the promotion branch lives on the public remote.
restore
echo "promote: PR opened; restored $ORIG_BRANCH"