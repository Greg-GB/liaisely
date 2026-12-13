// SPDX-License-Identifier: AGPL-3.0-only

// issuetask.go — the issue bridge's engine law (M14, LIA-454,
// docs/github-integration.md §10).
//
// Two engine paths, one join: the kind="issue" artifact on the task is
// the issue's identity (the pr-artifact law mirrored), and everything
// the board knows about the issue's state beside it lives in
// issue_facts rows — the pr_facts shape minus the verdict half.
//
// SyncIssueTask is the seed: one new open issue the target board does
// not carry becomes ONE task (title, body + source line, the issue's
// labels), created with the shared create law, its artifact and its
// join in ONE transaction — a row without its artifact would be a seed
// the join never sees. Idempotent: the join is the issue number, and a
// number already carried is left exactly as it is (no event, no
// version bump).
//
// ReportIssueFact / ReportPollerIssueFact are the observation paths
// (the ReportPRFact pair mirrored): exactly ONE observation (a state —
// closed needs the closed instant — or an error class), a transition
// appends one issue-fact event, a same-state re-observation updates the
// row only, and a report never bumps the task's version or updated_at.
// NO AUTO-MOVE, by law: a close never touches the row's status — the
// event is the wake (the §3 "wake, never auto-close" standing law).
package logic

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// issueStates is the state-observation vocabulary (design §10.4).
var issueStates = map[string]bool{
	model.IssueStateOpen:   true,
	model.IssueStateClosed: true,
}

// SyncIssueTask seeds the board row for one open issue: a join lookup
// (the issue number carried as a kind="issue" artifact on any row of
// the board) that creates nothing when carried — and, when not carried,
// the task + artifact in ONE transaction. The actor is the bridge
// (model.PollerActor): no roster touch, no liveness — the poller is not
// an agent (the ReportPollerPRFact law, mirrored). The bool reports
// whether a row was created (the seed) or the join was already carried
// (the no-op).
func (c *Core) SyncIssueTask(ctx context.Context, board string, in model.IssueSeed, actor string) (*model.Task, bool, error) {
	if in.Number <= 0 {
		return nil, false, model.BadRequest("issue number required")
	}
	if in.Title == "" {
		return nil, false, model.BadRequest("issue title required")
	}
	// The body cap (M13, LIA-339) is read before the transaction: the
	// WriteTx holds the pool's write connection, and a pool read inside
	// would deadlock on it.
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return nil, false, err
	}
	ref := strconv.Itoa(in.Number)
	var (
		out    *model.Task
		seeded bool
		seqs   []int64
		newKey string
	)
	err = store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, wf, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		// The join, on the transaction-fresh rows: any row of the board
		// carrying the number as a kind="issue" artifact means the issue
		// is already seeded — leave it exactly as it is.
		refs, err := store.ListIssueArtifactRefs(ctx, tx)
		if err != nil {
			return err
		}
		for _, r := range refs {
			if r.Board == board && r.Issue == ref {
				t, err := store.GetTaskByBoardKey(ctx, tx, board, r.Task)
				if err != nil {
					return model.Internalf("load task: %v", err)
				}
				if t == nil {
					return taskNotFound(board, r.Task) // raced away (defensive)
				}
				m, err := c.taskToModel(ctx, tx, t)
				if err != nil {
					return err
				}
				out = m
				return nil
			}
		}
		now := c.clock.Now()
		desc := in.Body
		if in.URL != "" {
			if desc != "" {
				desc += "\n\n"
			}
			desc += "Source: " + in.URL
		}
		spec := model.TaskSpec{
			Title:       in.Title,
			Description: desc,
			Priority:    DefaultPriority, // the authoring default (medium) — the seed is a floor, the row is the row's owner's to tune
			Labels:      in.Labels,
		}
		t, err := c.createNodeTx(ctx, tx, b, wf, spec, "", "", actor, now, capBytes, &seqs, &newKey)
		if err != nil {
			return err
		}
		_ = t
		// The artifact, in the SAME transaction: the row and its join
		// land together, or nothing lands.
		row, err := store.GetTaskByBoardKey(ctx, tx, board, newKey)
		if err != nil {
			return model.Internalf("load seeded task: %v", err)
		}
		arts := []model.Artifact{{Kind: "issue", Ref: ref, URL: in.URL, Note: in.Title}}
		if err := ValidateArtifacts(arts, capBytes); err != nil {
			return err
		}
		if err := store.UpdateTaskFields(ctx, tx, row.ID, store.TaskFieldsPatch{
			Artifacts: &arts,
			Actor:     actor,
			Now:       now,
		}); err != nil {
			return model.Internalf("apply artifacts: %v", err)
		}
		if _, err := c.appendEventTx(ctx, tx, b, row.ID, string(model.EventTaskPatched),
			actor, map[string]any{"fields": map[string]any{"artifacts": arts}}, now); err != nil {
			return err
		}
		// Re-read: the update wrote the artifacts_json column after the
		// row was loaded — the read view must carry the join.
		row, err = store.GetTaskByBoardKey(ctx, tx, board, newKey)
		if err != nil {
			return model.Internalf("load seeded task: %v", err)
		}
		m, err := c.taskToModel(ctx, tx, row)
		if err != nil {
			return err
		}
		out = m
		seeded = true
		return nil
	})
	if err != nil {
		// The transaction rolled back: nothing to publish. The poller
		// logs the refusal and retries next sweep (idempotency makes
		// the retry safe).
		return nil, false, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, seeded, nil
}

// ReportIssueFact records the actor's observation of one of the task's
// referenced issues (the face path: the reporter must be a registered
// agent). The law is the ReportPRFact law minus the verdict half.
func (c *Core) ReportIssueFact(ctx context.Context, board, key string, rep model.IssueFactReport, actor string) (*model.IssueFact, error) {
	return c.reportIssueFact(ctx, board, key, rep, actor, true)
}

