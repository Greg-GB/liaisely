// SPDX-License-Identifier: AGPL-3.0-only

// document.go — the board-scoped document entity (LIA-677,
// docs/product-direction.md): a first-class, versioned, sha-pinned,
// searchable reference. A document is a reference, not a work item — no
// claim, no status, no lifecycle.
//
// The laws (the design note's Decisions, 2026-12-03):
//
//   - the key is "DOC-<n>" — the documents sequence is its own (distinct
//     from the task key space, which rides the board's key_prefix); a
//     deleted key is never reused (the AUTOINCREMENT sequence);
//   - the sha is over the body bytes only — markdown is its own
//     canonical form. A title-only revision keeps the sha and carries a
//     note; a body change moves it. A pin verified against the body and
//     seeing drift is a named sha-mismatch, never silently consumed (the
//     pinned-document law, AGENTS.md) — the read path re-checks the
//     stored sha against the stored body, so a corrupt row is a named
//     integrity refusal, not a silent serve;
//   - one writer: owner-only edits. transfer changes the owner (the
//     handover idiom as a recorded revision). The operator stands over
//     the actor-scoped check, like every other actor-scoped check in the
//     engine;
//   - delete is a revision: the row goes, the key is unusable
//     afterwards, the body stays in the log (the board is an audit
//     system — deletion is never erasure);
//   - every operation appends its event in the same transaction
//     (doc-created / doc-updated / doc-transferred / doc-deleted) —
//     document events carry no task ref (the log row's task_id is null;
//     the document's key rides the data payload).
package logic

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// CreateDocument creates a document on the board: the owner is the
// creating agent, the key is DOC-<id> (the documents sequence), the
// initial sha is the body's sha256, and the first revision records the
// create. One doc-created event, same transaction.
func (c *Core) CreateDocument(ctx context.Context, board string, spec model.DocumentSpec, actor string) (*model.Document, []model.DocumentRevision, error) {
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(spec.Title) == "" {
		return nil, nil, model.BadRequest("title required")
	}
	if len(spec.Title) > MaxTitleLen {
		return nil, nil, model.BadRequest("title exceeds " + strconv.Itoa(MaxTitleLen) + " chars")
	}
	if strings.TrimSpace(spec.Body) == "" {
		return nil, nil, model.BadRequest("body required (a document is a reference with content)")
	}
	if err := checkInputLen("document body", spec.Body, capBytes); err != nil {
		return nil, nil, err
	}
	var (
		out  *model.Document
		revs []model.DocumentRevision
		seqs []int64
	)
	err = store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		now := c.clock.Now()
		if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
			return err
		}
		// The refs law (phase 2): each ref is a same-board task key,
		// validated at write — a dangling ref is a write-time error.
		if err := validateDocRefsTx(ctx, tx, b.Key, spec.Refs); err != nil {
			return err
		}
		id, err := store.NextDocumentID(ctx, tx)
		if err != nil {
			return model.Internalf("next document id: %v", err)
		}
		row := &store.DocumentRow{
			Board:     b.Key,
			Key:       "DOC-" + strconv.FormatInt(id, 10),
			Title:     spec.Title,
			Body:      spec.Body,
			Sha:       store.Sha256Hex([]byte(spec.Body)),
			Owner:     actor,
			Labels:    spec.Labels,
			Refs:      spec.Refs,
			Version:   1,
			CreatedBy: actor,
			UpdatedBy: actor,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if row.Labels == nil {
			row.Labels = []string{}
		}
		if row.Refs == nil {
			row.Refs = []string{}
		}
		if _, err := store.CreateDocumentTx(ctx, tx, row); err != nil {
			return model.Internalf("create document: %v", err)
		}
		seq, err := c.appendDocEventTx(ctx, tx, b, string(model.EventDocCreated), actor,
			map[string]any{"doc": row.Key, "title": spec.Title, "owner": actor}, now)
		if err != nil {
			return err
		}
		seqs = append(seqs, seq)
		fresh, err := store.GetDocumentByBoardKey(ctx, tx, b.Key, row.Key)
		if err != nil || fresh == nil {
			return model.Internalf("reload new document: %v", err)
		}
		out = c.docToModel(fresh)
		revs, err = c.documentRevisions(ctx, tx, fresh, out.Key)
		if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, revs, nil
}

