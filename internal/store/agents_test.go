// SPDX-License-Identifier: AGPL-3.0-only

// agents_test.go — the D0/D5 store gate (plan M7 §4.1, §4.6): the
// capability setter (pre-registration upsert), the single-agent reader,
// row deletion, and the cross-board active-claim predicate.
package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func openAgentsTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func mustBoard(t *testing.T, db *DB, key string) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
		 VALUES (?, 't', 'T', '{"statuses":[]}', ?)`,
		key, nowText(time.Now())); err != nil {
		t.Fatalf("insert board: %v", err)
	}
}

// D0: setting capabilities on an unknown agent pre-registers it — the row
// exists and carries the set, but the agent is NOT alive: last_seen is
// seeded at the epoch so liveness still comes from traffic (plan M7 §4.1:
// "configuration, not liveness").
func TestSetAgentCapabilities_PreRegisters(t *testing.T) {
	db := openAgentsTestDB(t)
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	if err := SetAgentCapabilities(context.Background(), db, "hermes", []string{"go", "verify"}, now); err != nil {
		t.Fatalf("set: %v", err)
	}
	row, err := GetAgent(context.Background(), db, "hermes")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row == nil {
		t.Fatal("agent not created by the capability setter")
	}
	if len(row.Capabilities) != 2 || row.Capabilities[0] != "go" || row.Capabilities[1] != "verify" {
		t.Fatalf("caps = %v, want [go verify]", row.Capabilities)
	}
	if !row.FirstSeen.Equal(now) {
		t.Fatalf("first_seen = %s, want %s (the registration time)", row.FirstSeen, now)
	}
	epoch := time.Unix(0, 0).UTC()
	if !row.LastSeen.Equal(epoch) {
		t.Fatalf("last_seen = %s, want epoch (a pre-registered agent is not alive)", row.LastSeen)
	}
}

// D0: the setter updates the set in place and preserves liveness fields
// (an agent row created by traffic keeps first_seen).
func TestSetAgentCapabilities_UpdatesInPlace(t *testing.T) {
	db := openAgentsTestDB(t)
	first := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	last := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	if err := UpsertAgent(context.Background(), db, "opencode", "", 0, first); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := UpsertAgent(context.Background(), db, "opencode", "", 0, last); err != nil {
		t.Fatalf("upsert refresh: %v", err)
	}
	setAt := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	if err := SetAgentCapabilities(context.Background(), db, "opencode", []string{"review"}, setAt); err != nil {
		t.Fatalf("set: %v", err)
	}
	row, err := GetAgent(context.Background(), db, "opencode")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row == nil {
		t.Fatal("agent row vanished after capability update")
	}
	if len(row.Capabilities) != 1 || row.Capabilities[0] != "review" {
		t.Fatalf("caps = %v, want [review]", row.Capabilities)
	}
	if !row.FirstSeen.Equal(first) {
		t.Fatalf("first_seen = %s, want %s (preserved)", row.FirstSeen, first)
	}
	if !row.LastSeen.Equal(last) {
		t.Fatalf("last_seen = %s, want %s (the setter must not touch liveness)", row.LastSeen, last)
	}
}

func TestGetAgent_Absent(t *testing.T) {
	db := openAgentsTestDB(t)
	row, err := GetAgent(context.Background(), db, "nope")
	if err != nil {
		t.Fatalf("get absent: %v", err)
	}
	if row != nil {
		t.Fatalf("get absent = %+v, want nil", row)
	}
}

// D5: deletion removes the row; unknown agents report false.
func TestDeleteAgent(t *testing.T) {
	db := openAgentsTestDB(t)
	now := time.Now().UTC()
	if err := UpsertAgent(context.Background(), db, "ghost", "", 0, now); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	ok, err := DeleteAgent(context.Background(), db, "ghost")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !ok {
		t.Fatal("delete known agent = false, want true")
	}
	row, err := GetAgent(context.Background(), db, "ghost")
	if err != nil || row != nil {
		t.Fatalf("after delete: row=%+v err=%v, want gone", row, err)
	}
	ok, err = DeleteAgent(context.Background(), db, "ghost")
	if err != nil {
		t.Fatalf("delete again: %v", err)
	}
	if ok {
		t.Fatal("delete absent agent = true, want false")
	}
}

// D5: the delete-refusal predicate — only UNEXPIRED claims count, across
// all boards; expired claims and unclaimed rows do not.
func TestActiveHeldTasks(t *testing.T) {
	db := openAgentsTestDB(t)
	mustBoard(t, db, "m1")
	mustBoard(t, db, "m2")
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	ins := func(board, key, assignee string, expires *string) {
		t.Helper()
		var exp interface{}
		if expires != nil {
			exp = *expires
		}
		if _, err := db.ExecContext(context.Background(),
			`INSERT INTO tasks (board, key, title, status, assignee, created_by, updated_by, claim_expires_at, created_at, updated_at)
			 VALUES (?, ?, 't', 'in_progress', ?, 'cli', 'cli', ?, ?, ?)`,
			board, key, assignee, exp, nowText(now), nowText(now)); err != nil {
			t.Fatalf("insert task %s: %v", key, err)
		}
	}
	live := nowText(now.Add(30 * time.Minute))
	expired := nowText(now.Add(-time.Minute))
	ins("m1", "T-1", "greg", &live)    // live claim
	ins("m1", "T-2", "greg", &expired) // expired claim
	ins("m2", "T-3", "greg", &live)    // live claim on another board
	ins("m2", "T-4", "other", &live)   // another agent's claim
	ins("m1", "T-5", "greg", nil)      // never claimed

	got, err := ActiveHeldTasks(context.Background(), db, "greg", now)
	if err != nil {
		t.Fatalf("active held: %v", err)
	}
	want := []HeldTask{{Board: "m1", Task: "T-1"}, {Board: "m2", Task: "T-3"}}
	if len(got) != len(want) {
		t.Fatalf("active held = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("active held = %+v, want %+v", got, want)
		}
	}
}
