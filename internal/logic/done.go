// SPDX-License-Identifier: AGPL-3.0-only

// done.go — the work loop's finishing move.
//
// done = move the task to the workflow's PRIMARY END status (the end-role
// status that requires an evidence note, else the first end role — see
// model.Workflow.PrimaryEnd). The note is the evidence (plan P2: agents
// cannot bypass or fake the evidence gate); the review gate still applies
// on top, so a reviewer-set task on a gated board must go through
// review → approve first, exactly like any other move.
package logic

import (
	"context"

	"github.com/Greg-GB/liaisely/internal/model"
)

// Done moves a task to its board's primary end status with an evidence
// note. ifVersion, when non-nil, enforces optimistic concurrency.
func (c *Core) Done(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	b, err := c.GetBoard(ctx, board)
	if err != nil {
		return nil, err
	}
	endSt, err := b.Workflow.PrimaryEnd()
	if err != nil {
		return nil, model.New(model.CodeWorkflowInvalid, err.Error())
	}
	return c.MoveTask(ctx, board, key, endSt.Key, note, ifVersion, actor)
}
