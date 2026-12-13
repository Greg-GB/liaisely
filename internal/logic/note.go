// SPDX-License-Identifier: AGPL-3.0-only

// note.go — the board-scoped note entity (LIA-748,
// docs/engine-features.md): the engine-authored, append-only record of a
// done task — the "what was learned" half of the board's memory.
//
// The provenance law (this file owns it):
//
//   - a note is written by the BOARD ACTOR inside the done move's
//     transaction (doneNoteTx, called from applyMoveTx — the single
//     choke point every terminal path rides, so no path can forget):
//     the note exists iff the move exists. A refused move writes no
//     note; a cancelled task writes no note (only the PRIMARY end
//     earns one);
//   - a note is APPEND-ONLY — never updated, never deleted. Done is
//     terminal-final, so one note per task, ever; the UNIQUE
//     board+task_key constraint is the law's backstop;
//   - the note is distinct from the document (DOC-): a document is
//     owner-authored, versioned, sha-pinned, and mutable; a note is
//     engine-authored and final. The two provenances stay separate
//     entities.
//
// The byte-stable rendering law: the body is a pure function of the
// task state at done, the task's event slice, the thread tail, the
// verdict reports, and the anchor (the done event's timestamp) — no
// wall clock, no I/O in the renderer. The same state + the same anchor
// re-renders to identical bytes; the stored sha is the pin that
// catches a drift (the read re-verifies it, like the pinned document).
package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// noteEventCap bounds the task's event slice the note scans (the
// timeline's first-active walk is oldest-first; a task with more
// events than the cap keeps its oldest noteEventCap — the walk then
// degrades to "(unknown)" deterministically, never to a different
// answer for the same log).
const noteEventCap = 1000

// noteTailCap is the thread tail's window: the last 5 comments.
const noteTailCap = 5

// noteCommentCap is the per-comment size cap in the thread tail
// (truncation at a word boundary, the render law).
const noteCommentCap = 500

// noteVerdict is one review-verdict report as the note records it
// (the pr-fact row's verdict half — the state columns stay GitHub's
// observation, the verdict is the reviewer's; the note carries the
// judgment, not the observation).
type noteVerdict struct {
	PR      string
	Verdict string
	Note    string
	By      string
	At      time.Time
}

// doneNoteTx writes the note for the task that pm lands in the
// primary end status — inside the caller's transaction (the done
// move's: the note exists iff the move exists). It is the single
// choke point: applyMoveTx is the one function every terminal path
// rides (the move, the approve, the rollup reflex), so the law holds
// for every path by construction. A move that does not land in the
// primary end (a cancel, an active-role move) writes nothing.
func (c *Core) doneNoteTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, t *store.TaskRow, pm *plannedMove, now time.Time) (int64, error) {
	if pm.heartbeat || pm.patch.Status == t.Status {
		return 0, nil
	}
	_, wf, err := c.boardAndWorkflow(ctx, tx, b.Key)
	if err != nil {
		return 0, err
	}
	endSt, err := wf.PrimaryEnd()
	if err != nil {
		return 0, model.Internalf("note %s: %v", t.Key, err)
	}
	if pm.patch.Status != endSt.Key {
		return 0, nil // not the primary end (a cancellation writes no note)
	}
	activeSt, _ := wf.ByRole(model.RoleActive)
	post := postMoveRow(t, pm.patch)
	events, err := noteEvents(ctx, tx, t.ID)
	if err != nil {
		return 0, model.Internalf("note %s: %v", t.Key, err)
	}
	comments, err := lastComments(ctx, tx, t.ID, noteTailCap)
	if err != nil {
		return 0, model.Internalf("note %s: %v", t.Key, err)
	}
	verdicts, err := noteVerdicts(ctx, tx, b.Key, t.Key, events)
	if err != nil {
		return 0, model.Internalf("note %s: %v", t.Key, err)
	}
	body := renderNote(b.Key, post, pm, events, comments, verdicts, activeSt.Key, now)
	id, err := store.NextNoteID(ctx, tx)
	if err != nil {
		return 0, model.Internalf("note %s: %v", t.Key, err)
	}
	row := &store.NoteRow{
		Board:     b.Key,
		Key:       fmt.Sprintf("NT-%d", id),
		TaskKey:   t.Key,
		Title:     t.Title,
		Body:      body,
		Sha:       store.Sha256Hex([]byte(body)),
		CreatedBy: boardActor,
		CreatedAt: now,
	}
	if _, err := store.CreateNoteTx(ctx, tx, row); err != nil {
		return 0, model.Internalf("note %s: %v", t.Key, err)
	}
	return row.ID, nil
}

