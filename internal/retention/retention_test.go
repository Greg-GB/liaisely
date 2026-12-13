// SPDX-License-Identifier: AGPL-3.0-only

// retention_test.go — the D4 gate for log retention (plan M7 §4.5/§5):
//
//	eligibility    closed tasks only (done AND cancelled); active tasks
//	                 never; board-level (task_id NULL) never; a task with a
//	                 live claim never; window arithmetic with a fake clock
//	                 (a row exactly at the cutoff is NOT a candidate)
//	move           hot rows -> .jsonl.gz + manifest; sha256 verifies from
//	                 disk; manifest fields; hot delete only after verify
//	verify failure injected verify failure leaves the hot rows INTACT and
//	                 leaves no archive behind
//	idempotency    a second pass archives 0 rows, writes nothing
//	replay         gapless across the boundary (hot ∪ archives == 1..max);
//	                 negatives: a deleted hot row (gap), a corrupt archive
//	                 (sha), a hand-crafted archive duplicating a hot seq
//	                 (overlap)
//	0d regression  retention <= 0 is a zero-behavior no-op
package retention

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// testNow is the fixed "present" — the fake clock (the Compact parameter).
var testNow = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func ctx() context.Context { return context.Background() }

func newTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// createBoard inserts a board with the W1 default workflow (end roles:
// done, cancelled).
func createBoard(t *testing.T, db *store.DB, key string) {
	t.Helper()
	wf, err := json.Marshal(model.W1Default)
	if err != nil {
		t.Fatalf("marshal workflow: %v", err)
	}
	if err := store.WriteTx(ctx(), db, func(tx *sql.Tx) error {
		_, err := store.CreateBoard(ctx(), tx, key, "Test "+key, "TST", string(wf), 0, 0, false, 0, 0, testNow)
		return err
	}); err != nil {
		t.Fatalf("create board: %v", err)
	}
}

// createTask inserts a task already in the given status (the engine's
// move path is not under test here; only the row's status matters for
// eligibility).
func createTask(t *testing.T, db *store.DB, board, key, status string) int64 {
	t.Helper()
	var id int64
	if err := store.WriteTx(ctx(), db, func(tx *sql.Tx) error {
		var e error
		id, e = store.CreateTask(ctx(), tx, &store.TaskRow{
			Board: board, Key: key, Title: "task " + key, Status: status,
			Priority: 2, CreatedBy: "setup", UpdatedBy: "setup",
			CreatedAt: testNow, UpdatedAt: testNow,
		}, nil)
		return e
	}); err != nil {
		t.Fatalf("create task %s: %v", key, err)
	}
	return id
}

// appendEvent appends one hot event with an explicit timestamp — the
// backdating seam (AppendEvent takes `now` from its caller).
func appendEvent(t *testing.T, db *store.DB, board string, taskID *int64, kind string, at time.Time) int64 {
	t.Helper()
	var seq int64
	if err := store.WriteTx(ctx(), db, func(tx *sql.Tx) error {
		var e error
		seq, e = store.AppendEvent(ctx(), tx, board, taskID, kind, "setup", "{}", at)
		return e
	}); err != nil {
		t.Fatalf("append event: %v", err)
	}
	return seq
}

func hotSet(t *testing.T, db *store.DB) map[int64]bool {
	t.Helper()
	seqs, err := store.HotSeqs(ctx(), db, "")
	if err != nil {
		t.Fatalf("hot seqs: %v", err)
	}
	set := make(map[int64]bool, len(seqs))
	for _, s := range seqs {
		set[s] = true
	}
	return set
}

// archiveFiles lists the archive files (gz only) next to the db.
func archiveFiles(t *testing.T, db *store.DB) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Dir(db.Path))
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var out []string
	base := ArchiveBaseName(db)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), base) && strings.HasSuffix(e.Name(), ".jsonl.gz") {
			out = append(out, e.Name())
		}
	}
	return out
}

