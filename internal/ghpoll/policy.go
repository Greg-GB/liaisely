// SPDX-License-Identifier: AGPL-3.0-only

// policy.go — the auto-merge policy (M11, LIA-130,
// docs/llm-surfaces.md §5, docs/github-integration.md §9).
//
// Auto-merge is a policy, not a feature: the board performs the merge
// act only when every gate is green, and everything else queues for
// the human — by construction the owner's queue contains only the
// things the gates could not decide.
//
// The gate law (M11, LIA-137, design §9): the safeguards are a closed
// vocabulary of Gate implementations, not a runtime rule language. A
// needed precondition becomes a new pinned Gate — tested, reviewed, in
// the standing bar — and the vocabulary grows by merge, not at runtime
// (autonomy §6: per-board conditions and actions are permanently
// off-budget; a rule verdict on the synchronous merge path would force
// an unsafe choice when unavailable, and a decision produced outside
// the durable log is not reconstructable).
//
// The chain (all must hold; each cheap gate before the next, so the
// paid reads happen only for a row that already passed the free ones —
// the phase split is structural: the free gates make no
// GitHub calls, and the paid chain — the PR's file list (the
// line-bound count and the sensitive-paths list, one read, two
// readers), then the head commit's check runs, each only after every
// earlier gate — runs
// last, in order, and a refusal at any free gate (or at an earlier
// paid gate) means every later paid read is never spent):
//
//   - frozen (only when the operator's kill switch is set),
//   - auto-merge-off (only when the posture is off — the DEFAULT,
//     the perimeter law: the board never performs an outbound act
//     unless the operator opts in, the LIAISELY_OTEL precedent):
//     refuses every row — the read-only gates record the decision,
//     the refusal is marked on the row with the named reason, and no
//     paid read and no merge call are ever spent. It sits behind
//     frozen (the emergency keeps its gate-0 seat) and ahead of
//     every other gate,
//   - no-auto-label: the row does NOT carry the opt-out label
//     (default-on, owner decision 2026-11-14: every row is on the
//     [auto] path unless the owner explicitly opts it out — the label
//     is the owner's call, operations.md; the legacy opt-in `auto`
//     label is inert — it no longer gates anything). Gate 0: it stays
//     ahead of the risk-level gate (the owner's opt-out outranks the
//     row's declared risk, whatever it is),
//   - risk-level: the row's declared risk level (M13, LIA-575, the
//     owner's 2026-11-25 decision: high forces human merge, medium
//     requires a posted review verdict, low runs the normal chain):
//     high refuses — the row stays in the active status for the
//     owner's manual merge, the refusal names the level; medium
//     refuses while NO review verdict is posted (a posted verdict —
//     pass or fail — clears it; a FAIL is then refused again by the
//     review-verdict gate later in this same chain); low and absent
//     (a pre-v30 row by construction) pass. Row state (a local read)
//     — free, second in the free phase: a refusal never spends a paid
//     read,
//   - active-status: the row sits in the board's ACTIVE status (the
//     workflow's claim target — work done, awaiting the merge; never
//     review, never a terminal role, never blocked),
//   - pr-open: the PR is open,
//   - mergeable: GitHub's mergeability flag (null = still computing =
//     refuse, like false),
//   - diff-bound: the diff is under the bound (operator config,
//     defaults the documented constants — the auto path is for the
//     small class; a big PR queues for the human),
//   - review-verdict: the reviewer's posted verdict on the task's PR
//     fact (M12, LIA-147, autonomy §6 — a new safeguard is a new
//     pinned Gate): a FAIL refuses — the judgment outranks green CI —
//     while pass, pending (no verdict yet) and no fact pass;
//     deliberately, never a refusal on pending, so an absent reviewer
//     never stalls the path. Board state (a local pr_facts read) —
//     free, and LAST in the free phase: a FAIL never spends a paid
//     read,
//   - sensitive-paths (paid, first in the paid chain): the PR's
//     changed file list (one GET, the files endpoint) touches none of
//     the sensitive-path list's entries (M13, LIA-491) — the risk
//     tier is set by the change, not its size or the author; the
//     refusal names the first sensitive file in the list's order,
//   - ci-gates (paid, last): the head commit's check runs say the CI is
//     green: the standing-bar run is completed+success (one job
//     subsumes the bar, the scan and the coverage floor — ordered
//     steps, fail fast). The scope-drift run, where present on the
//     head, is deliberately NOT consulted: its red is the
//     non-blocking signal in the PR's check list feeding the
//     owner's queue (owner decision 2026-11-12, the PR #123
//     instance) — the same law the workflow carries on GitHub's own
//     side.
//
// The credential design (design §9): the GATE reads and the MERGE ACT
// ride on the poller's ONE operator credential (single-credential
// mode, LIA-208): in the PAT mode the same classic PAT — its
// pull-request write is the act's permission — and in app mode the
// same installation token (the app's per-repo pull-requests write).
// The Merger holds the write side, structurally apart from the
// read-only Client, which has no write methods and no path to gain
// them; the credential's blast radius is the one repo, never the
// owner-wide identity.
//
// Degradation: a gate refusal or a merge failure changes nothing on
// the board: the row stays in the owner's queue, and the next sweep
// re-evaluates. Every act and refusal leaves a log line carrying a
// class, never a message.
package ghpoll

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// The policy's law, as documented DEFAULTS (design §9) — the operator
// config (M11, LIA-137) overrides them; zero config = these values,
// byte-for-byte the LIA-130 behavior.
const (
	// NoAutoLabel is the default label that opts a row OUT of the
	// auto path (owner decision 2026-11-14 — default-on: every row is
	// auto-merge-eligible unless the owner explicitly opts it out).
	NoAutoLabel = "no-auto"

	// MaxAutoChangedFiles is the default diff bound on changed files: a
	// PR touching more files than this never auto-merges, whatever the
	// machines say (the bound is the readable-residual guarantee —
	// auto-merged PRs stay small enough that a post-merge read is
	// realistic). The single source lives in model (the routing's
	// diff_over condition reads the same constant — one bound, two
	// readers); this alias keeps the gate's name.
	MaxAutoChangedFiles = model.MaxAutoChangedFiles

	// MaxAutoDiffLines is the default diff bound on total lines
	// (additions + deletions). Same rationale as MaxAutoChangedFiles.
	MaxAutoDiffLines = model.MaxAutoDiffLines

	// barCheckName is the default standing-bar check run (ci.yml): ONE
	// run that subsumes the bar, the scan and the coverage floor
	// (ordered steps, fail fast — a red step is a red run). It is the
	// default ci-gates gate requirement: the scope-drift run is the
	// non-blocking signal, never a merge gate (owner decision
	// 2026-11-12, the PR #123 instance). The operator's knob
	// (LIAISELY_AUTO_MERGE_BAR_CHECK) may name MORE runs — every
	// listed run is required (M13, LIA-494).
	barCheckName = "standing-bar"
)

