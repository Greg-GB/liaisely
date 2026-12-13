// SPDX-License-Identifier: AGPL-3.0-only

// Package resume — the E4 resume summaries (plan M8 §5 D2).
//
// UC5 (master plan §7): a session dies mid-task; the successor resumes
// from the task's activity + comments. This package makes that resume a
// first-class artifact: a deterministic compressor walks the task's
// thread and emits a fixed-section brief.
//
// The deterministic floor is the product (plan M8 locked decision 2):
// the composer is a pure function of the thread — no I/O, no clock, the
// same inputs always give the same brief — with exact, verbatim content:
//
//	facts         — the task's lifecycle spine from the activity log
//	                (creation, claim, move, done, and review events with
//	                actors and times, rendered straight from the log
//	                fields), newest first
//	open questions — unanswered @mention comments: a mention with no
//	                later reply by the mentioned agent. The reply law is
//	                the plan-M6 one (also R5's, dispatcher.hasReply):
//	                "reply = comment by mentioned agent with greater
//	                comment id" (comment ids are monotonic). Each
//	                unanswered mention comment is listed exactly once.
//	decisions     — done-notes and approve-notes, quoted short.
//
// A bare task (no thread beyond its own events) gets the facts section
// only — empty sections are omitted, so this falls out of the render.
//
// The LLM layer (gated on LLM_BASE_URL, the M7 §2.3 pattern) may fold
// the comment thread into tighter prose. The facts section is never
// LLM-touched: the LLM's only input is the comment thread, and its
// output is appended after the deterministic brief, never inside it. An
// unset client means zero calls, ever; a failure degrades to the
// deterministic brief, never blocks it.
//
// Surfaces: the `Resume:` section of the E1 context pack
// (internal/dispatcher, deterministic only — the wake is the pull-side
// machine signal and stays byte-stable) and `liaisely task get <key>
// --resume` (CLI, the human read surface where the optional prose
// layer lives).
package resume

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/llm"
	"github.com/Greg-GB/liaisely/internal/model"
)

const (
	// Section bounds (the brief is a wake-sized artifact; the full
	// thread stays on the board).
	maxFacts     = 10
	maxQuestions = 5
	maxDecisions = 3

	// quoteBound caps a decision note to a short quote.
	quoteBound = 200
)

// Fact is one lifecycle event from the activity log, rendered verbatim
// (every field is the log's, none re-derived).
type Fact struct {
	Kind  string // the event kind: claimed / task-moved / approved / rejected
	Actor string
	At    time.Time
	From  string // from status (moves, approve, reject; empty when absent)
	To    string // to status (same)
}

// Question is one unanswered @mention comment.
type Question struct {
	Mentioned string    // the mentioned agent
	Author    string    // who raised it
	At        time.Time // when raised
	Body      string    // one-line digest of the comment
}

// Decision is one done-note or approve-note, quoted short.
type Decision struct {
	Kind  string // "done" or "approved"
	Actor string
	At    time.Time
	Note  string // the short quote
}

// Brief is the deterministic resume brief: the fixed sections, each
// newest first, each bounded.
type Brief struct {
	Task      string
	Facts     []Fact
	Questions []Question
	Decisions []Decision
}

// spineKinds are the fact kinds: the task's lifecycle spine (creation,
// claims, moves, done, the review actions). Everything else on the log
// (comments, mentions, patches) belongs to the other sections or stays
// on the board.
var spineKinds = map[model.EventKind]bool{
	model.EventTaskCreated: true,
	model.EventClaimed:     true,
	model.EventTaskMoved:   true,
	model.EventApproved:    true,
	model.EventRejected:    true,
}

