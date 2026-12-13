// SPDX-License-Identifier: AGPL-3.0-only

// briefing.go — the deterministic task briefing composer (LIA-451).
//
// The pack is a pure function of the values the service read — no I/O
// of its own (the digest composer is the precedent: internal/digest's
// Compose takes its whole world as arguments), and no LLM by law: the
// prose layer (the CLI --resume surface's optional LLM_BASE_URL layer)
// never touches the pack. An MCP client that cannot run the OpenCode
// plugin or the host-side dispatcher gets the same composed wake
// context on this face.
//
// The dependency summaries carry key, status, assignee per the row's
// law: each task the briefing's task is blocked by, and each task that
// is blocked by it. A dependency whose row the task set does not carry
// is named with status "unknown" (the ref is real; the row is absent —
// the pack degrades a dependency, never drops it).
//
// The Related work section (the note entity's delivery, LIA-748 PR 2,
// docs/engine-features.md): the board's recent done-task notes ranked by
// their relation to the briefing's task — shares a paths glob > same
// parent > the keys cross-reference in either direction's text > label
// overlap; ties break by note key. A note with no relation is not
// related work, and the budget belongs to the strongest relations.
// The note body is untrusted board content carried as data (the
// standing anti-injection rule): a field of the pack, never prose the
// pack itself speaks.

package briefing

import (
	"sort"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
)

// Compose builds the briefing pack for task: the task, its dependency
// summaries (blockers in the task's declared order; blockees in the
// task set's order), the task's recent events, the board's law
// summary (the workflow's claim config + review gate), and the
// Related work section (the board's recent done-task notes, ranked by
// their relation to the briefing's task).
func Compose(task *model.Task, tasks []model.Task, events []model.Event, law *model.LawSummary, notes []model.Note) *model.TaskBriefing {
	byKey := make(map[string]model.Task, len(tasks))
	blockees := []model.DepRef{}
	for _, t := range tasks {
		byKey[t.Key] = t
		for _, dep := range t.BlockedBy {
			if dep == task.Key {
				blockees = append(blockees, model.DepRef{Key: t.Key, Status: t.Status, Assignee: t.Assignee})
			}
		}
	}
	blockers := make([]model.DepRef, 0, len(task.BlockedBy))
	for _, dep := range task.BlockedBy {
		if t, ok := byKey[dep]; ok {
			blockers = append(blockers, model.DepRef{Key: dep, Status: t.Status, Assignee: t.Assignee})
		} else {
			blockers = append(blockers, model.DepRef{Key: dep, Status: "unknown"})
		}
	}
	evs := events
	if evs == nil {
		evs = []model.Event{}
	}
	return &model.TaskBriefing{
		Task:        task,
		Blockers:    blockers,
		Blockees:    blockees,
		Events:      evs,
		Law:         *law,
		RelatedWork: relatedWork(task, byKey, notes),
	}
}

// relatedBudget is the Related work section's character budget
// (bytes, the conservative measure for UTF-8): the pack is the wake
// context — it must fit in one read. ~10 KB.
const relatedBudget = 10240

// relatedEntryOverhead is the per-entry cost outside the body: the
// key, task, and title fields and the JSON separators that carry them
// (a conservative count — the budget law is about the pack's size, and
// over-counting only makes the section smaller).
const relatedEntryOverhead = 24