// parseBarChecks parses the bar-check knob (the ci-gates gate's
// required run list, M13, LIA-494): a single check-run name (today's
// default law) or a comma-separated list — every listed run must be
// completed + success on the head commit. Whitespace-trimmed, empty
// parts dropped, duplicates dropped (order kept). An empty result is
// the default standing-bar: zero config = the LIA-130 defaults.
func parseBarChecks(raw string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	if len(out) == 0 {
		out = []string{barCheckName}
	}
	return out
}

// Gate is one safeguard of the auto-merge policy (M11, LIA-137,
// design §9 — the gate law): a named check of the closed vocabulary
// that says whether the merge may proceed. New safeguards are new Gate
// implementations — tested, reviewed, in the standing bar — never a
// runtime rule (autonomy §6). Eval is pure with respect to the board:
// it reads the GateInput (the row is loaded ONCE by the policy before
// the chain runs, transaction-fresh for this evaluation); only the
// PAID gate may make GitHub calls. The phase split is structural
// (Policy.free / Policy.paid): the free gates run first, and a refusal
// at any free gate means the paid gate — the one extra GitHub read —
// never runs. The refusal names the reason; the policy's log line
// carries the gate's name.
type Gate interface {
	Name() string
	Eval(ctx context.Context, in *GateInput) (pass bool, refusal string)
}

// GateInput is one policy evaluation, passed to every gate: the row
// (freshly loaded for this evaluation — a nil TaskRow is not passed;
// the policy refuses before the chain), the board's active status, the
// poller's observation of the PR, and the gate's own voice (the
// operational log lines — an anomaly the operator must see is a warn
// from the gate; the standard refusal line is the policy's, at debug).
type GateInput struct {
	Board string
	Task  string
	PR    string
	// Repo — the repo this evaluation's PR lives in: resolved from
	// the artifact URL when the URL names one, else the configured
	// repo (the policy resolves it once, with the input). Every
	// GitHub read of the chain (the files read, the check runs) and
	// the merge act itself run against it — never the configured
	// repo blindly (a cross-repo artifact must never gate or merge
	// against the wrong repo's PR).
	Repo    string
	TaskRow *store.TaskRow
	// PRFact — the task's PR fact for the PR under evaluation, loaded
	// ONCE by the policy with the row (transaction-fresh for this
	// evaluation; nil = no fact observed yet). The review-verdict gate
	// reads its ReviewVerdict (M12, LIA-147).
	PRFact *store.PRFactRow
	Active string // the board's active status (the workflow's claim target)
	// Review — the board's review status key ("" when the workflow has
	// no review role). The role gate's R4 admission: a row in THIS
	// status is admitted only with a recorded agent-class review
	// decision (merge-then-approve; the human class keeps the human
	// merge, a row with no recorded decision is not agent-class).
	Review string
	// ReviewDecisionClass — the row's recorded review decision's class
	// (R1): "none" / "agent" / "human"; "" = no decision recorded.
	ReviewDecisionClass string
	// Files — the PR's changed file list as the sweep read it (the ONE
	// paid files read, R2), with each file's own additions/deletions
	// (the line-bound count's per-file shares). The line-bound gate
	// consumes the shares and the sensitive-paths gate the names —
	// both from this one read (one paid read per sweep, the sweep's
	// law). Nil = a gate reads it itself (the standalone evaluation
	// path; the line-bound gate stashes its read here so the gate
	// behind it spends no second read).
	Files []logic.FileDelta
	// FilesReadErr — the failure class of the sweep's files read (R2):
	// set when the sweep's ONE read failed, so the gate refuses with the
	// SAME class WITHOUT a second read (a failed read that is retried
	// inside the same sweep is the double-read the test law pins
	// against: one read, one answer). Empty = the sweep did not read
	// (the gate's own read stands, the standalone path).
	FilesReadErr string
	// Proof — the board's auto-merge proof mode (M13, LIA-368), loaded
	// by the policy with the active status: "bar" (the default — an
	// absent check run is a refusal) or "relaxed" (the board's
	// explicit decision — the bar run's ABSENCE is tolerated; a run
	// that exists and is red or in flight still refuses in both
	// modes: relaxed never tolerates counter-evidence).
	Proof string
	// BoardAutoMergeOff — the board's per-board auto-merge posture
	// (LIA-968), loaded by the policy with the proof mode: true only
	// when the board's workflow explicitly sets
	// auto_merge.enabled=false. The board-off gate refuses on it;
	// absent (the default) inherits the server posture.
	BoardAutoMergeOff bool
	// ProofUsed — the proof that actually backed this merge, set by
	// the paid gate on pass: "bar" (a green check run) or "relaxed"
	// (the run was absent under the relaxed mode). The policy records
	// it in the audit event (the data's proof field).
	ProofUsed string
	Pull      *Pull // the poller's observation of the PR
	Log       *slog.Logger
}

// The production gate set, as pinned implementations (design §9).

// frozenGate is the operator's kill switch (M11, LIA-137): set, the
// policy refuses every row — no free-gate work beyond this, no
// check-run read, no merge. A gate in the closed vocabulary, not a
// control surface (no hot toggle: env at serve start + restart, the
// transport law).
type frozenGate struct{}

func (frozenGate) Name() string { return "frozen" }
func (frozenGate) Eval(context.Context, *GateInput) (bool, string) {
	return false, "frozen (the operator's kill switch is set)"
}

// autoMergeOffGate is the posture gate (the perimeter law,
// product-direction.md: the board never performs an outbound act
// unless the operator opts in — the LIAISELY_OTEL precedent): with
// the merge act OFF (the default), the chain refuses every row here —
// before the no-auto-label gate, before any paid read, before the
// merge. The row parks in the owner's queue with the named reason
// (the no-auto face, docs/operations.md): the readable trace of a
// policy stood down by POSTURE, not by emergency (that is the
// frozen gate's seat, which stays ahead of this one). Enabling the
// act is the operator's LIAISELY_AUTO_MERGE=on (env at serve start +
// restart — a gate in the closed vocabulary, not a control surface:
// no hot toggle, no endpoint, no board mutation).
type autoMergeOffGate struct{}

func (autoMergeOffGate) Name() string { return "auto-merge-off" }
func (autoMergeOffGate) Eval(context.Context, *GateInput) (bool, string) {
	return false, "auto-merge off (the merge act is opt-in — set LIAISELY_AUTO_MERGE=on to enable it)"
}

// boardOffGate is the per-board posture gate (LIA-968): the server
// posture (autoMergeOffGate) stands the merge act down for the whole
// serve instance; this gate stands it down for ONE board. A board
// whose workflow sets auto_merge.enabled=false refuses every row
// here — even while the server posture is on and other boards merge —
// the public-repo case: the owner keeps merges human on that board
// without freezing the instance. Absent (the default) inherits the
// server posture byte-for-byte; enabled=true is equivalent (the
// server posture is the perimeter — a board cannot opt in). Set the
// same way as the proof mode: the board's workflow, operator-class
// only (an agent-class workflow edit that changes it is refused).
type boardOffGate struct{}

