// SPDX-License-Identifier: AGPL-3.0-only

// prartifact_test.go — LIA-235: the board-side PR-artifact auto-link
// law (docs/github-integration.md §2): the poller's observation
// of a PR body's LIA key citation sets the row's missing kind="pr"
// artifact — create only, never a replacement of a set artifact,
// idempotent, one audited task-patched event per create.
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// The create path: a fresh row gains exactly the observed artifact,
// one task-patched event (the poller's identity, the patch surface's
// fields.artifacts payload), and one version bump.
func TestUpsertPRArtifactCreate(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()

	key := e.add(t, "the auto-linked task", nil).Key
	t0 := e.task(t, key)
	if len(t0.Artifacts) != 0 {
		t.Fatalf("fresh task carries artifacts: %+v", t0.Artifacts)
	}
	base := e.lastSeq(t)

	t1, err := e.core.UpsertPRArtifact(ctx, e.board, key, "29")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if len(t1.Artifacts) != 1 || t1.Artifacts[0].Kind != "pr" || t1.Artifacts[0].Ref != "29" {
		t.Fatalf("artifacts after create: %+v", t1.Artifacts)
	}
	if t1.Version != t0.Version+1 {
		t.Fatalf("version: %d -> %d, want %d+1", t0.Version, t1.Version, t0.Version)
	}
	evs := e.events(t, base)
	if len(evs) != 1 {
		t.Fatalf("events after create = %d, want 1", len(evs))
	}
	ev := evs[0]
	if ev.Kind != model.EventTaskPatched || ev.Actor != model.PollerActor {
		t.Fatalf("event: kind=%s actor=%s (want task-patched / %s)", ev.Kind, ev.Actor, model.PollerActor)
	}
	fields, ok := ev.Data.(map[string]any)["fields"].(map[string]any)
	if !ok {
		t.Fatalf("event data: %v", ev.Data)
	}
	arts, ok := fields["artifacts"].([]any)
	if !ok || len(arts) != 1 {
		t.Fatalf("fields.artifacts: %v", fields["artifacts"])
	}
	m, _ := arts[0].(map[string]any)
	if m["kind"] != "pr" || m["ref"] != "29" {
		t.Fatalf("artifact payload: %v", m)
	}
}

// The create-only law: once the row carries a kind="pr" artifact — the
// same ref or another — nothing is written (no event, no version bump):
// a set artifact is the identity, and the link fills gaps, it does not
// correct them.
func TestUpsertPRArtifactCreateOnly(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()

	key := e.add(t, "the linked task", nil).Key
	base := e.lastSeq(t)
	t1, err := e.core.UpsertPRArtifact(ctx, e.board, key, "29")
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// Same ref: a no-op (idempotency — the sweep's common case).
	if _, err := e.core.UpsertPRArtifact(ctx, e.board, key, "29"); err != nil {
		t.Fatalf("same-ref re-link: %v", err)
	}
	// A different ref: still a no-op — never a replacement.
	t3, err := e.core.UpsertPRArtifact(ctx, e.board, key, "30")
	if err != nil {
		t.Fatalf("different-ref re-link: %v", err)
	}
	if len(t3.Artifacts) != 1 || t3.Artifacts[0].Ref != "29" {
		t.Fatalf("artifact replaced: %+v (want the original ref 29)", t3.Artifacts)
	}
	if t3.Version != t1.Version {
		t.Fatalf("version bumped on a no-op: %d -> %d", t1.Version, t3.Version)
	}
	// Exactly the one create event stands.
	if got := e.events(t, base); len(got) != 1 {
		t.Fatalf("events = %d, want 1 (the create only)", len(got))
	}
}

// Refusals: a malformed ref is refused before any write (the artifact
// validation law — positive integer, no leading zeros), and a citation
// no row carries is a NOT_FOUND. Neither writes anything.
func TestUpsertPRArtifactRefusals(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()

	key := e.add(t, "the refusal task", nil).Key
	base := e.lastSeq(t)
	for _, bad := range []string{"", "0", "029", "-1", "1.5", "29 ", "2 9"} {
		if _, err := e.core.UpsertPRArtifact(ctx, e.board, key, bad); e.code(t, err) != model.CodeBadRequest {
			t.Fatalf("ref %q: want BAD_REQUEST, got %v", bad, err)
		}
	}
	// A citation no row carries: NOT_FOUND.
	if _, err := e.core.UpsertPRArtifact(ctx, e.board, "T-999999", "29"); e.code(t, err) != model.CodeNotFound {
		t.Fatalf("unknown key: want NOT_FOUND, got %v", err)
	}
	// Nothing written.
	if got := e.events(t, base); len(got) != 0 {
		t.Fatalf("refusals wrote events: %d", len(got))
	}
	if row := e.task(t, key); len(row.Artifacts) != 0 {
		t.Fatalf("refusals wrote artifacts: %+v", row.Artifacts)
	}
}