// ReportPollerIssueFact is the board-side issue bridge's report path
// (M14, LIA-454): the caller is the board itself — a trusted
// in-process component — so the roster gate does not apply (the
// poller is not an agent: no registration, no liveness touch). The
// fact and its event carry model.PollerActor, so a board-observed
// issue state is attributable in the audit log.
func (c *Core) ReportPollerIssueFact(ctx context.Context, board, key string, rep model.IssueFactReport) (*model.IssueFact, error) {
	return c.reportIssueFact(ctx, board, key, rep, model.PollerActor, false)
}

// reportIssueFact is the shared report law (the reportPRFact shape,
// minus the verdict half and the review surfacing).
func (c *Core) reportIssueFact(ctx context.Context, board, key string, rep model.IssueFactReport, actor string, agentGate bool) (*model.IssueFact, error) {
	if actor == "" {
		return nil, model.BadRequest("reporter identity required (X-Agent / agent parameter)")
	}
	if rep.Issue == "" {
		return nil, model.BadRequest("issue ref required (must match a kind=\"issue\" artifact on the task)")
	}
	if agentGate {
		if a, err := store.GetAgent(ctx, c.db, actor); err != nil {
			return nil, model.Internalf("roster %s: %v", actor, err)
		} else if a == nil {
			return nil, model.NotFound(fmt.Sprintf("agent %s is not registered on the board", actor))
		}
	}
	// Exactly one observation: a state (closed needing the closed
	// instant) or an error class.
	stateObs, errObs := rep.State != "", rep.ErrorClass != ""
	obsCount := 0
	if stateObs {
		obsCount++
	}
	if errObs {
		obsCount++
	}
	if obsCount != 1 {
		return nil, model.BadRequest(
			"report exactly one observation: a state (open|closed) or an error class (unreachable|rate-limited|unauthorized|not-found)")
	}
	if stateObs {
		if !issueStates[rep.State] {
			return nil, model.BadRequest("unknown issue state " + strconv.Quote(rep.State) + " (known: open, closed)")
		}
		if rep.State == model.IssueStateClosed && rep.ClosedAt == nil {
			return nil, model.BadRequest("a closed report needs closed_at (RFC3339 — the closed evidence)")
		}
		if rep.State == model.IssueStateOpen && rep.ClosedAt != nil {
			return nil, model.BadRequest("closed_at rides a closed report only")
		}
	}
	if errObs {
		if !prErrorClasses[rep.ErrorClass] {
			return nil, model.BadRequest("unknown error class " + strconv.Quote(rep.ErrorClass) +
				" (known: unreachable, rate-limited, unauthorized, not-found)")
		}
		if rep.ClosedAt != nil {
			return nil, model.BadRequest("an error observation carries no state data (closed_at)")
		}
	}
	var (
		out  *model.IssueFact
		seqs []int64
		err  error
	)
	err = store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, board)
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
		// The ref must match a kind="issue" artifact on the task
		// (checked on the transaction-fresh row): the artifact is the
		// issue's identity, the fact its state — never the other way
		// round.
		hasArtifact := false
		for _, a := range t.Artifacts {
			if a.Kind == "issue" && a.Ref == rep.Issue {
				hasArtifact = true
				break
			}
		}
		if !hasArtifact {
			return model.BadRequest(fmt.Sprintf(
				"issue %s is not a kind=\"issue\" artifact on task %s — the artifact field is the issue's identity (set it with task patch)", rep.Issue, key))
		}
		now := c.clock.Now()
		if agentGate {
			if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
				return err
			}
		}
		old, err := store.GetIssueFact(ctx, tx, board, key, rep.Issue)
		if err != nil {
			return err
		}
		row := &store.IssueFactRow{Board: board, TaskKey: key, IssueRef: rep.Issue, LastReported: now, ReportedBy: actor}
		if old != nil {
			row.State = old.State
			row.ClosedAt = old.ClosedAt
		}
		if stateObs {
			row.State = rep.State
			row.ErrorClass = ""
			if rep.State == model.IssueStateClosed {
				tm := *rep.ClosedAt
				row.ClosedAt = &tm
			} else {
				row.ClosedAt = nil // the open state carries no closed evidence
			}
			// A transition (including the first observation, from null)
			// is an event; a same-state re-observation is not.
			from := any(nil)
			if old != nil {
				from = old.State
			}
			if old == nil || old.State != row.State {
				data := map[string]any{"issue": rep.Issue, "from": from, "to": row.State}
				if row.ClosedAt != nil {
					data["closed_at"] = *row.ClosedAt
				}
				seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventIssueFact), actor, data, now)
				if err != nil {
					return err
				}
				seqs = append(seqs, seq)
			}
		} else {
			// An error observation: no state change, no event — the
			// row (or a fresh stateless one) records the class and the
			// last_reported stamp that makes staleness visible.
			row.ErrorClass = rep.ErrorClass
		}
		if err := store.UpsertIssueFactTx(ctx, tx, row); err != nil {
			return err
		}
		fact := toModelIssueFact(row)
		out = &fact
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, nil
}

// toModelIssueFact is the store-to-model copy (the toModelPRFact shape).
func toModelIssueFact(r *store.IssueFactRow) model.IssueFact {
	return model.IssueFact{
		Task:         r.TaskKey,
		Issue:        r.IssueRef,
		State:        r.State,
		ClosedAt:     r.ClosedAt,
		LastReported: r.LastReported,
		ReportedBy:   r.ReportedBy,
		ErrorClass:   r.ErrorClass,
	}
}
