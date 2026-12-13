// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// compose_test.go — E1 briefing composer unit tests (LIA-2): the R4 wake
// carries the four-part briefing when the board state supports it, and a
// bare task's wake stays byte-identical to the pre-E1 template. Layer 1
// (the durable board comment) keeps the template in both cases.
package dispatcher

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/dispatcher/channels"
	"github.com/Greg-GB/liaisely/internal/model"
)

// TestComposeWake_BareFallback: a task with no description, no
// dependencies and no comments gets the exact pre-E1 template, and the
// layer-1 comment keeps it verbatim.
func TestComposeWake_BareFallback(t *testing.T) {
	noop := &channels.Noop{}
	h := newHarness(t, Config{Channels: map[string]channels.Channel{"a1": noop}})
	h.fb.setAgents(agent("a1", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.deliver(h.fb.Move("LIA-1", "ready"))

	if len(noop.Recorded) != 1 {
		t.Fatalf("noop recorded %d wakes, want 1", len(noop.Recorded))
	}
	want := bodyFor(RuleWorkReady, "LIA-1", "a1", 0, "")
	if got := noop.Recorded[0].Body; got != want {
		t.Fatalf("bare wake = %q, want the exact template %q", got, want)
	}
	cs := h.fb.dispatchComments("LIA-1")
	if len(cs) != 1 || cs[0].Body != want {
		t.Fatalf("layer-1 comments = %+v, want one carrying the exact template", cs)
	}
}

// TestComposeWake_Briefing: a task with description, dependencies and a
// comment gets the four-part briefing (Task, Description, Deps, Recent +
// loop conventions); the first line stays the greppable template and
// layer 1 keeps it verbatim.
func TestComposeWake_Briefing(t *testing.T) {
	noop := &channels.Noop{}
	h := newHarness(t, Config{Channels: map[string]channels.Channel{"a1": noop}})
	h.fb.setAgents(agent("a1", true, nil))

	h.fb.AddTask("LIA-9", "in_progress", "a2", "") // a blocker (the fake board enforces no engine law)
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.fb.AddTask("LIA-2", "backlog", "", "") // a blockee of LIA-1
	h.fb.SetTaskFields("LIA-1", func(t *model.Task) {
		t.Title = "E1 briefing composer"
		t.Description = "Wakes carry a context pack, not a template prompt."
		t.BlockedBy = []string{"LIA-9"}
	})
	h.fb.SetTaskFields("LIA-2", func(t *model.Task) {
		t.BlockedBy = []string{"LIA-1"}
	})
	h.fb.Reply("LIA-1", "a2")

	h.deliver(h.fb.Move("LIA-1", "ready"))

	if len(noop.Recorded) != 1 {
		t.Fatalf("noop recorded %d wakes, want 1", len(noop.Recorded))
	}
	got := noop.Recorded[0].Body

	// Line 1 is still the greppable template (the pull-side signal).
	first := got[:strings.IndexByte(got, '\n')]
	if want := bodyFor(RuleWorkReady, "LIA-1", "a1", 0, ""); first != want {
		t.Fatalf("wake first line = %q, want the template %q", first, want)
	}
	for _, part := range []string{
		"Task: E1 briefing composer",
		"Description:",
		"Wakes carry a context pack, not a template prompt.",
		"Deps:",
		"blocked by LIA-9 (in_progress)",
		"blocks LIA-2 (backlog)",
		"Recent:",
		"comment a2:",
		"moved in_progress→ready by agent",
		"Loop (LIA-1):",
	} {
		if !strings.Contains(got, part) {
			t.Fatalf("wake missing %q:\n%s", part, got)
		}
	}

	// Layer 1 keeps the template (the durable mention is unchanged).
	cs := h.fb.dispatchComments("LIA-1")
	if len(cs) != 1 || cs[0].Body != bodyFor(RuleWorkReady, "LIA-1", "a1", 0, "") {
		t.Fatalf("layer-1 comments = %+v, want one carrying the exact template", cs)
	}
}

// TestComposeWake_DegradedRead: when the task read failed (tsk nil), the
// wake falls back to the template — the composer never loses the wake.
func TestComposeWake_DegradedRead(t *testing.T) {
	h := newHarness(t, Config{})
	if got, want := h.d.composeWake(context.Background(), "d1", "LIA-1", "a1", nil),
		bodyFor(RuleWorkReady, "LIA-1", "a1", 0, ""); got != want {
		t.Fatalf("degraded wake = %q, want the template %q", got, want)
	}
}

// TestComposeWake_ResumeSection: E4 — a task with a description, a
// thread and spine events gets the Resume section between Recent and
// Loop: facts verbatim from the log (newest first), the unanswered
// mention listed exactly once, and no decisions (a reject note is
// review feedback, not a decision).
func TestComposeWake_ResumeSection(t *testing.T) {
	noop := &channels.Noop{}
	h := newHarness(t, Config{Channels: map[string]channels.Channel{"a1": noop}})
	h.fb.setAgents(agent("a1", true, nil))
	h.fb.AddTask("LIA-1", "in_progress", "", "")
	h.fb.SetTaskFields("LIA-1", func(t *model.Task) {
		t.Title = "E4 resume brief"
		t.Description = "Wakes carry the task's thread as a brief."
	})
	// Spine (the fake board enforces no engine law): a claim, the
	// claim-move, and one rejected review round.
	h.fb.emitKindLocked("LIA-1", "a2", model.EventClaimed, map[string]any{"ttl_min": 30})
	h.fb.emitKindLocked("LIA-1", "a2", model.EventTaskMoved, map[string]any{"from": "ready", "to": "in_progress"})
	h.fb.emitKindLocked("LIA-1", "greg-gb", model.EventRejected,
		map[string]any{"from": "review", "to": "in_progress", "note": "needs bar evidence"})
	// The thread: one plain comment, one unanswered mention of a1.
	if _, err := h.fb.AddComment(context.Background(), "d1", "LIA-1", "Kicking off.", "", "a2"); err != nil {
		t.Fatalf("seed comment: %v", err)
	}
	if _, err := h.fb.AddComment(context.Background(), "d1", "LIA-1", "Can you confirm the gate?", "a1", "a2"); err != nil {
		t.Fatalf("seed mention: %v", err)
	}

	h.deliver(h.fb.Move("LIA-1", "ready"))

	if len(noop.Recorded) != 1 {
		t.Fatalf("noop recorded %d wakes, want 1", len(noop.Recorded))
	}
	got := noop.Recorded[0].Body

	// Section order: Recent < Resume < Loop.
	recIdx := strings.Index(got, "\nRecent:")
	resIdx := strings.Index(got, "\nResume:")
	loopIdx := strings.Index(got, "\nLoop (LIA-1):")
	if recIdx < 0 || resIdx < 0 || loopIdx < 0 || !(recIdx < resIdx && resIdx < loopIdx) {
		t.Fatalf("wake missing or misordered sections (Recent=%d Resume=%d Loop=%d):\n%s",
			recIdx, resIdx, loopIdx, got)
	}
	resumePart := got[resIdx:loopIdx]

	// Facts: verbatim from the log, newest first (the wake's own move
	// is the newest — actor "agent" is the fake's Move actor).
	wantFacts := []string{
		"moved in_progress→ready by agent (",
		"rejected review→in_progress by greg-gb (",
		"moved ready→in_progress by a2 (",
		"claimed by a2 (",
	}
	pos := -1
	for _, f := range wantFacts {
		next := strings.Index(resumePart, "  "+f)
		if next < 0 {
			t.Fatalf("resume missing fact %q:\n%s", f, resumePart)
		}
		if next <= pos {
			t.Fatalf("resume facts out of order at %q:\n%s", f, resumePart)
		}
		pos = next
	}

	// Open questions: the unanswered mention, listed exactly once with
	// its body.
	if n := strings.Count(resumePart, "@a1 from a2 ("); n != 1 {
		t.Fatalf("resume lists the mention %d times, want exactly once:\n%s", n, resumePart)
	}
	if !strings.Contains(resumePart, "Can you confirm the gate?") {
		t.Fatalf("resume missing the question body:\n%s", resumePart)
	}
	// A reject note is not a decision (plan M8 §5 D2: done-notes and
	// approve-notes only).
	if strings.Contains(resumePart, "decisions:") {
		t.Fatalf("resume must not list a decision for a reject note:\n%s", resumePart)
	}
}

// TestComposeWake_ResumeDegrades: a degraded thread fetch drops the
// Resume section — never the wake (the E1 degradation law, extended to
// the E4 section).
func TestComposeWake_ResumeDegrades(t *testing.T) {
	inject := errors.New("injected fetch failure")

	seed := func(h *harness) {
		h.fb.AddTask("LIA-1", "in_progress", "", "")
		h.fb.SetTaskFields("LIA-1", func(t *model.Task) {
			t.Title = "E4 degraded fetch"
			t.Description = "The section drops; the wake stands."
		})
		h.fb.emitKindLocked("LIA-1", "a2", model.EventClaimed, map[string]any{"ttl_min": 30})
		if _, err := h.fb.AddComment(context.Background(), "d1", "LIA-1", "Any status on the gate?", "a1", "a2"); err != nil {
			t.Fatalf("seed mention: %v", err)
		}
	}

	// (a) the event snapshot fails: the brief keeps the open question
	// (comment feed) and drops the facts.
	{
		noop := &channels.Noop{}
		h := newHarness(t, Config{Channels: map[string]channels.Channel{"a1": noop}})
		h.fb.setAgents(agent("a1", true, nil))
		seed(h)
		h.fb.waitEventsErr = inject
		h.deliver(h.fb.Move("LIA-1", "ready"))
		if len(noop.Recorded) != 1 {
			t.Fatalf("wake lost on a degraded snapshot: recorded %d wakes", len(noop.Recorded))
		}
		got := noop.Recorded[0].Body
		if !strings.Contains(got, "Task: E4 degraded fetch") || !strings.Contains(got, "Loop (LIA-1):") {
			t.Fatalf("degraded wake lost its core sections:\n%s", got)
		}
		if !strings.Contains(got, "Resume:") || !strings.Contains(got, "open questions:") {
			t.Fatalf("degraded wake missing the comment-derived section:\n%s", got)
		}
		if strings.Contains(got, "facts:") {
			t.Fatalf("facts must drop with the snapshot:\n%s", got)
		}
	}

	// (b) both feeds fail: the brief is empty and the section drops
	// entirely — the wake still stands.
	{
		noop := &channels.Noop{}
		h := newHarness(t, Config{Channels: map[string]channels.Channel{"a1": noop}})
		h.fb.setAgents(agent("a1", true, nil))
		seed(h)
		h.fb.waitEventsErr = inject
		h.fb.listCommentsErr = inject
		h.deliver(h.fb.Move("LIA-1", "ready"))
		if len(noop.Recorded) != 1 {
			t.Fatalf("wake lost on fully degraded fetches: recorded %d wakes", len(noop.Recorded))
		}
		got := noop.Recorded[0].Body
		if !strings.Contains(got, "Task: E4 degraded fetch") || !strings.Contains(got, "Loop (LIA-1):") {
			t.Fatalf("degraded wake lost its core sections:\n%s", got)
		}
		if strings.Contains(got, "Resume:") {
			t.Fatalf("an empty brief must drop the section entirely:\n%s", got)
		}
	}
}
