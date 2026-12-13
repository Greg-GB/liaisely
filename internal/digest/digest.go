// SPDX-License-Identifier: AGPL-3.0-only

// Package digest — the E3 digest writer (plan M8 §5 D1).
//
// The report asked for in words ("what happened on the board in the last
// 24h") is a deterministic rollup plus an optional prose layer:
//
//   - the rollup is the product: a pure function of board state (current
//     tasks + the activity log + the board workflow) with exact numbers,
//     always. It is the single source of every number shown or spoken.
//   - the prose is optional: with an LLM client configured the rollup's
//     text is rendered into a short natural-language digest. The LLM sees
//     the rollup text only — it is a writer, not a participant: no token,
//     no mutation path, and its numbers are the rollup's numbers, never
//     re-derived.
//
// The same policy as the M7 LLM substrate (plan M7 §2.3, internal/llm):
// no client configured ⇒ zero calls, the deterministic rollup stands;
// an LLM failure degrades to the deterministic rollup, never blocks.
//
// Surface: the `liaisely digest` CLI command (internal/cli) and this
// package itself — callable from a cron like the M7 metrics (the composer
// takes no I/O, only values).
package digest

import (
	"context"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/llm"
	"github.com/Greg-GB/liaisely/internal/model"
)

// Window is one rollup window. Since == nil means the full history.
// Inclusion is inclusive on both ends: Since <= At <= Until.
type Window struct {
	Since *time.Time `json:"since,omitempty"`
	Until time.Time  `json:"until"`
}

// OldestOpen is the open (non-terminal) task that has existed longest.
type OldestOpen struct {
	Key  string  `json:"key"`
	AgeH float64 `json:"age_h"`
}

// Rollup is the deterministic board-state rollup: the exact counts.
//
// Current-state fields (a snapshot at Until):
//
//	ByStatus         — every workflow status, zero included (stable output)
//	CompletedByAgent — terminal tasks credited by their final actor
//	OldestOpen       — the oldest non-terminal task and its age
//
// Window fields (activity-log counts over the window):
//
//	Created  — task-created events
//	Done     — completions: task-moved to the workflow's primary end
//	           status, plus approvals that land there (the engine records
//	           an approval as a single kind=approved event, not a pair)
//	Reviewed — approved + rejected events (the review actions)
type Rollup struct {
	Board            string         `json:"board"`
	Window           Window         `json:"window"`
	ByStatus         map[string]int `json:"by_status"`
	CompletedByAgent map[string]int `json:"completed_by_agent,omitempty"`
	Created          int            `json:"created"`
	Done             int            `json:"done"`
	Reviewed         int            `json:"reviewed"`
	OldestOpen       *OldestOpen    `json:"oldest_open,omitempty"`
}

// Compose builds the rollup from board state. It is a pure function: no
// I/O, no clock (the window is the time), no side effects — the same
// inputs always give the same rollup (fixture-tested, exact counts).
func Compose(board string, wf *model.Workflow, tasks []model.Task, events []model.Event, w Window) Rollup {
	r := Rollup{
		Board:            board,
		Window:           w,
		ByStatus:         make(map[string]int, len(wf.Statuses)),
		CompletedByAgent: map[string]int{},
	}
	for _, st := range wf.Statuses {
		r.ByStatus[st.Key] = 0
	}
	primaryEnd, _ := wf.PrimaryEnd() // zero Status when the workflow has no end role

	var oldest *model.Task
	for i := range tasks {
		t := tasks[i]
		st, ok := wf.Status(t.Status)
		if ok {
			r.ByStatus[t.Status]++
		}
		terminal := ok && st.Role == model.RoleEnd
		if terminal {
			if t.UpdatedBy != "" {
				r.CompletedByAgent[t.UpdatedBy]++
			}
			continue
		}
		if oldest == nil || t.CreatedAt.Before(oldest.CreatedAt) ||
			(t.CreatedAt.Equal(oldest.CreatedAt) && t.Key < oldest.Key) {
			tt := t
			oldest = &tt
		}
	}
	if oldest != nil {
		ageH := w.Until.Sub(oldest.CreatedAt).Hours()
		if ageH < 0 {
			ageH = 0
		}
		r.OldestOpen = &OldestOpen{Key: oldest.Key, AgeH: math.Round(ageH*100) / 100}
	}

	for i := range events {
		ev := events[i]
		if w.Since != nil && ev.At.Before(*w.Since) {
			continue
		}
		if ev.At.After(w.Until) {
			continue
		}
		switch ev.Kind {
		case model.EventTaskCreated:
			r.Created++
		case model.EventTaskMoved:
			if to, _ := ev.Data.(map[string]any)["to"].(string); primaryEnd.Key != "" && to == primaryEnd.Key {
				r.Done++
			}
		case model.EventApproved:
			// Engine fidelity (logic.task.go reviewMove): an approval is
			// ONE event, kind approved, carrying planMove's data (incl.
			// `to`) — there is no paired task-moved. On a review-gated
			// board every completion is an approval, so one landing on
			// the primary end counts as done too: the task was both.
			r.Reviewed++
			if to, _ := ev.Data.(map[string]any)["to"].(string); primaryEnd.Key != "" && to == primaryEnd.Key {
				r.Done++
			}
		case model.EventRejected:
			r.Reviewed++
		}
	}
	if len(r.CompletedByAgent) == 0 {
		r.CompletedByAgent = nil
	}
	return r
}