// postMoveRow applies a status patch to a copy of the pre-move row —
// the task state at done, without re-reading (the patch is the
// move's own write; the row's other fields are unchanged by it).
func postMoveRow(t *store.TaskRow, p store.StatusPatch) *store.TaskRow {
	out := *t
	out.Status = p.Status
	if p.Assignee != nil {
		out.Assignee = *p.Assignee
	}
	if p.ClaimExpiresAt != nil {
		out.ClaimExpiresAt = p.ClaimExpiresAt
	}
	if p.BlockedStatus != nil {
		out.BlockedStatus = p.BlockedStatus
	}
	if p.BlockedReason != nil {
		out.BlockedReason = p.BlockedReason
	}
	if p.AwaitingMergeSince != nil {
		out.AwaitingMergeSince = p.AwaitingMergeSince
	}
	if p.LastGateRefusal != nil {
		out.LastGateRefusal = p.LastGateRefusal
	}
	if p.Labels != nil {
		out.Labels = *p.Labels
	}
	if p.Cost != nil {
		out.Cost = p.Cost
	}
	out.Version++
	return &out
}

// noteEvents collects the task's event slice for the note: the
// oldest noteEventCap events (the timeline walk) plus, when the
// window is full (a long-lived task), the newest 100 (the verdict
// trail sits at the tail). The union is de-duplicated on seq and
// ordered oldest-first — a deterministic function of the log.
func noteEvents(ctx context.Context, q store.Queryer, taskID int64) ([]*store.Event, error) {
	asc, err := store.EventsForTaskAsc(ctx, q, taskID, noteEventCap)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]bool, len(asc))
	for _, e := range asc {
		seen[e.Seq] = true
	}
	if len(asc) == noteEventCap {
		desc, err := store.EventsForTask(ctx, q, taskID, 100)
		if err != nil {
			return nil, err
		}
		for _, e := range desc {
			if !seen[e.Seq] {
				asc = append(asc, e)
				seen[e.Seq] = true
			}
		}
	}
	sortEventsAsc(asc)
	return asc, nil
}

// sortEventsAsc orders a slice of events by seq ascending (the note's
// canonical order; the merge in noteEvents can interleave two windows).
func sortEventsAsc(evs []*store.Event) {
	for i := 1; i < len(evs); i++ {
		for j := i; j > 0 && evs[j-1].Seq > evs[j].Seq; j-- {
			evs[j-1], evs[j] = evs[j], evs[j-1]
		}
	}
}

// lastComments returns the task's last n comments in seq order
// (ListComments is newest-first; the tail is the first page reversed).
func lastComments(ctx context.Context, q store.Queryer, taskID int64, n int) ([]*store.CommentRow, error) {
	rows, _, err := store.ListComments(ctx, q, taskID, n, 0)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return rows, nil
}

// noteVerdicts collects the task's review-verdict reports from the
// event slice: a pr-fact event with a note key and NO check key is a
// verdict (the four pr-fact writer shapes: state {pr,from,to}, check
// {pr,check,conclusion,from,to}, diff {pr,diff_files,…}, verdict
// {pr,from,to,note}). The verdict VALUE comes from the pr-fact row
// (the reviewer's half — the event carries the note, the row carries
// pass|fail). One line per distinct PR, in first-appearance order
// (the row is the latest state; a re-report overwrites, it does not
// append).
func noteVerdicts(ctx context.Context, q store.Queryer, board, taskKey string, events []*store.Event) ([]noteVerdict, error) {
	var out []noteVerdict
	seen := map[string]bool{}
	for _, e := range events {
		if e.Kind != string(model.EventPRFact) {
			continue
		}
		d, err := e.Data()
		if err != nil {
			continue
		}
		m, ok := d.(map[string]any)
		if !ok {
			continue
		}
		note, _ := m["note"].(string)
		if note == "" {
			continue
		}
		if _, hasCheck := m["check"]; hasCheck {
			continue
		}
		ref, _ := m["pr"].(string)
		if ref == "" || seen[ref] {
			continue
		}
		row, err := store.GetPRFact(ctx, q, board, taskKey, ref)
		if err != nil {
			return nil, err
		}
		if row == nil {
			continue
		}
		seen[ref] = true
		out = append(out, noteVerdict{
			PR:      ref,
			Verdict: row.ReviewVerdict,
			Note:    row.ReviewNote,
			By:      row.ReportedBy,
			At:      row.LastReported,
		})
	}
	return out, nil
}

// GetNote is the (board, key) point read. The read enforces the sha
// pin: the stored sha is re-computed from the stored body, and a drift
// is a named sha-mismatch refusal, never a silent serve (the
// pinned-document law, the note's version).
func (c *Core) GetNote(ctx context.Context, board, key string) (*model.Note, error) {
	row, err := store.GetNoteByBoardKey(ctx, c.db, board, key)
	if err != nil {
		return nil, model.Internalf("load note: %v", err)
	}
	if row == nil {
		return nil, model.NotFound("note " + key)
	}
	if want := store.Sha256Hex([]byte(row.Body)); want != row.Sha {
		return nil, model.Keyf(model.CodeInternal,
			"sha-mismatch: note "+key+" body drifted from its stored sha — restore from a backup", key)
	}
	return noteToModel(row), nil
}