// seedEligible builds a board whose task "d4-1" has two events 40 days
// old (well past a 30d window) in status `status`, and returns the seqs.
func seedEligible(t *testing.T, db *store.DB, status string) (int64, int64) {
	t.Helper()
	createBoard(t, db, "d4")
	id := createTask(t, db, "d4", "d4-1", status)
	old := testNow.Add(-40 * 24 * time.Hour)
	s1 := appendEvent(t, db, "d4", &id, "task_created", old)
	s2 := appendEvent(t, db, "d4", &id, "move", old.Add(time.Hour))
	return s1, s2
}

// TestEligibility — the matrix: only events older than the window on
// closed tasks (end role, no live claim) are candidates.
func TestEligibility(t *testing.T) {
	db := newTestDB(t)
	old := testNow.Add(-40 * 24 * time.Hour)
	createBoard(t, db, "d4")

	// done 40 days ago — CANDIDATES.
	idDone := createTask(t, db, "d4", "d4-1", "done")
	seqDone1 := appendEvent(t, db, "d4", &idDone, "task_created", old)
	seqDone2 := appendEvent(t, db, "d4", &idDone, "move", old.Add(time.Hour))

	// cancelled 40 days ago — CANDIDATES (the other end role).
	idCancelled := createTask(t, db, "d4", "d4-2", "cancelled")
	seqCancelled := appendEvent(t, db, "d4", &idCancelled, "task_created", old)

	// in_progress, old events — NEVER.
	idActive := createTask(t, db, "d4", "d4-3", "in_progress")
	seqActive := appendEvent(t, db, "d4", &idActive, "task_created", old)

	// done but recent (5 days) — inside the window, NEVER.
	idRecent := createTask(t, db, "d4", "d4-4", "done")
	seqRecent := appendEvent(t, db, "d4", &idRecent, "task_created", testNow.Add(-5*24*time.Hour))

	// done 40 days ago but a live claim — NEVER (claim_expires_at set).
	idClaimed := createTask(t, db, "d4", "d4-5", "done")
	seqClaimed := appendEvent(t, db, "d4", &idClaimed, "task_created", old)
	if _, err := db.ExecContext(ctx(),
		`UPDATE tasks SET claim_expires_at = ? WHERE id = ?`,
		testNow.Add(24*time.Hour).UTC().Format(time.RFC3339Nano), idClaimed); err != nil {
		t.Fatalf("set claim: %v", err)
	}

	// board-level event (task_id NULL), old — NEVER (M7: board-level
	// events stay hot; they are few).
	seqBoard := appendEvent(t, db, "d4", nil, "board_event", old)

	rep, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if rep.Archived != 3 {
		t.Fatalf("archived = %d, want 3 (two done + one cancelled), report %v", rep.Archived, rep)
	}
	if rep.PerBoard["d4"] != 3 {
		t.Fatalf("per-board d4 = %d, want 3", rep.PerBoard["d4"])
	}
	hot := hotSet(t, db)
	for name, seq := range map[string]int64{
		"active":  seqActive,
		"recent":  seqRecent,
		"claimed": seqClaimed,
		"board":   seqBoard,
	} {
		if !hot[seq] {
			t.Fatalf("eligibility: %s event seq %d must stay hot", name, seq)
		}
	}
	for name, seq := range map[string]int64{
		"done":      seqDone1,
		"done2":     seqDone2,
		"cancelled": seqCancelled,
	} {
		if hot[seq] {
			t.Fatalf("eligibility: %s event seq %d must have left the hot table", name, seq)
		}
	}
}

// TestWindowBoundary — the window arithmetic (fake clock via the Compact
// parameter): strictly older. A row exactly at the cutoff is NOT a
// candidate; one second before it is.
func TestWindowBoundary(t *testing.T) {
	db := newTestDB(t)
	createBoard(t, db, "d4")
	id := createTask(t, db, "d4", "d4-1", "done")
	cutoff := testNow.Add(-30 * 24 * time.Hour)
	seqAtCutoff := appendEvent(t, db, "d4", &id, "task_created", cutoff)
	seqBefore := appendEvent(t, db, "d4", &id, "move", cutoff.Add(-time.Second))

	rep, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if rep.Archived != 1 {
		t.Fatalf("archived = %d, want 1 (only the pre-cutoff row)", rep.Archived)
	}
	hot := hotSet(t, db)
	if !hot[seqAtCutoff] {
		t.Fatalf("row exactly at the cutoff must stay hot")
	}
	if hot[seqBefore] {
		t.Fatalf("row one second before the cutoff must be archived")
	}
}

