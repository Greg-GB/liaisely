// SPDX-License-Identifier: AGPL-3.0-only

// prfacts.go — the PR-fact engine law (M10, LIA-60,
// docs/github-integration.md §1/§2).
//
// A task's PR identity lives in its artifacts (LIA-10, human-set,
// assignee-gated through the patch surface). What a PR is doing lives
// here: PR facts, engine-written from observations. Two writers, two
// fields, never mixed — the engine enforces the join: a report's ref must
// match a kind="pr" artifact on the task.
//
// Two report paths, one law: the face path (ReportPRFact) is the
// agent-reported surface (M10 Phase 1) — the reporter must be a registered
// agent; the poller path (ReportPollerPRFact) is the board-side GitHub
// poller (M10 Phase 2) — the board reporting its own observation as
// PollerActor, with no roster gate or liveness touch.
//
// The report law:
//
//   - the face path's reporter must be a REGISTERED agent (NOT_FOUND
//     otherwise): the roster check runs before any transaction, so an unknown
//     reporter neither registers itself nor writes a row
//   - exactly ONE of four observations: a STATE observation
//     (open/merged/closed — merged needs merged_at + merge_commit, the
//     merged evidence), an ERROR observation (a failure class, never the
//     message: no state change, no wake), a REVIEW verdict
//     (pass/fail + the note reference to the findings — M11, LIA-128,
//     face path only: the board's own poller reports what GitHub says,
//     never a review judgment), or a CHECK observation
//     (docs/github-integration.md, LIA-468 — the bar check run's name plus
//     its gate-relevant conclusion, poller path only: the board reads
//     GitHub's check runs under the operator's credential, and an agent
//     has no read of them)
//   - the observations are ORTHOGONAL: a report touches exactly one half
//     of the fact, and the other halves are preserved from the old row —
//     a state or error observation never touches the verdict or the check
//     half, the verdict never touches the state (a FAIL survives the merge
//     it warns about), and a check observation never touches the state,
//     the verdict, or the error class
//   - a transition appends one pr-fact event — a state transition
//     (including the first observation, from null), a verdict transition
//     (the first verdict, or a change), or a check transition (the first
//     observation, or a change of the conclusion or the run's name); a
//     same-value re-observation only updates the row (last_reported moves,
//     no event)
//   - a report never bumps the task's version or updated_at: a fact is a
//     separate field, and an observed state or a reported judgment is
//     not a task mutation
package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// prStates is the state-observation vocabulary (design note §1).
var prStates = map[string]bool{
	model.PRStateOpen:   true,
	model.PRStateMerged: true,
	model.PRStateClosed: true,
}

// prErrorClasses is the error-observation vocabulary (design note §5):
// a class names the failure shape; the message (URLs, token shape) is
// never stored.
var prErrorClasses = map[string]bool{
	model.PRErrorUnreachable:  true,
	model.PRErrorRateLimited:  true,
	model.PRErrorUnauthorized: true,
	model.PRErrorNotFound:     true,
}

// prVerdicts is the review-verdict vocabulary (M11, LIA-128, design
// note §8): the reviewer agent's judgment, the third observation class.
var prVerdicts = map[string]bool{
	model.PRVerdictPass: true,
	model.PRVerdictFail: true,
}

// prCheckConclusions is the check-observation conclusion vocabulary
// (docs/github-integration.md, LIA-468): the gate-relevant state of the bar
// check run, the fourth observation class. GitHub's raw conclusions are an
// open enum; the board stores a class (pending|success|failed). An ABSENT
// run is not an observation — the poller reports nothing, and absence is a
// board proof-mode concern, not a fact about CI.
var prCheckConclusions = map[string]bool{
	model.PRCheckPending: true,
	model.PRCheckSuccess: true,
	model.PRCheckFailed:  true,
}

// ReportPRFact records the actor's observation of one of the task's
// referenced PRs and returns the fact after the report. The reporter must
// be a registered agent (the face path; see reportPRFact).
func (c *Core) ReportPRFact(ctx context.Context, board, key string, rep model.PRFactReport, actor string) (*model.PRFact, error) {
	return c.reportPRFact(ctx, board, key, rep, actor, true)
}

