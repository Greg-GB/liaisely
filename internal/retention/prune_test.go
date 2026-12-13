// SPDX-License-Identifier: AGPL-3.0-only

// prune_test.go — the M8 D4 gate for archive pruning (plan M8 §5 D4):
//
//	pruned     an archive past the window with a VERIFIED hash: the
//	            payload is gone, the manifest is retained and marked
//	            pruned_at, every other manifest field untouched
//	tampered   a tampered manifest OR payload blocks the prune: the file
//	            is kept and unmarked (the M7 D4 invariant, now against
//	            deletion)
//	idempotent a second prune is a no-op (the marked-pruned archive is
//	            skipped; the manifest bytes are unchanged)
//	replay     prune-aware in BOTH directions: a pruned range is accepted;
//	            a gap in a non-pruned range still fails
//	window     a fresh archive (within the window) is untouched; window 0
//	            is a zero-behaviour no-op
//	dry-run    verifies and reports (would_prune), changes nothing
//	unmarked   a missing payload on an UNMARKED manifest is kept by Prune
//	            and fails Verify (a loss is never a policy hole)
//	board      --board prunes only the named board's single-board archive
package retention

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// pruneNow advances the fake clock 45 days past testNow: an archive
// created at testNow is then 45 days old — past a 30d window.
var pruneNow = testNow.Add(45 * 24 * time.Hour)

// seedArchivedEvents builds a board "prune" with a done task carrying two
// events 50 days old and an active task with one recent event, runs one
// Compact pass at testNow (window 30d — the two old rows are archived,
// the recent one stays hot), and returns the archive + manifest paths.
func seedArchivedEvents(t *testing.T, db *store.DB) (string, string) {
	t.Helper()
	createBoard(t, db, "prune")
	doneID := createTask(t, db, "prune", "pr-done", "done")
	activeID := createTask(t, db, "prune", "pr-active", "in_progress")
	old := testNow.Add(-50 * 24 * time.Hour)
	appendEvent(t, db, "prune", &doneID, "task_created", old)
	appendEvent(t, db, "prune", &doneID, "move", old.Add(time.Hour))
	appendEvent(t, db, "prune", &activeID, "task_created", testNow.Add(-time.Hour))
	rep, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if len(rep.Archives) != 1 || rep.Archived != 2 {
		t.Fatalf("compact: %+v (want 1 archive, 2 rows)", rep)
	}
	return rep.Archives[0], rep.Archives[0] + ".meta.json"
}

func readMetaFile(t *testing.T, path string) Manifest {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	return m
}

// TestPrune_Verified — the happy path: past the window + verified hash ⇒
// payload deleted, manifest retained and marked, everything else intact.
func TestPrune_Verified(t *testing.T) {
	db := newTestDB(t)
	arch, meta := seedArchivedEvents(t, db)
	before := readMetaFile(t, meta)

	rep, err := Prune(db, pruneNow, "", 30*24*time.Hour, false)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if len(rep.Pruned) != 1 || len(rep.Kept) != 0 || len(rep.Skipped) != 0 {
		t.Fatalf("prune report: %+v (want exactly one pruned entry)", rep)
	}
	if filepath.Base(rep.Pruned[0].File) != filepath.Base(arch) {
		t.Fatalf("pruned file %q, want %q", rep.Pruned[0].File, filepath.Base(arch))
	}
	if fileExists(arch) {
		t.Fatal("payload still present after prune")
	}
	after := readMetaFile(t, meta)
	if after.PrunedAt == "" {
		t.Fatal("manifest not marked pruned_at")
	}
	if after.CreatedAt != before.CreatedAt || after.SourceDB != before.SourceDB ||
		after.Rows != before.Rows || after.SHA256 != before.SHA256 ||
		len(after.PerBoard) != len(before.PerBoard) {
		t.Fatalf("manifest changed beyond pruned_at: %+v vs %+v", after, before)
	}
	for k, v := range before.PerBoard {
		if after.PerBoard[k] != v {
			t.Fatalf("per-board %q changed: %+v -> %+v", k, v, after.PerBoard[k])
		}
	}
	// The marked manifest still serves as a record: replay must pass on
	// the pruned range.
	if _, err := Verify(ctx(), db, ""); err != nil {
		t.Fatalf("verify after prune: %v", err)
	}
}

