#!/bin/sh
# leak-check — the public-surface leak gate: the reference class
# (board ticket keys + private names), the next of kin to `liaisely
# scan` (the credential class). AGENTS.md "Ticket keys stay on the
# board" + "No sensitive data in the repo", promoted from discipline to
# a program: a gate is a program.
#
# The repo is public. Two reference classes must never ride into it:
#   - a board ticket key (LIA-<n> or any board's equivalent): the key
#     is unresolvable outside the board that issued it; the citation
#     lives on the board (the task's thread and its kind-pr artifact);
#   - a private project's name: naming a non-public repo, host, or
#     board pins the public repo to internal infrastructure.
#
# The surfaces a PR exposes — checked here, in order of how final they
# are (a squash-merge folds the body into the commit, so a body leak
# lands in history):
#   1. the PR title + body          (pr mode; text mode for a draft)
#   2. the PR's commit messages     (pr mode)
#   3. the diff's ADDED lines       (pr / range mode — the rule is
#                                    "new code is key-free"; historical
#                                    keys in untouched lines are
#                                    provenance and stay)
#
# Usage:
#   ./leak-check.sh pr <N>              surfaces 1-3 of PR <N> (needs gh)
#   ./leak-check.sh range <base> <head> commit messages (base..head) +
#                                       added lines (base...head) — the
#                                       local half, what the pre-push
#                                       hook runs over the push surface
#   ./leak-check.sh text [file]         arbitrary text checked whole —
#                                       a drafted PR body or comment
#                                       (stdin when no file): run it
#                                       BEFORE `gh pr create`, the body
#                                       is public the moment it returns
#   ./leak-check.sh wording             the internal-usage wording class
#                                       over the tracked tree (the
#                                       semantic scrub's target set); the
#                                       product feature is not this class
#   ./leak-check.sh selftest            the drill: the gate must bite
#                                       (planted key red, clean text
#                                       green, test-file fixture exempt)
#
# The patterns:
#   - ticket-key (built-in): the board-key shape, LIA-<digits> (the
#     product's default prefix). A board with a custom prefix adds its
#     regex to the denylist.
#   - plan-phase (built-in): the two bookkeeping idioms — the
#     "(phase N)" suffix and "phase N ... plan" in one clause. Scoped
#     to the idioms, not the word "phase" (engine-structure prose and
#     provenance refs are not this class). Test-file fixtures exempt
#     (the ticket-key carve-out).
#   - internal-usage wording (built-in): the semantic scrub's target
#     set — phrases that pin the public repo to internal infrastructure
#     or practice (possessive mirror ownership, the LAN topology, the
#     internal verification practice, internal incident references, the
#     promotion-workflow asides). Scoped to the revealing framing, NOT
#     the product feature (the feature stays, the internal usage goes).
#     Test-file fixtures exempt (the ticket-key carve-out).
#   - denylist (LOCAL, never committed): `leak-denylist` at the repo
#     root — one `<regex> # <reason>` per line, case-insensitive ERE,
#     the scanignore format. It names what must never appear in the
#     public repo (private project names, internal hosts, other
#     boards' key prefixes). The file ITSELF is sensitive — it IS the
#     list of names that must not be public — so it is gitignored and
#     `leak-denylist.sample` shows the format. A missing denylist is a
#     WARNING, not a failure: the ticket-key class still runs.
#
# Exemptions (mirroring the scan gate's fixture carve-outs):
#   - test files (*_test.go, *.test.ts(x), *.test.js, *_test.ts,
#     *_test.py, test_*.py, any testdata/ path) are exempt from the
#     TICKET-KEY class — a fixture key is data, not a reference (the
#     scan's throwaway-fixture law). The DENYLIST class applies
#     EVERYWHERE: a private name is a leak in a fixture too.
#   - the body / commit-message / text surfaces carry NO exemptions:
#     prose is prose.
#
# Known gap (documented, not hidden): the ticket-key check is
# line-based and cannot tell a comment from data — a real key in a
# TEST-FILE COMMENT is the residual class the gate does not police
# (it is indistinguishable from fixture data to a line scanner). The
# rule stands regardless: code comments carry no ticket keys, in test
# files included.
#
# A hit is a finding, not a verdict (the recipe's law): findings fail
# the gate (exit 1), and a borderline hit gets a deliberate decision —
# the decision rides the PR body, like the scan recipe's. There is no
# allowlist manifest: the key-shape table takes no exemptions, and
# neither does this class — the fix for a false positive is the code
# shape (a fixture belongs in a test file), not a waiver.
#
# Exit law (the scan's): 0 clean, 1 findings, 2 operational error.