// TestMove_Manifest — the move: hot rows to .jsonl.gz + manifest, and the
// manifest's sha256 verifies against the archive bytes on disk.
func TestMove_Manifest(t *testing.T) {
	db := newTestDB(t)
	s1, s2 := seedEligible(t, db, "done")

	rep, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if len(rep.Archives) != 1 {
		t.Fatalf("archives = %v, want exactly one file", rep.Archives)
	}
	path := rep.Archives[0]
	name := filepath.Base(path)
	want := "t.db.archive-2026-11-01.jsonl.gz" // UTC date of testNow
	if name != want {
		t.Fatalf("archive name = %q, want %q (db name incl. .db + UTC date)", name, want)
	}

	// Manifest sidecar: fields + sha256 of the gzipped bytes.
	meta, err := readMeta(path + ".meta.json")
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if meta.SourceDB != "t.db" {
		t.Fatalf("manifest source_db = %q, want t.db", meta.SourceDB)
	}
	if meta.Rows != 2 {
		t.Fatalf("manifest rows = %d, want 2", meta.Rows)
	}
	if meta.PerBoard["d4"] != [2]int64{s1, s2} {
		t.Fatalf("manifest per_board d4 = %v, want [%d %d]", meta.PerBoard["d4"], s1, s2)
	}
	if _, err := time.Parse(time.RFC3339Nano, meta.CreatedAt); err != nil {
		t.Fatalf("manifest created_at %q: %v", meta.CreatedAt, err)
	}
	sum, err := sha256File(path)
	if err != nil {
		t.Fatalf("sha256 file: %v", err)
	}
	if hex.EncodeToString(sum[:]) != meta.SHA256 {
		t.Fatalf("manifest sha256 = %s, file says %x", meta.SHA256, sum)
	}

	// Archive content: two canonical rows, seqs in order, task key
	// resolved, data as an object.
	rows, _, err := readArchive(path)
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("archive rows = %d, want 2", len(rows))
	}
	for i, want := range []int64{s1, s2} {
		if rows[i].Seq != want {
			t.Fatalf("archive row %d seq = %d, want %d", i, rows[i].Seq, want)
		}
		if rows[i].Board != "d4" || rows[i].TaskKey == nil || *rows[i].TaskKey != "d4-1" {
			t.Fatalf("archive row %d: board/key = %q/%v", i, rows[i].Board, rows[i].TaskKey)
		}
		if _, ok := rows[i].Data.(map[string]any); !ok {
			t.Fatalf("archive row %d data must be a JSON object: %T", i, rows[i].Data)
		}
	}

	// The hot table lost exactly those rows.
	hot := hotSet(t, db)
	if hot[s1] || hot[s2] {
		t.Fatalf("hot delete did not remove the archived seqs")
	}
}

// TestSameDayCollision — a second compaction the same day gets -2, never
// an overwrite.
func TestSameDayCollision(t *testing.T) {
	db := newTestDB(t)
	seedEligible(t, db, "done")
	first, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("compact 1: %v", err)
	}
	// New candidates on the same day: another closed task.
	id := createTask(t, db, "d4", "d4-2", "done")
	_ = appendEvent(t, db, "d4", &id, "task_created", testNow.Add(-40*24*time.Hour))
	second, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("compact 2: %v", err)
	}
	if len(second.Archives) != 1 {
		t.Fatalf("second pass archives = %v, want one new file", second.Archives)
	}
	if filepath.Base(second.Archives[0]) == filepath.Base(first.Archives[0]) {
		t.Fatalf("second pass overwrote the first archive: %s", second.Archives[0])
	}
	if got := archiveFiles(t, db); len(got) != 2 {
		t.Fatalf("archive files = %v, want 2", got)
	}
	if _, err := Verify(ctx(), db, ""); err != nil {
		t.Fatalf("verify with two same-day archives: %v", err)
	}
}