func (boardOffGate) Name() string { return "board-off" }
func (boardOffGate) Eval(_ context.Context, in *GateInput) (bool, string) {
	if in.BoardAutoMergeOff {
		return false, "auto-merge off for this board (the board's workflow sets auto_merge.enabled=false)"
	}
	return true, ""
}

// noAutoLabelGate: NEITHER the row NOR the PR carries the opt-out
// label — auto-merge is default-on (owner decision 2026-11-14): every
// row is on the [auto] path unless the owner explicitly opts it out
// with the no-auto label (the owner's call, operations.md). The label
// rides TWO faces and either one refuses (M13, LIA-506): the ROW's
// label (the owner's row-level opt-out, durable) and the PR's label
// (applied at creation, the [auto] convention — the #330 hold: the PR
// label alone must refuse even when the row carries none). The
// human-merge queue for the owner's judgment, whatever the machines
// say.
type noAutoLabelGate struct{ optOut string }

func (noAutoLabelGate) Name() string { return "no-auto-label" }
func (g noAutoLabelGate) Eval(_ context.Context, in *GateInput) (bool, string) {
	if hasLabel(in.TaskRow.Labels, g.optOut) ||
		(in.Pull != nil && hasLabel(in.Pull.Labels, g.optOut)) {
		return false, g.optOut + " label (row is opted out of the auto path)"
	}
	return true, ""
}

// riskGate (M13, LIA-575): the row's declared risk level — the
// owner's 2026-11-25 decision, pinned: HIGH forces human merge (a
// refusal that never auto-merges; the row stays in the active status
// — the human-merge queue — and the refusal names the level), MEDIUM
// requires a posted review verdict (a refusal while NO verdict is
// posted — a posted verdict, pass or fail, clears this gate; a FAIL
// is then refused by the review-verdict gate later in this same
// chain), LOW and ABSENT run the normal chain (absent is the
// pre-v30 construction: a pre-v30 file opens clean, byte-for-byte
// today's policy). Row state (a local read) — FREE: second in the
// free phase, right after the no-auto-label gate (gate 0 stays ahead
// of it: the owner's opt-out outranks the row's declared risk),
// before any paid GitHub read.
type riskGate struct{}

func (riskGate) Name() string { return "risk-level" }
func (riskGate) Eval(_ context.Context, in *GateInput) (bool, string) {
	risk := in.TaskRow.Risk
	switch risk {
	case "", "low":
		// Absent (the pre-v30 default) behaves as low: the normal
		// chain, unchanged.
		return true, ""
	case "medium":
		if in.PRFact != nil && in.PRFact.ReviewVerdict != "" {
			return true, ""
		}
		return false, "risk level medium (requires a posted review verdict before the auto path)"
	case "high":
		return false, "risk level high (forces human merge)"
	default:
		// The engine validates the level on every write; a stored
		// value outside the vocabulary is an anomaly — refuse closed
		// and name it for the operator's log.
		in.Log.Warn("auto-merge policy: unknown risk level stored",
			"board", in.Board, "task", in.Task, "risk", risk)
		return false, "risk level " + risk + " (unknown level — refusing closed)"
	}
}

// activeStatusGate: the row sits in the board's ACTIVE status — work
// done, awaiting the merge; never review, never a terminal role, never
// blocked (a row waiting on a human is exactly what the owner should
// merge).
// activeStatusGate: the row is in a role the merge act may touch.
// Pre-R4 the law was the active role alone ("never in review" — the
// review role's gate is the reviewer, and the auto-merge sat behind
// the human's merge act, serializing the chain). R4 (the review-rules
// rollout, the design doc §4) widens WHICH rows the act may touch,
// never HOW it touches them: a row in the REVIEW role is admitted when
// its recorded review decision (R1) is the AGENT class — the agent's
// verdict IS the review, so the merge runs in parallel with it instead
// of in series behind a human merge. The class is the gate: a
// human-class row keeps the human merge (the class's definition: a
// human is in the loop), and a row with no recorded decision is not
// agent-class — today's refusal stands, byte-for-byte (an uncomputed
// row is exactly the pre-R2 world). Every other gate applies
// unchanged to an admitted row (the no-auto faces, the PR state,
// the mergeability, the diff bound, the sensitive paths, the proof
// mode, the verdict law — the verdict outranks the merge).
type activeStatusGate struct{}

func (activeStatusGate) Name() string { return "active-status" }
func (activeStatusGate) Eval(_ context.Context, in *GateInput) (bool, string) {
	if in.TaskRow.Status == in.Active {
		return true, ""
	}
	if in.Review != "" && in.TaskRow.Status == in.Review {
		if in.ReviewDecisionClass == model.ReviewClassAgent {
			return true, ""
		}
		if in.ReviewDecisionClass == "" {
			return false, "row in review with no recorded review decision (the auto-merge admits agent-class review rows only)"
		}
		return false, "row in review, not agent-class (" + in.ReviewDecisionClass + "): the human-class row keeps the human merge"
	}
	return false, "row not in the active status (" + in.TaskRow.Status + ")"
}

// reviewDecisionClassOf returns the row's recorded review decision's
// class (R1) — "" when no decision is recorded (the uncomputed row: not
// agent-class, the pre-R2 refusal stands) or undecodable (never act on
// a guess).
func reviewDecisionClassOf(t *store.TaskRow) string {
	if t.ReviewDecisionJSON == nil {
		return ""
	}
	var d model.ReviewDecision
	if json.Unmarshal([]byte(*t.ReviewDecisionJSON), &d) != nil {
		return ""
	}
	return d.Class
}

// evalRepo is the repo one gate evaluation reads against: the
// evaluation's resolved repo (the production path — consider always
// sets it, from the artifact URL when the URL names one and the
// configured repo otherwise), else the gate's configured repo (the
// standalone evaluation path, where no input carries the resolution).
func evalRepo(in *GateInput, configured string) string {
	if in.Repo != "" {
		return in.Repo
	}
	return configured
}

// prOpenGate: the PR is open (a closed PR — merged or not — refuses;
// the act is one-shot).
type prOpenGate struct{}

func (prOpenGate) Name() string { return "pr-open" }
func (prOpenGate) Eval(_ context.Context, in *GateInput) (bool, string) {
	if in.Pull.State != "open" {
		return false, "PR not open (" + in.Pull.State + ")"
	}
	return true, ""
}

// mergeableGate: GitHub's mergeability — null (still computing) is a
// refusal like false (the branch conflicts).
type mergeableGate struct{}

func (mergeableGate) Name() string { return "mergeable" }
func (mergeableGate) Eval(_ context.Context, in *GateInput) (bool, string) {
	if in.Pull.Mergeable == nil {
		return false, "mergeability pending"
	}
	if !*in.Pull.Mergeable {
		return false, "branch not mergeable"
	}
	return true, ""
}

