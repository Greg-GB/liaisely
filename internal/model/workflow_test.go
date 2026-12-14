// SPDX-License-Identifier: AGPL-3.0-only

// workflow_test.go — U16: workflow validation and change safety. Pure model
// tests, no DB. See plan §25.1.
package model

import (
	"bytes"
	"encoding/json"
	"testing"
)

// cloneW1 returns a mutable copy of the default workflow. The package-level
// workflow vars must never be mutated by a test.
func cloneW1() *Workflow {
	wf := W1Default
	wf.Statuses = append([]Status(nil), W1Default.Statuses...)
	return &wf
}

func dropStatus(wf *Workflow, key string) *Workflow {
	out := make([]Status, 0, len(wf.Statuses))
	for _, s := range wf.Statuses {
		if s.Key != key {
			out = append(out, s)
		}
	}
	wf.Statuses = out
	return wf
}

func addStatus(wf *Workflow, s Status) *Workflow {
	wf.Statuses = append(wf.Statuses, s)
	return wf
}

func TestU16ValidWorkflows(t *testing.T) {
	if err := ValidateWorkflow(&W1Default); err != nil {
		t.Fatalf("W1Default must be valid: %v", err)
	}
	if err := ValidateWorkflow(&W2ReviewGated); err != nil {
		t.Fatalf("W2ReviewGated must be valid: %v", err)
	}
}