// TestPrune_TamperedManifest_Blocks — the M7 D4 invariant, now against
// deletion: a manifest that does not pin the file's bytes blocks the
// prune; the file is kept and stays unmarked.
func TestPrune_TamperedManifest_Blocks(t *testing.T) {
	db := newTestDB(t)
	arch, meta := seedArchivedEvents(t, db)
	m := readMetaFile(t, meta)
	h := []byte(m.SHA256)
	if h[len(h)-1] == 'a' {
		h[len(h)-1] = 'b'
	} else {
		h[len(h)-1] = 'a'
	}
	m.SHA256 = string(h)
	mb, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(meta, append(mb, '\n'), 0o644); err != nil {
		t.Fatalf("tamper manifest: %v", err)
	}

	rep, err := Prune(db, pruneNow, "", 30*24*time.Hour, false)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if len(rep.Kept) != 1 || len(rep.Pruned) != 0 {
		t.Fatalf("report: %+v (want exactly one kept entry)", rep)
	}
	if !strings.Contains(rep.Kept[0].Reason, "sha256") {
		t.Fatalf("kept reason %q does not name the sha256 mismatch", rep.Kept[0].Reason)
	}
	if !fileExists(arch) {
		t.Fatal("payload deleted despite a tampered manifest")
	}
	if readMetaFile(t, meta).PrunedAt != "" {
		t.Fatal("a tampered manifest was marked pruned")
	}
}

// TestPrune_TamperedPayload_Blocks — the mirror case: the manifest is
// honest, the stored bytes are not.
func TestPrune_TamperedPayload_Blocks(t *testing.T) {
	db := newTestDB(t)
	arch, meta := seedArchivedEvents(t, db)
	raw, err := os.ReadFile(arch)
	if err != nil {
		t.Fatalf("read payload: %v", err)
	}
	raw[len(raw)-1] ^= 0xFF // flip a byte of the stored gz
	if err := os.WriteFile(arch, raw, 0o644); err != nil {
		t.Fatalf("tamper payload: %v", err)
	}

	rep, err := Prune(db, pruneNow, "", 30*24*time.Hour, false)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if len(rep.Kept) != 1 || len(rep.Pruned) != 0 {
		t.Fatalf("report: %+v (want exactly one kept entry)", rep)
	}
	if rep.Kept[0].Reason == "" {
		t.Fatal("kept entry has no reason")
	}
	if !fileExists(arch) {
		t.Fatal("payload deleted despite tampered bytes")
	}
	if readMetaFile(t, meta).PrunedAt != "" {
		t.Fatal("a tampered payload was marked pruned")
	}
}

// TestPrune_Idempotent — a second pass is a no-op: the marked-pruned
// archive is skipped and the manifest bytes are untouched.
func TestPrune_Idempotent(t *testing.T) {
	db := newTestDB(t)
	_, meta := seedArchivedEvents(t, db)
	if _, err := Prune(db, pruneNow, "", 30*24*time.Hour, false); err != nil {
		t.Fatalf("prune: %v", err)
	}
	first, err := os.ReadFile(meta)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}

	rep2, err := Prune(db, pruneNow, "", 30*24*time.Hour, false)
	if err != nil {
		t.Fatalf("second prune: %v", err)
	}
	if len(rep2.Pruned) != 0 || len(rep2.Kept) != 0 {
		t.Fatalf("second prune: %+v (want no pruned/kept entries)", rep2)
	}
	if len(rep2.Skipped) != 1 || !strings.Contains(rep2.Skipped[0].Reason, "already pruned") {
		t.Fatalf("second prune skipped: %+v (want one 'already pruned')", rep2.Skipped)
	}
	second, err := os.ReadFile(meta)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("the second prune rewrote the manifest")
	}
}

// TestPrune_ReplayBothDirections — the plan's two-direction gate: a
// pruned range is ACCEPTED by Verify; a gap in a NON-pruned range still
// FAILS it.
func TestPrune_ReplayBothDirections(t *testing.T) {
	db := newTestDB(t)
	seedArchivedEvents(t, db)
	if _, err := Verify(ctx(), db, ""); err != nil {
		t.Fatalf("verify before prune: %v", err)
	}
	if _, err := Prune(db, pruneNow, "", 30*24*time.Hour, false); err != nil {
		t.Fatalf("prune: %v", err)
	}
	v, err := Verify(ctx(), db, "")
	if err != nil {
		t.Fatalf("verify after prune (a pruned range must be accepted): %v", err)
	}
	if v.Pruned != 2 {
		t.Fatalf("verify.Pruned = %d, want 2 (the pruned manifest's rows)", v.Pruned)
	}
	// Direction 2: delete the recent HOT row — its seq is outside every
	// pruned range, so Verify must fail. Two hot rows exist: the recent
	// one and the compaction audit marker (LIA-260, board ""). Delete the
	// recent one, not the marker.
	hot := hotSet(t, db)
	if len(hot) != 2 {
		t.Fatalf("hot set: %v (want the recent row + the compaction audit marker)", hot)
	}
	var seq int64
	for s := range hot {
		ev, err := store.GetEventBySeq(ctx(), db, s)
		if err != nil {
			t.Fatalf("get event %d: %v", s, err)
		}
		if ev.Kind != string(model.EventRetentionCompact) {
			seq = s
		}
	}
	if seq == 0 {
		t.Fatalf("hot set: %v (the recent row is missing)", hot)
	}
	if _, err := db.ExecContext(ctx(), `DELETE FROM events WHERE seq = ?`, seq); err != nil {
		t.Fatalf("delete hot row: %v", err)
	}
	if _, err := Verify(ctx(), db, ""); err == nil {
		t.Fatal("verify after deleting a non-pruned hot row: must fail (gap in a non-pruned range)")
	}
}