// diffBoundFilesGate is the diff bound's FILE half (M13): the PR's
// changed-file count is under the bound (operator config; the auto
// path is for the small class — a big PR queues for the human). It is
// the FREE gate of the pair — it spends no read (the bound and the
// file count both come from the sweep's PR read), so an over-file PR
// is refused before any paid read is spent. The bound resolves LIVE
// per evaluation: the board-level override (the boards row; the
// operator-only write) > the startup env resolution (the
// LIAISELY_AUTO_MERGE_MAX_* bound or the documented constant,
// resolved once at policy construction into the base below). A
// board-row read error falls back to the base: the gate degrades to
// the documented policy, never past it.
type diffBoundFilesGate struct {
	db        store.Queryer
	baseFiles int // the startup env resolution (or the documented constant)
}

func (diffBoundFilesGate) Name() string { return "diff-bound" }

// boundsFor resolves the effective bound for the board under
// evaluation: board override > startup env > constant (the base).
// Both bound halves read it (the file gate the file half, the line
// gate the line half); a board-row read error falls back to the base
// (the documented policy, never past it).
func boundsFor(ctx context.Context, db store.Queryer, board string, baseFiles, baseLines int) (files, lines int) {
	files, lines = baseFiles, baseLines
	if db != nil && board != "" {
		if b, err := store.GetBoard(ctx, db, board); err == nil && b != nil {
			if b.AutoMergeMaxFiles > 0 {
				files = int(b.AutoMergeMaxFiles)
			}
			if b.AutoMergeMaxLines > 0 {
				lines = int(b.AutoMergeMaxLines)
			}
		}
	}
	return files, lines
}

func (g diffBoundFilesGate) Eval(ctx context.Context, in *GateInput) (bool, string) {
	files, _ := boundsFor(ctx, g.db, in.Board, g.baseFiles, 0)
	if in.Pull.ChangedFiles > files {
		return false, fmt.Sprintf("diff over the file bound (%d > %d)", in.Pull.ChangedFiles, files)
	}
	return true, ""
}

// diffBoundLinesGate is the diff bound's LINE half (the owner's
// decision (a) on the line bound): the NON-TEST line count is under
// the line bound. The line bound measures the volume of SHIPPED code
// — the cumulative additions+deletions over the files that are not Go
// test files (*_test.go; the count law is logic.NonTestLineCount).
// The file bound (the free gate above) counts every changed file and
// is unchanged by the decision.
//
// The PAID gate of the pair — the count needs the per-file split,
// which is the sweep's ONE paid files read (carried in the input; on
// the standalone path the gate reads it itself and stashes the result
// back in the input, so the sensitive-paths gate behind it spends no
// second read — the one-read law). The count degrades to the PR's
// cumulative total — the pre-decision behavior, the fail-closed
// direction: a degraded read can only over-count, never under-count —
// when the read failed (the sweep's failure class is inherited as the
// refusal, no second read) or the page came back full (a partial list
// can only under-count).
type diffBoundLinesGate struct {
	read      *Client
	repo      string
	db        store.Queryer
	baseLines int // the startup env resolution (or the documented constant)
}

func (diffBoundLinesGate) Name() string { return "diff-bound-lines" }

func (g diffBoundLinesGate) Eval(ctx context.Context, in *GateInput) (bool, string) {
	_, lines := boundsFor(ctx, g.db, in.Board, 0, g.baseLines)
	cumulative := in.Pull.Additions + in.Pull.Deletions
	files := in.Files
	if files == nil {
		if in.FilesReadErr != "" {
			// The sweep's ONE read failed: inherit the refusal with
			// the same class, no second read (the one-read law).
			in.Log.Warn("auto-merge policy: file-list read failed (the sweep's read)", "board", in.Board, "task", in.Task, "pr", in.PR, "class", in.FilesReadErr)
			return false, "file-list read failed (" + in.FilesReadErr + ")"
		}
		var err error
		files, _, err = g.read.GetPullFiles(ctx, evalRepo(in, g.repo), in.Pull.Number)
		if err != nil {
			class := model.PRErrorUnreachable
			if pe := IsPollError(err); pe != nil {
				class = pe.Class
			}
			in.Log.Warn("auto-merge policy: file-list read failed", "board", in.Board, "task", in.Task, "pr", in.PR, "class", class)
			return false, "file-list read failed (" + class + ")"
		}
		// The one-read law: the sensitive-paths gate behind this
		// consumes the list without a second read.
		in.Files = files
	}
	count := cumulative
	if len(files) < filesPerPage {
		count = logic.NonTestLineCount(files, cumulative)
	}
	// A full page (len == filesPerPage) may be truncated: the
	// cumulative stands (the fail-closed direction above).
	if count > lines {
		if count == cumulative {
			return false, fmt.Sprintf("diff over the line bound (%d > %d)", count, lines)
		}
		return false, fmt.Sprintf("diff over the line bound (%d non-test > %d)", count, lines)
	}
	return true, ""
}

// reviewVerdictGate is the cross-review safeguard (M12, LIA-147,
// autonomy §6 — the gate law: a new safeguard is a new pinned Gate,
// tested, reviewed, in the standing bar): the reviewer's posted
// verdict on the task's PR fact. A FAIL refuses the merge — the
// judgment outranks green CI — named in the policy's refusal line like
// any other gate. pass, pending (the empty verdict while no
// reviewer has reported), and no PR fact at all pass: deliberately,
// never a refusal on pending — an absent reviewer must not stall the
// auto path (the queue is for what a decision exists on, not for what
// nobody has decided). The verdict is board state (the pr_facts row
// the face-path report wrote, M11 LIA-128), read locally: the gate is
// FREE — it makes no GitHub call — and it is assembled LAST in the
// free phase, so a FAIL never spends a paid read.
//
// The verdict-staleness law (M13, LIA-492): a PASS verdict is STALE
// when the PR's head moved after the verdict was reported: reviews
// are of a commit, and a push during or after review voids the
// result. The verdict's own time is the verdict-transition
// event in the durable log (the fact-report path writes one per
// verdict change); last_reported is NOT the verdict's time — the
// poller's per-sweep state re-observations re-stamp it. The signal is
// Pull.UpdatedAt (the PR's GitHub updated_at, read every sweep): a
// push moves it, and so do a comment or a label change — an
// over-refusal in the safe direction (the merge is held until a
// re-verdict; a re-verdict is newer than any such update, so the path
// converges). This is an ADDITIONAL refusal layered on the fail law —
// it replaces nothing.
type reviewVerdictGate struct {
	db store.Queryer // the durable log (the verdict-transition events)
}

func (reviewVerdictGate) Name() string { return "review-verdict" }
func (g reviewVerdictGate) Eval(ctx context.Context, in *GateInput) (bool, string) {
	if in.PRFact == nil {
		return true, ""
	}
	if in.PRFact.ReviewVerdict == model.PRVerdictFail {
		return false, "review verdict fail (the reviewer's judgment on the task's PR fact)"
	}
	if in.PRFact.ReviewVerdict == model.PRVerdictPass && in.Pull != nil && !in.Pull.UpdatedAt.IsZero() {
		at, found, err := g.verdictPassedAt(ctx, in)
		if err != nil {
			in.Log.Warn("auto-merge policy: verdict-time read failed", "board", in.Board, "task", in.Task, "pr", in.PR)
			return false, "verdict-time read failed (the durable log could not be read)"
		}
		if found && in.Pull.UpdatedAt.After(at) {
			// The head moved after the verdict: stale.
			return false, "review verdict stale (the PR head moved after the pass verdict was reported — a re-review is owed)"
		}
	}
	return true, ""
}