set -u

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
SELF="$ROOT/$(basename -- "$0")"
DENYLIST="$ROOT/leak-denylist"

# The built-in ticket-key shape: the product's default prefix, with
# word boundaries (a key embedded in a longer token is not a key).
TICKET_RE='(^|[^A-Za-z0-9_])(LIA-[0-9]+)([^0-9A-Za-z_]|$)'

# The plan-phase class — internal plan bookkeeping on a public surface
# (a PR title, body, or commit subject is the classic home). Scoped to
# the two bookkeeping idioms, NOT the word "phase" generally: the tree
# carries legitimate engine-structure prose ("Phase 1 — the pre-end
# gate") and provenance milestone refs, and those are not this class.
#   - the parenthesized suffix: "(phase N)", "(phase Nb — the decided
#     split)" — the title/commit-suffix idiom;
#   - phase + plan in one clause: "Phase N of the <plan>" — the
#     plan-name idiom (the clause stays inside
#     letters/digits/space/comma/colon/semicolon/hyphen so an unrelated
#     "plan" elsewhere on the line does not pair up).
# Both ride the ticket-key exemption (a test-file fixture is data — a
# test pinning the absence of phase refs carries the shape as data).
# No \b anywhere: the busybox grep lacks it (the ticket-key pattern's
# explicit boundary is the house style).
PLAN_PAREN_RE='\(phase[- ]?[0-9]'
PLAN_CO_RE='phase[- ]?[0-9][A-Za-z0-9 ,:;-]*plan([^A-Za-z0-9]|$)|plan([^A-Za-z0-9]|$)[A-Za-z0-9 ,:;-]*phase[- ]?[0-9]'

# The internal-usage wording class — phrases that pin the public repo to
# internal infrastructure or practice (the semantic scrub's target set):
# possessive ownership of the mirrors, the LAN topology, the internal
# verification practice, internal incident references, the promotion
# workflow, the nightly process. Scoped to the revealing FRAMING, not the
# product feature: GiteaClient, the LIAISELY_GITEA_* env-var names, "a
# Gitea mirror" as a feature term, and test fixtures with placeholder
# hosts are NOT this class (the scrub's scope law — the feature stays,
# the internal usage goes). No \b anywhere (busybox grep); matched
# case-insensitively at match time (grep -i).
W_OUR_MIRROR_RE='(^|[^A-Za-z0-9_])our[- _]mirrors?([^0-9A-Za-z_]|$)'
W_LAN_LOCAL_RE='(^|[^A-Za-z0-9_])lan[- ]local([^0-9A-Za-z_]|$)'
W_VERIFIED_LIVE_RE='verified[ ]live[ ]on[ ]the[ ](mirror|instance|server|host|box)'
W_MIRROR_PR_INCIDENT_RE='mirror[- ]pr[- ]incident'
W_OPERATOR_HAND_RE='operator.s[ ]hand'
W_NIGHTLY_LOOP_RE='nightly[ ]loop[ ]actually[ ]works'
W_INTERNAL_MIRROR_RE='(^|[^A-Za-z0-9_])internal[ ]mirrors?([^0-9A-Za-z_]|$)'