// TestVerifyFailure_LeavesHotIntact — the injected verify failure: the
// hot rows survive, and no archive file is left behind.
func TestVerifyFailure_LeavesHotIntact(t *testing.T) {
	db := newTestDB(t)
	s1, s2 := seedEligible(t, db, "done")
	before := hotSet(t, db)

	orig := verifyArchiveFromDisk
	verifyArchiveFromDisk = func(string, Manifest, []store.RetentionCandidate) error {
		return errors.New("injected verify failure")
	}
	t.Cleanup(func() { verifyArchiveFromDisk = orig })

	_, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err == nil {
		t.Fatalf("injected verify failure must surface as an error")
	}
	if !strings.Contains(err.Error(), "injected verify failure") {
		t.Fatalf("error must carry the injected cause: %v", err)
	}
	// Hot rows INTACT.
	after := hotSet(t, db)
	if len(after) != len(before) || !after[s1] || !after[s2] {
		t.Fatalf("hot rows must survive a failed verify (before %d, after %d)", len(before), len(after))
	}
	// No archive file left behind.
	if got := archiveFiles(t, db); len(got) != 0 {
		t.Fatalf("a failed verify must delete its own archive, left: %v", got)
	}
	if _, err := ListArchives(db); err != nil {
		t.Fatalf("list archives after cleanup: %v", err)
	}
}

// TestIdempotency — the second pass archives 0 rows and writes nothing.
func TestIdempotency(t *testing.T) {
	db := newTestDB(t)
	seedEligible(t, db, "done")
	first, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if first.Archived != 2 {
		t.Fatalf("first pass archived = %d, want 2", first.Archived)
	}
	second, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if second.Archived != 0 || second.Candidates != 0 || len(second.Archives) != 0 {
		t.Fatalf("second pass must archive nothing: %+v", second)
	}
	if got := archiveFiles(t, db); len(got) != 1 {
		t.Fatalf("archive files = %v, want still 1", got)
	}
}

// TestReplayGapless — the archive-aware 1..max gate passes across the
// boundary, with the right totals.
func TestReplayGapless(t *testing.T) {
	db := newTestDB(t)
	seedEligible(t, db, "done")
	// Extra hot rows (board-level + a fresh task) after the archive point.
	seqBoard := appendEvent(t, db, "d4", nil, "board_event", testNow)
	id := createTask(t, db, "d4", "d4-2", "ready")
	seqFresh := appendEvent(t, db, "d4", &id, "task_created", testNow)

	rep, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if rep.Archived != 2 {
		t.Fatalf("compact archived = %d, want 2", rep.Archived)
	}

	v, err := Verify(ctx(), db, "")
	if err != nil {
		t.Fatalf("verify across the boundary: %v", err)
	}
	max := int64(seqFresh)
	if seqBoard > max {
		max = seqBoard
	}
	// The compaction audit marker (LIA-260) takes the next seq after the
	// archive point, and it stays hot (board-level rows are never
	// candidates).
	max++
	if v.Max != max {
		t.Fatalf("verify max = %d, want %d", v.Max, max)
	}
	if v.Hot != 3 || v.Archived != 2 || v.Archives != 1 {
		t.Fatalf("verify totals = hot %d + archived %d across %d archive(s), want 3 + 2 across 1", v.Hot, v.Archived, v.Archives)
	}
	if v.PerBoard["d4"] != 4 {
		t.Fatalf("per-board d4 = %d, want 4 (all rows, hot + archived)", v.PerBoard["d4"])
	}

	// The board-scoped report line (the check itself stays global).
	vb, err := Verify(ctx(), db, "d4")
	if err != nil {
		t.Fatalf("verify scoped: %v", err)
	}
	if len(vb.PerBoard) != 1 || vb.PerBoard["d4"] != 4 {
		t.Fatalf("scoped per-board = %v, want d4:4", vb.PerBoard)
	}
}

// TestReplay_Empty — no events at all: trivially gapless.
func TestReplay_Empty(t *testing.T) {
	db := newTestDB(t)
	v, err := Verify(ctx(), db, "")
	if err != nil {
		t.Fatalf("verify on an empty db: %v", err)
	}
	if v.Max != 0 || v.Hot != 0 || v.Archived != 0 {
		t.Fatalf("empty verify = %+v, want all zeros", v)
	}
}