// Compose builds the brief from a task's thread. It is a pure function:
// no I/O, no clock, no side effects — the same inputs always give the
// same brief (fixture-tested, exact). taskKey filters the events;
// endStatus is the workflow's primary end key ("" when the workflow
// read degraded — decisions then carry approve-notes only); comments and
// events are the task's thread in any order (the composer sorts).
func Compose(taskKey, endStatus string, comments []model.Comment, events []model.Event) *Brief {
	b := &Brief{Task: taskKey}

	// Facts: the spine events for this task, newest first, bounded.
	var spine []Fact
	for i := range events {
		ev := events[i]
		if ev.Task == nil || *ev.Task != taskKey || !spineKinds[ev.Kind] {
			continue
		}
		f := Fact{Kind: string(ev.Kind), Actor: ev.Actor, At: ev.At}
		if m, ok := ev.Data.(map[string]any); ok {
			f.From, _ = m["from"].(string)
			f.To, _ = m["to"].(string)
		}
		spine = append(spine, f)
	}
	sort.Slice(spine, func(i, j int) bool {
		if !spine[i].At.Equal(spine[j].At) {
			return spine[i].At.After(spine[j].At)
		}
		return spine[i].Kind < spine[j].Kind
	})
	if len(spine) > maxFacts {
		spine = spine[:maxFacts]
	}
	b.Facts = spine

	// Open questions: mention comments with no later reply by the
	// mentioned agent (the plan-M6 reply law: greater comment id).
	// Each comment is listed exactly once.
	var qs []Question
	for i := range comments {
		c := comments[i]
		if c.At == nil || *c.At == "" {
			continue
		}
		mentioned := *c.At
		answered := false
		for j := range comments {
			if comments[j].Author == mentioned && comments[j].ID > c.ID {
				answered = true
				break
			}
		}
		if answered {
			continue
		}
		qs = append(qs, Question{
			Mentioned: mentioned,
			Author:    c.Author,
			At:        c.CreatedAt,
			Body:      strings.Join(strings.Fields(c.Body), " "),
		})
	}
	sort.Slice(qs, func(i, j int) bool {
		if !qs[i].At.Equal(qs[j].At) {
			return qs[i].At.After(qs[j].At)
		}
		return qs[i].Mentioned < qs[j].Mentioned
	})
	if len(qs) > maxQuestions {
		qs = qs[:maxQuestions]
	}
	b.Questions = qs

	// Decisions: done-notes (moves into the primary end with a note) and
	// approve-notes (the gated path's done), quoted short.
	var ds []Decision
	for i := range events {
		ev := events[i]
		if ev.Task == nil || *ev.Task != taskKey {
			continue
		}
		note, _ := ev.Data.(map[string]any)["note"].(string)
		switch ev.Kind {
		case model.EventTaskMoved:
			if to, _ := ev.Data.(map[string]any)["to"].(string); endStatus != "" && to == endStatus && note != "" {
				ds = append(ds, Decision{Kind: "done", Actor: ev.Actor, At: ev.At, Note: quote(note)})
			}
		case model.EventApproved:
			if note != "" {
				ds = append(ds, Decision{Kind: "approved", Actor: ev.Actor, At: ev.At, Note: quote(note)})
			}
		}
	}
	sort.Slice(ds, func(i, j int) bool {
		if !ds[i].At.Equal(ds[j].At) {
			return ds[i].At.After(ds[j].At)
		}
		return ds[i].Actor < ds[j].Actor
	})
	if len(ds) > maxDecisions {
		ds = ds[:maxDecisions]
	}
	b.Decisions = ds

	return b
}

// Empty reports whether the brief carries no section at all.
func (b *Brief) Empty() bool {
	return len(b.Facts) == 0 && len(b.Questions) == 0 && len(b.Decisions) == 0
}