TMPD=$(mktemp -d "${TMPDIR:-/tmp}/leak-check.XXXXXX") || exit 2
DENY_TMP="$TMPD/deny"
WORK_TMP="$TMPD/work"
WORDING_TMP="$TMPD/wording"
trap 'rm -rf "$TMPD"' EXIT INT TERM
: > "$DENY_TMP"
# The wording patterns are built-in (committed guardrails, like the
# ticket-key shape) — loaded once into a pattern file for grep -f. None
# of them self-match this script's own text (the regex character classes
# break the literal); the tree scan still exempts this file as belt.
printf '%s\n' \
	"$W_OUR_MIRROR_RE" \
	"$W_LAN_LOCAL_RE" \
	"$W_VERIFIED_LIVE_RE" \
	"$W_MIRROR_PR_INCIDENT_RE" \
	"$W_OPERATOR_HAND_RE" \
	"$W_NIGHTLY_LOOP_RE" \
	"$W_INTERNAL_MIRROR_RE" \
	>"$WORDING_TMP"

findings=0
deny_loaded=0

# report <where> <class>: one finding line. The denylist MATCH is never
# echoed (the scan's masking law — a leak must not round-trip through
# the gate's own output); the recorded reason in leak-denylist is the
# pointer.
report() {
	findings=$((findings + 1))
	echo "leak-check: $1: $2" >&2
}

# is_test_file <path>: the scan gate's fixture carve-out, the same
# shapes across the repo's languages (a fixture key is data).
is_test_file() {
	case $1 in
	testdata/* | */testdata/* | *_test.go | *_test.ts | *_test.tsx | *_test.js | *_test.py | test_*.py | */test_*.py | *.test.ts | *.test.tsx | *.test.js)
		return 0
		;;
	esac
	return 1
}

# load_denylist: read the local denylist into DENY_TMP (one ERE per
# line). A missing file warns loudly — the private-name class goes
# unchecked on record, not silently. An entry without a reason is an
# error: the decision is the point (the scanignore law).
load_denylist() {
	if [ ! -f "$DENYLIST" ]; then
		echo "leak-check: WARNING — no leak-denylist at the repo root: the private-name class is UNCHECKED (cp leak-denylist.sample leak-denylist and record the names; the file is gitignored — it is sensitive)" >&2
		return 0
	fi
	deny_loaded=1
	awk '
		/^[[:space:]]*$/ || /^[[:space:]]*#/ { next }
		{
			cut = index($0, " # ")
			if (cut == 0) {
				printf "leak-check: denylist line %d: missing \" # reason\" (the decision is the point)\n", NR > "/dev/stderr"
				exit 2
			}
			pat = substr($0, 1, cut - 1)
			gsub(/^[[:space:]]+|[[:space:]]+$/, "", pat)
			if (pat == "") {
				printf "leak-check: denylist line %d: empty pattern\n", NR > "/dev/stderr"
				exit 2
			}
			print pat
		}
	' "$DENYLIST" >"$DENY_TMP" || exit 2
}

# check_line <where> <line> <key_exempt:yes|no>
check_line() {
	where=$1
	line=$2
	key_exempt=$3
	if [ "$key_exempt" != yes ] && printf '%s\n' "$line" | grep -Eq "$TICKET_RE"; then
		report "$where" "ticket-key — a board key is unresolvable outside its board; cite it on the board (the task's thread / the kind-pr artifact), not here"
	fi
	if [ "$key_exempt" != yes ] && { printf '%s\n' "$line" | grep -Eiq "$PLAN_PAREN_RE" || printf '%s\n' "$line" | grep -Eiq "$PLAN_CO_RE"; }; then
		report "$where" "plan-phase reference — a plan's phase number is internal bookkeeping (the \"(phase N)\" suffix or the \"Phase N of the <plan>\" form); it rides on the board's task thread, not here"
	fi
	if [ "$key_exempt" != yes ] && [ -s "$WORDING_TMP" ] && printf '%s\n' "$line" | grep -Eiq -f "$WORDING_TMP"; then
		report "$where" "internal-usage wording — a phrase that pins the public repo to internal infrastructure or practice (the semantic scrub's target set); reword to describe the feature, not the internal usage (the matched text is not echoed)"
	fi
	if [ "$deny_loaded" = 1 ] && [ -s "$DENY_TMP" ] && printf '%s\n' "$line" | grep -Eiq -f "$DENY_TMP"; then
		report "$where" "denylist match — a private name (see leak-denylist for the recorded reason; the match is never echoed)"
	fi
}