func TestU16ValidateWorkflow(t *testing.T) {
	cases := []struct {
		name    string
		wf      *Workflow
		invalid bool
	}{
		{"no_statuses", &Workflow{}, true},
		{"missing_start", dropStatus(cloneW1(), "backlog"), true},
		{"missing_ready", dropStatus(cloneW1(), "ready"), true},
		{"missing_active", dropStatus(cloneW1(), "in_progress"), true},
		{"missing_end", dropStatus(dropStatus(cloneW1(), "done"), "cancelled"), true},
		{"duplicate_key", addStatus(cloneW1(), Status{Key: "backlog", Label: "X", Role: RoleBlocked}), true},
		{"duplicate_ready_role", addStatus(cloneW1(), Status{Key: "ready2", Label: "R", Role: RoleReady}), true},
		// The end role is multi-slot by design: W1 ships done + cancelled.
		{"three_end_roles_ok", addStatus(cloneW1(), Status{Key: "archived", Label: "A", Role: RoleEnd}), false},
		{"unknown_role", addStatus(cloneW1(), Status{Key: "weird", Label: "W", Role: Role("hmm")}), true},
		{"claim_from_not_ready", func() *Workflow { w := cloneW1(); w.Claim.From = "backlog"; return w }(), true},
		{"claim_to_not_active", func() *Workflow { w := cloneW1(); w.Claim.To = "ready"; return w }(), true},
		{"ttl_zero", func() *Workflow { w := cloneW1(); w.Claim.TTLMin = 0; return w }(), true},
		{"ttl_too_big", func() *Workflow { w := cloneW1(); w.Claim.TTLMin = 1441; return w }(), true},
		{"ttl_min_ok", func() *Workflow { w := cloneW1(); w.Claim.TTLMin = 1; return w }(), false},
		{"ttl_max_ok", func() *Workflow { w := cloneW1(); w.Claim.TTLMin = 1440; return w }(), false},
		{"max_held_absent_ok", func() *Workflow { w := cloneW1(); w.Claim.MaxHeld = 0; return w }(), false},
		{"max_held_negative", func() *Workflow { w := cloneW1(); w.Claim.MaxHeld = -1; return w }(), true},
		{"max_held_min_ok", func() *Workflow { w := cloneW1(); w.Claim.MaxHeld = 1; return w }(), false},
		{"max_held_max_ok", func() *Workflow { w := cloneW1(); w.Claim.MaxHeld = 100; return w }(), false},
		{"max_held_too_big", func() *Workflow { w := cloneW1(); w.Claim.MaxHeld = 101; return w }(), true},
		{"gated_by_bogus", func() *Workflow { w := cloneW1(); w.Review.GatedBy = "human"; return w }(), true},
		// Attempt ceiling (M11, LIA-121): a non-negative attempt count;
		// zero means off.
		{"max_attempts_absent_ok", cloneW1(), false},
		{"max_attempts_zero_ok", func() *Workflow { w := cloneW1(); w.Claim.MaxAttempts = 0; return w }(), false},
		{"max_attempts_valid", func() *Workflow { w := cloneW1(); w.Claim.MaxAttempts = 5; return w }(), false},
		{"max_attempts_negative", func() *Workflow { w := cloneW1(); w.Claim.MaxAttempts = -1; return w }(), true},
		// Attention thresholds (M11, LIA-120): zero = engine default,
		// otherwise a sane minute count.
		{"attention_absent_ok", cloneW1(), false},
		{"attention_zero_ok", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{}; return w }(), false},
		{"attention_valid", func() *Workflow {
			w := cloneW1()
			w.Attention = AttentionConf{ActiveStaleMin: 60, BlockedStaleMin: 720, ReviewStaleMin: 720}
			return w
		}(), false},
		{"attention_max_ok", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{BlockedStaleMin: 525600}; return w }(), false},
		{"attention_negative", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{ActiveStaleMin: -1}; return w }(), true},
		{"attention_too_big", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{ReviewStaleMin: 525601}; return w }(), true},
		// Review-unclaimed threshold (LIA-594): a minute field like the
		// rest — zero = the engine default (120), otherwise 1..a year.
		{"review_unclaimed_zero_ok", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{ReviewUnclaimedMin: 0}; return w }(), false},
		{"review_unclaimed_valid", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{ReviewUnclaimedMin: 120}; return w }(), false},
		{"review_unclaimed_max_ok", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{ReviewUnclaimedMin: 525600}; return w }(), false},
		{"review_unclaimed_negative", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{ReviewUnclaimedMin: -1}; return w }(), true},
		{"review_unclaimed_too_big", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{ReviewUnclaimedMin: 525601}; return w }(), true},
		// Reviewer-stale window (M13, LIA-340): opt-in, in DAYS — 0/absent
		// is off (not a default), 1..365 when set.
		{"reviewer_stale_absent_ok", cloneW1(), false},
		{"reviewer_stale_zero_off_ok", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{ReviewerStaleDays: 0}; return w }(), false},
		{"reviewer_stale_valid", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{ReviewerStaleDays: 1}; return w }(), false},
		{"reviewer_stale_max_ok", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{ReviewerStaleDays: 365}; return w }(), false},
		{"reviewer_stale_negative", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{ReviewerStaleDays: -1}; return w }(), true},
		{"reviewer_stale_too_big", func() *Workflow { w := cloneW1(); w.Attention = AttentionConf{ReviewerStaleDays: 366}; return w }(), true},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateWorkflow(tc.wf)
			if tc.invalid && err == nil {
				t.Fatal("expected WORKFLOW_INVALID, got nil")
			}
			if !tc.invalid && err != nil {
				t.Fatalf("expected valid, got %v", err)
			}
			if err != nil && err.Code != CodeWorkflowInvalid {
				t.Fatalf("code: %s", err.Code)
			}
		})
	}

	// LIA-46: the standard workflows carry the cap explicitly, and the
	// field round-trips through JSON (the board workflow set surface).
	if W1Default.Claim.MaxHeld != 1 {
		t.Fatalf("W1Default.Claim.MaxHeld = %d, want 1", W1Default.Claim.MaxHeld)
	}
	if W2ReviewGated.Claim.MaxHeld != 1 {
		t.Fatalf("W2ReviewGated.Claim.MaxHeld = %d, want 1", W2ReviewGated.Claim.MaxHeld)
	}

	in := cloneW1()
	in.Claim.MaxHeld = 2
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out Workflow
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("strict decode: %v", err)
	}
	if out.Claim.MaxHeld != 2 {
		t.Fatalf("round-tripped MaxHeld = %d, want 2", out.Claim.MaxHeld)
	}

	// Absent field: a workflow saved before max_held existed (the zero
	// value omits the field from the JSON) decodes to 0 — the engine
	// default of 1 then applies at the cap.
	legacy := cloneW1()
	legacy.Claim.MaxHeld = 0
	legacyData, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	if bytes.Contains(legacyData, []byte("max_held")) {
		t.Fatal("zero MaxHeld must be omitted from the JSON (omitempty)")
	}
	var out2 Workflow
	if err := json.Unmarshal(legacyData, &out2); err != nil {
		t.Fatalf("legacy decode: %v", err)
	}
	if out2.Claim.MaxHeld != 0 {
		t.Fatalf("absent max_held must decode to 0, got %d", out2.Claim.MaxHeld)
	}
}

