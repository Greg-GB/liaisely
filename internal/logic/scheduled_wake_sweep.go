// SPDX-License-Identifier: AGPL-3.0-only

package logic

// The scheduled-wake sweep + fire path: the board-native
// heartbeat that moves the acta nights off opencode's host automation.
// The sibling of the recurrence spawner (recurrence.go) — same shape,
// same transaction discipline (the fire, its run row, its mention wakes,
// and its state stamp share one transaction: one or nothing). The
// difference is the delivery: a recurrence spawn creates a child and
// stops; a scheduled wake ALSO fans out one mention per agent (the
// pingReviewerTx shape — the event is the carrier, comment_id 0), so the
// wake lands on each agent's attention window instead of waiting to be
// polled. There is no board opt-in gate for v1: the declaration is the
// intent (a row fires only because someone scheduled it), so the sweep
// scans every board; the boards.scheduled_wake column stays a future
// board-level safeguard.

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// SpawnDueScheduledWakes is the serve-tick sweep: it walks every board,
// finds the rows whose scheduled-wake declaration is armed and due, and
// fires each one (the scheduled-wake sibling of SpawnDueRecurrences).
// The count returned is the number of fires this tick. Rows fire
// independently; one row's failure never blocks another's.
func (c *Core) SpawnDueScheduledWakes(ctx context.Context) (int, error) {
	now := c.clock.Now()
	boards, err := store.ListBoards(ctx, c.db)
	if err != nil {
		return 0, model.Internalf("scheduled-wake sweep: list boards: %v", err)
	}
	fired := 0
	var seqs []int64
	var firstErr error
	for _, b := range boards {
		var wf model.Workflow
		if err := json.Unmarshal([]byte(b.WorkflowJSON), &wf); err != nil {
			if firstErr == nil {
				firstErr = model.Internalf("scheduled-wake sweep: board %s workflow: %v", b.Key, err)
			}
			continue
		}
		tasks, err := store.ListScheduledWakeTasks(ctx, c.db, b.Key)
		if err != nil {
			if firstErr == nil {
				firstErr = model.Internalf("scheduled-wake sweep: board %s: %v", b.Key, err)
			}
			continue
		}
		for _, t := range tasks {
			if t.ScheduledWakeNextDue == nil {
				continue // spent or disarmed: the stored state stands
			}
			if now.Before(*t.ScheduledWakeNextDue) {
				continue // not due
			}
			var decl model.ScheduledWake
			if err := json.Unmarshal([]byte(*t.ScheduledWakeJSON), &decl); err != nil {
				if firstErr == nil {
					firstErr = model.Internalf("scheduled-wake sweep: task %s declaration: %v", t.Key, err)
				}
				continue
			}
			seq, firedOne, err := c.spawnOneScheduledWake(ctx, b, &wf, t, &decl, now)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if seq > 0 {
				seqs = append(seqs, seq) // publish the fire or the guard-skip event
			}
			if firedOne {
				fired++
			}
		}
	}
	c.publishAfterCommit(ctx, seqs)
	return fired, firstErr
}