// TestPrune_FreshArchiveUntouched — an archive created only 10 days ago
// is within a 30d window: skipped, payload and manifest untouched.
func TestPrune_FreshArchiveUntouched(t *testing.T) {
	db := newTestDB(t)
	arch, meta := seedArchivedEvents(t, db)

	rep, err := Prune(db, testNow.Add(10*24*time.Hour), "", 30*24*time.Hour, false)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if len(rep.Skipped) != 1 || !strings.Contains(rep.Skipped[0].Reason, "within the window") {
		t.Fatalf("skipped: %+v (want one 'within the window')", rep.Skipped)
	}
	if !fileExists(arch) {
		t.Fatal("payload deleted within the window")
	}
	if readMetaFile(t, meta).PrunedAt != "" {
		t.Fatal("manifest marked within the window")
	}
}

// TestPrune_ZeroWindowNoop — window <= 0: zero behavior change (the
// --window 0 regression gate, mirroring --retention 0d).
func TestPrune_ZeroWindowNoop(t *testing.T) {
	db := newTestDB(t)
	arch, meta := seedArchivedEvents(t, db)
	before, err := os.ReadFile(meta)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	for _, zero := range []time.Duration{0, -time.Hour} {
		rep, err := Prune(db, pruneNow, "", zero, false)
		if err != nil {
			t.Fatalf("prune(%v): %v", zero, err)
		}
		if rep.Pruned != nil || rep.Kept != nil || rep.Skipped != nil || rep.WouldPrune != nil {
			t.Fatalf("window %v must list nothing: %+v", zero, rep)
		}
	}
	after, err := os.ReadFile(meta)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("window 0 rewrote the manifest")
	}
	if !fileExists(arch) {
		t.Fatal("window 0 deleted the payload")
	}
}

// TestPrune_DryRun — verifies and reports (would_prune) but changes
// nothing: no deletion, no mark.
func TestPrune_DryRun(t *testing.T) {
	db := newTestDB(t)
	arch, meta := seedArchivedEvents(t, db)

	rep, err := Prune(db, pruneNow, "", 30*24*time.Hour, true)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !rep.DryRun || len(rep.WouldPrune) != 1 || len(rep.Pruned) != 0 {
		t.Fatalf("dry-run report: %+v (want one would_prune entry, nothing pruned)", rep)
	}
	if !fileExists(arch) {
		t.Fatal("dry-run deleted the payload")
	}
	if readMetaFile(t, meta).PrunedAt != "" {
		t.Fatal("dry-run marked the manifest")
	}
}

// TestVerify_MissingPayloadUnmarked — a payload deleted WITHOUT the
// manifest being marked is neither pruned nor policy: Prune keeps and
// reports it (it cannot verify what is gone), and Verify fails — the replay
// checker — fails: a loss is never a policy hole.
func TestVerify_MissingPayloadUnmarked(t *testing.T) {
	db := newTestDB(t)
	arch, _ := seedArchivedEvents(t, db)
	if err := os.Remove(arch); err != nil {
		t.Fatalf("remove payload: %v", err)
	}

	rep, err := Prune(db, pruneNow, "", 30*24*time.Hour, false)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if len(rep.Kept) != 1 || !strings.Contains(rep.Kept[0].Reason, "unmarked") {
		t.Fatalf("kept: %+v (want the unmarked missing payload kept)", rep.Kept)
	}
	if _, err := Verify(ctx(), db, ""); err == nil {
		t.Fatal("verify with a missing unmarked payload: must fail")
	}
}

// TestPrune_BoardScope — --board prunes only the named board's
// single-board archive; the wrong board leaves it intact.
func TestPrune_BoardScope(t *testing.T) {
	db := newTestDB(t)
	arch, _ := seedArchivedEvents(t, db)

	rep, err := Prune(db, pruneNow, "other", 30*24*time.Hour, false)
	if err != nil {
		t.Fatalf("prune --board other: %v", err)
	}
	if len(rep.Skipped) != 1 || !strings.Contains(rep.Skipped[0].Reason, "board") {
		t.Fatalf("skipped: %+v (want a board-scope skip)", rep.Skipped)
	}
	if !fileExists(arch) {
		t.Fatal("payload deleted under the wrong --board")
	}

	rep, err = Prune(db, pruneNow, "prune", 30*24*time.Hour, false)
	if err != nil {
		t.Fatalf("prune --board prune: %v", err)
	}
	if len(rep.Pruned) != 1 || fileExists(arch) {
		t.Fatalf("scoped prune: %+v", rep)
	}
}