func TestU16RequiresNoteEndRoleOnly(t *testing.T) {
	// requires_note is only meaningful on end-role statuses.
	w := cloneW1()
	for i := range w.Statuses {
		if w.Statuses[i].Key == "ready" {
			w.Statuses[i].RequiresNote = true
		}
	}
	if err := ValidateWorkflow(w); err == nil || err.Code != CodeWorkflowInvalid {
		t.Fatalf("requires_note on a non-end status: got %v", err)
	}
}

func TestU16RequiresArtifactEndRoleOnly(t *testing.T) {
	// requires_artifact (M13, LIA-341) is only meaningful on end-role
	// statuses, like requires_note.
	w := cloneW1()
	for i := range w.Statuses {
		if w.Statuses[i].Key == "ready" {
			w.Statuses[i].RequiresArtifact = true
		}
	}
	if err := ValidateWorkflow(w); err == nil || err.Code != CodeWorkflowInvalid {
		t.Fatalf("requires_artifact on a non-end status: got %v", err)
	}
	// An end status carries it: valid.
	w2 := cloneW1()
	for i := range w2.Statuses {
		if w2.Statuses[i].Key == "done" {
			w2.Statuses[i].RequiresArtifact = true
		}
	}
	if err := ValidateWorkflow(w2); err != nil {
		t.Fatalf("requires_artifact on an end status: got %v", err)
	}
}

// U16 — change safety: a workflow update may ADD statuses and change flags,
// but a status that a task currently sits in must survive with the same role
// (removing or re-rolling it would strand or misclassify live tasks).
func TestU16WorkflowChange(t *testing.T) {
	t.Run("remove_in_use_refused", func(t *testing.T) {
		old := cloneW1()
		next := dropStatus(cloneW1(), "cancelled") // still structurally valid (done remains)
		inUse := map[string]Role{"cancelled": RoleEnd}
		if err := ValidateWorkflowChange(old, next, inUse); err == nil || err.Code != CodeWorkflowInvalid {
			t.Fatalf("expected refusal, got %v", err)
		}
	})

	t.Run("role_change_in_use_refused", func(t *testing.T) {
		// A minimal workflow where the re-role stays structurally valid (the
		// target role slot is empty, claim is untouched), so the refusal can
		// only come from the in-use rule.
		mk := func() *Workflow {
			return &Workflow{
				Statuses: []Status{
					{Key: "a", Label: "A", Role: RoleStart},
					{Key: "b", Label: "B", Role: RoleReady},
					{Key: "c", Label: "C", Role: RoleActive},
					{Key: "d", Label: "D", Role: RoleEnd},
					{Key: "e", Label: "E", Role: RoleReview},
				},
				Claim:  ClaimConf{From: "b", To: "c", TTLMin: 30},
				Review: ReviewConf{GatedBy: "none"},
			}
		}
		old := mk()
		next := mk()
		for i := range next.Statuses {
			if next.Statuses[i].Key == "e" {
				next.Statuses[i].Role = RoleBlocked // blocked slot is empty here
			}
		}
		if err := ValidateWorkflow(next); err != nil {
			t.Fatalf("precondition: next must be structurally valid: %v", err)
		}
		inUse := map[string]Role{"e": RoleReview}
		if err := ValidateWorkflowChange(old, next, inUse); err == nil || err.Code != CodeWorkflowInvalid {
			t.Fatalf("expected refusal, got %v", err)
		}
	})

	t.Run("add_status_ok", func(t *testing.T) {
		old := cloneW1()
		next := addStatus(cloneW1(), Status{Key: "archived", Label: "Archived", Role: RoleEnd})
		if err := ValidateWorkflowChange(old, next, map[string]Role{"backlog": RoleStart}); err != nil {
			t.Fatalf("adding a status must be allowed: %v", err)
		}
	})

	t.Run("flag_change_on_unused_ok", func(t *testing.T) {
		old := cloneW1()
		next := cloneW1()
		for i := range next.Statuses {
			if next.Statuses[i].Key == "cancelled" {
				next.Statuses[i].RequiresNote = true
			}
		}
		if err := ValidateWorkflowChange(old, next, map[string]Role{"backlog": RoleStart}); err != nil {
			t.Fatalf("a flag change on an unused status must be allowed: %v", err)
		}
	})
}