// relatedWork ranks the board's recent notes by their relation to the
// briefing's task and fills the budget, strongest relation first:
//
//	tier 0: the note's task shares a paths glob with the briefing's task
//	tier 1: the note's task has the same parent
//	tier 2: the keys cross-reference in either direction's text —
//	       the note's body names the briefing's task, or the
//	       briefing's task's text names the note's task
//	tier 3: the note's task's labels overlap the briefing's task's
//
// A note with no relation is not related work (the section is the
// relations; the budget belongs to the strongest of them), and a note
// whose task row the task set does not carry degrades to the text
// relation alone (the pack degrades a note, never drops it with an
// error — the dependency idiom). Ties break by note key (the string
// order — the law's tie-break). Each body is truncated at a word
// boundary to fit the budget; an entry whose shell (key + task +
// title) no longer fits ends the section.
func relatedWork(task *model.Task, byKey map[string]model.Task, notes []model.Note) []model.RelatedNote {
	type ranked struct {
		n    model.Note
		tier int
	}
	var rel []ranked
	for _, n := range notes {
		t := byKey[n.TaskKey] // absent row: the zero value degrades the row relations
		tier := 4
		switch {
		case sharesGlob(task.Paths, t.Paths):
			tier = 0
		case task.Parent != nil && t.Parent != nil && *task.Parent == *t.Parent:
			tier = 1
		case mentions(n.Body, task.Key) || mentions(task.Title+"\n"+task.Description, n.TaskKey):
			tier = 2
		case sharesLabel(task.Labels, t.Labels):
			tier = 3
		}
		if tier < 4 {
			rel = append(rel, ranked{n, tier})
		}
	}
	sort.Slice(rel, func(i, j int) bool {
		if rel[i].tier != rel[j].tier {
			return rel[i].tier < rel[j].tier
		}
		return rel[i].n.Key < rel[j].n.Key
	})
	out := []model.RelatedNote{}
	remaining := relatedBudget
	for _, r := range rel {
		shell := len(r.n.Key) + len(r.n.TaskKey) + len(r.n.Title) + relatedEntryOverhead
		if shell > remaining {
			break // the section is full: no room even for an entry shell
		}
		body := r.n.Body
		if len(body) > remaining-shell {
			if remaining-shell < 3 {
				break // not even the truncation ellipsis (three bytes) fits
			}
			body = truncateWord(body, remaining-shell)
		}
		out = append(out, model.RelatedNote{Key: r.n.Key, Task: r.n.TaskKey, Title: r.n.Title, Body: body})
		remaining -= shell + len(body)
	}
	return out
}

// sharesGlob reports whether the two path declarations share a glob
// (the exact string — a glob is its own identity; the scope-drift
// matcher is the engine's, not the ranking's concern).
func sharesGlob(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

// sharesLabel reports whether the two label sets overlap.
func sharesLabel(a, b []string) bool {
	seen := make(map[string]bool, len(b))
	for _, y := range b {
		seen[y] = true
	}
	for _, x := range a {
		if seen[x] {
			return true
		}
	}
	return false
}

// mentions reports whether key appears in text as a whole word — the
// boundary is a non-word character or the string's edge, so "T-1" is
// not mentioned in "T-12" (the digit after the key is a word character)
// and not in "XT-1" (the letter before it is).
func mentions(text, key string) bool {
	if key == "" {
		return false
	}
	for off := 0; ; {
		i := strings.Index(text[off:], key)
		if i < 0 {
			return false
		}
		i += off
		before := i == 0 || !isWordChar(text[i-1])
		after := i+len(key) == len(text) || !isWordChar(text[i+len(key)])
		if before && after {
			return true
		}
		off = i + 1
	}
}

func isWordChar(c byte) bool {
	return c == '_' ||
		(c >= '0' && c <= '9') ||
		(c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z')
}

// truncateWord cuts s to at most cap bytes on a word boundary — the
// note renderer's idiom (internal/logic/note.go) made strict: the
// ellipsis that marks the truncation sits INSIDE the cap, so a
// truncated result never exceeds cap bytes (the budget law counts
// bytes; the ellipsis is three of them). The cut is the last space at
// or before it, else the hard cut. A cap below the ellipsis yields the
// ellipsis alone.
func truncateWord(s string, cap int) string {
	if len(s) <= cap {
		return s
	}
	if cap <= 3 {
		return "…"
	}
	cut := s[:cap-3]
	if i := strings.LastIndex(cut, " "); i > 0 {
		cut = cut[:i]
	}
	return cut + "…"
}
