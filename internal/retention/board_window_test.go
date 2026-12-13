// SPDX-License-Identifier: AGPL-3.0-only

// board_window_test.go — M13, LIA-338: the per-board event retention
// window. The board's own value (set at create, seconds) wins when > 0;
// 0 = inherit the caller's window (the server's --retention flag) —
// byte-for-byte the pre-LIA-338 behaviour. One test per acceptance:
// the two-board accept/refuse, the fallback with a windowed sibling,
// and the window that WIDENS past the fallback (the board's value
// replaces the fallback, it does not clamp it).
package retention

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// createBoardWith is createBoard with an explicit per-board retention
// window (seconds; 0 = inherit).
func createBoardWith(t *testing.T, db *store.DB, key string, retention int64) {
	t.Helper()
	wf, err := json.Marshal(model.W1Default)
	if err != nil {
		t.Fatalf("marshal workflow: %v", err)
	}
	if err := store.WriteTx(ctx(), db, func(tx *sql.Tx) error {
		_, err := store.CreateBoard(ctx(), tx, key, "Test "+key, "TST", string(wf), 0, retention, false, 0, 0, testNow)
		return err
	}); err != nil {
		t.Fatalf("create board %s: %v", key, err)
	}
}

// compactEvent is the latest retention-compact marker in the hot set
// (there is at most one per pass; the pass under test writes it last).
func compactEvent(t *testing.T, db *store.DB) store.Event {
	t.Helper()
	var found store.Event
	for s := range hotSet(t, db) {
		ev, err := store.GetEventBySeq(ctx(), db, s)
		if err != nil {
			t.Fatalf("get event %d: %v", s, err)
		}
		if ev.Kind == string(model.EventRetentionCompact) {
			found = *ev
		}
	}
	if found.Seq == 0 {
		t.Fatal("no retention-compact event in the hot set")
	}
	return found
}

// TestPerBoardRetentionWindow — the acceptance: two boards, one pass.
// A board created with a 1h window archives its 3-day-old events; the
// other board (no field, 0 = inherit) keeps its 3-day-old events under
// the 7d fallback. The compact event carries the compacted board's key.
func TestPerBoardRetentionWindow(t *testing.T) {
	db := newTestDB(t)
	createBoardWith(t, db, "short", 3600) // 1h window
	createBoardWith(t, db, "long", 0)     // inherit

	threeDays := testNow.Add(-3 * 24 * time.Hour)
	shortID := createTask(t, db, "short", "s-1", "done")
	shortSeq := appendEvent(t, db, "short", &shortID, "task_created", threeDays)
	longID := createTask(t, db, "long", "l-1", "done")
	longSeq := appendEvent(t, db, "long", &longID, "task_created", threeDays)

	rep, err := Compact(ctx(), db, testNow, "", 7*24*time.Hour)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if rep.Archived != 1 {
		t.Fatalf("archived = %d, want 1 (only the 1h board's event): %+v", rep.Archived, rep)
	}
	if rep.PerBoard["short"] != 1 || len(rep.PerBoard) != 1 {
		t.Fatalf("per-board = %+v, want exactly {short: 1}", rep.PerBoard)
	}

	hot := hotSet(t, db)
	if hot[shortSeq] {
		t.Fatal("the 1h board must archive the 3-day-old event (older than its window)")
	}
	if !hot[longSeq] {
		t.Fatal("the inherit board must keep the 3-day-old event (inside the 7d fallback)")
	}

	// The compact event carries the board key it compacted.
	var data compactEventData
	if err := json.Unmarshal([]byte(compactEvent(t, db).DataJSON), &data); err != nil {
		t.Fatalf("compact event data: %v", err)
	}
	if data.Boards["short"] != 1 {
		t.Fatalf("the event must carry the compacted board's key: %+v", data.Boards)
	}
	if _, ok := data.Boards["long"]; ok {
		t.Fatalf("the inherit board (untouched) must not appear: %+v", data.Boards)
	}
}

// TestPerBoardRetentionFallback — a board WITHOUT a window still rides
// the fallback when its sibling carries its own: 40-day-old events are
// archived on BOTH (the 1h board and the 7d-inherit board) — the
// inherit path is byte-for-byte the pre-LIA-338 behaviour, even next to
// a windowed board.
func TestPerBoardRetentionFallback(t *testing.T) {
	db := newTestDB(t)
	createBoardWith(t, db, "short", 3600)
	createBoardWith(t, db, "long", 0)

	fortyDays := testNow.Add(-40 * 24 * time.Hour)
	shortID := createTask(t, db, "short", "s-1", "done")
	shortSeq := appendEvent(t, db, "short", &shortID, "task_created", fortyDays)
	longID := createTask(t, db, "long", "l-1", "done")
	longSeq := appendEvent(t, db, "long", &longID, "task_created", fortyDays)

	rep, err := Compact(ctx(), db, testNow, "", 7*24*time.Hour)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if rep.Archived != 2 {
		t.Fatalf("archived = %d, want 2 (both boards past their windows): %+v", rep.Archived, rep)
	}
	hot := hotSet(t, db)
	if hot[shortSeq] || hot[longSeq] {
		t.Fatal("both 40-day-old events must be archived")
	}
}

// TestPerBoardRetentionWiden — a board's own window can be WIDER than
// the fallback: the board's value replaces the fallback, it does not
// clamp it. A 30d-window board keeps its 10-day-old events while the
// 7d fallback (a sibling board's effective window) would not.
func TestPerBoardRetentionWiden(t *testing.T) {
	db := newTestDB(t)
	createBoardWith(t, db, "wide", 30*24*3600) // 30d window
	createBoardWith(t, db, "tight", 0)         // inherit the 7d fallback

	tenDays := testNow.Add(-10 * 24 * time.Hour)
	wideID := createTask(t, db, "wide", "w-1", "done")
	wideSeq := appendEvent(t, db, "wide", &wideID, "task_created", tenDays)
	tightID := createTask(t, db, "tight", "t-1", "done")
	tightSeq := appendEvent(t, db, "tight", &tightID, "task_created", tenDays)

	rep, err := Compact(ctx(), db, testNow, "", 7*24*time.Hour)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if rep.Archived != 1 || rep.PerBoard["tight"] != 1 {
		t.Fatalf("archived = %d, per-board = %+v (want only the inherit board): %+v",
			rep.Archived, rep.PerBoard, rep)
	}
	hot := hotSet(t, db)
	if !hot[wideSeq] {
		t.Fatal("the 30d-window board must keep the 10-day-old event (inside its own window)")
	}
	if hot[tightSeq] {
		t.Fatal("the inherit board must archive the 10-day-old event (past the 7d fallback)")
	}
}