// Text renders the rollup deterministically: fixed line set, sorted keys,
// the exact numbers. This is the output that stands on its own (no LLM)
// and the only thing the LLM is shown when it writes the prose.
func (r Rollup) Text() string {
	var b strings.Builder
	b.WriteString("board: " + r.Board)
	if r.Window.Since == nil {
		b.WriteString(" · window: all history")
	} else {
		b.WriteString(" · window " + r.Window.Since.Format(time.RFC3339) + "→" +
			r.Window.Until.Format(time.RFC3339) + " (" + r.Window.Until.Sub(*r.Window.Since).String() + ")")
	}
	b.WriteString("\nflow: created " + strconv.Itoa(r.Created) + " · done " +
		strconv.Itoa(r.Done) + " · reviewed " + strconv.Itoa(r.Reviewed))

	b.WriteString("\nstatus: " + countsLine(r.ByStatus))
	if len(r.CompletedByAgent) == 0 {
		b.WriteString("\ncompleted: none")
	} else {
		b.WriteString("\ncompleted: " + countsLine(r.CompletedByAgent))
	}
	if r.OldestOpen != nil {
		b.WriteString("\noldest open: " + r.OldestOpen.Key + " (" + strconv.FormatFloat(r.OldestOpen.AgeH, 'f', 2, 64) + "h)")
	}
	return b.String()
}

func countsLine(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + " " + strconv.Itoa(m[k])
	}
	return strings.Join(parts, " · ")
}

const systemPrompt = `You write terse digests of kanban-board activity. From the rollup given, write a short natural-language digest of what happened in the window: 2 to 4 sentences, plain text, no markdown, no headings. Use only the numbers in the rollup — never invent or re-derive them. If the window is quiet, say so in one sentence.`

// Render returns (deterministic text, prose, error). The deterministic
// text is always produced; prose is non-empty only when an LLM client is
// enabled AND the call succeeded. On any LLM failure the deterministic
// text stands and the error is returned for the caller to log — it never
// blocks the report (plan M7 §2.3).
func Render(ctx context.Context, c *llm.Client, r Rollup) (string, string, error) {
	text := r.Text()
	if c == nil || !c.Enabled() {
		return text, "", nil
	}
	raw, err := c.Chat(ctx, systemPrompt, text)
	if err != nil {
		return text, "", err
	}
	return text, sanitizeProse(raw), nil
}

// sanitizeProse bounds the LLM's reply: whitespace-collapsed to one
// fragment, capped at 600 characters (the numbers were already checked
// against the rollup by construction — the LLM only ever saw it).
func sanitizeProse(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	const maxProse = 600
	if runes := []rune(s); len(runes) > maxProse {
		s = string(runes[:maxProse]) + "…"
	}
	return s
}