// verdictPassedAt returns the time the current pass verdict was
// reported: the NEWEST pr-fact event for the task whose verdict
// transition ("to") is "pass" for this PR — "pass" is unique to
// verdict events (state transitions are open|merged|closed, check
// observations pending|success|failed). found=false when no such
// event exists (a verdict seeded without the face path — no evidence
// of staleness, treated as fresh).
func (g reviewVerdictGate) verdictPassedAt(ctx context.Context, in *GateInput) (time.Time, bool, error) {
	if in.TaskRow == nil {
		return time.Time{}, false, nil
	}
	evs, err := store.EventsForTask(ctx, g.db, in.TaskRow.ID, 500)
	if err != nil {
		return time.Time{}, false, err
	}
	for _, e := range evs { // seq descending: the newest first
		if e.Kind != string(model.EventPRFact) {
			continue
		}
		data, err := e.Data()
		if err != nil {
			continue
		}
		m, ok := data.(map[string]any)
		if !ok || m["to"] != model.PRVerdictPass || m["pr"] != in.PR {
			continue
		}
		return e.At, true, nil
	}
	return time.Time{}, false, nil
}

// SensitivePaths — the sensitive-paths gate's list (M13, LIA-491),
// the engine-constant FALLBACK of the board-scoped field (R2, LIA-725,
// docs/review-rules.md §2): a board that sets
// review.sensitive_paths reads its own list; a board that sets nothing
// reads this one, byte-for-byte the pre-R2 list. The single source
// lives in model (model.SensitivePathsDefault) — one list, two readers
// (the gate's refusal and the routing's human condition) can never
// disagree about what is sensitive. The risk tier is set by the
// change, not its size or the author: a PR touching any listed path is
// refused by the sensitive-paths gate, no matter how small. The owner
// may still merge such a PR manually — the gate governs auto-merge
// only. Entries ending in "/" are directory prefixes (the whole
// subtree is sensitive); the rest are exact file names.
var SensitivePaths = model.SensitivePathsDefault

// sensitiveHit returns the first list entry that matches the file
// (exact for file entries, prefix for directory entries) — "" when
// the file is not sensitive.
func sensitiveHit(paths []string, file string) string {
	for _, p := range paths {
		if strings.HasSuffix(p, "/") {
			if strings.HasPrefix(file, p) {
				return p
			}
		} else if file == p {
			return p
		}
	}
	return ""
}

// sensitivePathsGate is the sensitive-path law (M13; the
// board-scoped list is R2): the second paid gate — the line-bound
// gate ahead of it carries the files read (the one-read law: this
// gate consumes the SAME list and spends no read of its own on the
// sweep path; it reads only on the standalone path when no gate
// before it did). It runs only after every free gate (a FAIL verdict
// never spends its read) and its refusal never spends the check-run
// read that follows. Its list is the PR's changed files (one GET, the
// files endpoint — same read-only pull permission, same failure
// classes as the other reads: a class, never the message). A read
// failure is a refusal like the check-run read's: the row stays in
// the queue, the next sweep retries.
//
// The list is board-scoped (one list, two readers): the gate reads the
// board's workflow review.sensitive_paths, and the routing's human
// condition reads the same field — the two surfaces can never
// disagree about what is sensitive. A board that sets no list reads
// the engine constant (g.paths — model.SensitivePathsDefault),
// byte-for-byte the pre-R2 list.
type sensitivePathsGate struct {
	read  *Client
	repo  string
	paths []string // the engine-constant fallback (boards without a list)
	db    store.Queryer
}

// boardPaths resolves the board's sensitive list for this evaluation:
// the board's workflow field when present, the engine constant
// otherwise. A board read failure (or an unparseable workflow) falls
// back to the constant — the gate degrades to the documented policy,
// never past it (the diff-bound gate's board-read law, mirrored).
func (g sensitivePathsGate) boardPaths(ctx context.Context, board string) []string {
	if g.db != nil && board != "" {
		if b, err := store.GetBoard(ctx, g.db, board); err == nil && b != nil && b.WorkflowJSON != "" {
			var wf model.Workflow
			if json.Unmarshal([]byte(b.WorkflowJSON), &wf) == nil && len(wf.Review.SensitivePaths) > 0 {
				return wf.Review.SensitivePaths
			}
		}
	}
	return g.paths
}

func (sensitivePathsGate) Name() string { return "sensitive-paths" }
func (g sensitivePathsGate) Eval(ctx context.Context, in *GateInput) (bool, string) {
	// The ONE paid files read (the line-bound gate's on the
	// standalone path, the sweep's on the sweep path) when carried;
	// a read that FAILED is inherited as the refusal (the same class,
	// no second read — the one-read law); the gate's own read only on
	// the standalone path when no gate before it read.
	files := in.Files
	if files == nil {
		if in.FilesReadErr != "" {
			in.Log.Warn("auto-merge policy: file-list read failed (the sweep's read)", "board", in.Board, "task", in.Task, "pr", in.PR, "class", in.FilesReadErr)
			return false, "file-list read failed (" + in.FilesReadErr + ")"
		}
		var err error
		files, _, err = g.read.GetPullFiles(ctx, evalRepo(in, g.repo), in.Pull.Number)
		if err != nil {
			class := model.PRErrorUnreachable
			if pe := IsPollError(err); pe != nil {
				class = pe.Class
			}
			in.Log.Warn("auto-merge policy: file-list read failed", "board", in.Board, "task", in.Task, "pr", in.PR, "class", class)
			return false, "file-list read failed (" + class + ")"
		}
	}
	// The list for this board (one list, two readers — the routing
	// reads the same field), then the refusal names the first
	// sensitive file in the file list's order — the mark says which
	// path to take out of the diff.
	paths := g.boardPaths(ctx, in.Board)
	for _, f := range files {
		if sensitiveHit(paths, f.Path) != "" {
			return false, "sensitive path changed: " + f.Path
		}
	}
	return true, ""
}

// ciGatesGate is the LAST paid gate: the head commit's check runs. One
// GET (the read PAT's second permission, checks: read) — "CI green +
// scan clean + the coverage floor holds" reduces to the bar run
// (ordered steps, fail-fast). The scope-drift run, where present on
// the same head commit, is deliberately not a gate: its red is the
// non-blocking signal in the PR's check list feeding the owner's
// queue (owner decision 2026-11-12, the PR #123 instance) — the same
// law the workflow carries on GitHub's own side.
type ciGatesGate struct {
	read *Client
	repo string
	// bars is the required check-run list (M13, LIA-494): every named
	// run must be completed + success on the head commit. The default
	// (zero config) is the single standing-bar run — byte-for-byte the
	// pre-LIA-494 law.
	bars []string
}

