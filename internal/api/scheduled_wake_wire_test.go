// SPDX-License-Identifier: AGPL-3.0-only

// scheduled_wake_wire_test.go — the scheduled-wake declaration through the
// REMOTE client (internal/api/client.go — the face the MCP server rides
// when it runs with --url): the CreateTask wire body must carry it, exactly
// as it carries recurrence, steps, paths, artifacts, template, and risk.
//
// Regression (the create-body-drop class): a remote create with a declared
// scheduled wake silently created the row WITHOUT it — the hand-written
// mirror dropped the declaration at create. The mirror is retired (the
// client builds the REST face's own createTaskBody), so a new create field
// cannot be dropped by a second definition. This test pins the client wire
// and the persisted re-read, the same harness as
// recurrence_children_wire_test.go.
package api_test

import (
	"context"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// TestRemoteScheduledWakeWire — create carries the scheduled-wake
// declaration, and a re-read proves it persisted (not just echoed).
func TestRemoteScheduledWakeWire(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()
	remote := api.NewRemote(e.ts.URL, itToken, itAgent)

	board, err := remote.CreateBoard(ctx, model.BoardSpec{
		Key: "sww", Name: "Scheduled Wake Wire", Prefix: "SW", Workflow: model.W1Default,
	}, itAgent)
	if err != nil {
		t.Fatalf("create board: %v", err)
	}

	created, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{
		Title: "nightly acta brief",
		ScheduledWake: &model.ScheduledWake{
			Schedule: model.ScheduledWakeSchedule{DailyAt: "05:45", Tz: "America/New_York"},
			Wake:     model.ScheduledWakeWake{Agents: []string{"pi"}},
			Count:    7,
		},
	}, itAgent)
	if err != nil {
		t.Fatalf("create scheduled-wake task: %v", err)
	}
	if created.ScheduledWake == nil ||
		created.ScheduledWake.Schedule.DailyAt != "05:45" ||
		created.ScheduledWake.Count != 7 {
		t.Fatalf("created scheduled_wake = %+v, want {schedule.daily_at:05:45 count:7}", created.ScheduledWake)
	}

	// A re-read proves it persisted (not just echoed).
	st, err := remote.GetTask(ctx, board.Key, created.Key, itAgent)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.ScheduledWake == nil ||
		st.Task.ScheduledWake.Schedule.DailyAt != "05:45" ||
		st.Task.ScheduledWake.Count != 7 {
		t.Fatalf("persisted scheduled_wake = %+v, want {schedule.daily_at:05:45 count:7} (the wire dropped it at create)", st.Task.ScheduledWake)
	}
}