// TestVerify_Gap — a deleted NEWEST hot row (simulated corruption) is
// caught by the tail check: the 1..max union is untouched (max is derived
// from what exists), so the seq high-water counter is what detects it.
func TestVerify_Gap(t *testing.T) {
	db := newTestDB(t)
	seedEligible(t, db, "done")
	if _, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour); err != nil {
		t.Fatalf("compact: %v", err)
	}
	// A fresh hot row, then delete it: the union still reaches seq 3 (the
	// compaction audit marker is hot), but the high-water mark says 4 was
	// allocated.
	id := createTask(t, db, "d4", "d4-2", "ready")
	seq := appendEvent(t, db, "d4", &id, "task_created", testNow)
	if seq != 4 {
		t.Fatalf("newest seq = %d, want 4 (the counter must not reuse archived seqs)", seq)
	}
	if _, err := db.ExecContext(ctx(), `DELETE FROM events WHERE seq = ?`, seq); err != nil {
		t.Fatalf("delete: %v", err)
	}
	_, err := Verify(ctx(), db, "")
	if err == nil || !strings.Contains(err.Error(), "gap at tail") {
		t.Fatalf("verify must report the lost tail (seq %d), got: %v", seq, err)
	}
}

// TestVerify_GapMid — a deleted row in the MIDDLE of the union is caught
// by the plain 1..max coverage check.
func TestVerify_GapMid(t *testing.T) {
	db := newTestDB(t)
	// Three hot rows, no compaction: 1..3 all hot.
	createBoard(t, db, "d4")
	id := createTask(t, db, "d4", "d4-1", "done")
	_ = appendEvent(t, db, "d4", &id, "task_created", testNow.Add(-time.Hour))
	seqMid := appendEvent(t, db, "d4", &id, "move", testNow.Add(-30*time.Minute))
	_ = appendEvent(t, db, "d4", &id, "note", testNow)
	if _, err := db.ExecContext(ctx(), `DELETE FROM events WHERE seq = ?`, seqMid); err != nil {
		t.Fatalf("delete: %v", err)
	}
	_, err := Verify(ctx(), db, "")
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("gap at seq %d", seqMid)) {
		t.Fatalf("verify must report the gap at seq %d, got: %v", seqMid, err)
	}
}

// TestVerify_CorruptArchive — a byte flipped in the archive is caught by
// the sha256 re-check (the manifest is re-read from disk too).
func TestVerify_CorruptArchive(t *testing.T) {
	db := newTestDB(t)
	seedEligible(t, db, "done")
	rep, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	path := rep.Archives[0]
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	b[len(b)/2] ^= 0x01 // flip a bit mid-file
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("corrupt archive: %v", err)
	}
	_, err = Verify(ctx(), db, "")
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("verify must report the sha mismatch, got: %v", err)
	}
}

// TestVerify_Overlap — a hand-crafted archive duplicating a HOT seq is
// caught: the manifest is honest about its own file, yet the union
// overlaps.
func TestVerify_Overlap(t *testing.T) {
	db := newTestDB(t)
	createBoard(t, db, "d4")
	id := createTask(t, db, "d4", "d4-1", "done")
	seq := appendEvent(t, db, "d4", &id, "task_created", testNow) // stays hot

	path := filepath.Join(filepath.Dir(db.Path), "t.db.archive-2020-01-01.jsonl.gz")
	ae := archiveEvent{
		Seq: seq, Board: "d4", TaskID: &id, Kind: "task_created",
		Actor: "setup", Data: map[string]any{}, At: testNow,
	}
	taskKey := "d4-1"
	ae.TaskKey = &taskKey
	if err := writeGzipFile(path, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(ae)
	}); err != nil {
		t.Fatalf("write fake archive: %v", err)
	}
	sum, err := sha256File(path)
	if err != nil {
		t.Fatalf("sha: %v", err)
	}
	m := Manifest{
		CreatedAt: "2020-01-01T00:00:00Z",
		SourceDB:  "t.db",
		Rows:      1,
		PerBoard:  map[string][2]int64{"d4": {seq, seq}},
		SHA256:    hex.EncodeToString(sum[:]),
	}
	mb, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(path+".meta.json", append(mb, '\n'), 0o644); err != nil {
		t.Fatalf("write fake meta: %v", err)
	}
	_, err = Verify(ctx(), db, "")
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("overlap at seq %d", seq)) {
		t.Fatalf("verify must report the overlap at seq %d, got: %v", seq, err)
	}
}