// GetDocument returns the document with its full revision log (the
// audit trail). The read enforces the pinned-document law at its
// choke point: the stored sha is re-computed from the stored body, and
// a drift between the row's own fields is a named integrity refusal
// (sha-mismatch), never a silent serve.
func (c *Core) GetDocument(ctx context.Context, board, key string) (*model.Document, []model.DocumentRevision, error) {
	row, err := store.GetDocumentByBoardKey(ctx, c.db, board, key)
	if err != nil {
		return nil, nil, model.Internalf("load document: %v", err)
	}
	if row == nil {
		return nil, nil, model.NotFound("document " + key)
	}
	if want := store.Sha256Hex([]byte(row.Body)); want != row.Sha {
		return nil, nil, model.Keyf(model.CodeInternal,
			"sha-mismatch: document "+key+" body drifted from its stored sha — restore from a backup", key)
	}
	doc := c.docToModel(row)
	revs, err := c.documentRevisions(ctx, c.db, row, key)
	if err != nil {
		return nil, nil, err
	}
	return doc, revs, nil
}

// ListDocuments returns one page of the board's documents in creation
// order (id ascending), newest last.
func (c *Core) ListDocuments(ctx context.Context, board string, limit, cursor int) (*model.Page[model.Document], error) {
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	rows, next, err := store.ListDocuments(ctx, c.db, board, limit, cursor)
	if err != nil {
		return nil, model.Internalf("list documents: %v", err)
	}
	items := make([]model.Document, 0, len(rows))
	for _, r := range rows {
		items = append(items, *c.docToModel(r))
	}
	page := &model.Page[model.Document]{Items: items}
	if next > 0 {
		n := strconv.Itoa(next)
		page.NextCursor = &n
	}
	return page, nil
}

// UpdateDocument rewrites a document's title and body (a full replace:
// sending the body unchanged is the title-only revision — the sha
// keeps, the version bumps) and its labels, appends the new revision,
// and logs one doc-updated event. One writer: only the owner (or the
// operator, who stands over actor-scoped checks) may update; the
// optional ifVersion is the optimistic-concurrency law.
func (c *Core) UpdateDocument(ctx context.Context, board, key string, spec model.DocumentSpec, note string, ifVersion *int, actor string) (*model.Document, []model.DocumentRevision, error) {
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(spec.Title) == "" {
		return nil, nil, model.BadRequest("title required")
	}
	if len(spec.Title) > MaxTitleLen {
		return nil, nil, model.BadRequest("title exceeds " + strconv.Itoa(MaxTitleLen) + " chars")
	}
	if strings.TrimSpace(spec.Body) == "" {
		return nil, nil, model.BadRequest("body required (a document is a reference with content)")
	}
	if err := checkInputLen("document body", spec.Body, capBytes); err != nil {
		return nil, nil, err
	}
	if err := checkInputLen("note", note, capBytes); err != nil {
		return nil, nil, err
	}
	var (
		out  *model.Document
		revs []model.DocumentRevision
		seqs []int64
	)
	err = store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		now := c.clock.Now()
		if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
			return err
		}
		row, err := store.GetDocumentByBoardKey(ctx, tx, board, key)
		if err != nil {
			return model.Internalf("load document: %v", err)
		}
		if row == nil {
			return model.NotFound("document " + key)
		}
		// One writer: owner-only. The operator (the deployment's human
		// authority) stands over the check, like the reviewer gate and
		// the handover law.
		if actor != row.Owner && !c.isOperatorActor(ctx, tx, actor) {
			return model.Keyf(model.CodeNotAssignee,
				"only the owner ("+row.Owner+") may update this document — transfer it first", key)
		}
		if ifVersion != nil && *ifVersion != row.Version {
			return model.Keyf(model.CodeVersionConflict,
				"document changed (version "+strconv.Itoa(row.Version)+", got "+strconv.Itoa(*ifVersion)+"); re-read and retry", key)
		}
		// The refs law (phase 2): a dangling ref is a write-time error.
		if err := validateDocRefsTx(ctx, tx, b.Key, spec.Refs); err != nil {
			return err
		}
		prevSha := row.Sha
		updated, err := store.UpdateDocumentTx(ctx, tx, board, key, spec.Title, spec.Body, spec.Labels, spec.Refs, actor, note, now)
		if err != nil {
			return err
		}
		data := map[string]any{"doc": key, "version": updated.Version, "sha": updated.Sha}
		if updated.Sha != prevSha {
			data["from_sha"] = prevSha
		}
		seq, err := c.appendDocEventTx(ctx, tx, b, string(model.EventDocUpdated), actor, data, now)
		if err != nil {
			return err
		}
		seqs = append(seqs, seq)
		out = c.docToModel(updated)
		revs, err = c.documentRevisions(ctx, tx, updated, key)
		if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, revs, nil
}