# check_blob <label> <file>: every line of a text blob, no exemptions
# (body / commit messages / text mode — prose is prose).
check_blob() {
	label=$1
	n=0
	while IFS= read -r line || [ -n "$line" ]; do
		n=$((n + 1))
		check_line "$label line $n" "$line" no
	done <"$2"
}

# check_diff <label> <file>: the ADDED lines of a unified diff
# (--unified=0 preferred; context lines are tracked so the new-file
# line numbers stay true). Test files are exempt from the ticket-key
# class; the denylist applies everywhere.
check_diff() {
	label=$1
	file=""
	lineno=0
	while IFS= read -r line || [ -n "$line" ]; do
		case $line in
		'@@'*)
			newstart=$(printf '%s\n' "$line" | sed -n 's/^@@ -[^ ]* +\([0-9][0-9]*\).*/\1/p')
			case $newstart in
			'' | *[!0-9]*) newstart=1 ;;
			esac
			lineno=$((newstart - 1))
			;;
		'+++ b/'*)
			file=${line#'+++ b/'}
			;;
		'+++ /dev/null')
			file=""
			;;
		'--- '* | 'diff --git '* | 'index '* | 'new file mode'* | 'deleted file mode'* | 'old mode'* | 'new mode'* | 'similarity index'* | 'rename '* | 'copy '* | 'Binary files '* | 'GIT binary patch'*)
			;;
		'+'*)
			lineno=$((lineno + 1))
			key_exempt=no
			if [ -n "$file" ] && is_test_file "$file"; then
				key_exempt=yes
			fi
			rest=${line#?}
			check_line "$label ${file:-?}:$lineno" "$rest" "$key_exempt"
			;;
		' '*)
			lineno=$((lineno + 1))
			;;
		esac
	done <"$2"
}

# finish: the exit law.
finish() {
	if [ "$findings" -gt 0 ]; then
		echo "leak-check: $findings finding(s) — the public surface carries no board ticket keys and no private names (AGENTS.md: 'Ticket keys stay on the board', 'No sensitive data in the repo')" >&2
		exit 1
	fi
	echo "leak-check: clean (no ticket keys, no denylist matches)"
	exit 0
}

case ${1:-} in
pr)
	N=${2:-}
	[ -n "$N" ] || {
		echo "usage: leak-check.sh pr <N>" >&2
		exit 2
	}
	command -v gh >/dev/null 2>&1 || {
		echo "leak-check: gh not found (exit 2)" >&2
		exit 2
	}
	load_denylist
	# Surface 1: the title + body — what a squash-merge folds into history.
	gh pr view "$N" --json title,body --jq '.title + "\n" + .body' >"$WORK_TMP" 2>/dev/null || {
		echo "leak-check: gh pr view $N failed (exit 2)" >&2
		exit 2
	}
	check_blob "PR#$N title+body" "$WORK_TMP"
	# Surface 2: every commit message — the PR's commit list is public.
	gh api "repos/{owner}/{repo}/pulls/$N/commits" --paginate --jq '.[].commit.message' >"$WORK_TMP" 2>/dev/null || {
		echo "leak-check: gh api pulls/$N/commits failed (exit 2)" >&2
		exit 2
	}
	check_blob "PR#$N commit messages" "$WORK_TMP"
	# Surface 3: the diff's added lines.
	gh pr diff "$N" >"$TMPD/diff" 2>/dev/null || {
		echo "leak-check: gh pr diff $N failed (exit 2)" >&2
		exit 2
	}
	check_diff "PR#$N diff" "$TMPD/diff"
	finish
	;;
range)
	BASE=${2:-}
	HEAD=${3:-}
	[ -n "$BASE" ] && [ -n "$HEAD" ] || {
		echo "usage: leak-check.sh range <base> <head>" >&2
		exit 2
	}
	git rev-parse --verify --quiet "$BASE^{commit}" >/dev/null &&
		git rev-parse --verify --quiet "$HEAD^{commit}" >/dev/null || {
			echo "leak-check: bad ref: $BASE / $HEAD (exit 2)" >&2
			exit 2
		}
	load_denylist
	git log --format=%B "$BASE..$HEAD" >"$WORK_TMP" 2>/dev/null || exit 2
	check_blob "range commits ($BASE..$HEAD)" "$WORK_TMP"
	git diff --unified=0 "$BASE...$HEAD" >"$TMPD/diff" 2>/dev/null || exit 2
	check_diff "range diff ($BASE...$HEAD)" "$TMPD/diff"
	finish
	;;
