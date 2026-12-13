// SPDX-License-Identifier: AGPL-3.0-only

// document_test.go — the document entity's engine law (LIA-677,
// docs/product-direction.md): the key space, the sha (body bytes
// only — a title-only revision keeps it; a drift between the row's own
// fields is a named sha-mismatch, never a silent serve), the one-writer
// rule (owner-only, the operator stands over), transfer as the handover
// idiom, deletion as a revision (the key is never reused, the body
// stays in the log), and the events (one per operation, no task ref).
// Fake clock, store-level, like the rest of the suite.
package logic

import (
	"strconv"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// doc creates a document and fails the test on error.
func (e *env) doc(t *testing.T, title, body, actor string) *model.Document {
	t.Helper()
	spec := model.DocumentSpec{Title: title, Body: body, Labels: []string{"pin"}}
	out, _, err := e.core.CreateDocument(e.ctx(), e.board, spec, actor)
	if err != nil {
		t.Fatalf("create document %q: %v", title, err)
	}
	return out
}

// docRef creates a document carrying the given refs and fails the test
// on error.
func (e *env) docRef(t *testing.T, title, body string, refs []string) *model.Document {
	t.Helper()
	spec := model.DocumentSpec{Title: title, Body: body, Labels: []string{"pin"}, Refs: refs}
	out, _, err := e.core.CreateDocument(e.ctx(), e.board, spec, "pi")
	if err != nil {
		t.Fatalf("create document %q: %v", title, err)
	}
	return out
}

// docRevisions reloads a document's revision log.
func (e *env) docRevisions(t *testing.T, key string) []model.DocumentRevision {
	t.Helper()
	_, revs, err := e.core.GetDocument(e.ctx(), e.board, key)
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	return revs
}

// docEvents returns the board's events of the given kind.
func (e *env) docEvents(t *testing.T, kind model.EventKind) []model.Event {
	t.Helper()
	var out []model.Event
	for _, ev := range e.events(t, 0) {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

// The create: the key is DOC-<n> (the documents sequence — its own
// numbering, distinct from the task key space), the owner is the
// creating agent, the sha is the body's sha256, the revision log starts
// with one create record, and one doc-created event lands in the log
// with no task ref.
func TestDocumentCreate(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.register(t, "pi")
	e.add(t, "a task", nil) // the board also has tasks: T-1

	d := e.doc(t, "the doc", "# hello\nbody bytes", "pi")

	if d.Key != "DOC-1" {
		t.Fatalf("key = %q, want DOC-1 (the documents sequence, not the task key space)", d.Key)
	}
	if d.Owner != "pi" || d.CreatedBy != "pi" || d.UpdatedBy != "pi" {
		t.Fatalf("ownership: owner=%q created_by=%q updated_by=%q", d.Owner, d.CreatedBy, d.UpdatedBy)
	}
	if d.Version != 1 {
		t.Fatalf("version = %d, want 1", d.Version)
	}
	if want := store.Sha256Hex([]byte("# hello\nbody bytes")); d.Sha != want {
		t.Fatalf("sha %q != %q", d.Sha, want)
	}
	if len(d.Labels) != 1 || d.Labels[0] != "pin" {
		t.Fatalf("labels: %v", d.Labels)
	}

	revs := e.docRevisions(t, d.Key)
	if len(revs) != 1 {
		t.Fatalf("revisions = %d, want 1", len(revs))
	}
	if revs[0].Version != 1 || revs[0].Sha != d.Sha || revs[0].Actor != "pi" {
		t.Fatalf("create revision: %+v", revs[0])
	}

	evs := e.docEvents(t, model.EventDocCreated)
	if len(evs) != 1 {
		t.Fatalf("doc-created events = %d, want 1", len(evs))
	}
	if evs[0].Task != nil {
		t.Fatalf("document events carry no task ref: %+v", evs[0].Task)
	}
}

// The second create takes the next sequence number — the numbering is
// per-board, per-entity (DOC-2 beside T-1).
func TestDocumentKeySequence(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.register(t, "pi")
	d1 := e.doc(t, "one", "b1", "pi")
	d2 := e.doc(t, "two", "b2", "pi")
	if d1.Key != "DOC-1" || d2.Key != "DOC-2" {
		t.Fatalf("keys %q, %q — the documents sequence is its own", d1.Key, d2.Key)
	}
}

// The create validation: the title is required (and bounded), the body
// is required (a document is a reference WITH content) and capped at
// the board's input cap.
func TestDocumentCreateValidation(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.register(t, "pi")

	_, _, err := e.core.CreateDocument(e.ctx(), e.board, model.DocumentSpec{Title: "", Body: "b"}, "pi")
	if e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("empty title: %v", err)
	}
	_, _, err = e.core.CreateDocument(e.ctx(), e.board, model.DocumentSpec{Title: strings.Repeat("x", MaxTitleLen+1), Body: "b"}, "pi")
	if e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("long title: %v", err)
	}
	_, _, err = e.core.CreateDocument(e.ctx(), e.board, model.DocumentSpec{Title: "t", Body: ""}, "pi")
	if e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("empty body: %v", err)
	}
}