// TransferDocument hands a document to a named successor owner: the
// handover idiom as a recorded revision (the body — and its sha — do
// not move). The note is required (the handover record: why the
// ownership moved), the successor must be a named agent (the
// handover's successor law, name shape included), and only the current
// owner (or the operator) may transfer.
func (c *Core) TransferDocument(ctx context.Context, board, key, to, note, actor string) (*model.Document, []model.DocumentRevision, error) {
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return nil, nil, err
	}
	if note == "" {
		return nil, nil, model.Keyf(model.CodeNoteRequired,
			"transfer requires a note (why the ownership is moving)", key)
	}
	if err := checkInputLen("note", note, capBytes); err != nil {
		return nil, nil, err
	}
	var (
		out  *model.Document
		revs []model.DocumentRevision
		seqs []int64
	)
	err = store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		now := c.clock.Now()
		if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
			return err
		}
		row, err := store.GetDocumentByBoardKey(ctx, tx, board, key)
		if err != nil {
			return model.Internalf("load document: %v", err)
		}
		if row == nil {
			return model.NotFound("document " + key)
		}
		// One writer: only the current owner (or the operator) may
		// transfer.
		if actor != row.Owner && !c.isOperatorActor(ctx, tx, actor) {
			return model.Keyf(model.CodeNotAssignee,
				"only the owner ("+row.Owner+") may transfer this document", key)
		}
		// The successor: name shape first (the roster hygiene law — a
		// padded or quote-bearing name is a client bug, refused before
		// it can rot a roster row), then existence (a named agent,
		// the handover's successor law — the document does not have to
		// be alive to be handed to them).
		if to == "" {
			return model.Keyf(model.CodeBadRequest, "transfer requires a successor (to)", key)
		}
		if err := store.ValidateAgentName(to); err != nil {
			return model.Keyf(model.CodeBadRequest, "successor "+to+": "+err.Error(), key)
		}
		ag, err := store.GetAgent(ctx, tx, to)
		if err != nil {
			return model.Internalf("look up successor: %v", err)
		}
		if ag == nil {
			return model.Keyf(model.CodeNotFound, "successor "+to+" is not a named agent", key)
		}
		updated, err := store.TransferDocumentTx(ctx, tx, board, key, to, actor, note, now)
		if err != nil {
			return err
		}
		seq, err := c.appendDocEventTx(ctx, tx, b, string(model.EventDocTransferred), actor,
			map[string]any{"doc": key, "from": row.Owner, "to": to, "note": note}, now)
		if err != nil {
			return err
		}
		seqs = append(seqs, seq)
		out = c.docToModel(updated)
		revs, err = c.documentRevisions(ctx, tx, updated, key)
		if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, revs, nil
}

// DeleteDocument deletes a document: the row goes, the key is unusable
// afterwards (the sequence never reuses it), and the final revision
// keeps the body in the log — deletion is a revision, never erasure.
// The note is required (the audit's why), and only the owner (or the
// operator) may delete. The result is the final revision — the face's
// confirmation.
func (c *Core) DeleteDocument(ctx context.Context, board, key, note, actor string) (*model.DocumentRevision, error) {
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return nil, err
	}
	if note == "" {
		return nil, model.Keyf(model.CodeNoteRequired,
			"deletion requires a note (deletion is a revision — the note is the audit's why)", key)
	}
	if err := checkInputLen("note", note, capBytes); err != nil {
		return nil, err
	}
	var (
		out  *model.DocumentRevision
		seqs []int64
	)
	err = store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		now := c.clock.Now()
		if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
			return err
		}
		row, err := store.GetDocumentByBoardKey(ctx, tx, board, key)
		if err != nil {
			return model.Internalf("load document: %v", err)
		}
		if row == nil {
			return model.NotFound("document " + key)
		}
		if actor != row.Owner && !c.isOperatorActor(ctx, tx, actor) {
			return model.Keyf(model.CodeNotAssignee,
				"only the owner ("+row.Owner+") may delete this document", key)
		}
		id, err := store.DeleteDocumentTx(ctx, tx, board, key, actor, note, now)
		if err != nil {
			return err
		}
		seq, err := c.appendDocEventTx(ctx, tx, b, string(model.EventDocDeleted), actor,
			map[string]any{"doc": key, "version": row.Version, "sha": row.Sha, "note": note}, now)
		if err != nil {
			return err
		}
		seqs = append(seqs, seq)
		revs, err := store.RevisionsForDoc(ctx, tx, id)
		if err != nil {
			return model.Internalf("read final revision: %v", err)
		}
		if len(revs) == 0 {
			return model.Internalf("document %s: the deletion left no revision record", key)
		}
		last := revToModel(revs[len(revs)-1], key)
		out = &last
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, nil
}