// TestZeroRetentionNoop — retention <= 0: zero behavior change (the
// --retention 0d regression gate): no candidates, no files, nothing
// touched.
func TestZeroRetentionNoop(t *testing.T) {
	db := newTestDB(t)
	seedEligible(t, db, "done")
	before := hotSet(t, db)
	beforeFiles := archiveFiles(t, db)

	for _, zero := range []time.Duration{0, -time.Hour} {
		rep, err := Compact(ctx(), db, testNow, "", zero)
		if err != nil {
			t.Fatalf("compact(%v): %v", zero, err)
		}
		if rep.Candidates != 0 || rep.Archived != 0 || len(rep.Archives) != 0 {
			t.Fatalf("compact(%v) must be a no-op: %+v", zero, rep)
		}
	}
	if got := hotSet(t, db); len(got) != len(before) {
		t.Fatalf("hot rows changed by a zero-retention pass")
	}
	if got := archiveFiles(t, db); len(got) != len(beforeFiles) {
		t.Fatalf("archive files changed by a zero-retention pass: %v -> %v", beforeFiles, got)
	}
}

// TestBoardScope — compact --board: only the named board is touched; an
// unknown board is refused.
func TestBoardScope(t *testing.T) {
	db := newTestDB(t)
	old := testNow.Add(-40 * 24 * time.Hour)
	createBoard(t, db, "a")
	createBoard(t, db, "b")
	idA := createTask(t, db, "a", "a-1", "done")
	seqA := appendEvent(t, db, "a", &idA, "task_created", old)
	idB := createTask(t, db, "b", "b-1", "done")
	seqB := appendEvent(t, db, "b", &idB, "task_created", old)

	rep, err := Compact(ctx(), db, testNow, "a", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("compact --board a: %v", err)
	}
	if rep.Archived != 1 || rep.PerBoard["a"] != 1 {
		t.Fatalf("board-scoped compact = %+v, want only board a's 1 row", rep)
	}
	hot := hotSet(t, db)
	if hot[seqA] {
		t.Fatalf("board a's old event must be archived")
	}
	if !hot[seqB] {
		t.Fatalf("board b's old event must stay hot (scoped pass)")
	}
	if _, err := Verify(ctx(), db, ""); err != nil {
		t.Fatalf("verify after scoped compact: %v", err)
	}

	if _, err := Compact(ctx(), db, testNow, "ghost", 30*24*time.Hour); err == nil {
		t.Fatalf("compact on an unknown board must fail")
	}
}

