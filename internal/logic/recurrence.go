// SPDX-License-Identifier: AGPL-3.0-only

// recurrence.go — engine-native recurring tasks (LIA-452,
// docs/engine-features.md). One declaration, one driver, one event
// kind: the declaration rides the task row (creation-time only), the
// driver is the serve tick (the reaper's sibling), and every spawn is
// the named reflex event task-recurred.
package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// ValidateRecurrence is the write-time law (docs/engine-features.md,
// "the declaration"): a positive period plus EXACTLY ONE of until or
// count. Neither is a named refusal (an unbounded recurrence is a
// foot-gun, not a feature), and both is a named refusal.
func ValidateRecurrence(r *model.Recurrence) error {
	if r == nil {
		return nil
	}
	p, err := time.ParseDuration(r.Period)
	if err != nil || p <= 0 {
		return model.BadRequest("recurrence: period must be a positive duration (e.g. 24h)")
	}
	hasUntil := r.Until != ""
	hasCount := r.Count > 0
	if !hasUntil && !hasCount {
		return model.BadRequest("recurrence: exactly one of until or count is required (an unbounded recurrence is refused)")
	}
	if hasUntil && hasCount {
		return model.BadRequest("recurrence: exactly one of until or count (both is refused)")
	}
	if hasUntil {
		if _, err := time.Parse(time.RFC3339, r.Until); err != nil {
			return model.BadRequest("recurrence: until must be an RFC3339 instant")
		}
	}
	return nil
}

// RecurrenceNextDue is the timing law, pure given (declaration, arm
// instant, runs spawned): run N is due at arm + N*period, anchored to
// the arm instant (a late tick never drifts the schedule). spent means
// no further run spawns (the count law: the last run is spawned; the
// until law: the next due instant would be >= until). An invalid
// declaration reads as spent (the write-time validation is the
// invariant; the engine is defensive, not trusting).
func RecurrenceNextDue(r *model.Recurrence, arm time.Time, runs int) (*time.Time, bool) {
	if r == nil {
		return nil, true
	}
	p, err := time.ParseDuration(r.Period)
	if err != nil || p <= 0 {
		return nil, true
	}
	nextRun := runs + 1
	if r.Count > 0 && nextRun > r.Count {
		return nil, true
	}
	next := arm.Add(time.Duration(nextRun) * p)
	if r.Until != "" {
		until, err := time.Parse(time.RFC3339, r.Until)
		if err != nil {
			return nil, true
		}
		if !next.Before(until) {
			return nil, true
		}
	}
	return &next, false
}

// nextDueAfterSpawn computes the schedule state after spawning run
// runs+1: the next due instant is arm + (runs+2)*period, spent when
// the count or until law ends it, and then CATCH-UP ADJUSTED: if
// several periods were missed (the server was down), the state jumps
// to the first due instant strictly after now — the missed middle
// runs are skipped, not replayed. The jump re-checks the count and
// until laws at each candidate (a jump that crosses a boundary
// spends, never loops). nil = spent (the read renders
// recurrence_next_due null).
func nextDueAfterSpawn(r *model.Recurrence, arm time.Time, runs int, now time.Time) *time.Time {
	p, err := time.ParseDuration(r.Period)
	if err != nil || p <= 0 {
		return nil
	}
	var until time.Time
	hasUntil := false
	if r.Until != "" {
		until, err = time.Parse(time.RFC3339, r.Until)
		if err != nil {
			return nil
		}
		hasUntil = true
	}
	for k := runs + 2; ; k++ {
		if r.Count > 0 && k > r.Count {
			return nil
		}
		next := arm.Add(time.Duration(k) * p)
		if hasUntil && !next.Before(until) {
			return nil
		}
		if next.After(now) {
			return &next
		}
	}
}

