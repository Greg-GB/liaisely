// SPDX-License-Identifier: AGPL-3.0-only

// gate_validation_test.go — the pre-end gate declaration law (M12,
// LIA-142, docs/engine-law.md §3, fixture 12). Pure model
// tests, no DB.
package model

import (
	"testing"
)

// withGate returns a copy of W1Default with the given gate on the named
// status.
func withGate(wf *Workflow, statusKey string, g *GateConf) *Workflow {
	out := wf
	out.Statuses = append([]Status(nil), wf.Statuses...)
	for i := range out.Statuses {
		if out.Statuses[i].Key == statusKey {
			out.Statuses[i].Gate = g
		}
	}
	return out
}

func TestGateValidation(t *testing.T) {
	valid := &GateConf{Cmd: "/opt/checks/gate.sh", Argv: []string{"--strict"}, Env: []string{"GITHUB_TOKEN"}, TimeoutS: 120}
	cases := []struct {
		name    string
		wf      *Workflow
		invalid bool
	}{
		{"no_gate_ok", cloneW1(), false},
		{"valid_gate_on_end", withGate(cloneW1(), "done", valid), false},
		{"gate_on_second_end_ok", withGate(cloneW1(), "cancelled", valid), false},
		// The gate is an END-ROLE flag, next to requires_note: a gate on
		// any other role is a validation error.
		{"gate_on_ready", withGate(cloneW1(), "ready", valid), true},
		{"gate_on_active", withGate(cloneW1(), "in_progress", valid), true},
		{"gate_on_start", withGate(cloneW1(), "backlog", valid), true},
		// cmd: an absolute path with no whitespace (no shell, §5).
		{"cmd_relative", withGate(cloneW1(), "done", &GateConf{Cmd: "checks/gate.sh"}), true},
		{"cmd_bare_name", withGate(cloneW1(), "done", &GateConf{Cmd: "gate.sh"}), true},
		{"cmd_whitespace", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh --flag"}), true},
		{"cmd_empty", withGate(cloneW1(), "done", &GateConf{Cmd: ""}), true},
		{"cmd_argv_ok", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh", Argv: []string{"a b", "x|y"}}), false},
		// argv elements are bounded (title-scale, not a payload).
		{"argv_too_long", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh", Argv: []string{string(make([]byte, 1025))}}), true},
		{"argv_len_ok", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh", Argv: []string{string(make([]byte, 1024))}}), false},
		// env: identifier names, unique, bounded.
		{"env_bad_name", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh", Env: []string{"BAD-NAME"}}), true},
		{"env_bad_digit_start", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh", Env: []string{"1TOKEN"}}), true},
		{"env_ok_name", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh", Env: []string{"GITHUB_TOKEN", "_X"}}), false},
		{"env_duplicate", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh", Env: []string{"A", "A"}}), true},
		// timeout_s: 1..600, absent = default.
		{"timeout_zero_ok_default", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh"}), false},
		{"timeout_min_ok", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh", TimeoutS: 1}), false},
		{"timeout_max_ok", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh", TimeoutS: 600}), false},
		{"timeout_too_big", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh", TimeoutS: 601}), true},
		{"timeout_negative", withGate(cloneW1(), "done", &GateConf{Cmd: "/opt/checks/gate.sh", TimeoutS: -1}), true},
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
}

// The gate artifact ref law: an RFC3339 timestamp (the run's identity).
func TestGateArtifactRefLaw(t *testing.T) {
	okRefs := []string{
		"2026-11-15T22:01:07Z",
		"2026-11-15T22:01:07.123456789+02:00",
	}
	for _, r := range okRefs {
		if !GateArtifactRefOK(r) {
			t.Fatalf("ref %q must be OK", r)
		}
	}
	badRefs := []string{
		"",
		"not-a-timestamp",
		"2026-11-15 22:01:07",
		"22:01:07Z",
	}
	for _, r := range badRefs {
		if GateArtifactRefOK(r) {
			t.Fatalf("ref %q must be rejected", r)
		}
	}
}