// ReportPollerPRFact is the board-side GitHub poller's report path (M10
// Phase 2, docs/github-integration.md §2): the caller is the board
// itself — a trusted in-process component, not a face — so the roster gate
// does not apply (the poller is not an agent: no registration, no
// liveness touch; touching one would register a ghost in the roster).
// Everything else — exactly one observation, the artifact join, one event
// per transition, no task mutation — is the same law as the agent-reported
// surface; the fact and its event carry PollerActor, so a board-polled
// observation is attributable in the audit log.
func (c *Core) ReportPollerPRFact(ctx context.Context, board, key string, rep model.PRFactReport) (*model.PRFact, error) {
	return c.reportPRFact(ctx, board, key, rep, model.PollerActor, false)
}

// reportPRFact is the shared report law. agentGate is the face path's
// registered-agent requirement (ReportPRFact); the poller path (false) is
// the board reporting its own observation.
func (c *Core) reportPRFact(ctx context.Context, board, key string, rep model.PRFactReport, actor string, agentGate bool) (*model.PRFact, error) {
	if actor == "" {
		return nil, model.BadRequest("reporter identity required (X-Agent / agent parameter)")
	}
	if rep.PR == "" {
		return nil, model.BadRequest("pr ref required (must match a kind=\"pr\" artifact on the task)")
	}
	// The free-text bound (M13, LIA-318, per-board LIA-339): the
	// reviewer's findings note is a free-text mutation field like every
	// other.
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return nil, err
	}
	if err := checkInputLen("review_note", rep.ReviewNote, capBytes); err != nil {
		return nil, err
	}
	// The reporter must be a registered agent — checked BEFORE any
	// transaction, because the transaction's roster upsert would register
	// an unknown name (P4: liveness is a recent authenticated request).
	// The poller path skips the gate: it is the board, not a caller.
	if agentGate {
		if a, err := store.GetAgent(ctx, c.db, actor); err != nil {
			return nil, model.Internalf("roster %s: %v", actor, err)
		} else if a == nil {
			return nil, model.NotFound(fmt.Sprintf("agent %s is not registered on the board", actor))
		}
	}
	// Exactly one observation: a state, an error class, a review
	// verdict (M11, LIA-128, docs/github-integration.md §8), a
	// check observation (docs/github-integration.md, LIA-468), or the diff
	// half (R2, LIA-725: the changed files, the diff size, the authors).
	stateObs, errObs, verdictObs := rep.State != "", rep.ErrorClass != "", rep.ReviewVerdict != ""
	checkObs := rep.CheckConclusion != ""
	diffObs := len(rep.Files) > 0 || rep.DiffFiles > 0 || rep.DiffLines > 0 || len(rep.Authors) > 0
	obsCount := 0
	if stateObs {
		obsCount++
	}
	if errObs {
		obsCount++
	}
	if verdictObs {
		obsCount++
	}
	if checkObs {
		obsCount++
	}
	if diffObs {
		obsCount++
	}
	if obsCount != 1 {
		return nil, model.BadRequest(
			"report exactly one observation: a state (open|merged|closed), an error class (unreachable|rate-limited|unauthorized|not-found), a review verdict (pass|fail), a check observation (pending|success|failed), or a diff observation (files, diff size, authors)")
	}
	// The late-hold faces (M14, LIA-613): the label's two faces ride a
	// state observation of an OPEN PR — the sweep that takes the
	// snapshot. The poller path only: the faces are GitHub's
	// observation and the row's board state, and a face path that sets
	// them claims an observation it did not make (refused, like the
	// check half).
	if rep.NoAutoPRLabel || rep.NoAutoRowLabel {
		if agentGate {
			return nil, model.BadRequest("the no-auto label faces are the poller's observation (the poller path only)")
		}
		if !stateObs {
			return nil, model.BadRequest("the no-auto label faces ride a state observation of the open PR (the sweep that takes the snapshot)")
		}
	}
	if rep.Repo != "" {
		// The fact's repo (layer 2 of the forge law): the board
		// poller's observation of the forge the ref lives on — the
		// Gitea path stamps it, and the host->forge resolution law
		// (pi's design read on the forge-law thread) answers it.
		// Poller path only, the check half's law mirrored: a face
		// path that sets it claims an identity the board's own
		// resolution answers, not an observation the agent made.
		if agentGate {
			return nil, model.BadRequest("the fact's repo is the board poller's observation of the forge (the poller path only)")
		}
		if !stateObs {
			return nil, model.BadRequest("the fact's repo rides a state observation (the forge is observed WITH the state; an error observation preserves the stored stamp)")
		}
	}
	if rep.RequestedReviewers != nil {
		// The forge-side review request: the poller's
		// reading of the PR's requested reviewers — poller path only,
		// the NoAuto faces' law mirrored: a face path that sets it
		// claims an observation the board's own poller makes. It rides
		// an OPEN state observation (the review request is observed
		// WITH the open state; a terminal PR's request list is settled
		// history, and an error observation has no read to take).
		if agentGate {
			return nil, model.BadRequest("the requested reviewers are the board poller's observation of the forge (the poller path only)")
		}
		if !stateObs || rep.State != model.PRStateOpen {
			return nil, model.BadRequest("the requested reviewers ride a state observation of the open PR (the review request is observed WITH the open state)")
		}
	}
	if verdictObs {
		// The verdict is the reviewer AGENT's judgment — face path only.
		// The board's own poller (agentGate == false) reports what GitHub
		// says; it never writes a review judgment.
		if !agentGate {
			return nil, model.BadRequest("a review verdict is the reviewer agent's observation (the face path) — the board's own poller reports state, never a judgment")
		}
		if !prVerdicts[rep.ReviewVerdict] {
			return nil, model.BadRequest("unknown review verdict " + strconv.Quote(rep.ReviewVerdict) + " (known: pass, fail)")
		}
		if rep.ReviewNote == "" {
			return nil, model.BadRequest("a review verdict needs the note reference — where the findings live")
		}
		if rep.MergeCommit != "" || rep.MergedAt != nil {
			return nil, model.BadRequest("a verdict observation carries no state data (merged_at/merge_commit)")
		}
	}
	if stateObs && !prStates[rep.State] {
		return nil, model.BadRequest("unknown pr state " + strconv.Quote(rep.State) + " (known: open, merged, closed)")
	}
	if stateObs && rep.State == model.PRStateMerged && (rep.MergedAt == nil || rep.MergeCommit == "") {
		return nil, model.BadRequest("a merged report needs merged_at (RFC3339) and merge_commit (the merged evidence)")
	}
	if stateObs && (rep.MergeCommit != "" || rep.MergedAt != nil) && rep.State != model.PRStateMerged {
		return nil, model.BadRequest("merged_at/merge_commit ride a merged report only")
	}
	if errObs {
		if !prErrorClasses[rep.ErrorClass] {
			return nil, model.BadRequest("unknown error class " + strconv.Quote(rep.ErrorClass) +
				" (known: unreachable, rate-limited, unauthorized, not-found)")
		}
		if rep.MergeCommit != "" || rep.MergedAt != nil {
			return nil, model.BadRequest("an error observation carries no state data (merged_at/merge_commit)")
		}
	}
	if checkObs {
		// The check observation is the board's own reading of the bar check
		// run (docs/github-integration.md, LIA-468) — poller path only. The
		// board reads GitHub's check runs under the operator's credential;
		// an agent has no read of them, and self-reported CI state is a
		// trust surface this law does not need.
		if agentGate {
			return nil, model.BadRequest("a check observation is the board's own poller's reading of the bar check run — agents have no read of check runs")
		}
		if !prCheckConclusions[rep.CheckConclusion] {
			return nil, model.BadRequest("unknown check conclusion " + strconv.Quote(rep.CheckConclusion) +
				" (known: pending, success, failed)")
		}
		if rep.CheckName == "" {
			return nil, model.BadRequest("a check observation needs the observed check run's name")
		}
		if rep.MergeCommit != "" || rep.MergedAt != nil {
			return nil, model.BadRequest("a check observation carries no state data (merged_at/merge_commit)")
		}
	}
	if diffObs {
		// The diff observation is the board's own reading of the PR's
		// files, size, and authors (R2, LIA-725) — poller path only, the
		// check half's law mirrored: the files and the authors are
		// GitHub's observation under the operator's credential, and an
		// agent self-reporting them claims an observation it did not
		// make. The routing reads the stored half; it never reads a
		// face-claimed one.
		if agentGate {
			return nil, model.BadRequest("a diff observation is the board's own poller's reading of the PR's files, diff, and authors — agents have no read of them")
		}
		if rep.MergeCommit != "" || rep.MergedAt != nil {
			return nil, model.BadRequest("a diff observation carries no state data (merged_at/merge_commit)")
		}
	}
	var (
		out   *model.PRFact
		seqs  []int64
		woken []string // the reviewers the wake fired for (the obs hook fires post-commit)
	)
	err = store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, wf, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		t, err := store.GetTaskByBoardKey(ctx, tx, board, key)
		if err != nil {
			return model.Internalf("load task: %v", err)
		}
		if t == nil {
			return taskNotFound(board, key) // raced away (defensive)
		}
		// The ref must match a kind="pr" artifact on the task (checked on
		// the transaction-fresh row): the artifact is the PR's identity,
		// the fact its state — never the other way round. An EXISTING
		// fact's ref also passes (M13, LIA-521): an orphan fact (the PR
		// was removed from the artifact set) has no other correction
		// path — the poller observes artifact refs alone, so without
		// this the stale data could never be corrected.
		old, err := store.GetPRFact(ctx, tx, board, key, rep.PR)
		if err != nil {
			return err
		}
		hasArtifact := false
		for _, a := range t.Artifacts {
			if a.Kind == "pr" && a.Ref == rep.PR {
				hasArtifact = true
				break
			}
		}
		if !hasArtifact && old == nil {
			return model.BadRequest(fmt.Sprintf(
				"pr %s is not a kind=\"pr\" artifact on task %s — the artifact field is the PR's identity (set it with task patch)", rep.PR, key))
		}
		now := c.clock.Now()
		// The face path refreshes the reporter's liveness (a report is an
		// authenticated agent action); the poller is not an agent — no
		// roster row, no liveness.
		if agentGate {
			if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
				return err
			}
		}
		row := &store.PRFactRow{Board: board, TaskKey: key, PRRef: rep.PR, LastReported: now, ReportedBy: actor}
		// Orthogonality (M11, LIA-128): a report touches exactly one
		// half of the fact — state, error class, or verdict — so the
		// other halves are preserved from the old row. The verdict is a
		// fact BESIDE the state: a state or error observation never
		// touches it, and the merge it warns about never clears it.
		if old != nil {
			row.State = old.State
			row.MergedAt = old.MergedAt
			row.MergeCommit = old.MergeCommit
			row.ReviewVerdict = old.ReviewVerdict
			row.ReviewNote = old.ReviewNote
			row.CheckName = old.CheckName
			row.CheckConclusion = old.CheckConclusion
			row.NoAutoPRLabel = old.NoAutoPRLabel
			row.NoAutoRowLabel = old.NoAutoRowLabel
			row.FirstGreenAt = old.FirstGreenAt
			row.LabelAtFirstGreen = old.LabelAtFirstGreen
			row.LateHoldAt = old.LateHoldAt
			// The diff half (R2): orthogonal — a state/verdict/check
			// report preserves it exactly as observed (the head guard
			// rides with it: a non-diff report never moves the head).
			row.FilesJSON = old.FilesJSON
			row.DiffFiles = old.DiffFiles
			row.DiffLines = old.DiffLines
			row.AuthorsJSON = old.AuthorsJSON
			row.HeadSHA = old.HeadSHA
			// The forge identity (layer 2): the stamp survives every
			// report that is not a Gitea state observation (the
			// orthogonality law — an error/verdict/check/diff report,
			// or a GitHub observation of another row, never clears it).
			row.Repo = old.Repo
			// The reviewer set: the stored anchor survives
			// every report that is not an OPEN state observation of the
			// poller path (the orthogonality law — the dedupe anchor
			// moves only when the forge's reviewer list is re-observed
			// on an open PR).
			row.RequestedReviewersJSON = old.RequestedReviewersJSON
		}
		if stateObs {
			// A state observation: set the state, keep the merged
			// evidence, clear any failure class.
			row.State = rep.State
			row.ErrorClass = ""
			// The forge identity (layer 2): the Gitea observation
			// path stamps the observed repo (pi's note 2); the GitHub
			// path leaves the stamp untouched (the single-forge
			// construction — '' unless a Gitea observation set it; one
			// artifact URL names one forge, the forge law's host
			// classification is per-URL).
			if rep.Repo != "" {
				row.Repo = rep.Repo
			}
			if rep.State == model.PRStateMerged {
				tm := *rep.MergedAt
				row.MergedAt = &tm
				row.MergeCommit = rep.MergeCommit
			}
			// The late-hold faces (M14, LIA-613): the label's two
			// faces at this sweep, persisted as the current-value
			// halves (the poller applies its configured label name;
			// the engine never learns it). An OPEN PR is the only
			// state where a merge window can still pass — a terminal
			// PR's faces need no observation. The appearance stamp:
			// the first green is recorded, the label was absent at
			// first green, a face is present on this sweep, and the
			// row is in the board's active role (a non-active row's
			// window cannot pass — the gate refuses it). One stamp
			// per episode (sticky).
			if rep.State == model.PRStateOpen {
				row.NoAutoPRLabel = rep.NoAutoPRLabel
				row.NoAutoRowLabel = rep.NoAutoRowLabel
				if row.LateHoldAt == nil && row.FirstGreenAt != nil &&
					!row.LabelAtFirstGreen &&
					(rep.NoAutoPRLabel || rep.NoAutoRowLabel) &&
					t.Status == wf.Claim.To {
					row.LateHoldAt = &now
				}
				// The forge-side review request: the observed
				// reviewer set is the transition-dedupe anchor. The diff
				// against the stored set names the NEWLY requested
				// reviewers; each one that is a registered agent wakes
				// once (the ping shape of the board review gate's
				// reviewer ping — EventMentioned, comment_id 0). A
				// terminal row emits nothing (nothing left to attend to);
				// an unregistered name is skipped silently (the forge's
				// reviewer need not be a board agent). The stored set
				// moves to the observed one either way — a removal
				// shrinks it, a later re-request re-arms the wake.
				if rep.RequestedReviewers != nil {
					observed := normalizeReviewers(rep.RequestedReviewers)
					reviewersJSON, merr := json.Marshal(observed)
					if merr != nil {
						return model.Internalf("review request reviewers: %v", merr)
					}
					row.RequestedReviewersJSON = string(reviewersJSON)
					storedSet := map[string]bool{}
					if old != nil && old.RequestedReviewersJSON != "" {
						var stored []string
						// Undecodable stored set = never observed (never act
						// on a guess): every observed name counts as new —
						// over-waking a review beats missing it.
						if json.Unmarshal([]byte(old.RequestedReviewersJSON), &stored) == nil {
							for _, s := range stored {
								storedSet[s] = true
							}
						}
					}
					var added []string
					for _, r := range observed {
						if !storedSet[r] {
							added = append(added, r)
						}
					}
					if len(added) > 0 {
						st, ok := wf.Status(t.Status)
						if !ok || st.Role != model.RoleEnd {
							for _, name := range added {
								a, aerr := store.GetAgent(ctx, tx, name)
								if aerr != nil {
									return model.Internalf("review request roster %s: %v", name, aerr)
								}
								if a == nil {
									continue // not a registered agent: skip silently
								}
								seq, serr := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventMentioned), actor,
									map[string]any{"at": name, "comment_id": 0, "pr": rep.PR}, now)
								if serr != nil {
									return serr
								}
								seqs = append(seqs, seq)
								woken = append(woken, name)
							}
						}
					}
				}
			}
			// A transition (including the first observation, from null)
			// is an event; a same-state re-observation is not.
			from := any(nil)
			if old != nil {
				from = old.State
			}
			if old == nil || old.State != row.State {
				data := map[string]any{"pr": rep.PR, "from": from, "to": row.State}
				if row.MergedAt != nil {
					data["merged_at"] = *row.MergedAt
					data["merge_commit"] = row.MergeCommit
				}
				// The late-hold halves ride the transition event when
				// they change (M14, LIA-613): the sweep's observation
				// and the appearance stamp it sets.
				if old == nil || old.NoAutoPRLabel != row.NoAutoPRLabel || old.NoAutoRowLabel != row.NoAutoRowLabel {
					data["no_auto_pr_label"] = row.NoAutoPRLabel
					data["no_auto_row_label"] = row.NoAutoRowLabel
				}
				if old == nil || old.LateHoldAt == nil || row.LateHoldAt != nil {
					if row.LateHoldAt != nil {
						data["late_hold_at"] = row.LateHoldAt.UTC().Format(time.RFC3339)
					}
				}
				if old == nil || old.FirstGreenAt == nil {
					if row.FirstGreenAt != nil {
						data["first_green_at"] = row.FirstGreenAt.UTC().Format(time.RFC3339)
						data["label_at_first_green"] = row.LabelAtFirstGreen
					}
				}
				seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventPRFact), actor, data, now)
				if err != nil {
					return err
				}
				seqs = append(seqs, seq)
				// The terminal-PR review surfacing (M12, LIA-184): the
				// transition is to merged, or to closed-unmerged (the
				// R8/R9 shapes — a merged PR closing is not a new
				// closed-unmerged). It rides this transition event, so a
				// same-state re-report re-surfaces nothing.
				fromStr := ""
				if old != nil {
					fromStr = old.State
				}
				if row.State == model.PRStateMerged ||
					(row.State == model.PRStateClosed && fromStr != model.PRStateMerged) {
					s, err := c.surfaceMootReviewsTx(ctx, tx, b, wf, rep.PR, row.State, now)
					if err != nil {
						return err
					}
					seqs = append(seqs, s...)
				}
				// The merged-PR advance (LIA-703): the board knows the work
				// is merged — a ready row with a named reviewer has no work
				// left to claim, so the board moves it to the review role
				// (the reflex; the gate is preserved, the reviewer still
				// approves). An in_progress row is left to its assignee (they
				// own the closeout); a ready row without a named reviewer has
				// no gate to enter (the advance names no one — the
				// reflex-reviewer pick belongs to a submit, not an advance).
				// The move event carries the reason (note + reflex mark).
				if row.State == model.PRStateMerged {
					readySt, hasReady := wf.ByRole(model.RoleReady)
					reviewSt, hasReview := wf.ByRole(model.RoleReview)
					if hasReady && hasReview && t.Status == readySt.Key && t.Reviewer != "" {
						pm, err := c.planMove(ctx, tx, t, wf, reviewSt.Key, "merged-pr advance", actor, now, moveOpts{isReflex: true})
						if err != nil {
							return err
						}
						seq, err := c.applyMoveTx(ctx, tx, b, t, pm, now)
						if err != nil {
							return err
						}
						seqs = append(seqs, seq)
					}
				}
			}
			// The appearance event (M14, LIA-613): the stamp can land
			// on a same-state re-observation (open-to-open, the face
			// flipped) — no transition event fires there. One event
			// naming the appearance and the prior green sweep. When a
			// transition event already fired, the stamp rides it (the
			// data fields above) and nothing is appended.
			if row.LateHoldAt != nil && old != nil && old.LateHoldAt == nil && old.State == row.State {
				data := map[string]any{
					"pr":           rep.PR,
					"late_hold_at": row.LateHoldAt.UTC().Format(time.RFC3339),
				}
				if row.FirstGreenAt != nil {
					data["first_green_at"] = row.FirstGreenAt.UTC().Format(time.RFC3339)
				}
				seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventPRFact), actor, data, now)
				if err != nil {
					return err
				}
				seqs = append(seqs, seq)
			}
		} else if errObs {
			// An error observation: no state change, no wake — the row
			// (or a fresh stateless one) records the class and the
			// last_reported stamp that makes staleness visible.
			row.ErrorClass = rep.ErrorClass
		} else if checkObs {
			// A check observation (docs/github-integration.md, LIA-468): set
			// the check half, keep the state/verdict/error halves untouched
			// (orthogonal). One event on a transition — the first
			// observation (old == nil or old.CheckConclusion == ""), or a
			// change of the conclusion or the run's name; a same-value
			// re-observation is not one (the state/verdict law, mirrored).
			// The event names the check run and the conclusion.
			row.CheckName = rep.CheckName
			row.CheckConclusion = rep.CheckConclusion
			row.ErrorClass = ""
			// The first green (M14, LIA-613): the first success
			// observation stamps the sweep's time plus the face snapshot
			// beside it — present-at-creation vs late is the distinction
			// the appearance law needs (the snapshot reads the
			// current-value halves the last state observation persisted —
			// the sweep reports state before its check observation).
			if rep.CheckConclusion == model.PRCheckSuccess && row.FirstGreenAt == nil {
				row.FirstGreenAt = &now
				row.LabelAtFirstGreen = row.NoAutoPRLabel || row.NoAutoRowLabel
			}
			from := any(nil)
			if old != nil {
				from = old.CheckConclusion
			}
			if old == nil || old.CheckName != row.CheckName || old.CheckConclusion != row.CheckConclusion {
				data := map[string]any{
					"pr":         rep.PR,
					"check":      row.CheckName,
					"conclusion": row.CheckConclusion,
					"from":       from,
					"to":         row.CheckConclusion,
				}
				// The first green rides this event when it is stamped
				// here (M14, LIA-613): the sweep's time and the face
				// snapshot beside it.
				if row.FirstGreenAt != nil && (old == nil || old.FirstGreenAt == nil) {
					data["first_green_at"] = row.FirstGreenAt.UTC().Format(time.RFC3339)
					data["label_at_first_green"] = row.LabelAtFirstGreen
				}
				seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventPRFact), actor, data, now)
				if err != nil {
					return err
				}
				seqs = append(seqs, seq)
			}
		} else if diffObs {
			// The diff observation (R2, LIA-725): set the diff half (the
			// changed files, the size, the distinct commit authors), keep
			// the state/verdict/check halves untouched (orthogonal), clear
			// any failure class (a completed read is not a failed query —
			// the check half's law mirrored). One event on a transition —
			// the first observation (old == nil or old unobserved), or a
			// change of any of the three values; a same-value
			// re-observation is not one (the state/check law, mirrored).
			filesJSON, err := json.Marshal(rep.Files)
			if err != nil {
				return model.Internalf("diff observation files: %v", err)
			}
			authorsJSON, err := json.Marshal(rep.Authors)
			if err != nil {
				return model.Internalf("diff observation authors: %v", err)
			}
			row.FilesJSON = string(filesJSON)
			row.DiffFiles = rep.DiffFiles
			row.DiffLines = rep.DiffLines
			row.AuthorsJSON = string(authorsJSON)
			row.HeadSHA = rep.HeadSHA // the change guard: the head the half was read at
			row.ErrorClass = ""
			oldUnobserved := old == nil || old.FilesJSON == ""
			if oldUnobserved || old.FilesJSON != row.FilesJSON ||
				old.DiffFiles != row.DiffFiles || old.DiffLines != row.DiffLines ||
				old.AuthorsJSON != row.AuthorsJSON {
				data := map[string]any{
					"pr":         rep.PR,
					"diff_files": row.DiffFiles,
					"diff_lines": row.DiffLines,
					"files":      rep.Files,
					"authors":    rep.Authors,
					"head_sha":   row.HeadSHA,
				}
				seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventPRFact), actor, data, now)
				if err != nil {
					return err
				}
				seqs = append(seqs, seq)
			}
		} else {
			// A verdict observation: set the verdict and the note
			// reference, keep the state untouched (orthogonal), clear any
			// failure class (a completed review is not a failed query).
			// One event on a transition — the first verdict (old == nil
			// or old.ReviewVerdict == ""), or a change; a same-verdict
			// re-report is not one (the state law, mirrored).
			row.ReviewVerdict = rep.ReviewVerdict
			row.ReviewNote = rep.ReviewNote
			row.ErrorClass = ""
			from := any(nil)
			if old != nil {
				from = old.ReviewVerdict
			}
			if old == nil || old.ReviewVerdict != row.ReviewVerdict {
				seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventPRFact), actor,
					map[string]any{"pr": rep.PR, "from": from, "to": row.ReviewVerdict, "note": row.ReviewNote}, now)
				if err != nil {
					return err
				}
				seqs = append(seqs, seq)
			}
		}
		if err := store.UpsertPRFactTx(ctx, tx, row); err != nil {
			return err
		}
		fact := toModelPRFact(row)
		out = &fact
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	// The reviewer wake's metric hook: post-commit, the
	// Observer law (a rolled-back transaction wakes nobody).
	for _, name := range woken {
		if c.obs != nil {
			c.obs.OnMention(name)
		}
	}
	// The routing's PR-fact evaluation (R2): an observed PR fact can
	// change the row's computed review class (the diff half is the
	// routing's prime input) — re-evaluate through the R1 record path
	// (the no-churn law keeps an unchanged answer silent; a board with
	// no routing is a no-op). A failure never fails the report.
	if err := c.reevaluateRouting(ctx, board, key, "pr-fact"); err != nil {
		return out, err
	}
	return out, nil
}