// docToModel maps a store row to the wire document.
func (c *Core) docToModel(r *store.DocumentRow) *model.Document {
	labels := r.Labels
	if labels == nil {
		labels = []string{}
	}
	refs := r.Refs
	if refs == nil {
		refs = []string{}
	}
	return &model.Document{
		Key:       r.Key,
		Board:     r.Board,
		Title:     r.Title,
		Body:      r.Body,
		Sha:       r.Sha,
		Owner:     r.Owner,
		Labels:    labels,
		Refs:      refs,
		Version:   r.Version,
		CreatedBy: r.CreatedBy,
		UpdatedBy: r.UpdatedBy,
		CreatedAt: r.CreatedAt,
		UpdatedAt: r.UpdatedAt,
	}
}

// revToModel maps a revision log record to the wire form.
func revToModel(r *store.DocumentRevisionRow, key string) model.DocumentRevision {
	return model.DocumentRevision{
		Doc:     key,
		Version: r.Version,
		Sha:     r.Sha,
		Actor:   r.Actor,
		Note:    r.Note,
		At:      r.At,
	}
}

// documentRevisions reads a document's full revision log (oldest
// first) in the caller's transaction/queryer.
func (c *Core) documentRevisions(ctx context.Context, q store.Queryer, row *store.DocumentRow, key string) ([]model.DocumentRevision, error) {
	rows, err := store.RevisionsForDoc(ctx, q, row.ID)
	if err != nil {
		return nil, model.Internalf("list document revisions: %v", err)
	}
	out := make([]model.DocumentRevision, 0, len(rows))
	for _, r := range rows {
		out = append(out, revToModel(r, key))
	}
	return out, nil
}

// appendDocEventTx appends a document event to the activity log inside
// the caller's transaction. Document events carry no task ref (a
// document is not a task) — the log row's task_id is null and the
// document's key rides the data payload.
func (c *Core) appendDocEventTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, kind, actor string, data any, now time.Time) (int64, error) {
	seq, err := store.AppendEvent(ctx, tx, b.Key, nil, kind, actor, dataJSON(data), now)
	if err != nil {
		return 0, model.Internalf("append %s event: %v", kind, err)
	}
	return seq, nil
}

// SearchDocuments returns one page of board documents matching every
// search term of q (the task_search phrase law, phase 2: each
// whitespace-separated term matches as a phrase, all terms required),
// ranked by BM25, ties by document id. An empty q returns an empty page
// (the documented law — never a full scan). limit clamps to
// [1, MaxListLimit]; cursor is an offset (see store.SearchDocuments).
func (c *Core) SearchDocuments(ctx context.Context, board, q string, limit, cursor int) (*model.Page[model.Document], error) {
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	rows, next, err := store.SearchDocuments(ctx, c.db, board, q, limit, cursor)
	if err != nil {
		return nil, model.Internalf("search documents: %v", err)
	}
	items := make([]model.Document, 0, len(rows))
	for _, r := range rows {
		items = append(items, *c.docToModel(r))
	}
	page := &model.Page[model.Document]{Items: items}
	if next > 0 {
		n := strconv.Itoa(next)
		page.NextCursor = &n
	}
	return page, nil
}

// validateDocRefsTx enforces the document refs law (phase 2): a
// document's refs list is a set of same-board task keys (the reverse of
// the task->document artifact reference), and each is validated at
// write — a dangling ref is a write-time error, refused in the caller's
// transaction, so a board read never shows a dead reference.
func validateDocRefsTx(ctx context.Context, tx *sql.Tx, board string, refs []string) error {
	for _, ref := range refs {
		t, err := store.GetTaskByBoardKey(ctx, tx, board, ref)
		if err != nil {
			return model.Internalf("check document ref "+ref+": %v", err)
		}
		if t == nil {
			return model.Keyf(model.CodeBadRequest,
				"refs: no such task "+ref+" on board "+board+" (a document ref is validated at write — it must exist)",
				"refs")
		}
	}
	return nil
}