// SpawnDueRecurrences is the sweep the serve tick runs (the reaper's
// sibling): per board that opted in, per armed declaration whose
// stored next_due has arrived, the engine spawns ONE child (the run's
// row: a normal task — the parent's title/description/priority, the
// board's start status, parent = the declaring row), writes the
// task-recurred reflex event, and advances the schedule state in the
// same transaction (one or nothing; idempotent — a re-run at the same
// clock instant spawns nothing new). The clock is the engine's (the
// injected clock in the tests, SetClock); the engine owns the whole
// law. Returns the number of spawns and the first error (the ticker
// logs it; the remaining boards are still scanned).
func (c *Core) SpawnDueRecurrences(ctx context.Context) (int, error) {
	now := c.clock.Now()
	boards, err := store.ListBoards(ctx, c.db)
	if err != nil {
		return 0, model.Internalf("recurrence sweep: list boards: %v", err)
	}
	spawned := 0
	var seqs []int64
	var firstErr error
	for _, b := range boards {
		if !b.Recurrence {
			continue // not opted in: today, byte-for-byte
		}
		var wf model.Workflow
		if err := json.Unmarshal([]byte(b.WorkflowJSON), &wf); err != nil {
			if firstErr == nil {
				firstErr = model.Internalf("recurrence sweep: board %s workflow: %v", b.Key, err)
			}
			continue
		}
		tasks, err := store.ListRecurrenceTasks(ctx, c.db, b.Key)
		if err != nil {
			if firstErr == nil {
				firstErr = model.Internalf("recurrence sweep: board %s: %v", b.Key, err)
			}
			continue
		}
		for _, t := range tasks {
			if t.RecurrenceNextDue == nil {
				continue // spent or disarmed: the stored state stands
			}
			if now.Before(*t.RecurrenceNextDue) {
				continue // not due
			}
			var decl model.Recurrence
			if err := json.Unmarshal([]byte(*t.RecurrenceJSON), &decl); err != nil {
				if firstErr == nil {
					firstErr = model.Internalf("recurrence sweep: task %s declaration: %v", t.Key, err)
				}
				continue
			}
			seq, spawnedOne, err := c.spawnOneRecurrence(ctx, b, &wf, t, &decl, now)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if spawnedOne {
				spawned++
				seqs = append(seqs, seq)
			}
		}
	}
	c.publishAfterCommit(ctx, seqs)
	return spawned, firstErr
}

// spawnOneRecurrence spawns ONE run of t's declaration inside one
// transaction: re-read the row (the sweep's read is advisory — the
// transaction is the authority), re-check due and the terminal-parent
// law, create the child with the shared create law (createNodeTx — the
// same per-node law as a standalone create, boardActor as the actor),
// write the task-recurred reflex event, and advance the schedule
// state. Returns (event seq, spawned) — (0, false, nil) when it
// correctly did not spawn.
func (c *Core) spawnOneRecurrence(ctx context.Context, b *store.BoardRow, wf *model.Workflow, t *store.TaskRow, decl *model.Recurrence, now time.Time) (int64, bool, error) {
	var seq int64
	var created bool
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		// The transaction is the authority: re-read the sweep read raced a
		// commit (a spent or disarmed state, a passed due).
		fresh, err := store.GetTaskByBoardKey(ctx, tx, b.Key, t.Key)
		if err != nil {
			return model.Internalf("recurrence sweep: reload %s: %v", t.Key, err)
		}
		if fresh == nil || fresh.RecurrenceNextDue == nil || now.Before(*fresh.RecurrenceNextDue) {
			return nil // spent / disarmed / not due since the sweep read
		}
		// The terminal-parent law: a done or cancelled parent is
		// disarmed — no further spawns. A blocked parent does NOT
		// stop the schedule (orthogonal to the schedule).
		st, ok := wf.Status(fresh.Status)
		if !ok || st.Role == model.RoleEnd {
			return nil
		}
		spec := model.TaskSpec{
			Title:       fresh.Title,
			Description: fresh.Description,
			Priority:    fresh.Priority,
			Parent:      fresh.Key,
		}
		var nodeSeqs []int64
		var newKey string
		child, err := c.createNodeTx(ctx, tx, b, wf, spec, fresh.Key, "", boardActor, now, b.InputCap, &nodeSeqs, &newKey)
		if err != nil {
			return err
		}
		if err := store.SetRecurrenceState(ctx, tx, fresh.ID, fresh.RecurrenceRuns+1,
			nextDueAfterSpawn(decl, fresh.CreatedAt, fresh.RecurrenceRuns, now)); err != nil {
			return model.Internalf("recurrence sweep: state %s: %v", fresh.Key, err)
		}
		// The named reflex event: the audit row for the spawn (the
		// child key is the event's task; the data names the parent
		// and the run number).
		seq, err = c.appendEventTx(ctx, tx, b, child.ID, string(model.EventTaskRecurred), boardActor,
			map[string]any{"parent": fresh.Key, "run": fresh.RecurrenceRuns + 1}, now)
		if err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return seq, created, nil
}
