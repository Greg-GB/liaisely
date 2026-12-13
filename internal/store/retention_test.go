// SPDX-License-Identifier: AGPL-3.0-only

// retention_test.go — the LIA-421 store pins: the retention/compaction
// layer (retention.go) was entirely untested. These tests pin the
// candidate-selection law (strictly older at second precision, end-role,
// no live claim), the hot-delete law (one transaction, chunked over 500,
// the count is the truth), the high-water law (the counter survives
// compaction — it is the replay baseline, not the hot max), and the
// line's item (3): compaction PRESERVES gapless replay under write load
// — the union of archived seqs and the hot log is always exactly 1..max.
package store_test

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// seedRetentionBoard builds a board with three tasks through the engine:
// T1 (done — end role), T2 (ready — active), T3 (done but carrying a
// claim — the no-live-claim law's case, forced with a direct column
// write because the engine never holds a claim on an end-role row).
func seedRetentionBoard(t *testing.T, db *store.DB) (string, [3]string) {
	t.Helper()
	ctx := context.Background()
	core := logic.New(db)
	board, err := core.CreateBoard(ctx, model.BoardSpec{Name: "Retention", Key: "ret", Prefix: "R", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	var keys [3]string
	for _, title := range []string{"T1", "T2", "T3"} {
		if _, err := core.CreateTask(ctx, board.Key, model.TaskSpec{Title: title, Priority: 2}, "op"); err != nil {
			t.Fatalf("create task %s: %v", title, err)
		}
	}
	all, err := store.AllTasks(ctx, db, board.Key)
	if err != nil {
		t.Fatalf("all tasks: %v", err)
	}
	for i := range all {
		keys[i] = all[i].Key
	}
	if _, err := core.MoveTask(ctx, board.Key, keys[0], "done", "retention fixture", nil, "op"); err != nil {
		t.Fatalf("move T1 done: %v", err)
	}
	if _, err := core.MoveTask(ctx, board.Key, keys[1], "ready", "", nil, "op"); err != nil {
		t.Fatalf("move T2 ready: %v", err)
	}
	if _, err := core.MoveTask(ctx, board.Key, keys[2], "done", "retention fixture", nil, "op"); err != nil {
		t.Fatalf("move T3 done: %v", err)
	}
	// Force the no-live-claim case: T3 is end-role yet still carries a
	// claim expiry (the engine would never produce this shape; the
	// candidate law must still exclude it).
	if _, err := db.ExecContext(ctx,
		`UPDATE tasks SET claim_expires_at = ? WHERE key = ?`,
		time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano), keys[2]); err != nil {
		t.Fatalf("force T3 claim: %v", err)
	}
	return board.Key, keys
}

// backdateTasks sets a task's events to a fixed past instant (fixture
// control: the candidate cutoff is relative, the seeded events are not).
func backdateTasks(t *testing.T, db *store.DB, at time.Time, keys ...string) {
	t.Helper()
	ctx := context.Background()
	q := `UPDATE events SET at = ? WHERE task_id IN (SELECT id FROM tasks WHERE key IN (`
	for i := range keys {
		if i > 0 {
			q += ", "
		}
		q += "?"
	}
	q += `))`
	args := []any{at.UTC().Format(time.RFC3339Nano)}
	for _, k := range keys {
		args = append(args, k)
	}
	if _, err := db.ExecContext(ctx, q, args...); err != nil {
		t.Fatalf("backdate: %v", err)
	}
}

// TestSelectRetentionCandidates — the candidate law: strictly older than
// the cutoff (second precision), end-role (the workflow's end statuses),
// no live claim; seq ascending; task keys resolved; board-level events
// (task_id NULL) are not candidates (the task join excludes them).
func TestSelectRetentionCandidates(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/ret.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	board, keys := seedRetentionBoard(t, db)
	cutoff := time.Now().UTC()
	// T1 (done) old; T2 (ready) old too (excluded by role);
	// T3 (done, claimed) old (excluded by the live claim).
	backdateTasks(t, db, cutoff.Add(-48*time.Hour), keys[0], keys[1], keys[2])
	// One fresh event on T1 after the backdate: a new comment keeps the
	// recent half of the task alive — only the OLD events are candidates.
	core := logic.New(db)
	if _, err := core.AddComment(ctx, board, keys[0], "fresh", "", "op"); err != nil {
		t.Fatalf("fresh comment: %v", err)
	}

	cands, err := store.SelectRetentionCandidates(ctx, db, board, []string{"done", "cancelled"}, cutoff)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	// Expectation: exactly T1's events strictly older than the cutoff.
	all, err := store.ListEvents(ctx, db, board, 0, 100000)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var wantSeqs []int64
	for _, e := range all {
		if e.TaskKey != nil && *e.TaskKey == keys[0] && e.At.Before(cutoff) {
			wantSeqs = append(wantSeqs, e.Seq)
		}
	}
	if len(wantSeqs) == 0 {
		t.Fatalf("fixture broken: no old T1 events below the cutoff")
	}
	if len(cands) != len(wantSeqs) {
		t.Fatalf("candidates = %d (%v), want %d (%v) — T2 (active) and T3 (claimed) must be excluded", len(cands), cands, len(wantSeqs), wantSeqs)
	}
	for i, c := range cands {
		if c.Seq != wantSeqs[i] {
			t.Fatalf("candidate %d seq = %d, want %d (seq ascending)", i, c.Seq, wantSeqs[i])
		}
		if c.Board != board {
			t.Fatalf("candidate %d board = %q, want %q", i, c.Board, board)
		}
		if c.TaskKey != keys[0] {
			t.Fatalf("candidate %d task key = %q, want %q (resolved from the task id)", i, c.TaskKey, keys[0])
		}
	}

	// Strictness: an event at exactly the cutoff second is not a
	// candidate (strftime('%s') compares at second precision).
	ev0 := cands[0]
	if _, err := db.ExecContext(ctx, `UPDATE events SET at = ? WHERE seq = ?`,
		cutoff.UTC().Format(time.RFC3339Nano), ev0.Seq); err != nil {
		t.Fatalf("bump at: %v", err)
	}
	cands2, err := store.SelectRetentionCandidates(ctx, db, board, []string{"done", "cancelled"}, cutoff)
	if err != nil {
		t.Fatalf("re-select: %v", err)
	}
	if len(cands2) != len(cands)-1 {
		t.Fatalf("after bumping one event to the cutoff: candidates = %d, want %d (strictly older)", len(cands2), len(cands)-1)
	}
	for _, c := range cands2 {
		if c.Seq == ev0.Seq {
			t.Fatalf("the event at exactly the cutoff is still a candidate")
		}
	}

	// An empty end-status list returns no candidates (the law's refusal).
	none, err := store.SelectRetentionCandidates(ctx, db, board, nil, cutoff)
	if err != nil {
		t.Fatalf("select (no end statuses): %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("candidates = %d with an empty end-status list, want 0", len(none))
	}
}

// TestDeleteEventsBySeq — the hot-delete law: one transaction, the
// count is the truth, chunking over the 500-seq boundary, and the high
// water survives the delete.
func TestDeleteEventsBySeq(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/del.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	board, keys := seedRetentionBoard(t, db)
	// 1200 events on T2 (well over the 500500-per-chunk boundary) — raw fixture
	// insert: this test is about the delete path, not the engine's
	// write path.
	const n = 1200
	{
		id, err := taskID(ctx, db, keys[1])
		if err != nil {
			t.Fatalf("task id: %v", err)
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		at := time.Now().UTC().Format(time.RFC3339Nano)
		for i := 0; i < n; i++ {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO events (board, task_id, kind, actor, data_json, at) VALUES (?, ?, 'comment', 'op', ?, ?)`,
				board, id, `{"body":"fixture"}`, at); err != nil {
				t.Fatalf("insert %d: %v", i, err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}
	seqs, err := store.HotSeqs(ctx, db, board)
	if err != nil {
		t.Fatalf("hot seqs: %v", err)
	}
	if len(seqs) < n {
		t.Fatalf("hot seqs = %d, want at least %d", len(seqs), n)
	}
	highBefore, err := store.SeqHighWater(ctx, db)
	if err != nil {
		t.Fatalf("high water: %v", err)
	}

	// Delete the fixture's 1200 (the newest seqs; the engine events have
	// lower seqs and stay hot).
	toDelete := seqs[len(seqs)-n:]
	got, err := store.DeleteEventsBySeq(ctx, db, toDelete)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got != n {
		t.Fatalf("deleted = %d, want %d (the count is the truth)", got, n)
	}
	after, err := store.HotSeqs(ctx, db, board)
	if err != nil {
		t.Fatalf("hot seqs after: %v", err)
	}
	if len(after) != len(seqs)-n {
		t.Fatalf("hot seqs after delete = %d, want %d", len(after), len(seqs)-n)
	}
	// The high water is the replay baseline: it does not fall.
	highAfter, err := store.SeqHighWater(ctx, db)
	if err != nil {
		t.Fatalf("high water after: %v", err)
	}
	if highAfter != highBefore {
		t.Fatalf("high water changed across compaction: %d -> %d (the counter must survive)", highBefore, highAfter)
	}

	// A seq that is not in the hot log deletes nothing.
	ghost, err := store.DeleteEventsBySeq(ctx, db, []int64{highBefore + 1})
	if err != nil {
		t.Fatalf("delete ghost: %v", err)
	}
	if ghost != 0 {
		t.Fatalf("deleted = %d for a missing seq, want 0", ghost)
	}
	// An empty list is a no-op, not an error.
	zero, err := store.DeleteEventsBySeq(ctx, db, nil)
	if err != nil {
		t.Fatalf("delete empty: %v", err)
	}
	if zero != 0 {
		t.Fatalf("deleted = %d for an empty list, want 0", zero)
	}
}

func taskID(ctx context.Context, db *store.DB, key string) (int64, error) {
	var id int64
	err := db.QueryRowContext(ctx, `SELECT id FROM tasks WHERE key = ?`, key).Scan(&id)
	return id, err
}

// TestSeqHighWater — a fresh DB reports zero; after writes the high
// water is the max allocated seq (with nothing deleted, it equals the
// hot max).
func TestSeqHighWater(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/shw.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if hw, err := store.SeqHighWater(ctx, db); err != nil {
		t.Fatalf("fresh high water: %v", err)
	} else if hw != 0 {
		t.Fatalf("fresh DB high water = %d, want 0", hw)
	}
	core := logic.New(db)
	board, err := core.CreateBoard(ctx, model.BoardSpec{Name: "HW", Key: "hw", Prefix: "H", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	if _, err := core.CreateTask(ctx, board.Key, model.TaskSpec{Title: "T"}, "op"); err != nil {
		t.Fatalf("create task: %v", err)
	}
	hw, err := store.SeqHighWater(ctx, db)
	if err != nil {
		t.Fatalf("high water: %v", err)
	}
	hot, err := store.HotSeqs(ctx, db, "")
	if err != nil {
		t.Fatalf("hot seqs: %v", err)
	}
	if hw == 0 || len(hot) == 0 || hw != hot[len(hot)-1] {
		t.Fatalf("high water = %d, hot max = %v; with nothing deleted they must agree", hw, hot)
	}
}

// TestHotSeqsAndCounts — global vs per-board seq sets and per-board
// counts (all and scoped).
func TestHotSeqsAndCounts(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/hot.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	core := logic.New(db)
	b1, err := core.CreateBoard(ctx, model.BoardSpec{Name: "B1", Key: "b1", Prefix: "A", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create b1: %v", err)
	}
	b2, err := core.CreateBoard(ctx, model.BoardSpec{Name: "B2", Key: "b2", Prefix: "B", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create b2: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := core.CreateTask(ctx, b1.Key, model.TaskSpec{Title: "T1"}, "op"); err != nil {
			t.Fatalf("create task: %v", err)
		}
		if _, err := core.CreateTask(ctx, b2.Key, model.TaskSpec{Title: "T2"}, "op"); err != nil {
			t.Fatalf("create task: %v", err)
		}
	}
	all, err := store.HotSeqs(ctx, db, "")
	if err != nil {
		t.Fatalf("hot seqs (all): %v", err)
	}
	if !sort.SliceIsSorted(all, func(i, j int) bool { return all[i] < all[j] }) {
		t.Fatalf("hot seqs not ascending: %v", all)
	}
	s1, err := store.HotSeqs(ctx, db, b1.Key)
	if err != nil {
		t.Fatalf("hot seqs b1: %v", err)
	}
	s2, err := store.HotSeqs(ctx, db, b2.Key)
	if err != nil {
		t.Fatalf("hot seqs b2: %v", err)
	}
	if len(s1) == 0 || len(s2) == 0 || len(s1)+len(s2) != len(all) {
		t.Fatalf("per-board split disagrees with the global set: b1=%d b2=%d all=%d", len(s1), len(s2), len(all))
	}
	counts, err := store.HotBoardCounts(ctx, db, "")
	if err != nil {
		t.Fatalf("counts (all): %v", err)
	}
	if counts[b1.Key] != len(s1) || counts[b2.Key] != len(s2) {
		t.Fatalf("counts = %v, want b1=%d b2=%d", counts, len(s1), len(s2))
	}
	only1, err := store.HotBoardCounts(ctx, db, b1.Key)
	if err != nil {
		t.Fatalf("counts (b1): %v", err)
	}
	if len(only1) != 1 || only1[b1.Key] != len(s1) {
		t.Fatalf("scoped counts = %v, want only b1=%d", only1, len(s1))
	}
}

// TestCompactionGaplessReplayUnderWrites — the line's item (3): while a
// writer goroutine drives live traffic, the compaction cycle (select
// candidates, capture them — the test IS the archive — hot-delete)
// leaves the union of archived seqs and the hot log exactly 1..max: no
// gaps, no overlap, and the writer's new seqs continue without reuse.
func TestCompactionGaplessReplayUnderWrites(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/gap.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	board, keys := seedRetentionBoard(t, db)

	// The writer: live comment traffic on the active row.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		core := logic.New(db)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := core.AddComment(ctx, board, keys[1], "live", "", "op"); err != nil {
				t.Errorf("writer: %v", err)
				return
			}
		}
	}()

	// Backdate the done row's events, then run the compaction cycle.
	cutoff := time.Now().UTC().Add(10 * time.Second)
	backdateTasks(t, db, cutoff.Add(-48*time.Hour), keys[0])
	cands, err := store.SelectRetentionCandidates(ctx, db, board, []string{"done", "cancelled"}, cutoff)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(cands) == 0 {
		t.Fatalf("no candidates in the compaction fixture")
	}
	// The archive step: the capture. The law under test is that the hot
	// delete removes nothing the capture does not hold.
	archive := make(map[int64]store.Event, len(cands))
	for _, c := range cands {
		full, err := store.GetEventBySeq(ctx, db, c.Seq)
		if err != nil {
			t.Fatalf("capture seq %d: %v", c.Seq, err)
		}
		archive[c.Seq] = *full
	}
	var seqs []int64
	for s := range archive {
		seqs = append(seqs, s)
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	if got, err := store.DeleteEventsBySeq(ctx, db, seqs); err != nil {
		t.Fatalf("delete: %v", err)
	} else if got != len(seqs) {
		t.Fatalf("deleted = %d, want %d (the archive contract: exact match)", got, len(seqs))
	}
	// Let the writer keep running past the delete (the write load the
	// law must survive), then stop it.
	time.Sleep(150 * time.Millisecond)
	close(stop)
	wg.Wait()

	// Gaplessness: archived seqs + hot seqs = exactly 1..max.
	hot, err := store.HotSeqs(ctx, db, board)
	if err != nil {
		t.Fatalf("hot seqs: %v", err)
	}
	high, err := store.SeqHighWater(ctx, db)
	if err != nil {
		t.Fatalf("high water: %v", err)
	}
	if high == 0 || len(hot) == 0 || hot[len(hot)-1] != high {
		t.Fatalf("hot max %v != high water %d (the newest events must be hot)", hot, high)
	}
	seen := make(map[int64]bool, len(hot)+len(seqs))
	for _, s := range hot {
		if seen[s] {
			t.Fatalf("seq %d is in both the hot log and the archive (overlap)", s)
		}
		seen[s] = true
	}
	for _, s := range seqs {
		if seen[s] {
			t.Fatalf("seq %d is in both the hot log and the archive (overlap)", s)
		}
		seen[s] = true
	}
	if len(seen) != int(high) {
		t.Fatalf("union of hot and archived seqs = %d entries for high water %d: gapless replay requires exactly 1..max", len(seen), high)
	}
	for s := int64(1); s <= high; s++ {
		if !seen[s] {
			t.Fatalf("seq %d is missing from both the hot log and the archive: replay has a gap", s)
		}
	}
	// The capture survived intact: every selected candidate is fully
	// readable from the capture (the archive's read path).
	if len(archive) != len(cands) {
		t.Fatalf("capture holds %d events, selected %d", len(archive), len(cands))
	}
}
