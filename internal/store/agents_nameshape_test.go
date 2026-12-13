// SPDX-License-Identifier: AGPL-3.0-only

// agents_nameshape_test.go — the name-shape law at the roster's single
// choke point (roster hygiene): a name with leading/trailing whitespace
// or a quote character anywhere is refused by UpsertAgent (ErrBadAgentName)
// and no row is written — the client bug is a BAD_REQUEST, not a roster
// row that reads dead forever.
package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestValidateAgentName(t *testing.T) {
	valid := []string{
		"pi",
		"my-agent",
		"my agent", // interior spaces are legal
		"agent_1",  // underscores, digits
		"operator", // the class names
		"opencode",
	}
	for _, name := range valid {
		if err := ValidateAgentName(name); err != nil {
			t.Errorf("ValidateAgentName(%q) = %v, want nil", name, err)
		}
	}
	invalid := []string{
		" pi",     // leading space
		"pi ",     // trailing space
		"  pi  ",  // both
		"\tpi",    // leading tab
		"pi\n",    // trailing newline
		"'owner",  // the incident's shape: a stray single quote
		"own\"er", // an interior double quote
		"o'wner",
	}
	for _, name := range invalid {
		err := ValidateAgentName(name)
		if err == nil {
			t.Errorf("ValidateAgentName(%q) = nil, want a refusal", name)
			continue
		}
		if !errors.Is(err, ErrBadAgentName) {
			t.Errorf("ValidateAgentName(%q) = %v, want ErrBadAgentName", name, err)
		}
	}
}

// The law is enforced at the choke point: a malformed name is refused
// before any write, so the roster never carries the shape.
func TestUpsertAgentRefusesMalformedName(t *testing.T) {
	db := openAgentsTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()

	for _, name := range []string{" pi", "pi ", "'owner", "own\"er"} {
		err := UpsertAgent(ctx, db, name, "host1", 42, now)
		if !errors.Is(err, ErrBadAgentName) {
			t.Fatalf("UpsertAgent(%q) = %v, want ErrBadAgentName", name, err)
		}
		got, err := GetAgent(ctx, db, name)
		if err != nil {
			t.Fatalf("GetAgent(%q): %v", name, err)
		}
		if got != nil {
			t.Fatalf("refused name %q left a row: %+v", name, got)
		}
	}

	// A clean name through the same path still works (the law is
	// precise, not a wall).
	if err := UpsertAgent(ctx, db, "pi", "host1", 42, now); err != nil {
		t.Fatalf("UpsertAgent(clean): %v", err)
	}
	got, err := GetAgent(ctx, db, "pi")
	if err != nil {
		t.Fatalf("GetAgent: %v", err)
	}
	if got == nil {
		t.Fatal("a clean name was refused")
	}
}