text)
	load_denylist
	if [ $# -ge 2 ] && [ -n "${2:-}" ]; then
		[ -f "$2" ] || {
			echo "leak-check: no such file: $2 (exit 2)" >&2
			exit 2
		}
		cat -- "$2" >"$WORK_TMP"
	else
		cat >"$WORK_TMP"
	fi
	check_blob "text" "$WORK_TMP"
	finish
	;;
wording)
	# The internal-usage wording class over the TRACKED tree: the scrub's
	# target is the tree STATE, not just a diff's added lines, so this is
	# a whole-tree gate. Test files are exempt (the fixture carve-out — a
	# fixture phrase is data); this script is exempt (the patterns live
	# here; none self-match, the carve-out is belt against a grep-version
	# quirk). The matched text is NEVER echoed (the masking law — a phrase
	# must not round-trip through the gate's own output); a finding names
	# the file:line + the class. Exit law as always: 0 clean, 1 findings.
	git ls-files >"$TMPD/wfiles" 2>/dev/null || {
		echo "leak-check: git ls-files failed (exit 2)" >&2
		exit 2
	}
	while IFS= read -r f; do
		[ -n "$f" ] || continue
		is_test_file "$f" && continue
		[ "$f" = "leak-check.sh" ] && continue
		[ -f "$f" ] || continue
		if grep -nEif "$WORDING_TMP" "$f" >"$TMPD/wmatches" 2>/dev/null; then
			while IFS= read -r m; do
				ln=${m%%:*}
				report "$f:$ln" "internal-usage wording — a phrase that pins the public repo to internal infrastructure or practice; reword to describe the feature, not the internal usage (the matched text is not echoed)"
			done <"$TMPD/wmatches"
		fi
	done <"$TMPD/wfiles"
	finish
	;;
