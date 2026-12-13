// SPDX-License-Identifier: AGPL-3.0-only

// agents_roles_test.go — the LIA-441 role setter: same liveness law as
// the capability setter (configuration, not liveness), in-place update,
// and the NULL-upgrade read (a pre-roles row decodes as the empty set).
package store

import (
	"context"
	"testing"
	"time"
)

// LIA-441: setting roles on an unknown agent pre-registers it — the row
// exists and carries the set, last_seen seeded at the epoch (a
// pre-registered agent is not alive until its first real request).
func TestSetAgentRoles_PreRegisters(t *testing.T) {
	db := openAgentsTestDB(t)
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	if err := SetAgentRoles(context.Background(), db, "hermes", []string{"developer", "reviewer"}, now); err != nil {
		t.Fatalf("set: %v", err)
	}
	row, err := GetAgent(context.Background(), db, "hermes")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row == nil {
		t.Fatal("agent not created by the role setter")
	}
	if len(row.Roles) != 2 || row.Roles[0] != "developer" || row.Roles[1] != "reviewer" {
		t.Fatalf("roles = %v, want [developer reviewer]", row.Roles)
	}
	epoc := time.Unix(0, 0).UTC()
	if !row.LastSeen.Equal(epoc) {
		t.Fatalf("last_seen = %s, want epoch (configuration is not liveness)", row.LastSeen)
	}
}

// LIA-441: the setter updates the set in place and preserves liveness
// fields (a traffic-created row keeps first_seen and last_seen — the
// setter must never make an idle agent look alive, or vice versa).
func TestSetAgentRoles_UpdatesInPlace(t *testing.T) {
	db := openAgentsTestDB(t)
	first := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	last := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	if err := UpsertAgent(context.Background(), db, "opencode", "", 0, first); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := UpsertAgent(context.Background(), db, "opencode", "", 0, last); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := SetAgentRoles(context.Background(), db, "opencode", []string{"reviewer"}, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("set: %v", err)
	}
	row, err := GetAgent(context.Background(), db, "opencode")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(row.Roles) != 1 || row.Roles[0] != "reviewer" {
		t.Fatalf("roles = %v, want [reviewer]", row.Roles)
	}
	if !row.FirstSeen.Equal(first) || !row.LastSeen.Equal(last) {
		t.Fatalf("liveness fields moved: first %s last %s, want %s / %s", row.FirstSeen, row.LastSeen, first, last)
	}
}

// LIA-441: a pre-roles row (roles_json NULL) decodes as the empty set —
// an old DB opens clean, and the agent simply carries no roles.
func TestGetAgent_RolesNullUpgradesToEmpty(t *testing.T) {
	db := openAgentsTestDB(t)
	if err := UpsertAgent(context.Background(), db, "legacy", "", 0, time.Now()); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	row, err := GetAgent(context.Background(), db, "legacy")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row == nil {
		t.Fatal("row missing")
	}
	if len(row.Roles) != 0 {
		t.Fatalf("roles = %v, want the empty set (NULL upgrades clean)", row.Roles)
	}
}
