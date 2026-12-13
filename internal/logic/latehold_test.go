// SPDX-License-Identifier: AGPL-3.0-only

// latehold_test.go — the late-hold observation law (M14, LIA-613): the
// no-auto label's appearance AFTER the row's first green sweep — the
// engine twin of the prose-only no-auto-at-creation law (AGENTS.md
// verification convention 5; the #326/#330 incidents in
// docs/rulebook-history.md). The observation half: the label's two
// faces (the PR's GitHub labels, the row's board labels) as the
// poller sees them, the first-green stamp with its face snapshot, and
// the appearance stamp that the attention projection marks from.
package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// lateHoldSeed wires one claimed row (the board's active role) with a
// kind="pr" artifact and returns its key — the late-hold stage. The
// claim is best-ready and idempotent per actor, so each seed calls a
// fresh actor to claim its own row.
func lateHoldSeed(t *testing.T, e *env, actor string) string {
	t.Helper()
	key := e.add(t, "late hold row", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, actor) // ready -> in_progress (W1Default's active role)
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}}
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key,
		TaskPatch{Artifacts: &arts}, &v, actor); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	return key
}

// U64 — the late-hold derivation: the faces ride a poller state
// observation, the first green stamps with its face snapshot, and the
// appearance stamps once (the prior green + the later face presence).
func TestU64LateHoldDerivation(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()
	key := lateHoldSeed(t, e, "a1")

	// --- the face path is refused (the faces are the poller's) ----
	// a1 is registered by the claim.
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, NoAutoPRLabel: true}, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("agent face report must be refused: %v", err)
	}
	// The faces also refuse to ride a non-state observation (no sweep
	// there to take the snapshot).
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "bar", CheckConclusion: model.PRCheckSuccess, NoAutoPRLabel: true}); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("faces on a check observation must be refused: %v", err)
	}

	// --- first open sweep: label absent on both faces --------------
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen}); err != nil {
		t.Fatalf("open report: %v", err)
	}
	rows := e.prFacts(t, key)
	if len(rows) != 1 || rows[0].FirstGreenAt != nil {
		t.Fatalf("no green yet: %+v", rows)
	}

	// --- the first green: the face snapshot beside it ---------------
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "bar", CheckConclusion: model.PRCheckSuccess}); err != nil {
		t.Fatalf("check report: %v", err)
	}
	rows = e.prFacts(t, key)
	if len(rows) != 1 {
		t.Fatalf("facts: %+v", rows)
	}
	if rows[0].FirstGreenAt == nil {
		t.Fatal("the first success must stamp first_green_at")
	}
	if rows[0].LabelAtFirstGreen {
		t.Fatal("the label was absent on both faces at first green")
	}
	green := rows[0].FirstGreenAt

	// --- the appearance: the label arrives on a later sweep ---------
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, NoAutoPRLabel: true}); err != nil {
		t.Fatalf("face report: %v", err)
	}
	rows = e.prFacts(t, key)
	if len(rows) != 1 {
		t.Fatalf("facts: %+v", rows)
	}
	if rows[0].LateHoldAt == nil {
		t.Fatal("first green + later face presence must stamp late_hold_at")
	}
	if !rows[0].NoAutoPRLabel || rows[0].NoAutoRowLabel {
		t.Fatalf("the face halves: pr=%v row=%v (the PR face was observed)", rows[0].NoAutoPRLabel, rows[0].NoAutoRowLabel)
	}
	first := rows[0].LateHoldAt
	if !rows[0].FirstGreenAt.Equal(*green) {
		t.Fatalf("first_green_at moved: %v != %v", rows[0].FirstGreenAt, green)
	}

	// The appearance event: one event naming the appearance and the
	// prior green sweep (the same-state re-observation fires no
	// transition event — the dedicated appearance event carries it).
	evs := e.prFactEvents(t, 0)
	sawAppearance := false
	for _, ev := range evs {
		d, ok := ev.Data.(map[string]any)
		if !ok {
			continue
		}
		if d["late_hold_at"] != nil && d["first_green_at"] != nil && d["pr"] == "7" {
			sawAppearance = true
		}
	}
	if !sawAppearance {
		t.Fatalf("no appearance event naming the appearance + the prior green: %+v", evs)
	}

	// --- the stamp is once per episode ------------------------------
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, NoAutoPRLabel: true}); err != nil {
		t.Fatalf("re-report: %v", err)
	}
	rows = e.prFacts(t, key)
	if len(rows) != 1 || rows[0].LateHoldAt == nil || !rows[0].LateHoldAt.Equal(*first) {
		t.Fatalf("the appearance stamp must not move: %+v", rows)
	}

	// A terminal PR's window has passed: the record keeps the stamp
	// (the episode stands), but the PR's state leaves open.
	now := green.Add(time.Hour)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &now, MergeCommit: "c1"}); err != nil {
		t.Fatalf("merged report: %v", err)
	}
}