// The read: the document plus its full revision log; a missing document
// is a NOT_FOUND (a deleted document's row is gone — its log is the
// audit).
func TestDocumentGet(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.register(t, "pi")
	d := e.doc(t, "the doc", "body", "pi")

	got, revs, err := e.core.GetDocument(e.ctx(), e.board, d.Key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Key != d.Key || got.Sha != d.Sha || len(revs) != 1 {
		t.Fatalf("get: %+v, %d revisions", got, len(revs))
	}

	_, _, err = e.core.GetDocument(e.ctx(), e.board, "DOC-99")
	if e.code(t, err) != model.CodeNotFound {
		t.Fatalf("missing document: %v", err)
	}
}

// The update law: one writer — a non-owner is refused (NOT_ASSIGNEE,
// the row untouched); the owner's update bumps the version and moves
// the sha with the body; a title-only update (same body) KEEPS the sha
// and carries its note; if_version is the optimistic-concurrency law.
func TestDocumentUpdateLaw(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.register(t, "pi")
	e.register(t, "opencode")
	d := e.doc(t, "the doc", "body-v1", "pi")

	// Non-owner: refused, the row untouched.
	_, _, err := e.core.UpdateDocument(e.ctx(), e.board, d.Key, model.DocumentSpec{Title: "the doc", Body: "hax"}, "", nil, "opencode")
	if e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("non-owner update: %v", err)
	}
	if got := e.docRevisions(t, d.Key); len(got) != 1 {
		t.Fatalf("refusal changed the log: %d revisions", len(got))
	}

	// Owner, body change: version 2, the sha moves.
	updated, _, err := e.core.UpdateDocument(e.ctx(), e.board, d.Key, model.DocumentSpec{Title: "the doc", Body: "body-v2"}, "edit", nil, "pi")
	if err != nil {
		t.Fatalf("owner update: %v", err)
	}
	if updated.Version != 2 || updated.Sha != store.Sha256Hex([]byte("body-v2")) {
		t.Fatalf("updated: version=%d sha=%q", updated.Version, updated.Sha)
	}

	// Title-only (same body): the sha KEEPS, the version bumps.
	titleOnly, _, err := e.core.UpdateDocument(e.ctx(), e.board, d.Key, model.DocumentSpec{Title: "the doc, renamed", Body: "body-v2"}, "title: the doc -> the doc, renamed", nil, "pi")
	if err != nil {
		t.Fatalf("title-only update: %v", err)
	}
	if titleOnly.Version != 3 {
		t.Fatalf("version = %d, want 3", titleOnly.Version)
	}
	if titleOnly.Sha != updated.Sha {
		t.Fatalf("title-only change moved the sha: %q -> %q", updated.Sha, titleOnly.Sha)
	}

	// The optimistic-concurrency law: a stale if_version is a
	// VERSION_CONFLICT.
	stale := 2
	_, _, err = e.core.UpdateDocument(e.ctx(), e.board, d.Key, model.DocumentSpec{Title: "the doc, renamed", Body: "body-v2"}, "", &stale, "pi")
	if e.code(t, err) != model.CodeVersionConflict {
		t.Fatalf("stale if_version: %v", err)
	}

	// One doc-updated event per update, the title-only one carrying the
	// note in its revision.
	evs := e.docEvents(t, model.EventDocUpdated)
	if len(evs) != 2 {
		t.Fatalf("doc-updated events = %d, want 2", len(evs))
	}
	revs := e.docRevisions(t, d.Key)
	if len(revs) != 3 {
		t.Fatalf("revisions = %d, want 3", len(revs))
	}
	if revs[2].Note == "" {
		t.Fatal("the title-only revision carries its note (the sha is shared with the previous record)")
	}
}

