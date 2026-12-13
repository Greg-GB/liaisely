// SPDX-License-Identifier: AGPL-3.0-only

// migrate_v28_test.go — the v28 migration (LIA-464, process
// liveness): a pre-v28 file opens clean (host/pid land as ” / 0 —
// an unregistered agent is byte-for-byte today's touch-based reading)
// and a fresh DB lands at version 27.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestMigrateV28AgentLivenessColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v28.db")
	buildV22DBWithOwner(t, path)

	// A pre-v28 agent row: it must read as unregistered (host '',
	// pid 0) after the columns land.
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.ExecContext(context.Background(),
		`INSERT INTO agents (name, capabilities_json, first_seen, last_seen)
		 VALUES ('bob', '[]', ?, ?)`, nowText(time.Now()), nowText(time.Now())); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	raw.Close()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	v, err := SchemaVersionOf(path)
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if v != SchemaVersion {
		t.Fatalf("schema version = %d, want %d (the tip)", v, SchemaVersion)
	}
	ag, err := GetAgent(ctx, db, "bob")
	if err != nil {
		t.Fatalf("get agent: %v", err)
	}
	if ag == nil {
		t.Fatalf("pre-v28 agent row lost by the migration")
	}
	if ag.Host != "" || ag.PID != 0 {
		t.Fatalf("pre-v28 agent reads registered (%q, %d), want unregistered", ag.Host, ag.PID)
	}
}

func TestMigrateV28FreshDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if v, err := SchemaVersionOf(path); err != nil || v != SchemaVersion {
		t.Fatalf("schema version = %v (%v), want %d (the tip)", v, err, SchemaVersion)
	}
	// The registration round trip works on the fresh table.
	ctx := context.Background()
	if err := UpsertAgent(ctx, db, "carol", "h1", 4242, time.Now()); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	ag, err := GetAgent(ctx, db, "carol")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if ag.Host != "h1" || ag.PID != 4242 {
		t.Fatalf("registration = (%q, %d), want (h1, 4242)", ag.Host, ag.PID)
	}
}
