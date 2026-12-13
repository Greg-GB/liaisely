// SPDX-License-Identifier: AGPL-3.0-only

// notes.go — the REST face of the board-scoped note entity
// (docs/engine-features.md, LIA-748). A note is an engine-authored,
// append-only record of a done task: no write routes exist on this
// face at all — the provenance law (the note is written by the board
// actor inside the done move's transaction) leaves the face a thin
// decode/call/encode over the two reads.
//
//   - GET /api/v1/boards/{key}/notes           → a page of notes
//   - GET /api/v1/boards/{key}/notes/{notekey} → {note}
package api

import (
	"net/http"
	"strconv"

	"github.com/Greg-GB/liaisely/internal/model"
)

// listNotes — GET .../notes → a page of notes in creation order
// (the notes sequence is the ordering), newest last.
func (s *Server) listNotes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	cursor, _ := strconv.Atoi(q.Get("cursor"))
	page, err := s.svc.ListNotes(r.Context(), r.PathValue("key"), limit, cursor)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// getNote — GET .../notes/{notekey} → {note}. The engine enforces the
// sha pin on the read: a stored sha that no longer matches the stored
// body is a named sha-mismatch refusal, never a silent serve.
func (s *Server) getNote(w http.ResponseWriter, r *http.Request) {
	note, err := s.svc.GetNote(r.Context(), r.PathValue("key"), r.PathValue("notekey"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Note *model.Note `json:"note"`
	}{Note: note})
}