// Text renders the brief deterministically: a fixed section set, fixed
// line grammar, newest first. Empty sections are omitted, so a bare task
// (no thread beyond its own events) reads as the facts section only.
// This is the output that stands on its own (no LLM) and the only board
// content the LLM layer is shown (the comment thread, not this text).
func (b *Brief) Text() string {
	var out strings.Builder
	if len(b.Facts) > 0 {
		out.WriteString("facts:\n")
		for _, f := range b.Facts {
			out.WriteString("  " + factLine(f) + "\n")
		}
	}
	if len(b.Questions) > 0 {
		out.WriteString("open questions:\n")
		for _, q := range b.Questions {
			out.WriteString(fmt.Sprintf("  @%s from %s (%s): %s\n",
				q.Mentioned, q.Author, q.At.UTC().Format(time.RFC3339), q.Body))
		}
	}
	if len(b.Decisions) > 0 {
		out.WriteString("decisions:\n")
		for _, d := range b.Decisions {
			out.WriteString(fmt.Sprintf("  %s by %s (%s): %s\n",
				d.Kind, d.Actor, d.At.UTC().Format(time.RFC3339), d.Note))
		}
	}
	return strings.TrimRight(out.String(), "\n")
}

// factLine renders one spine event straight from its log fields
// (verbatim: no re-derivation, no paraphrase).
func factLine(f Fact) string {
	t := f.At.UTC().Format(time.RFC3339)
	switch f.Kind {
	case string(model.EventTaskCreated):
		return fmt.Sprintf("created by %s (%s)", f.Actor, t)
	case string(model.EventClaimed):
		return fmt.Sprintf("claimed by %s (%s)", f.Actor, t)
	case string(model.EventTaskMoved):
		return movedLine(f, "moved", t)
	case string(model.EventApproved):
		return movedLine(f, "approved", t)
	case string(model.EventRejected):
		return movedLine(f, "rejected", t)
	default:
		return fmt.Sprintf("%s by %s (%s)", f.Kind, f.Actor, t)
	}
}

func movedLine(f Fact, verb, t string) string {
	if f.From != "" && f.To != "" {
		return fmt.Sprintf("%s %s→%s by %s (%s)", verb, f.From, f.To, f.Actor, t)
	}
	return fmt.Sprintf("%s by %s (%s)", verb, f.Actor, t)
}

// quote collapses a note to one line and bounds it to a short quote.
func quote(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > quoteBound {
		return string(r[:quoteBound]) + "…"
	}
	return s
}

const systemPrompt = `You summarize discussion threads on a kanban board. From the comment thread given, write a short plain-text summary of what was discussed and agreed: 2 to 4 sentences, no markdown, no headings. Use only what is said in the thread — never invent or re-derive anything. If the thread is quiet, say so in one sentence.`

// Render returns (deterministic text, prose, error). The deterministic
// text is always produced. Prose is non-empty only when a client is
// enabled, the thread is non-empty (an empty thread is never sent to the
// LLM), and the call succeeded. The LLM's only input is the comment
// thread — the facts section is never LLM-touched. On any failure the
// deterministic text stands and the error is returned for the caller to
// log — it never blocks the brief (plan M7 §2.3).
func Render(ctx context.Context, c *llm.Client, b *Brief, thread []model.Comment) (string, string, error) {
	text := b.Text()
	if c == nil || !c.Enabled() || len(thread) == 0 {
		return text, "", nil
	}
	raw, err := c.Chat(ctx, systemPrompt, threadText(thread))
	if err != nil {
		return text, "", err
	}
	return text, sanitizeProse(raw), nil
}

// threadText renders the comment thread as the LLM's only input: one
// line per comment, author + time + body.
func threadText(thread []model.Comment) string {
	lines := make([]string, 0, len(thread))
	for _, c := range thread {
		lines = append(lines, fmt.Sprintf("comment %s (%s): %s",
			c.Author, c.CreatedAt.UTC().Format(time.RFC3339),
			strings.Join(strings.Fields(c.Body), " ")))
	}
	return strings.Join(lines, "\n")
}

// sanitizeProse bounds the LLM's reply: whitespace-collapsed to one
// fragment, capped at 600 characters (the same bound as the M8 D1
// digest prose).
func sanitizeProse(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	const maxProse = 600
	if runes := []rune(s); len(runes) > maxProse {
		s = string(runes[:maxProse]) + "…"
	}
	return s
}