// U65 — the attention mark: the late-hold reason appears while the row
// is in the active role with a stamped, still-open PR; it clears when
// the row leaves the active role or the PR goes terminal.
func TestU65LateHoldAttention(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()
	key := lateHoldSeed(t, e, "a1")

	// Green first, then the label appears on the row face (the row's
	// board labels — the other face).
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen}); err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", CheckName: "bar", CheckConclusion: model.PRCheckSuccess}); err != nil {
		t.Fatalf("green: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, NoAutoRowLabel: true}); err != nil {
		t.Fatalf("row face: %v", err)
	}

	page, err := e.core.Attention(ctx, e.board, "owner", 0, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	reasons := reasonsOf(t, page, key)
	var sawLateHold, sawMergeGate bool
	for _, r := range reasons {
		switch r {
		case model.AttentionLateHold:
			sawLateHold = true
		case model.AttentionMergeGate:
			sawMergeGate = true
		}
	}
	if !sawLateHold {
		t.Fatalf("late-hold mark missing: %v", reasons)
	}
	if !sawMergeGate {
		t.Fatalf("merge-gate must stand beside the late-hold mark: %v", reasons)
	}

	// The row leaves the active role (blocked): the mark clears.
	e.move(t, key, "blocked", "stalled on a human wait", "a1")
	page, err = e.core.Attention(ctx, e.board, "owner", 0, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	for _, r := range reasonsOf(t, page, key) {
		if r == model.AttentionLateHold {
			t.Fatal("the late-hold mark must clear when the row leaves the active role")
		}
	}

	// A stamped row in the active role with a TERMINAL PR: the mark
	// clears with the state.
	key2 := lateHoldSeed(t, e, "a2")
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key2,
		model.PRFactReport{PR: "7", State: model.PRStateOpen}); err != nil {
		t.Fatalf("open2: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key2,
		model.PRFactReport{PR: "7", CheckName: "bar", CheckConclusion: model.PRCheckSuccess}); err != nil {
		t.Fatalf("green2: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key2,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, NoAutoPRLabel: true}); err != nil {
		t.Fatalf("face2: %v", err)
	}
	// Stamped + active + open: the mark stands before the merge.
	page, err = e.core.Attention(ctx, e.board, "owner", 0, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	var sawPre bool
	for _, r := range reasonsOf(t, page, key2) {
		if r == model.AttentionLateHold {
			sawPre = true
		}
	}
	if !sawPre {
		t.Fatalf("key2 must carry the late-hold mark before the merge: %v", reasonsOf(t, page, key2))
	}
	// The merge: a terminal PR's window has passed — the mark clears
	// with the state (the row drops out of attention: no open PR left
	// for merge-gate either).
	mt := e.prFacts(t, key2)[0].FirstGreenAt
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key2,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: mt, MergeCommit: "c1"}); err != nil {
		t.Fatalf("merged2: %v", err)
	}
	page, err = e.core.Attention(ctx, e.board, "owner", 0, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	if _, ok := entryInPage(page, key2); ok {
		for _, r := range reasonsOf(t, page, key2) {
			if r == model.AttentionLateHold {
				t.Fatal("the late-hold mark must clear when the PR goes terminal")
			}
		}
	}
}

// entryInPage reports whether the page carries the key (a cleared row
// may be entirely absent — every reason with it gone).
func entryInPage(page *model.Page[model.AttentionEntry], key string) (model.AttentionEntry, bool) {
	for _, en := range page.Items {
		if en.Key == key {
			return en, true
		}
	}
	return model.AttentionEntry{}, false
}