// ListNotes returns one page of the board's notes in creation order
// (the notes sequence is the ordering), newest last.
func (c *Core) ListNotes(ctx context.Context, board string, limit, cursor int) (*model.Page[model.Note], error) {
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	rows, next, err := store.ListNotes(ctx, c.db, board, limit, cursor)
	if err != nil {
		return nil, model.Internalf("list notes: %v", err)
	}
	items := make([]model.Note, 0, len(rows))
	for _, r := range rows {
		items = append(items, *noteToModel(r))
	}
	page := &model.Page[model.Note]{Items: items}
	if next > 0 {
		n := strconv.Itoa(next)
		page.NextCursor = &n
	}
	return page, nil
}

// noteToModel maps a notes row to the wire shape.
func noteToModel(r *store.NoteRow) *model.Note {
	return &model.Note{
		Key:       r.Key,
		Board:     r.Board,
		TaskKey:   r.TaskKey,
		Title:     r.Title,
		Body:      r.Body,
		Sha:       r.Sha,
		CreatedBy: r.CreatedBy,
		CreatedAt: r.CreatedAt,
	}
}

// renderNote is the note's pure renderer (the byte-stable rendering
// law, docs/engine-features.md): a pure function of the board key, the
// task state at done, the done move, the event slice (oldest-first),
// the thread tail (seq order), the verdict reports, the active
// status key, and the anchor (the done event's timestamp). No wall
// clock, no I/O: the same inputs re-render to identical bytes.
//
// The six sections, in order:
//
//  1. identity — key, title, final status, board, who/when
//  2. evidence — the done note (on a review-gated board the
//     approving reviewer's note IS the done note; it is named in the
//     judgment trail as well)
//  3. what landed — the PR artifact, the declared scope, the labels
//  4. thread — the last 5 comments, truncated at word boundaries
//  5. judgment — the review decision + the verdict reports
//  6. timeline — created / first active / done, lead and cycle
func renderNote(board string, t *store.TaskRow, pm *plannedMove, events []*store.Event,
	comments []*store.CommentRow, verdicts []noteVerdict, activeSt string, anchor time.Time) string {

	var sb strings.Builder
	sb.WriteString("# " + t.Key + " — " + t.Title + "\n\n")

	// 1. identity.
	sb.WriteString("- board: " + board + "\n")
	sb.WriteString("- status: " + t.Status + "\n")
	sb.WriteString("- done by: " + pm.patch.Actor + "\n")
	sb.WriteString("- done at: " + formatNoteTime(anchor) + "\n\n")

	// 2. evidence.
	sb.WriteString("## Evidence\n\n")
	note, _ := pm.data["note"].(string)
	if note == "" {
		sb.WriteString("(no note)\n")
	} else {
		sb.WriteString(note + "\n")
	}
	sb.WriteString("\n")

	// 3. what landed.
	sb.WriteString("## What landed\n\n")
	prs := make([]string, 0)
	for _, a := range t.Artifacts {
		if a.Kind != "pr" {
			continue
		}
		line := "- PR: #" + a.Ref
		if a.URL != "" {
			line += " (" + a.URL + ")"
		}
		prs = append(prs, line)
	}
	if len(prs) == 0 {
		sb.WriteString("- PR: (none)\n")
	} else {
		for _, l := range prs {
			sb.WriteString(l + "\n")
		}
	}
	if len(t.Paths) == 0 {
		sb.WriteString("- scope: (default)\n")
	} else {
		sb.WriteString("- scope: " + strings.Join(t.Paths, " ") + "\n")
	}
	if len(t.Labels) == 0 {
		sb.WriteString("- labels: (none)\n")
	} else {
		sb.WriteString("- labels: " + strings.Join(t.Labels, ", ") + "\n")
	}
	sb.WriteString("\n")

	// 4. thread (the last 5 comments, seq order).
	sb.WriteString("## Thread\n\n")
	if len(comments) == 0 {
		sb.WriteString("- (no comments)\n")
	} else {
		for _, cm := range comments {
			body := strings.ReplaceAll(cm.Body, "\n", " ")
			sb.WriteString("- **" + cm.Author + "** (" + formatNoteTime(cm.CreatedAt) + "): " +
				truncateWord(body, noteCommentCap) + "\n")
		}
	}
	sb.WriteString("\n")

	// 5. judgment.
	sb.WriteString("## Judgment\n\n")
	decision := ""
	if t.ReviewDecisionJSON != nil && *t.ReviewDecisionJSON != "" {
		var d model.ReviewDecision
		if jsonErr := json.Unmarshal([]byte(*t.ReviewDecisionJSON), &d); jsonErr == nil {
			decision = d.Class
			if d.Reviewer != "" {
				decision += " (reviewer: " + d.Reviewer + ")"
			}
			decision += " — reason: " + d.Reason
			if d.Rule != "" {
				decision += " [rule: " + d.Rule + "]"
			}
		}
	}
	if decision == "" {
		sb.WriteString("- decision: (none)\n")
	} else {
		sb.WriteString("- decision: " + decision + "\n")
	}
	if len(verdicts) == 0 {
		sb.WriteString("- verdict: (none)\n")
	} else {
		for _, v := range verdicts {
			line := "- verdict: " + v.Verdict + " (PR #" + v.PR
			if v.By != "" {
				line += ", " + v.By
			}
			line += ", " + formatNoteTime(v.At) + ")"
			if v.Note != "" {
				line += " — " + truncateWord(strings.ReplaceAll(v.Note, "\n", " "), noteCommentCap)
			}
			sb.WriteString(line + "\n")
		}
	}
	// The approving reviewer's note (a review-gated board: the done
	// move is the approval) — named here as the judgment it is, beside
	// the evidence it carries.
	if pm.kind == model.EventApproved {
		n, _ := pm.data["note"].(string)
		line := "- approved: " + pm.patch.Actor + " (" + formatNoteTime(anchor) + ")"
		if n != "" {
			line += " — " + truncateWord(strings.ReplaceAll(n, "\n", " "), noteCommentCap)
		}
		sb.WriteString(line + "\n")
	}
	sb.WriteString("\n")

	// 6. timeline.
	sb.WriteString("## Timeline\n\n")
	sb.WriteString("- created: " + formatNoteTime(t.CreatedAt) + "\n")
	firstActive := firstActiveAt(events, activeSt)
	if firstActive.IsZero() {
		sb.WriteString("- first active: (unknown)\n")
	} else {
		sb.WriteString("- first active: " + formatNoteTime(firstActive) + "\n")
	}
	sb.WriteString("- done: " + formatNoteTime(anchor) + "\n")
	sb.WriteString("- lead: " + humanDuration(anchor.Sub(t.CreatedAt)) + "\n")
	if firstActive.IsZero() {
		sb.WriteString("- cycle: (n/a)\n")
	} else {
		sb.WriteString("- cycle: " + humanDuration(anchor.Sub(firstActive)) + "\n")
	}
	return sb.String()
}