// The transfer law: the handover idiom as a recorded revision. The note
// is required; only the current owner may transfer; the successor must
// be a named agent (name shape + roster membership). On success the
// owner changes, the body — and its sha — do not move, and one
// doc-transferred event records the handover.
func TestDocumentTransferLaw(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.register(t, "pi")
	e.register(t, "opencode")
	d := e.doc(t, "the doc", "body", "pi")

	// The note is required.
	_, _, err := e.core.TransferDocument(e.ctx(), e.board, d.Key, "opencode", "", "pi")
	if e.code(t, err) != model.CodeNoteRequired {
		t.Fatalf("empty note: %v", err)
	}

	// Non-owner: refused.
	_, _, err = e.core.TransferDocument(e.ctx(), e.board, d.Key, "opencode", "nope", "opencode")
	if e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("non-owner transfer: %v", err)
	}

	// The successor must be a named agent.
	_, _, err = e.core.TransferDocument(e.ctx(), e.board, d.Key, "ghost", "moving", "pi")
	if e.code(t, err) != model.CodeNotFound {
		t.Fatalf("unknown successor: %v", err)
	}
	_, _, err = e.core.TransferDocument(e.ctx(), e.board, d.Key, "  padded  ", "moving", "pi")
	if e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("malformed successor name: %v", err)
	}

	// The handover: owner moves, the sha does not.
	out, _, err := e.core.TransferDocument(e.ctx(), e.board, d.Key, "opencode", "handing the doc over", "pi")
	if err != nil {
		t.Fatalf("transfer: %v", err)
	}
	if out.Owner != "opencode" {
		t.Fatalf("owner = %q, want opencode", out.Owner)
	}
	if out.Version != 2 {
		t.Fatalf("version = %d, want 2", out.Version)
	}
	if out.Sha != store.Sha256Hex([]byte("body")) {
		t.Fatalf("transfer moved the sha: %q", out.Sha)
	}

	evs := e.docEvents(t, model.EventDocTransferred)
	if len(evs) != 1 {
		t.Fatalf("doc-transferred events = %d, want 1", len(evs))
	}
}

// The delete law: deletion is a revision. The note is required; only
// the owner may delete. The row goes (the key is unusable afterwards —
// the sequence never reuses it), the final revision keeps the body in
// the log, and one doc-deleted event records it.
func TestDocumentDeleteLaw(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.register(t, "pi")
	e.register(t, "opencode")
	d := e.doc(t, "the doc", "body-to-keep", "pi")

	// The note is required (deletion is a revision — the note is the
	// audit's why).
	_, err := e.core.DeleteDocument(e.ctx(), e.board, d.Key, "", "pi")
	if e.code(t, err) != model.CodeNoteRequired {
		t.Fatalf("empty note: %v", err)
	}

	// Non-owner: refused.
	_, err = e.core.DeleteDocument(e.ctx(), e.board, d.Key, "nope", "opencode")
	if e.code(t, err) != model.CodeNotAssignee {
		t.Fatalf("non-owner delete: %v", err)
	}

	// The deletion.
	rev, err := e.core.DeleteDocument(e.ctx(), e.board, d.Key, "superseded by the v2 note", "pi")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if rev.Note != "superseded by the v2 note" {
		t.Fatalf("final revision note: %q", rev.Note)
	}
	if rev.Sha != store.Sha256Hex([]byte("body-to-keep")) {
		t.Fatalf("the final revision keeps the body's sha: %q", rev.Sha)
	}

	// The row is gone (a read is a NOT_FOUND — the log is the audit).
	_, _, err = e.core.GetDocument(e.ctx(), e.board, d.Key)
	if e.code(t, err) != model.CodeNotFound {
		t.Fatalf("deleted document read: %v", err)
	}

	// The key is never reused: the next create is DOC-2.
	d2 := e.doc(t, "the next", "b2", "pi")
	if d2.Key != "DOC-2" {
		t.Fatalf("next key = %q, want DOC-2 (a deleted key is unusable)", d2.Key)
	}

	evs := e.docEvents(t, model.EventDocDeleted)
	if len(evs) != 1 {
		t.Fatalf("doc-deleted events = %d, want 1", len(evs))
	}
}

