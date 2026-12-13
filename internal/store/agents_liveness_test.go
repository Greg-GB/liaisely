// SPDX-License-Identifier: AGPL-3.0-only

// agents_liveness_test.go — the host:pid registration law (LIA-464):
// the upsert round trip, the retention across unregistered refreshes
// (a died process is still probed on its last known PID), and the
// unregistered default (” / 0).
package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestUpsertAgentLiveness(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	// The registration round trip.
	if err := UpsertAgent(ctx, db, "bob", "host1", 4242, t0); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	ag, err := GetAgent(ctx, db, "bob")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if ag.Host != "host1" || ag.PID != 4242 {
		t.Fatalf("registration = (%q, %d), want (host1, 4242)", ag.Host, ag.PID)
	}

	// An unregistered refresh (host '', pid 0) keeps the stored
	// registration — and moves last_seen.
	t1 := t0.Add(time.Minute)
	if err := UpsertAgent(ctx, db, "bob", "", 0, t1); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	ag, err = GetAgent(ctx, db, "bob")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if ag.Host != "host1" || ag.PID != 4242 {
		t.Fatalf("unregistered refresh clobbered the registration: (%q, %d)", ag.Host, ag.PID)
	}
	if ag.LastSeen.Equal(t0) {
		t.Fatalf("refresh did not move last_seen")
	}

	// A re-registration replaces.
	if err := UpsertAgent(ctx, db, "bob", "host2", 9999, t1); err != nil {
		t.Fatalf("re-register: %v", err)
	}
	ag, err = GetAgent(ctx, db, "bob")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if ag.Host != "host2" || ag.PID != 9999 {
		t.Fatalf("re-registration = (%q, %d), want (host2, 9999)", ag.Host, ag.PID)
	}

	// A new agent defaults to unregistered.
	if err := UpsertAgent(ctx, db, "carol", "", 0, t0); err != nil {
		t.Fatalf("upsert carol: %v", err)
	}
	carol, err := GetAgent(ctx, db, "carol")
	if err != nil {
		t.Fatalf("get carol: %v", err)
	}
	if carol.Host != "" || carol.PID != 0 {
		t.Fatalf("new agent registered (%q, %d), want unregistered", carol.Host, carol.PID)
	}
}