// The auto-merge proof mode (M13, LIA-368): the closed vocabulary —
// absent (the bar, today's law), "bar", or "relaxed".
func TestU16AutoMergeProofValidation(t *testing.T) {
	for _, ok := range []string{"", AutoMergeProofBar, AutoMergeProofRelaxed} {
		w := cloneW1()
		w.AutoMerge = AutoMergeConf{Proof: ok}
		if err := ValidateWorkflow(w); err != nil {
			t.Fatalf("proof mode %q must validate: %v", ok, err)
		}
	}
	w := cloneW1()
	w.AutoMerge = AutoMergeConf{Proof: "weird"}
	if err := ValidateWorkflow(w); err == nil {
		t.Fatal("an unknown proof mode must refuse")
	}
}

// The per-board posture (LIA-968): absent/true/false all validate (a
// bool has no range to check — the type is enforced at unmarshal);
// BoardOff() is true only on an explicit false; the JSON round-trip
// keeps false and omits absent; a non-bool is an unmarshal error.
func TestAutoMergeEnabledBoardOff(t *testing.T) {
	off, on := false, true
	for _, c := range []struct {
		name string
		conf AutoMergeConf
		want bool
	}{
		{"absent", AutoMergeConf{}, false},
		{"true", AutoMergeConf{Enabled: &on}, false},
		{"false", AutoMergeConf{Enabled: &off}, true},
	} {
		w := cloneW1()
		w.AutoMerge = c.conf
		if err := ValidateWorkflow(w); err != nil {
			t.Fatalf("%s must validate: %v", c.name, err)
		}
		if got := c.conf.BoardOff(); got != c.want {
			t.Fatalf("%s: BoardOff() = %v, want %v", c.name, got, c.want)
		}
	}
	b, err := json.Marshal(AutoMergeConf{Enabled: &off})
	if err != nil || string(b) != `{"enabled":false}` {
		t.Fatalf("marshal false: %s, %v", b, err)
	}
	b, err = json.Marshal(AutoMergeConf{})
	if err != nil || string(b) != `{}` {
		t.Fatalf("marshal absent: %s, %v (absent must omit)", b, err)
	}
	var back AutoMergeConf
	if err := json.Unmarshal([]byte(`{"enabled":false}`), &back); err != nil || !back.BoardOff() {
		t.Fatalf("unmarshal false: %v, %+v", err, back)
	}
	if err := json.Unmarshal([]byte(`{"enabled":"no"}`), &back); err == nil {
		t.Fatal("a non-bool enabled must fail to unmarshal")
	}
}

// StatusRoles — the status-key → role lookup the engagement
// decision reads through (docs/dispatcher-engagement.md §3: rule 2 the
// review role, rule 4 the end role — by role, never by status key).
// Total over the workflow's statuses; the end role is multi-slot
// (W1 ships done + cancelled) and both land.
func TestStatusRoles(t *testing.T) {
	want := map[string]Role{
		"backlog":     RoleStart,
		"ready":       RoleReady,
		"in_progress": RoleActive,
		"review":      RoleReview,
		"done":        RoleEnd,
		"blocked":     RoleBlocked,
		"cancelled":   RoleEnd,
	}
	if got := W1Default.StatusRoles(); !sameRoleMap(got, want) {
		t.Fatalf("W1Default: %+v", got)
	}
	if got := W2ReviewGated.StatusRoles(); !sameRoleMap(got, want) {
		t.Fatalf("W2ReviewGated: %+v", got)
	}
	// A custom workflow's non-default keys survive: the map is keyed
	// by each status's own key, never by a hardcoded name.
	wf := &Workflow{Statuses: []Status{
		{Key: "inbox", Label: "Inbox", Role: RoleStart},
		{Key: "queued", Label: "Queued", Role: RoleReady},
		{Key: "grinding", Label: "Grinding", Role: RoleActive},
		{Key: "shipped", Label: "Shipped", Role: RoleEnd},
	}}
	wantCustom := map[string]Role{
		"inbox":    RoleStart,
		"queued":   RoleReady,
		"grinding": RoleActive,
		"shipped":  RoleEnd,
	}
	if got := wf.StatusRoles(); !sameRoleMap(got, wantCustom) {
		t.Fatalf("custom keys: %+v", got)
	}
}

func sameRoleMap(got, want map[string]Role) bool {
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}