// The pinned-document law on the read path: the stored sha is
// re-computed from the stored body, and a drift between the row's own
// fields is a named sha-mismatch refusal (INTERNAL, retryable), never a
// silent serve.
func TestDocumentShaMismatchRead(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.register(t, "pi")
	d := e.doc(t, "the doc", "body", "pi")

	// Corrupt the stored sha (simulating bit-rot / a bad write).
	if _, err := e.core.db.ExecContext(e.ctx(),
		`UPDATE documents SET sha = 'deadbeef' WHERE board = ? AND key = ?`,
		e.board, d.Key); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	_, _, err := e.core.GetDocument(e.ctx(), e.board, d.Key)
	ce, ok := model.As(err)
	if !ok {
		t.Fatalf("non-canonical error: %v", err)
	}
	if ce.Code != model.CodeInternal {
		t.Fatalf("code = %s, want INTERNAL (the named sha-mismatch)", ce.Code)
	}
	if !strings.Contains(ce.Message, "sha-mismatch") {
		t.Fatalf("message %q does not name the sha-mismatch", ce.Message)
	}
}

// The export carries the documents section: the whole entity (rows +
// revision logs), and the snapshot's version marks the new shape.
func TestDocumentExportSection(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.register(t, "pi")
	d := e.doc(t, "the doc", "body-v1", "pi")
	e.core.UpdateDocument(e.ctx(), e.board, d.Key, model.DocumentSpec{Title: "the doc", Body: "body-v2"}, "edit", nil, "pi")

	exp, err := e.core.Export(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if exp.Version != ExportVersion {
		t.Fatalf("export version = %q, want %q", exp.Version, ExportVersion)
	}
	if len(exp.Documents) != 1 {
		t.Fatalf("documents = %d, want 1", len(exp.Documents))
	}
	if exp.Documents[0].Key != d.Key || exp.Documents[0].Sha != store.Sha256Hex([]byte("body-v2")) {
		t.Fatalf("exported document: %+v", exp.Documents[0])
	}
	if len(exp.DocumentRevisions) != 2 { // create + update
		t.Fatalf("document revisions = %d, want 2", len(exp.DocumentRevisions))
	}
}

// The list: creation order (id ascending), newest last, with the page
// law (the limit clamps).
func TestDocumentList(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.register(t, "pi")
	e.doc(t, "one", "b1", "pi")
	e.doc(t, "two", "b2", "pi")
	e.doc(t, "three", "b3", "pi")

	page, err := e.core.ListDocuments(e.ctx(), e.board, 2, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != 2 || page.Items[0].Key != "DOC-1" || page.Items[1].Key != "DOC-2" {
		t.Fatalf("page: %+v", page.Items)
	}
	if page.NextCursor == nil {
		t.Fatal("expected a next cursor on a full page")
	}
	page2, err := e.core.ListDocuments(e.ctx(), e.board, 2, 2)
	if err != nil {
		t.Fatalf("list 2: %v", err)
	}
	if len(page2.Items) != 1 || page2.Items[0].Key != "DOC-3" || page2.NextCursor != nil {
		t.Fatalf("page 2: %+v, cursor %v", page2.Items, page2.NextCursor)
	}
}

// The refs law (phase 2, LIA-679): a document's refs are same-board
// task keys, each validated at write — a dangling ref is a write-time
// error, refused in the caller's transaction, so a board read never
// shows a dead reference. The reverse of the task->document artifact
// law, which validates the same way on the task side.
func TestDocumentRefsLaw(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	t1 := e.add(t, "task one", nil)
	t2 := e.add(t, "task two", nil)

	// A valid ref: the document records the task link.
	doc := e.docRef(t, "a doc", "body", []string{t1.Key})
	if len(doc.Refs) != 1 || doc.Refs[0] != t1.Key {
		t.Fatalf("refs = %v, want [%s]", doc.Refs, t1.Key)
	}
	// The create with no refs: an empty list (not null) in the model.
	empty := e.doc(t, "no refs", "body", "pi")
	if empty.Refs == nil || len(empty.Refs) != 0 {
		t.Fatalf("no-ref doc refs = %v, want an empty (non-nil) list", empty.Refs)
	}

	// A dangling ref on create: 400 BAD_REQUEST naming the ref, and no
	// row, no event, no key burned.
	_, _, err := e.core.CreateDocument(e.ctx(), e.board, model.DocumentSpec{
		Title: "bad", Body: "body", Refs: []string{"T-999"},
	}, "pi")
	if e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("dangling ref create: code %v, want BAD_REQUEST (%v)", e.code(t, err), err)
	}
	if !strings.Contains(err.Error(), "T-999") {
		t.Fatalf("dangling ref create: the error must name the ref: %v", err)
	}
	if len(e.docEvents(t, model.EventDocCreated)) != 2 {
		t.Fatalf("the refused create left a trace: %d doc-created events, want 2", len(e.docEvents(t, model.EventDocCreated)))
	}

	// A dangling ref on update: the same law, the row keeps its old
	// refs (the refused update changes nothing).
	doc2, _, err := e.core.UpdateDocument(e.ctx(), e.board, doc.Key, model.DocumentSpec{
		Title: "a doc", Body: "body", Refs: []string{"T-999"},
	}, "edit", nil, "pi")
	if e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("dangling ref update: code %v, want BAD_REQUEST (%v)", e.code(t, err), err)
	}
	if _, revs, gerr := e.core.GetDocument(e.ctx(), e.board, doc.Key); gerr != nil {
		t.Fatalf("get after refused update: %v", gerr)
	} else if len(revs) != 1 {
		t.Fatalf("the refused update left a revision: %d, want 1", len(revs))
	}
	_ = doc2

	// A valid re-link: the refs move (a full replace).
	doc3, _, err := e.core.UpdateDocument(e.ctx(), e.board, doc.Key, model.DocumentSpec{
		Title: "a doc", Body: "body", Refs: []string{t2.Key},
	}, "re-link", nil, "pi")
	if err != nil {
		t.Fatalf("re-link: %v", err)
	}
	if len(doc3.Refs) != 1 || doc3.Refs[0] != t2.Key {
		t.Fatalf("re-linked refs = %v, want [%s]", doc3.Refs, t2.Key)
	}
}

