// SPDX-License-Identifier: AGPL-3.0-only

// steps.go — the task's checklist validation (the steps feature, PR 1).
//
// Steps are agent-declared data: the engine's law is the SHAPE — a
// step is a non-empty text (a line, not a paragraph) plus a state from
// the closed vocabulary (pending | done | cancelled), and the list is
// bounded. A malformed step is a write-time refusal (BAD_REQUEST,
// naming the offending element), never silently dropped. The engine
// never enforces order or completeness — the agent decides the
// states.
package logic

import (
	"strconv"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
)

const (
	// MaxSteps caps one task's checklist: a checklist is a planning
	// aid, not a document (the bound is the shape law, independent of
	// the board's free-text input cap).
	MaxSteps = 100
	// maxStepTextLen is one step's text bound (a line, not a
	// paragraph: the title's scale).
	maxStepTextLen = 500
)

// ValidateSteps rejects a malformed checklist. Nil and empty are
// valid: a patch may clear the list, and a row's default is the empty
// list.
func ValidateSteps(steps []model.Step) error {
	if len(steps) > MaxSteps {
		return model.BadRequest("steps: at most " + strconv.Itoa(MaxSteps) + " steps per task")
	}
	for i, s := range steps {
		which := "steps[" + strconv.Itoa(i) + "]"
		text := strings.TrimSpace(s.Text)
		if text == "" {
			return model.BadRequest(which + ": text cannot be empty")
		}
		if len(text) > maxStepTextLen {
			return model.BadRequest(which + ": text exceeds " + strconv.Itoa(maxStepTextLen) +
				" chars (a step is a line, not a paragraph)")
		}
		if !model.ValidStepState(s.State) {
			return model.BadRequest(which + ": state must be \"pending\", \"done\", or \"cancelled\", got " +
				strconv.Quote(s.State))
		}
	}
	return nil
}