// spawnOneScheduledWake fires one due declaration in a single
// transaction: it re-reads the row (the transaction is the authority —
// the sweep read may have raced a commit), creates the run row (a child
// of the declaring row, inheriting its title and carrying its
// description as the wake contract), fans out one mention per wake agent
// on the run row, stamps last_fired and advances the schedule, and
// writes the named reflex event. It reports whether it fired (a spent,
// disarmed, or not-due row fires nothing).
func (c *Core) spawnOneScheduledWake(ctx context.Context, b *store.BoardRow, wf *model.Workflow, t *store.TaskRow, decl *model.ScheduledWake, now time.Time) (int64, bool, error) {
	var seq int64
	var fired bool
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		// The transaction is the authority: re-read the sweep read raced a
		// commit (a spent or disarmed state, a passed due).
		fresh, err := store.GetTaskByBoardKey(ctx, tx, b.Key, t.Key)
		if err != nil {
			return model.Internalf("scheduled-wake sweep: reload %s: %v", t.Key, err)
		}
		if fresh == nil || fresh.ScheduledWakeNextDue == nil || now.Before(*fresh.ScheduledWakeNextDue) {
			return nil // spent / disarmed / not due since the sweep read
		}
		// The terminal-parent law (the recurrence sibling): a done or
		// cancelled declaring row is disarmed — no further fires.
		st, ok := wf.Status(fresh.Status)
		if !ok || st.Role == model.RoleEnd {
			return nil
		}
		// The guard (skip-while-open-child, acceptance #3): when the
		// declaration opts in, skip the fire while the previous run's child
		// is still open (non-terminal). The skip is recorded (a
		// scheduled-wake-skipped event), not silent, and the occurrence is
		// consumed — the schedule advances, the run counter moves, last_fired
		// is left exactly as it was. A skipped night is lost, the next runs
		// fresh: the nightly open-check law, not a defer.
		if decl.SkipIfOpenChild {
			kids, gErr := store.ChildrenOf(ctx, tx, fresh.ID)
			if gErr != nil {
				return model.Internalf("scheduled-wake sweep: guard children %s: %v", fresh.Key, gErr)
			}
			for _, k := range kids {
				kSt, kOk := wf.Status(k.Status)
				if kOk && kSt.Role != model.RoleEnd {
					guardDue := scheduledWakeNextAfterFire(decl, fresh.CreatedAt, fresh.ScheduledWakeRuns, now)
					if sErr := store.SetScheduledWakeState(ctx, tx, fresh.ID, fresh.ScheduledWakeRuns+1, guardDue, fresh.ScheduledWakeLastFired); sErr != nil {
						return model.Internalf("scheduled-wake sweep: guard state %s: %v", fresh.Key, sErr)
					}
					skSeq, skErr := c.appendEventTx(ctx, tx, b, fresh.ID, string(model.EventScheduledWakeSkipped), boardActor,
						map[string]any{"parent": fresh.Key, "run": fresh.ScheduledWakeRuns + 1, "reason": "open_child"}, now)
					if skErr != nil {
						return skErr
					}
					seq = skSeq
					return nil // skipped: no run row, no wake, last_fired untouched
				}
			}
		}
		// The missed-fire mark (acceptance #4): a recurring fire landing more
		// than one 24h period after its due instant means the server was down
		// across a fire — a night was missed. Record it (a scheduled-wake-missed
		// event on the declaring row): the engine-side alarm independence, so
		// the board knows a night was missed even if the runner was dead. The
		// v1 threshold is one 24h period; the DST edge (a 23h/25h day) is
		// conservative, acceptable for a mark. The fire itself still proceeds.
		if decl.Schedule.DailyAt != "" && now.Sub(*fresh.ScheduledWakeNextDue) > 24*time.Hour {
			if _, mErr := c.appendEventTx(ctx, tx, b, fresh.ID, string(model.EventScheduledWakeMissed), boardActor,
				map[string]any{"parent": fresh.Key, "late_by_hours": int(now.Sub(*fresh.ScheduledWakeNextDue).Hours())}, now); mErr != nil {
				return model.Internalf("scheduled-wake sweep: missed mark %s: %v", fresh.Key, mErr)
			}
		}
		// The run row: a child of the declaring row, inheriting its title;
		// the description carries the wake contract (the prompt the agents
		// wake on).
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
		// Wake fan-out: one mention per agent (the pingReviewerTx shape —
		// the event is the carrier, comment_id 0), attached to the run row
		// so it lands on each agent's attention window.
		for _, agent := range decl.Wake.Agents {
			if _, err := c.appendEventTx(ctx, tx, b, child.ID, string(model.EventMentioned), boardActor,
				map[string]any{"at": agent, "comment_id": 0}, now); err != nil {
				return model.Internalf("scheduled-wake sweep: wake %s: %v", agent, err)
			}
		}
		// Stamp last_fired + advance the schedule (runs+1, next due with
		// catch-up) — engine state, not a row move.
		nextDue := scheduledWakeNextAfterFire(decl, fresh.CreatedAt, fresh.ScheduledWakeRuns, now)
		if err := store.SetScheduledWakeState(ctx, tx, fresh.ID, fresh.ScheduledWakeRuns+1, nextDue, &now); err != nil {
			return model.Internalf("scheduled-wake sweep: state %s: %v", fresh.Key, err)
		}
		// The named reflex event: the audit row for the fire (the run row
		// key is the event's task; the data names the parent and the run).
		seq, err = c.appendEventTx(ctx, tx, b, child.ID, string(model.EventScheduledWakeFired), boardActor,
			map[string]any{"parent": fresh.Key, "run": fresh.ScheduledWakeRuns + 1}, now)
		if err != nil {
			return err
		}
		fired = true
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return seq, fired, nil
}

// scheduledWakeNextAfterFire computes the next due after a fire, with
// catch-up: it returns the first occurrence strictly after now, so a
// server that was down skips the missed middles and never replays a
// missed wake (the daily wall-clock sibling of nextDueAfterSpawn —
// nthDailyOccurrence instead of arm.Add(k*period), so the wall-clock
// hour survives DST). Returns nil when the declaration is spent (a
// one-shot, a reached count, or a passed until).
func scheduledWakeNextAfterFire(w *model.ScheduledWake, arm time.Time, runs int, now time.Time) *time.Time {
	if w.Schedule.At != "" {
		return nil // a one-shot fires once and is spent
	}
	hh, mm, err := parseHHMM(w.Schedule.DailyAt)
	if err != nil {
		return nil
	}
	tz := w.Schedule.Tz
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil
	}
	for k := runs + 2; ; k++ {
		if w.Count > 0 && k > w.Count {
			return nil
		}
		next, err := nthDailyOccurrence(hh, mm, loc, arm, k)
		if err != nil {
			return nil
		}
		if w.Until != "" {
			until, err := time.Parse(time.RFC3339, w.Until)
			if err != nil {
				return nil
			}
			if !next.Before(until) {
				return nil
			}
		}
		if next.After(now) {
			return &next
		}
	}
}