func (ciGatesGate) Name() string { return "ci-gates" }
func (g ciGatesGate) Eval(ctx context.Context, in *GateInput) (bool, string) {
	if in.Pull.HeadSHA == "" {
		// A data anomaly the operator must see (a PR always has a
		// head) — a warn from the gate's own voice.
		in.Log.Warn("auto-merge policy: PR without a head SHA", "board", in.Board, "task", in.Task, "pr", in.PR)
		return false, "PR without a head SHA"
	}
	runs, _, err := g.read.GetCheckRuns(ctx, evalRepo(in, g.repo), in.Pull.HeadSHA)
	if err != nil {
		class := model.PRErrorUnreachable
		if pe := IsPollError(err); pe != nil {
			class = pe.Class
		}
		// A gate-read failure is the policy's own problem: it does not
		// steer the poller's interval (that is the fact-observation's
		// backoff state) and it changes no fact. The row stays in the
		// queue; the next sweep retries. An unauthorized class here is
		// the pre-revisit PAT (no checks permission) — the fix is the
		// operator's one PAT edit (operations.md).
		in.Log.Warn("auto-merge policy: check-run read failed", "board", in.Board, "task", in.Task, "pr", in.PR, "class", class)
		return false, "check-run read failed (" + class + ")"
	}
	ok, why := g.gateRefusal(ctx, in, runs)
	return ok, why
}

// gateRefusal is the check-run law with the board's proof mode applied
// (M13, LIA-368; the per-run list, LIA-494): EVERY required run must
// pass the pure gateRefusal below — a refusal names the first failing
// run in the list's order, so the mark says which check to fix. The
// one relaxation, per run: when the board has set auto_merge.proof =
// relaxed, a run that is ABSENT on the head commit is a pass — the
// proof is the PR's own good shape, already proven by the free gates
// (mergeable, in-bounds, active, unopted-out, unfailed). The merge's
// recorded proof is relaxed when at least one listed run was
// absent-and-tolerated, bar otherwise. Everything else is unchanged in
// both modes: a run that exists and is in flight or not successful is
// a refusal (relaxed tolerates absent proof, never counter-evidence).
func (g ciGatesGate) gateRefusal(_ context.Context, in *GateInput, runs []CheckRun) (bool, string) {
	relaxedUsed := false
	for _, bar := range g.bars {
		if findRun(runs, bar) == nil {
			if in.Proof != model.AutoMergeProofRelaxed {
				return false, bar + " check run absent"
			}
			relaxedUsed = true
			continue
		}
		ok, why := gateRefusal(runs, bar)
		if !ok {
			return false, why
		}
	}
	if relaxedUsed {
		in.ProofUsed = model.AutoMergeProofRelaxed
	} else {
		in.ProofUsed = model.AutoMergeProofBar
	}
	return true, ""
}

// Policy is the auto-merge policy. It is the poller's companion: the
// poller observes (facts, interval), the policy acts (the merge). It
// holds no mutable state; consider is called from the poller's check
// path, one call per PR observation.
type Policy struct {
	read  *Client // the poller's read-only PAT (the check-run reads)
	merge *Merger // the write side (the act)
	core  *logic.Core
	db    store.Queryer
	log   *slog.Logger
	repo  string
	on    bool   // the posture (cfg.AutoMergeOn): the poller's paid-read law keys on it
	free  []Gate // the free gates, in order — the first refusal stops the chain
	paid  []Gate // the paid chain (the two extra GitHub reads, in order)
	// build is the post-merge build check's worker (LIA-1213): the
	// policy enqueues each merge result after the audit; nil = the
	// check is off (the operator has not opted in, or the checkout
	// failed validation — the named refusal at startup).
	build *BuildChecker
}

// On reports the policy's posture (the merge act on or off). The
// poller's paid-read law keys on it: the off posture spends NO paid
// read — the files list, the commit authors, the check runs (the
// sweep's diff observation is part of the paid chain, the same law).

// NewPolicy builds a Policy from the poller's config: the read client
// and the merger share the poller's ONE operator credential — PAT
// mode: cfg.Token (single-credential mode, LIA-208); app credential
// mode: the installation token on both (M12 LIA-168). Construction is
// gated on a credential of either kind: a non-empty cfg.Token or a
// non-nil cfg.App (the poller's own opt-in — the policy cannot exist
// without the poller). The gate chain is assembled from the config
// here — the production gate set, with the operator knobs and (when
// set) the freeze gate first (M11, LIA-137: zero config = the LIA-130
// defaults).
// EffectiveAutoMerge — the operator config's auto-merge knobs
// resolved to the values the gate chain actually reads (design §9):
// an empty label is the default label, a non-positive bound is the
// documented default bound, the posture is the config's own bool
// (default off — the perimeter law). Exported so the info face
// prints the effective policy (M11, LIA-576) without re-stating this
// law.
func EffectiveAutoMerge(cfg Config) (noAutoLabel string, maxFiles int, maxLines int, on bool, frozen bool) {
	noAuto := cfg.NoAutoLabel
	if noAuto == "" {
		noAuto = NoAutoLabel
	}
	files := cfg.MaxChangedFiles
	if files <= 0 {
		files = MaxAutoChangedFiles
	}
	lines := cfg.MaxDiffLines
	if lines <= 0 {
		lines = MaxAutoDiffLines
	}
	return noAuto, files, lines, cfg.AutoMergeOn, cfg.Frozen
}

func (p *Policy) On() bool { return p.on }