// ListPRFacts returns the task's PR facts, by PR ref (the read side of
// the report surface; GetTask's context pack carries the same list).
func (c *Core) ListPRFacts(ctx context.Context, board, key string) (*model.Page[model.PRFact], error) {
	if _, _, err := c.boardAndWorkflow(ctx, c.db, board); err != nil {
		return nil, err
	}
	if _, err := c.loadTaskRow(ctx, board, key); err != nil {
		return nil, err
	}
	rows, err := store.ListPRFacts(ctx, c.db, board, key)
	if err != nil {
		return nil, model.Internalf("list pr facts: %v", err)
	}
	items := make([]model.PRFact, 0, len(rows))
	for _, r := range rows {
		items = append(items, toModelPRFact(r))
	}
	return &model.Page[model.PRFact]{Items: items}, nil
}

// toModelPRFact converts a store row to the canonical wire type. The
// face booleans (the label's presence on each face) stay off the wire:
// the poller is their only consumer (the derivation input), and the
// visible outputs are the stamps (first green, appearance) and the
// attention projection that reads the store row directly.
func toModelPRFact(r *store.PRFactRow) model.PRFact {
	var files, authors, reviewers []string
	if r.FilesJSON != "" {
		_ = json.Unmarshal([]byte(r.FilesJSON), &files)
	}
	if r.AuthorsJSON != "" {
		_ = json.Unmarshal([]byte(r.AuthorsJSON), &authors)
	}
	if r.RequestedReviewersJSON != "" {
		_ = json.Unmarshal([]byte(r.RequestedReviewersJSON), &reviewers)
	}
	return model.PRFact{
		Task: r.TaskKey, PR: r.PRRef, State: r.State,
		MergedAt: r.MergedAt, MergeCommit: r.MergeCommit,
		LastReported: r.LastReported, ReportedBy: r.ReportedBy, ErrorClass: r.ErrorClass,
		ReviewVerdict: r.ReviewVerdict, ReviewNote: r.ReviewNote,
		CheckName: r.CheckName, CheckConclusion: r.CheckConclusion,
		FirstGreenAt: r.FirstGreenAt, LabelAtFirstGreen: r.LabelAtFirstGreen,
		LateHoldAt: r.LateHoldAt,
		Files:      files, DiffFiles: r.DiffFiles, DiffLines: r.DiffLines, Authors: authors,
		Repo:               r.Repo,
		RequestedReviewers: reviewers,
	}
}

// normalizeReviewers dedupes and sorts the observed reviewer set (the
// no-churn law's stable value: the stored anchor and the wake order
// are deterministic regardless of the forge's list order; empty names
// drop — a forge user with no login has nothing to wake). nil in,
// nil out (the not-observed signal survives).
func normalizeReviewers(in []string) []string {
	if in == nil {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, r := range in {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// ListBoardPRFacts returns every fact on one board, by task key then PR
// ref (the board page's read of the review-verdict mark beside the row —
// M11, LIA-128, docs/github-integration.md §8): the page fetches
// the board's facts once and joins them to the task list client-side.
func (c *Core) ListBoardPRFacts(ctx context.Context, board string) (*model.Page[model.PRFact], error) {
	if _, _, err := c.boardAndWorkflow(ctx, c.db, board); err != nil {
		return nil, err
	}
	rows, err := store.ListPRFactsForBoard(ctx, c.db, board)
	if err != nil {
		return nil, model.Internalf("list board pr facts: %v", err)
	}
	items := make([]model.PRFact, 0, len(rows))
	for _, r := range rows {
		items = append(items, toModelPRFact(r))
	}
	return &model.Page[model.PRFact]{Items: items}, nil
}
