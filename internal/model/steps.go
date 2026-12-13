// SPDX-License-Identifier: AGPL-3.0-only

// steps.go — the task's checklist (the steps feature, PR 1).
//
// Steps are agent-declared data, exactly like the risk level: the
// engine stores and returns them; the agent decides the states. No
// workflow gate, no engine law beyond the shape — a step is a text
// (a line, not a paragraph) plus a state from the closed vocabulary
// (pending | done | cancelled). The list is ordered (checklist order
// is the author's) and replaced whole on every write surface: add /
// remove / re-state a step is the client's composition over the list
// — the same read-modify-write idiom as labels, paths, and artifacts.
package model

// Step states: the closed vocabulary (the shape law — an unknown
// state is a write-time refusal, like the role vocabulary).
const (
	StepStatePending   = "pending"
	StepStateDone      = "done"
	StepStateCancelled = "cancelled"
)

// Step is one element of a task's checklist.
type Step struct {
	// Text — the step's line (non-empty, at most 500 chars — a line,
	// not a paragraph; the engine bounds it on write).
	Text string `json:"text"`
	// State — one of pending | done | cancelled (agent-declared; the
	// engine stores and returns it, it never enforces it).
	State string `json:"state"`
}

// ValidStepState reports whether s is a legal step state.
func ValidStepState(s string) bool {
	switch s {
	case StepStatePending, StepStateDone, StepStateCancelled:
		return true
	}
	return false
}
