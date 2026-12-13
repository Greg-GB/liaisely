// SPDX-License-Identifier: AGPL-3.0-only

// prartifact.go — the board-side PR-artifact auto-link (LIA-235,
// docs/github-integration.md §2).
//
// The kind="pr" artifact is the row's PR identity: the auto-merge policy
// reads it (ListPRArtifactRefs), and a task without it has no PR observed
// — no PR fact, no auto-merge, no merged wake. The citation convention
// already exists (every Liaisely PR body cites its task's LIA key), but
// the artifact is still a manual patch step that agents forget. This is
// the engine's share of the fix: the board's own poller matches the
// citation against the rows and sets the missing artifact.
//
// The law (the caller is the board itself — the poller is a trusted
// in-process component, not an agent; the same premise as
// ReportPollerPRFact):
//
//   - the ref must be a positive integer (the artifact validation law,
//     prRefRe) — a malformed ref is refused before any write
//   - the task must exist (NOT_FOUND: a citation of a key no row carries
//     links nothing)
//   - CREATE ONLY: a row that already carries a kind="pr" artifact —
//     the same ref or another — is left exactly as it is. A manually set
//     artifact is never replaced by an observed one; the artifact the
//     assignee set is the identity, and the poller fills the gap, it
//     does not correct it
//   - idempotent: the common sweep case (the artifact already stands)
//     writes nothing — no event, no version bump, no updated_at touch
//   - a successful create writes ONE task-patched event (actor
//     board-poller, the fields.artifacts payload the patch surface
//     writes) and bumps the version like any other task mutation: the
//     artifact is a task field, and the audit log must reconstruct it
//     like the human-set copy

package logic

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// UpsertPRArtifact links one open PR to a row from the poller's
// observation of the PR body's LIA key citation (LIA-235). It returns
// the task after the link (unchanged when the row already carries a
// kind="pr" artifact). The caller is the board's poller — there is no
// face surface to this path, by design: the artifact it writes is the
// one the assignee would have patched, and the event marks who actually
// wrote it.
func (c *Core) UpsertPRArtifact(ctx context.Context, board, key, prRef string) (*model.Task, error) {
	if !prRefRe.MatchString(prRef) {
		return nil, model.BadRequest(fmt.Sprintf(
			"pr ref must be a positive integer (e.g. \"29\"), got %q", prRef))
	}
	// The body cap (M13, LIA-339) is read before the transaction: the
	// WriteTx holds the pool's write connection, and a pool read inside
	// would deadlock on it.
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return nil, err
	}
	var (
		out  *model.Task
		seqs []int64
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
			return taskNotFound(board, key)
		}
		// CREATE ONLY, checked on the transaction-fresh row: any
		// kind="pr" artifact — the same ref or a different one — means
		// the row already carries its PR identity. Leave it exactly as
		// it is (no event, no version bump: a no-op writes nothing).
		for _, a := range t.Artifacts {
			if a.Kind == "pr" {
				m, err := c.taskToModel(ctx, tx, t)
				if err != nil {
					return err
				}
				out = m
				return nil
			}
		}
		now := c.clock.Now()
		newArt := make([]model.Artifact, 0, len(t.Artifacts)+1)
		newArt = append(newArt, t.Artifacts...)
		newArt = append(newArt, model.Artifact{Kind: "pr", Ref: prRef})
		if err := ValidateArtifacts(newArt, capBytes); err != nil {
			return err
		}
		if err := store.UpdateTaskFields(ctx, tx, t.ID, store.TaskFieldsPatch{
			Artifacts: &newArt,
			Actor:     model.PollerActor,
			Now:       now,
		}); err != nil {
			return model.Internalf("apply artifacts: %v", err)
		}
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventTaskPatched),
			model.PollerActor,
			map[string]any{"fields": map[string]any{"artifacts": newArt}}, now)
		if err != nil {
			return err
		}
		seqs = append(seqs, seq)
		fresh, err := store.GetTaskByBoardKey(ctx, tx, board, key)
		if err != nil || fresh == nil {
			return model.Internalf("reload task after link: %v", err)
		}
		m, err := c.taskToModel(ctx, tx, fresh)
		if err != nil {
			return err
		}
		out = m
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, nil
}