// TestCompactAuditEvent — the compaction audit marker (M7 §4.5, LIA-260):
// a pass that archives rows appends exactly one retention-compact event —
// a global audit row (board "", task_id nil, actor board-retention) —
// carrying the row count, the archived seq range, the per-board breakdown,
// and the archive file name pinned by the sha256 of its gzipped bytes.
// A zero-row pass appends nothing.
func TestCompactAuditEvent(t *testing.T) {
	db := newTestDB(t)
	s1, s2 := seedEligible(t, db, "done")

	rep, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if rep.Archived != 2 {
		t.Fatalf("archived = %d, want 2", rep.Archived)
	}

	evs, err := store.ListEvents(ctx(), db, "", 0, 1000)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var compact []store.Event
	for _, e := range evs {
		if e.Kind == string(model.EventRetentionCompact) {
			compact = append(compact, *e)
		}
	}
	if len(compact) != 1 {
		t.Fatalf("retention-compact events = %d, want 1", len(compact))
	}
	ev := compact[0]
	if ev.Board != "" {
		t.Errorf("board = %q, want global (\"\")", ev.Board)
	}
	if ev.TaskID != nil {
		t.Errorf("task_id = %d, want nil", *ev.TaskID)
	}
	if ev.Actor != model.RetentionActor {
		t.Errorf("actor = %q, want %q", ev.Actor, model.RetentionActor)
	}

	var d compactEventData
	if err := json.Unmarshal([]byte(ev.DataJSON), &d); err != nil {
		t.Fatalf("unmarshal data: %v", err)
	}
	if d.Rows != 2 {
		t.Errorf("rows = %d, want 2", d.Rows)
	}
	if d.SeqMin != s1 || d.SeqMax != s2 {
		t.Errorf("seq range = [%d,%d], want [%d,%d]", d.SeqMin, d.SeqMax, s1, s2)
	}
	if d.Boards["d4"] != 2 {
		t.Errorf("boards = %v, want d4:2", d.Boards)
	}
	if len(d.Archives) != 1 {
		t.Fatalf("archives = %+v, want exactly one", d.Archives)
	}
	if d.Archives[0].File != filepath.Base(rep.Archives[0]) {
		t.Errorf("archive file = %q, want %q", d.Archives[0].File, filepath.Base(rep.Archives[0]))
	}
	sum, err := sha256File(rep.Archives[0])
	if err != nil {
		t.Fatalf("sha256 file: %v", err)
	}
	if d.Archives[0].SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("archive sha256 = %s, file says %x", d.Archives[0].SHA256, sum)
	}

	// A zero-row pass appends nothing: no event after this point, and
	// the gapless replay still passes with the audit row present.
	second, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if second.Archived != 0 {
		t.Fatalf("second pass archived = %d, want 0", second.Archived)
	}
	evs2, err := store.ListEvents(ctx(), db, "", ev.Seq, 1000)
	if err != nil {
		t.Fatalf("list events 2: %v", err)
	}
	if len(evs2) != 0 {
		t.Fatalf("a zero-row pass must append nothing, got %+v", evs2)
	}
	if _, err := Verify(ctx(), db, ""); err != nil {
		t.Fatalf("verify with the audit event present: %v", err)
	}
}

// TestCompactAuditEventWriteFailure: the rows are archived and hot-deleted
// before the marker write, so a failed marker write cannot be rolled back —
// Compact must fail the pass loudly instead of returning a clean report.
// The trigger aborts the marker's INSERT only (kind = retention-compact);
// the archived rows insert normally.
func TestCompactAuditEventWriteFailure(t *testing.T) {
	db := newTestDB(t)
	seedEligible(t, db, "done")

	_, err := db.Exec(`CREATE TRIGGER no_marker
		BEFORE INSERT ON events
		WHEN NEW.kind = 'retention-compact'
		BEGIN SELECT RAISE(ABORT, 'marker write blocked for test'); END`)
	if err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	_, err = Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err == nil || !strings.Contains(err.Error(), "marker write blocked for test") {
		t.Fatalf("compact err = %v, want the blocked marker write to surface", err)
	}

	evs, err := store.ListEvents(ctx(), db, "", 0, 1000)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	for _, e := range evs {
		if e.Kind == string(model.EventRetentionCompact) {
			t.Fatalf("marker present despite the failed write: seq %d", e.Seq)
		}
	}
}

// TestCompactNamesBoard — the job log's board context (G5, LIA-263):
// a per-board retention failure must name its board in the error, so
// the job's log line is debuggable from the log alone.
func TestCompactNamesBoard(t *testing.T) {
	db := newTestDB(t)
	createBoard(t, db, "rt")

	// An unreadable workflow JSON: the board's tick must refuse —
	// and the refusal must carry the board key.
	if err := store.WriteTx(ctx(), db, func(tx *sql.Tx) error {
		return store.SetBoardWorkflow(ctx(), tx, "rt", "{not-json")
	}); err != nil {
		t.Fatalf("corrupt workflow: %v", err)
	}

	_, err := Compact(ctx(), db, testNow, "", 30*24*time.Hour)
	if err == nil {
		t.Fatal("compact must fail on an unreadable workflow")
	}
	if !strings.Contains(err.Error(), "rt") {
		t.Fatalf("compact error must name the failing board %q: %v", "rt", err)
	}
}
