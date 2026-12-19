// SPDX-License-Identifier: AGPL-3.0-only

// steps_wire_test.go — the checklist field (the steps feature, PR 1)
// through the REMOTE client (internal/api/client.go — the face the MCP
// server rides when it runs with --url): the CreateTask and PatchTask
// wire bodies must carry the declaration, exactly as they carry paths
// (LIA-221), artifacts, template, and risk.
//
// Regression (the LIA-221 class, recurring): both remote bodies dropped
// the field — a remote create with a declared checklist silently created
// the row WITHOUT it, and a remote steps-only patch reached the server
// as an empty patch ("empty patch: nothing to change") while a
// steps+other-fields patch silently lost the checklist (observed on the
// live board, 2026-12-19). The REST and logic faces carry the field
// (internal/api/rest.go, internal/logic/patch.go — steps_test.go pins
// the logic law); this test pins the client wire, the same harness as
// claimlabel_test.go.
package api_test

import (
	"context"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
)

// TestRemoteStepsWire — create carries the checklist, patch carries it
// (steps-only AND steps+other-fields), and the wire carries it all the
// way to the engine's validation (an unknown state is a refusal, never
// a silent drop).
func TestRemoteStepsWire(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()
	remote := api.NewRemote(e.ts.URL, itToken, itAgent)

	board, err := remote.CreateBoard(ctx, model.BoardSpec{
		Key: "st", Name: "Steps Wire", Prefix: "ST", Workflow: model.W1Default,
	}, itAgent)
	if err != nil {
		t.Fatalf("create board: %v", err)
	}

	// Creation carries the declaration: the returned task carries it,
	// and a re-read proves it persisted (not just echoed).
	created, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{
		Title: "checklist row",
		Steps: []model.Step{{Text: "first", State: model.StepStatePending}},
	}, itAgent)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if len(created.Steps) != 1 || created.Steps[0].Text != "first" ||
		created.Steps[0].State != model.StepStatePending {
		t.Fatalf("created task steps = %+v, want the declared checklist", created.Steps)
	}
	st, err := remote.GetTask(ctx, board.Key, created.Key, itAgent)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if len(st.Task.Steps) != 1 || st.Task.Steps[0].Text != "first" {
		t.Fatalf("persisted steps = %+v, want the declared checklist (the wire dropped it at create)", st.Task.Steps)
	}

	// The checklist is assignee-only (LIA-1): move the row to ready and
	// claim it, as the live board's rows are when an agent patches them.
	if _, err := remote.PatchTask(ctx, board.Key, created.Key,
		logic.TaskPatch{Status: "ready"}, &st.Task.Version, itAgent); err != nil {
		t.Fatalf("move to ready: %v", err)
	}
	claimed, err := remote.ClaimTask(ctx, board.Key, created.Key, itAgent)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}

	// The patch: steps-only — the exact shape the live board refused
	// with "empty patch: nothing to change" (the server received a
	// version-only body).
	newSteps := []model.Step{
		{Text: "first", State: model.StepStateDone},
		{Text: "second", State: model.StepStatePending},
	}
	v := claimed.Task.Version
	patched, err := remote.PatchTask(ctx, board.Key, created.Key,
		logic.TaskPatch{Steps: &newSteps}, &v, itAgent)
	if err != nil {
		t.Fatalf("steps-only patch: %v", err)
	}
	if len(patched.Steps) != 2 || patched.Steps[0].Text != "first" ||
		patched.Steps[0].State != model.StepStateDone ||
		patched.Steps[1].Text != "second" {
		t.Fatalf("patched steps = %+v, want the replaced checklist", patched.Steps)
	}

	// Steps together with another field — the silent-loss shape (pre-fix
	// the other field landed and the checklist vanished).
	v = patched.Version
	labels := []string{"ops"}
	patched2, err := remote.PatchTask(ctx, board.Key, created.Key,
		logic.TaskPatch{Steps: &newSteps, Labels: &labels}, &v, itAgent)
	if err != nil {
		t.Fatalf("steps+labels patch: %v", err)
	}
	if len(patched2.Steps) != 2 {
		t.Fatalf("steps+labels patch steps = %+v, want the checklist carried", patched2.Steps)
	}
	if len(patched2.Labels) != 1 || patched2.Labels[0] != "ops" {
		t.Fatalf("steps+labels patch labels = %+v, want [ops]", patched2.Labels)
	}

	// The wire carries the declaration all the way to validation: an
	// unknown state is a write-time refusal. Paired with labels so the
	// patch is never "empty" — a dropped checklist would be silently
	// ACCEPTED here (the validation never sees it), which is the defect
	// this assertion pins.
	bad := []model.Step{{Text: "x", State: "bogus"}}
	_, err = remote.PatchTask(ctx, board.Key, created.Key,
		logic.TaskPatch{Steps: &bad, Labels: &labels}, &patched2.Version, itAgent)
	if err == nil {
		t.Fatal("unknown step state accepted — the wire dropped the checklist before validation (the LIA-221 class)")
	}
	if strings.Contains(err.Error(), "empty patch") {
		t.Fatalf("steps-only refusal is the empty-patch defect: %v", err)
	}
}