selftest)
	# The drill (the supply-chain gate's idiom — a gate that cannot
	# bite is a false green): a planted key MUST fail, clean text MUST
	# pass, and a fixture key in a test file MUST be exempt.
	#
	# The planted strings are built at runtime: a literal key in this
	# (non-test) file would be a finding against this script's own PR.
	fail=0
	planted() {
		printf 'cite LIA-%d during the wiring\n' "$1" >"$WORK_TMP"
	}
	clean() {
		printf 'a clean line, no keys, no names\n' >"$WORK_TMP"
	}

	# 1. A planted key in text mode: red.
	planted 1234
	if "$SELF" text "$WORK_TMP" >/dev/null 2>&1; then
		echo "selftest FAILED: a planted ticket key passed the text gate (false green)" >&2
		fail=1
	else
		echo "selftest: planted ticket key — red (ok)"
	fi

	# 1b. A planted plan-phase ref in text mode: red — both idioms.
	#     The shapes are built at runtime (this file's own law: a
	#     literal phase ref in this non-test file would be a finding
	#     against this script's own PR; "Phase %d" is not a phase ref).
	printf 'Phase %d of the public-readiness plan\n' 3 >"$WORK_TMP"
	if "$SELF" text "$WORK_TMP" >/dev/null 2>&1; then
		echo "selftest FAILED: a planted phase-of-plan ref passed the text gate (false green)" >&2
		fail=1
	else
		echo "selftest: planted phase-of-plan ref — red (ok)"
	fi
	printf 'the item (phase %d): the decided split\n' 2 >"$WORK_TMP"
	if "$SELF" text "$WORK_TMP" >/dev/null 2>&1; then
		echo "selftest FAILED: a planted parenthesized phase ref passed the text gate (false green)" >&2
		fail=1
	else
		echo "selftest: planted parenthesized phase ref — red (ok)"
	fi

	# 1c. The internal-usage wording class: a planted phrase MUST fail
	#     (text mode), and the product-feature terms MUST stay green (the
	#     scrub's scope law — the linter bites on the internal usage, not
	#     the feature). The planted phrase is built at runtime (this file's
	#     law: a literal internal-usage phrase in this non-test file would
	#     be a finding against this script's own tree scan; "our %s" + the
	#     argument carry no contiguous phrase).
	printf 'we verify on our %s\n' "mirrors" >"$WORK_TMP"
	if "$SELF" text "$WORK_TMP" >/dev/null 2>&1; then
		echo "selftest FAILED: a planted internal-usage phrase passed the text gate (false green)" >&2
		fail=1
	else
		echo "selftest: planted internal-usage phrase — red (ok)"
	fi
	printf 'GiteaClient, LIAISELY_GITEA_URL, LIAISELY_GITEA_TOKEN, a Gitea mirror\n' >"$WORK_TMP"
	if ! "$SELF" text "$WORK_TMP" >/dev/null 2>&1; then
		echo "selftest FAILED: a product-feature term was flagged (the linter bites on the feature)" >&2
		fail=1
	else
		echo "selftest: product-feature terms — green (ok)"
	fi

	# 2. Clean text: green.
	clean
	if ! "$SELF" text "$WORK_TMP" >/dev/null 2>&1; then
		echo "selftest FAILED: clean text was flagged" >&2
		fail=1
	else
		echo "selftest: clean text — green (ok)"
	fi

	# 3. The diff half: a key in a non-test file is red; the same key
	#    as a fixture in a test file is exempt. The drill repo is a
	#    throwaway (range mode reads the cwd's repo).
	DRILL=$(mktemp -d "${TMPDIR:-/tmp}/leak-check-drill.XXXXXX") || exit 2
	(
		set -u
		cd "$DRILL" || exit 2
		git init -q
		git config user.email drill@localhost
		git config user.name drill
		printf 'base\n' >app.ts
		git add -A
		git commit -qm base
		# The planted key is built at runtime (law of this file).
		key=$(printf 'LIA-%d' 4321)
		printf '// %s\n' "$key" >app.ts
		printf 'fixture: %s\n' "$key" >app.test.ts
		# The plan-phase class: a non-test file carrying ONLY the
		# phase ref must go red (the class bites on its own, without
		# a key riding along); the test-file fixture stays exempt
		# (the ticket-key carve-out, shared).
		printf '// work (phase %d): the decided split\n' 3 >app-phase.ts
		printf 'fixture: (phase %d)\n' 2 >phase.test.ts
		git add -A
		git commit -qm head
		base=$(git rev-parse HEAD~1)
		head=$(git rev-parse HEAD)
		out=$("$SELF" range "$base" "$head" 2>&1) || true
		case $out in
		*"app.ts"*) echo "selftest: diff half — non-test key red (ok)" ;;
		*)
			echo "selftest FAILED: the diff half did not flag the non-test key" >&2
			echo "$out" >&2
			exit 1
			;;
		esac
		case $out in
		*"app.test.ts"*)
			echo "selftest FAILED: a test-file fixture was flagged (exemption broken)" >&2
			exit 1
			;;
		esac
		echo "selftest: diff half — test-file fixture exempt (ok)"
		case $out in
		*"app-phase.ts"*) echo "selftest: diff half — non-test phase ref red (ok)" ;;
		*)
			echo "selftest FAILED: the diff half did not flag the non-test phase ref" >&2
			echo "$out" >&2
			exit 1
			;;
		esac
		case $out in
		*"phase.test.ts"*)
			echo "selftest FAILED: a test-file phase fixture was flagged (exemption broken)" >&2
			exit 1
			;;
		esac
		echo "selftest: diff half — test-file phase fixture exempt (ok)"
	) || fail=1
	rm -rf "$DRILL"
	[ "$fail" = 0 ] || exit 1
	echo "selftest: OK — the gate bites (planted key red), passes (clean green), and exempts fixtures (test-file green)"
	exit 0
	;;
*)
	echo "usage: leak-check.sh pr <N> | range <base> <head> | text [file] | wording | selftest" >&2
	exit 2
	;;
esac