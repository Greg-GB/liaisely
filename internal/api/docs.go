// SPDX-License-Identifier: AGPL-3.0-only

// docs.go — the REST face of the board-scoped document entity
// (docs/product-direction.md, LIA-677). A document is a reference,
// not a work item: no claim, no status, no lifecycle — the face is a
// thin decode/call/encode over the engine (internal/logic/document.go
// owns the laws: the key space, the sha, the one-writer rule, deletion
// as a revision).
//
//   - POST   /api/v1/boards/{key}/documents               → {document, revisions}
//   - GET    /api/v1/boards/{key}/documents              → a page of documents
//   - GET    /api/v1/boards/{key}/documents/{dockey}     → {document, revisions}
//   - PATCH  /api/v1/boards/{key}/documents/{dockey}     → {document, revisions}
//   - POST   /api/v1/boards/{key}/documents/{dockey}/transfer → {document, revisions}
//   - POST   /api/v1/boards/{key}/documents/{dockey}/delete   → {revision}
package api

import (
	"net/http"
	"strconv"

	"github.com/Greg-GB/liaisely/internal/model"
)

// docViewBody is the document face's response envelope: the document
// (nil once it has been deleted) and its revision log.
type docViewBody struct {
	Document  *model.Document          `json:"document,omitempty"`
	Revisions []model.DocumentRevision `json:"revisions,omitempty"`
}

// createDocument — POST .../documents → {document, revisions}. The
// creating agent becomes the owner (one writer: owner-only edits
// after).
func (s *Server) createDocument(w http.ResponseWriter, r *http.Request) {
	var spec model.DocumentSpec
	if err := decodeJSON(r, &spec); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	doc, revs, err := s.svc.CreateDocument(r.Context(), r.PathValue("key"), spec, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, docViewBody{Document: doc, Revisions: revs})
}

// listDocuments — GET .../documents → a page of documents in creation
// order (id ascending, newest last).
func (s *Server) listDocuments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	cursor, _ := strconv.Atoi(q.Get("cursor"))
	page, err := s.svc.ListDocuments(r.Context(), r.PathValue("key"), limit, cursor)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// searchDocuments — GET .../documents/search?q= → a page of documents
// matching every search term of q (the task_search phrase law, phase 2):
// each whitespace-separated term matches as a phrase, all terms are
// required, ranked by BM25, ties by document id. An empty q returns an
// empty page (never a full scan).
func (s *Server) searchDocuments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	cursor, _ := strconv.Atoi(q.Get("cursor"))
	page, err := s.svc.SearchDocuments(r.Context(), r.PathValue("key"), q.Get("q"), limit, cursor)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// getDocument — GET .../documents/{dockey} → {document, revisions}.
// The engine enforces the pinned-document law on the read: a stored sha
// that no longer matches the stored body is a named sha-mismatch
// refusal, never a silent serve.
func (s *Server) getDocument(w http.ResponseWriter, r *http.Request) {
	doc, revs, err := s.svc.GetDocument(r.Context(), r.PathValue("key"), r.PathValue("dockey"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, docViewBody{Document: doc, Revisions: revs})
}

// updateDocument — PATCH .../documents/{dockey} → {document,
// revisions}. A full replace of title + body (the same body is the
// title-only revision — the sha keeps, the version bumps) and labels.
// Owner-only; if_version is the optimistic-concurrency law.
func (s *Server) updateDocument(w http.ResponseWriter, r *http.Request) {
	var body struct {
		model.DocumentSpec
		Note      string `json:"note,omitempty"`
		IfVersion *int   `json:"if_version,omitempty"`
	}
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	doc, revs, err := s.svc.UpdateDocument(r.Context(), r.PathValue("key"), r.PathValue("dockey"), body.DocumentSpec, body.Note, body.IfVersion, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, docViewBody{Document: doc, Revisions: revs})
}

// transferDocument — POST .../documents/{dockey}/transfer →
// {document, revisions}. The handover idiom as a recorded revision: the
// body's sha does not move, the note is required, owner-only.
func (s *Server) transferDocument(w http.ResponseWriter, r *http.Request) {
	var body struct {
		To   string `json:"to"`
		Note string `json:"note"`
	}
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	doc, revs, err := s.svc.TransferDocument(r.Context(), r.PathValue("key"), r.PathValue("dockey"), body.To, body.Note, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, docViewBody{Document: doc, Revisions: revs})
}

// deleteDocument — POST .../documents/{dockey}/delete → {revision}.
// Deletion is a revision: the row goes, the key is unusable afterwards,
// the body stays in the log. The note is required (the audit's why);
// owner-only.
func (s *Server) deleteDocument(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Note string `json:"note"`
	}
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	rev, err := s.svc.DeleteDocument(r.Context(), r.PathValue("key"), r.PathValue("dockey"), body.Note, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Revision *model.DocumentRevision `json:"revision"`
	}{Revision: rev})
}