func NewPolicy(cfg Config, db store.Queryer, core *logic.Core, log *slog.Logger) *Policy {
	repo := cfg.Repo
	noAuto, maxFiles, maxLines, _, _ := EffectiveAutoMerge(cfg)
	bars := parseBarChecks(cfg.BarCheckName)
	read := NewClient(cfg.Token)
	if cfg.BaseURL != "" {
		read.BaseURL = cfg.BaseURL
	}
	merger := NewMerger(cfg.Token)
	if cfg.BaseURL != "" {
		merger.BaseURL = cfg.BaseURL
	}
	if cfg.App != nil {
		// The app credential mode (M12, LIA-168): the self-refreshing
		// installation token serves BOTH roles — the read client and
		// the merger mint per-request instead of holding the static
		// Token (which the app mode supersedes).
		read.TokenFunc = cfg.App.Token
		merger.TokenFunc = cfg.App.Token
	}
	p := &Policy{read: read, merge: merger, core: core, db: db, log: log, repo: repo, on: cfg.AutoMergeOn}
	if cfg.Frozen {
		// The kill switch is a gate, not a special case: first in the
		// chain, it refuses every row before any other gate runs.
		p.free = append(p.free, frozenGate{})
	}
	if !cfg.AutoMergeOn {
		// The posture gate (the DEFAULT — the perimeter law: the
		// merge act is opt-in): behind frozen (the emergency keeps
		// its gate-0 seat), ahead of every other gate — an off chain
		// never spends a paid read, and the refusal is marked on the
		// row with the named reason (the no-auto face).
		p.free = append(p.free, autoMergeOffGate{})
	}
	// The per-board posture gate (LIA-968): always in the chain —
	// behind the server-posture gates (an off chain refuses before
	// this one ever runs) and ahead of every row-level gate.
	p.free = append(p.free, boardOffGate{})
	p.free = append(p.free,
		noAutoLabelGate{optOut: noAuto},
		// M13, LIA-575: the row's declared risk level — the owner's
		// opt-out (above) stays ahead of it (gate 0), and it stays
		// ahead of every paid read (a risk refusal spends nothing on
		// GitHub).
		riskGate{},
		activeStatusGate{},
		prOpenGate{},
		mergeableGate{},
		diffBoundFilesGate{db: db, baseFiles: maxFiles},
		// LAST in the free phase (M12, LIA-147): a posted FAIL refuses
		// here, before a paid read is spent.
		reviewVerdictGate{db: db},
	)
	// The paid chain: the line-bound count first — it carries the
	// sweep's ONE files read to the gates behind it (one read, two
	// readers, never two reads) — then the sensitive-paths list (the
	// same read), then the head commit's check runs; a refusal at any
	// of them never spends the read that follows.
	p.paid = []Gate{
		diffBoundLinesGate{read: read, repo: repo, db: db, baseLines: maxLines},
		sensitivePathsGate{read: read, repo: repo, paths: SensitivePaths, db: db},
		ciGatesGate{read: read, repo: repo, bars: bars},
	}
	return p
}

// consider is one policy evaluation of one observed PR: load the row
// and the board's active status ONCE (transaction-fresh for this
// evaluation), run the gate chain, and when every gate is green,
// perform the merge and write the audit + the merged fact. A refusal
// at any gate is a log line (at debug level — a refusal is the COMMON
// case, not an incident; the gate's own voice carries the operator-
// visible warns) and nothing else.
func (p *Policy) consider(ctx context.Context, r store.PRArtifactRef, pr *Pull, files []logic.FileDelta, filesReadErr string) {
	// The repo this evaluation lives in: the artifact URL's repo when
	// the URL names one, else the board's binding, else the configured
	// repo. Every paid gate read and the merge act run against it
	// (GateInput.Repo) — the fallbacks are the precedence chain, never
	// a blind override.
	repo, foreign := resolveRepo(p.repo, r, p.log)
	if foreign {
		// Defense in depth (the collision law): check() skips
		// foreign refs before any observation, so the live path never
		// reaches here with one — and the merge act is GitHub-only by
		// construction (the Merger writes GitHub; a foreign forge's
		// merge endpoint is not the Merger's to reach). A foreign ref
		// evaluates nothing, merges nothing.
		return
	}
	in := &GateInput{Board: r.Board, Task: r.Task, PR: r.PR, Repo: repo, Pull: pr, Log: p.log, Files: files, FilesReadErr: filesReadErr}
	t, err := store.GetTaskByBoardKey(ctx, p.db, r.Board, r.Task)
	if err != nil {
		p.log.Warn("auto-merge policy: task lookup", "board", r.Board, "task", r.Task, "err", err)
		return
	}
	if t == nil {
		return // raced away (cancelled/deleted between list and check)
	}
	in.TaskRow = t
	// The PR fact (the reviewer's verdict beside the state — a local
	// board read, free like the row's): loaded with the row, fresh for
	// this evaluation. A fact the poller has not observed yet is nil
	// (pending = pass, at the review-verdict gate).
	fact, err := store.GetPRFact(ctx, p.db, r.Board, r.Task, r.PR)
	if err != nil {
		p.log.Warn("auto-merge policy: pr fact lookup", "board", r.Board, "task", r.Task, "pr", r.PR, "err", err)
		return
	}
	in.PRFact = fact
	active, err := p.core.ActiveStatus(ctx, r.Board)
	if err != nil {
		p.log.Warn("auto-merge policy: active status", "board", r.Board, "err", err)
		return
	}
	in.Active = active
	// The board's review status (R4's role-gate admission) and the
	// row's recorded review decision class (R1) — both local board
	// reads, free like the active status (the admission is a free gate;
	// it spends no paid read).
	review, err := p.core.ReviewStatus(ctx, r.Board)
	if err != nil {
		p.log.Warn("auto-merge policy: review status", "board", r.Board, "err", err)
		return
	}
	in.Review = review
	in.ReviewDecisionClass = reviewDecisionClassOf(t)
	// The board's auto-merge proof mode (M13, LIA-368): a local board
	// read, free like the active status — the paid chain applies it.
	proof, err := p.core.AutoMergeProof(ctx, r.Board)
	if err != nil {
		p.log.Warn("auto-merge policy: proof mode", "board", r.Board, "err", err)
		return
	}
	in.Proof = proof
	// The board's per-board auto-merge posture (LIA-968): a local
	// board read, free like the proof mode — the board-off gate
	// consumes it.
	boardOff, err := p.core.AutoMergeBoardOff(ctx, r.Board)
	if err != nil {
		p.log.Warn("auto-merge policy: board posture", "board", r.Board, "err", err)
		return
	}
	in.BoardAutoMergeOff = boardOff
	for _, g := range p.free {
		if ok, why := g.Eval(ctx, in); !ok {
			p.log.Debug("auto-merge policy: gate refused", "gate", g.Name(), "board", r.Board, "task", r.Task,
				"pr", r.PR, "reason", why)
			p.recordRefusal(ctx, r, why)
			return
		}
	}
	for _, g := range p.paid {
		if ok, why := g.Eval(ctx, in); !ok {
			p.log.Debug("auto-merge policy: gate refused", "gate", g.Name(), "board", r.Board, "task", r.Task,
				"pr", r.PR, "reason", why)
			p.recordRefusal(ctx, r, why)
			return
		}
	}
	// The proof that actually backed the merge (set by the ci-gates
	// gate on pass); an empty value is a data anomaly — record the default.
	proofUsed := in.ProofUsed
	if proofUsed == "" {
		proofUsed = model.AutoMergeProofBar
	}
	p.mergeAndAudit(ctx, r, repo, pr, proofUsed, t.Status)
}

// recordRefusal surfaces a gate refusal on the row (M13, LIA-367): the
// board-visible trace of why the row waits in the owner's merge queue —
// the reason string beside awaiting_merge_since on the board page,
// instead of a debug line only on the deploy host. The engine path
// (RecordGateRefusal) carries the write laws: no-churn (an identical
// stored reason writes nothing) and the waiting-row law (only an
// active-role row gets the mark). A write refusal is a board-side
// problem: the refusal stands regardless, the row stays in the queue,
// and the next sweep retries the mark — a warn, like the audit
// refusal's, never a steering of the merge decision.
func (p *Policy) recordRefusal(ctx context.Context, r store.PRArtifactRef, reason string) {
	if err := p.core.RecordGateRefusal(ctx, r.Board, r.Task, r.PR, reason); err != nil {
		p.log.Warn("auto-merge policy: refusal mark refused", "board", r.Board, "task", r.Task, "pr", r.PR, "err", err)
	}
}