// The search face (phase 2): the task_search phrase law over title +
// body — every whitespace-separated term required, ranked, cursor
// paginated; an empty q returns an empty page (never a full scan).
func TestDocumentSearch(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.doc(t, "alpha guide", "the alpha body", "pi")
	e.doc(t, "alpha notes", "body two", "pi")
	e.doc(t, "beta guide", "the beta body", "pi")

	// The empty query: an empty page, never a full scan.
	page, err := e.core.SearchDocuments(e.ctx(), e.board, "", 0, 0)
	if err != nil {
		t.Fatalf("empty query: %v", err)
	}
	if len(page.Items) != 0 || page.NextCursor != nil {
		t.Fatalf("empty query = %d items (next %v), want an empty page", len(page.Items), page.NextCursor)
	}

	// All terms required: "alpha guide" matches only the first doc.
	page, err = e.core.SearchDocuments(e.ctx(), e.board, "alpha guide", 0, 0)
	if err != nil {
		t.Fatalf("phrase search: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Key != "DOC-1" {
		t.Fatalf("phrase search = %v, want DOC-1 only", page.Items)
	}

	// Pagination: "alpha" matches two docs, one per page, next_cursor
	// carries the offset.
	page, err = e.core.SearchDocuments(e.ctx(), e.board, "alpha", 1, 0)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if len(page.Items) != 1 || page.NextCursor == nil {
		t.Fatalf("page 1 = %d items (next %v), want 1 + a next cursor", len(page.Items), page.NextCursor)
	}
	next, _ := strconv.Atoi(*page.NextCursor)
	page, err = e.core.SearchDocuments(e.ctx(), e.board, "alpha", 1, next)
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(page.Items) != 1 || page.NextCursor != nil {
		t.Fatalf("page 2 = %d items (next %v), want 1 and no next cursor", len(page.Items), page.NextCursor)
	}
}