// firstActiveAt finds the first event that lands the task in the
// active role: a claim grant, a move into the active status, or a
// rejection (review → active). Zero time when the window holds none
// (the timeline degrades to "(unknown)", deterministically).
func firstActiveAt(events []*store.Event, activeSt string) time.Time {
	for _, e := range events {
		switch e.Kind {
		case string(model.EventClaimed):
			return e.At
		case string(model.EventTaskMoved), string(model.EventRejected), string(model.EventApproved):
			d, err := e.Data()
			if err != nil {
				continue
			}
			m, ok := d.(map[string]any)
			if !ok {
				continue
			}
			if to, _ := m["to"].(string); to == activeSt {
				return e.At
			}
		}
	}
	return time.Time{}
}

// formatNoteTime is the note's timestamp format (RFC3339, UTC —
// the store's canonical text form, so a re-render of the same
// instant is byte-identical).
func formatNoteTime(t time.Time) string {
	if t.IsZero() {
		return "(unknown)"
	}
	return t.UTC().Format(time.RFC3339)
}

// truncateWord deterministically truncates s to cap bytes at a word
// boundary: cut at cap, back off to the last space, and mark the
// truncation with an ellipsis. A string at or under the cap is
// untouched (the no-op is part of the law).
func truncateWord(s string, cap int) string {
	if len(s) <= cap {
		return s
	}
	cut := s[:cap]
	if i := strings.LastIndex(cut, " "); i > 0 {
		cut = cut[:i]
	}
	return cut + "…"
}

// humanDuration renders a duration as d/h/m (minutes resolution;
// sub-minute work renders 0m): "5d 17h 15m", "17h 30m", "45m", "0m".
// Negative durations clamp to zero (a clock skew in the log must not
// render a minus sign).
func humanDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Truncate(time.Minute)
	days := int(d.Hours() / 24)
	hours := int(d.Hours()) % 24
	mins := int(d.Minutes()) % 60
	var parts []string
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%dd", days))
	}
	if hours > 0 || days > 0 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
	}
	if mins > 0 || len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("%dm", mins))
	}
	return strings.Join(parts, " ")
}