// mergeFailureQuietWindow is the attention event's rate limit (M12,
// LIA-239): one auto-merge-failed event per (PR, failure class) per
// window. The window is derived from the durable log (no new state),
// so a persistent failure (a forbidden class waiting on the
// operator's token fix) surfaces once per window — visible, not noisy.
const mergeFailureQuietWindow = 5 * time.Minute

// mergeAndAudit is the act and its trail: the merge (the squash method,
// the repo's convention) against the evaluation's resolved repo (repo —
// the artifact URL's repo when the URL names one, never the configured
// repo blindly), then the audit event (the ACT, actor
// MergeActor) and the merged fact (the OBSERVATION, actor PollerActor —
// its open→merged transition is the wake the assignee closes out with
// the evidence note, like any other merge). proof is the proof that
// backed the merge (M13, LIA-368) — recorded in the audit event's
// data. role is the row's status at the act (R4's audit: the role the
// merge came from — the active role, or the review role for the
// agent-class admission).
func (p *Policy) mergeAndAudit(ctx context.Context, r store.PRArtifactRef, repo string, pr *Pull, proof, role string) {
	ref, err := parseIntRef(r.PR)
	if err != nil {
		p.log.Warn("auto-merge policy: non-numeric pr ref", "board", r.Board, "task", r.Task, "ref", r.PR)
		return
	}
	sha, err := p.merge.MergePull(ctx, repo, ref)
	if err != nil {
		// A failed merge changes nothing on the board: no fact, no
		// version bump, no wake. The row stays in the owner's queue;
		// the next sweep re-evaluates (a conflict clears when the
		// branch is fixed; a forbidden class is the operator's token
		// fix). The WARN line carries the HTTP-level detail
		// (M12, LIA-238): status + a redacted message snippet + the
		// repo — the class alone cannot tell a GitHub 404 from an
		// intermediary's 404. The attention event (M12, LIA-239) is
		// the queue-visible trace of the failure — rate-limited per
		// PR+class over mergeFailureQuietWindow, derived from the log
		// itself.
		class := MergeUnreachable
		status := 0
		message := ""
		if me := IsMergeError(err); me != nil {
			class = me.Class
			status = me.Status
			message = me.Message
		}
		p.log.Warn("auto-merge policy: merge failed", "board", r.Board, "task", r.Task, "pr", r.PR,
			"class", class, "repo", repo, "status", status, "message", message)
		recent, err := p.core.AutoMergeFailedRecently(ctx, r.Board, r.PR, class, mergeFailureQuietWindow)
		if err != nil {
			p.log.Warn("auto-merge policy: failure window read", "board", r.Board, "task", r.Task, "pr", r.PR, "err", err)
			return
		}
		if !recent {
			if err := p.core.RecordAutoMergeFailed(ctx, r.Board, r.Task, model.AutoMergeFailedRecord{PR: r.PR, Class: class}); err != nil {
				p.log.Warn("auto-merge policy: failure event refused", "board", r.Board, "task", r.Task, "pr", r.PR, "err", err)
			}
		}
		return
	}
	p.auditAndReport(ctx, r, pr, sha, proof, role)
	// The post-merge build check (LIA-1213): the merge has landed and
	// its trail is written — the check of the merge RESULT is next, and
	// detection only (acceptance 3): the check never gates, delays, or
	// refuses the merge above. Nil worker = the check is off.
	if p.build != nil {
		p.build.Enqueue(buildCheckJob{Board: r.Board, Task: r.Task, PR: r.PR, SHA: sha})
	}
	p.log.Info("auto-merge policy: merged", "board", r.Board, "task", r.Task, "pr", r.PR,
		"merge_commit", sha, "proof", proof, "role", role, "files", pr.ChangedFiles, "lines", pr.Additions+pr.Deletions)
}

// auditAndReport writes the audit trail of the act and reports the
// merged observation: the auto-merge event (the ACT, actor MergeActor)
// first, then the PR fact (the OBSERVATION, actor PollerActor — its
// open→merged transition is what wakes the row's assignee to close it out
// (done with the evidence note), like any other merge.
func (p *Policy) auditAndReport(ctx context.Context, r store.PRArtifactRef, pr *Pull, sha, proof, role string) {
	if err := p.core.RecordAutoMerge(ctx, r.Board, r.Task, model.AutoMergeRecord{
		PR:           r.PR,
		MergeCommit:  sha,
		ChangedFiles: pr.ChangedFiles,
		DiffLines:    pr.Additions + pr.Deletions,
		Proof:        proof,
		Role:         role,
	}); err != nil {
		// The merge happened on GitHub; the board's audit refused to
		// record it. This is a board-side anomaly the operator MUST
		// see — a warn, not a debug (the audit trail is the law).
		p.log.Warn("auto-merge policy: audit record refused", "board", r.Board, "task", r.Task, "pr", r.PR, "err", err)
	}
	// The timestamp is the act's wall time; the next sweep's
	// re-observation (same state = row-only) overwrites it with
	// GitHub's authoritative merged_at, so the row converges on
	// GitHub's stamp.
	now := time.Now().UTC()
	if _, err := p.core.ReportPollerPRFact(ctx, r.Board, r.Task,
		model.PRFactReport{PR: r.PR, State: model.PRStateMerged, MergedAt: &now, MergeCommit: sha}); err != nil {
		p.log.Warn("auto-merge policy: merged fact report", "board", r.Board, "task", r.Task, "pr", r.PR, "err", err)
	}
}

// gateRefusal says why the check-run gate is not green ("" = green):
// the named bar run must exist on the head commit, be completed, and
// conclude success. Anything else — missing, in flight, failed,
// neutral — is a refusal (the queue's job). The scope-drift run,
// where present on the same head commit, is deliberately not
// consulted: it is the non-blocking signal, never a merge gate (the
// law above; owner decision 2026-11-12, the PR #123 instance).
func gateRefusal(runs []CheckRun, bar string) (bool, string) {
	cr := findRun(runs, bar)
	switch {
	case cr == nil:
		return false, bar + " check run absent"
	case cr.Status != "completed":
		return false, bar + " not completed (" + cr.Status + ")"
	case cr.Conclusion != "success":
		return false, bar + " conclusion " + cr.Conclusion
	}
	return true, ""
}

// findRun returns the run with the given name on the head commit (nil
// when absent).
func findRun(runs []CheckRun, name string) *CheckRun {
	for i := range runs {
		if runs[i].Name == name {
			return &runs[i]
		}
	}
	return nil
}

func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
	}
	return false
}

// parseIntRef parses a PR artifact ref (numeric-validated on write; a
// non-numeric ref is a data anomaly, like the poller's own check).
func parseIntRef(ref string) (int, error) {
	return strconv.Atoi(ref)
}
