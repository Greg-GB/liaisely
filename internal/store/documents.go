// SPDX-License-Identifier: AGPL-3.0-only

// documents.go — the board-scoped document entity (LIA-677,
// docs/product-direction.md): the documents row and the
// append-only doc_revisions log.
//
// The store owns rows and the log, not the law: the one-writer rule,
// the version law, and the actor checks live in the engine
// (internal/logic/document.go). What the store enforces is the shape:
//
//   - the key is "DOC-<id>" — the documents sequence is its own
//     (distinct from the task key space, which rides the board's
//     key_prefix); AUTOINCREMENT means a deleted key is never reused
//     (deletion is a revision, the key stays unusable);
//   - the sha is the sha256 of the exact stored body bytes — markdown
//     is its own canonical form, there is no JSON to normalize;
//   - the revision log is append-only: one record per
//     create/update/transfer/delete. No update and no delete touches
//     an existing record — a deleted document's body stays in the log
//     (the board is an audit system; deletion is never erasure).
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// Sha256Hex renders the pinned-document hash over b: exactly 64
// lowercase hex chars (the shape artifact sha fields validate against).
func Sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// DocumentRow is one documents row.
type DocumentRow struct {
	ID        int64
	Board     string
	Key       string
	Title     string
	Body      string
	Sha       string
	Owner     string
	Labels    []string
	Refs      []string // same-board task keys (LIA-679, phase 2)
	Version   int
	CreatedBy string
	UpdatedBy string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// DocumentRevisionRow is one doc_revisions record (the log is
// append-only; a record is never rewritten).
type DocumentRevisionRow struct {
	ID      int64
	Board   string
	DocID   int64
	Version int
	Sha     string
	Actor   string
	Note    string
	At      time.Time
}

// NextDocumentID returns the id the next INSERT will receive — the
// document key's number ("DOC-<id>"). It reads sqlite_sequence, the
// AUTOINCREMENT counter: the highest id EVER assigned, so a deleted
// document's key is never reused (deletion is a revision, the key stays
// unusable). The plain MAX(id)+1 would hand a deleted key back out.
// Safe inside a BEGIN IMMEDIATE transaction: no other writer can
// interleave.
func NextDocumentID(ctx context.Context, tx *sql.Tx) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx,
		`SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'documents'), 0) + 1`).Scan(&id)
	return id, err
}

// CreateDocumentTx inserts a new document (version 1) and its first
// revision in the caller's transaction. The caller computes the key
// ("DOC-" + NextDocumentID) and the sha (Sha256Hex of the body) — the
// store stores what it is given, the engine owns the law.
func CreateDocumentTx(ctx context.Context, tx *sql.Tx, r *DocumentRow) (int64, error) {
	labels, err := encodeJSON(r.Labels)
	if err != nil {
		return 0, fmt.Errorf("encode labels: %w", err)
	}
	refs, err := encodeJSON(r.Refs)
	if err != nil {
		return 0, fmt.Errorf("encode refs: %w", err)
	}
	var id int64
	err = tx.QueryRowContext(ctx,
		`INSERT INTO documents (board, key, title, body, sha, owner, labels_json, refs_json, version,
		                        created_by, updated_by, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 RETURNING id`,
		r.Board, r.Key, r.Title, r.Body, r.Sha, r.Owner, labels, refs, r.Version,
		r.CreatedBy, r.UpdatedBy, nowText(r.CreatedAt), nowText(r.UpdatedAt)).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("insert document: %w", err)
	}
	if err := appendDocumentRevisionTx(ctx, tx, r.Board, id, r.Version, r.Sha, r.CreatedBy, "", r.CreatedAt); err != nil {
		return 0, err
	}
	if err := syncDocIndexTx(ctx, tx, id); err != nil {
		return 0, err
	}
	return id, nil
}

// appendDocumentRevisionTx appends one record to a document's revision
// log (the only write the log ever takes).
func appendDocumentRevisionTx(ctx context.Context, tx *sql.Tx, board string, docID int64, version int, sha, actor, note string, at time.Time) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO doc_revisions (board, doc_id, version, sha, actor, note, at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		board, docID, version, sha, actor, note, nowText(at))
	if err != nil {
		return fmt.Errorf("append document revision: %w", err)
	}
	return nil
}

// GetDocumentByBoardKey is the (board, key) point read (nil, nil when
// absent — the document may have been deleted; its revision log
// survives, the row does not).
func GetDocumentByBoardKey(ctx context.Context, q Queryer, board, key string) (*DocumentRow, error) {
	row := q.QueryRowContext(ctx,
		`SELECT id, board, key, title, body, sha, owner, labels_json, version,
		        created_by, updated_by, created_at, updated_at, refs_json
		 FROM documents WHERE board = ? AND key = ?`, board, key)
	d, err := scanDocument(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return d, err
}

// ListDocuments returns one page of a board's documents in id order
// (creation order — the documents sequence is the ordering), newest
// last; cursor is an offset (the ListTasks idiom).
func ListDocuments(ctx context.Context, q Queryer, board string, limit, cursor int) ([]*DocumentRow, int, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, board, key, title, body, sha, owner, labels_json, version,
		        created_by, updated_by, created_at, updated_at, refs_json
		 FROM documents WHERE board = ? ORDER BY id ASC LIMIT ? OFFSET ?`,
		board, limit, cursor)
	if err != nil {
		return nil, 0, fmt.Errorf("list documents: %w", err)
	}
	defer rows.Close()
	var out []*DocumentRow
	for rows.Next() {
		d, err := scanDocument(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	next := cursor + len(out)
	if next < cursor { // offset ran past the end
		next = 0
	}
	if len(out) == limit {
		var more int
		if err := q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM documents WHERE board = ? AND id > ?`,
			board, out[len(out)-1].ID).Scan(&more); err != nil {
			return nil, 0, fmt.Errorf("count documents past page: %w", err)
		}
		if more > 0 {
			return out, next, nil
		}
	}
	return out, 0, nil
}

// UpdateDocumentTx rewrites a document's title, body, and labels,
// bumps its version, and appends the new revision. The sha is
// recomputed from the NEW body bytes — a title-only change (same body)
// therefore keeps the sha and the new revision carries the note as its
// explanation. The caller (the engine) enforces the one-writer and
// version laws; the store re-reads the row in the caller's
// transaction so the update and the revision commit together.
func UpdateDocumentTx(ctx context.Context, tx *sql.Tx, board, key, title, body string, labels, refs []string, actor, note string, now time.Time) (*DocumentRow, error) {
	cur, err := GetDocumentByBoardKey(ctx, tx, board, key)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, model.NotFound("document " + key)
	}
	enc, err := encodeJSON(labels)
	if err != nil {
		return nil, fmt.Errorf("encode labels: %w", err)
	}
	refsEnc, err := encodeJSON(refs)
	if err != nil {
		return nil, fmt.Errorf("encode refs: %w", err)
	}
	sh := Sha256Hex([]byte(body))
	res, err := tx.ExecContext(ctx,
		`UPDATE documents SET title = ?, body = ?, sha = ?, labels_json = ?, refs_json = ?,
		        version = version + 1, updated_by = ?, updated_at = ?
		 WHERE board = ? AND key = ?`,
		title, body, sh, enc, refsEnc, actor, nowText(now), board, key)
	if err != nil {
		return nil, fmt.Errorf("update document: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, model.NotFound("document " + key)
	}
	if err := appendDocumentRevisionTx(ctx, tx, board, cur.ID, cur.Version+1, sh, actor, note, now); err != nil {
		return nil, err
	}
	if err := syncDocIndexTx(ctx, tx, cur.ID); err != nil {
		return nil, err
	}
	return GetDocumentByBoardKey(ctx, tx, board, key)
}

// TransferDocumentTx changes the document's owner (the handover idiom
// as a revision: the body — and its sha — do not move) and appends the
// revision carrying the note (the handover record: why the ownership
// moved).
func TransferDocumentTx(ctx context.Context, tx *sql.Tx, board, key, to, actor, note string, now time.Time) (*DocumentRow, error) {
	cur, err := GetDocumentByBoardKey(ctx, tx, board, key)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, model.NotFound("document " + key)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE documents SET owner = ?, version = version + 1,
		        updated_by = ?, updated_at = ?
		 WHERE board = ? AND key = ?`,
		to, actor, nowText(now), board, key)
	if err != nil {
		return nil, fmt.Errorf("transfer document: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, model.NotFound("document " + key)
	}
	// The body did not move: the revision keeps it (the log is the
	// audit — the handover is readable in the sha's continuity).
	if err := appendDocumentRevisionTx(ctx, tx, board, cur.ID, cur.Version+1, cur.Sha, actor, note, now); err != nil {
		return nil, err
	}
	return GetDocumentByBoardKey(ctx, tx, board, key)
}

// DeleteDocumentTx removes the document's row and appends its final
// revision (delete is a revision: the body stays in the log, the key is
// unusable afterwards — the AUTOINCREMENT sequence never reuses it).
// Returns the deleted row's id.
func DeleteDocumentTx(ctx context.Context, tx *sql.Tx, board, key, actor, note string, now time.Time) (int64, error) {
	cur, err := GetDocumentByBoardKey(ctx, tx, board, key)
	if err != nil {
		return 0, err
	}
	if cur == nil {
		return 0, model.NotFound("document " + key)
	}
	res, err := tx.ExecContext(ctx,
		`DELETE FROM documents WHERE board = ? AND key = ?`, board, key)
	if err != nil {
		return 0, fmt.Errorf("delete document: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, model.NotFound("document " + key)
	}
	// The search-index row goes with the document (the index can never
	// outlive its source row).
	if _, err := tx.ExecContext(ctx, `DELETE FROM doc_search WHERE rowid = ?`, cur.ID); err != nil {
		return 0, fmt.Errorf("delete document index row: %w", err)
	}
	if err := appendDocumentRevisionTx(ctx, tx, board, cur.ID, cur.Version+1, cur.Sha, actor, note, now); err != nil {
		return 0, err
	}
	return cur.ID, nil
}

// RevisionsForDoc returns a document's full revision log, oldest
// first — the audit trail (a deleted document's log is readable
// through its doc id: the log outlives the row).
func RevisionsForDoc(ctx context.Context, q Queryer, docID int64) ([]*DocumentRevisionRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, board, doc_id, version, sha, actor, note, at
		 FROM doc_revisions WHERE doc_id = ? ORDER BY version ASC, id ASC`, docID)
	if err != nil {
		return nil, fmt.Errorf("list document revisions: %w", err)
	}
	defer rows.Close()
	var out []*DocumentRevisionRow
	for rows.Next() {
		r, err := scanDocumentRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// AllDocuments returns a board's documents in id order (the export's
// documents section).
func AllDocuments(ctx context.Context, q Queryer, board string) ([]*DocumentRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, board, key, title, body, sha, owner, labels_json, version,
		        created_by, updated_by, created_at, updated_at, refs_json
		 FROM documents WHERE board = ? ORDER BY id ASC`, board)
	if err != nil {
		return nil, fmt.Errorf("all documents: %w", err)
	}
	defer rows.Close()
	var out []*DocumentRow
	for rows.Next() {
		d, err := scanDocument(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// AllDocumentRevisions returns a board's full revision logs (the
// export's document-revisions section) in document id, then version
// order.
func AllDocumentRevisions(ctx context.Context, q Queryer, board string) ([]*DocumentRevisionRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, board, doc_id, version, sha, actor, note, at
		 FROM doc_revisions WHERE board = ? ORDER BY doc_id ASC, version ASC, id ASC`, board)
	if err != nil {
		return nil, fmt.Errorf("all document revisions: %w", err)
	}
	defer rows.Close()
	var out []*DocumentRevisionRow
	for rows.Next() {
		r, err := scanDocumentRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func scanDocument(s scanner) (*DocumentRow, error) {
	var (
		d         DocumentRow
		labels    string
		refs      string
		createdAt string
		updatedAt string
	)
	if err := s.Scan(&d.ID, &d.Board, &d.Key, &d.Title, &d.Body, &d.Sha,
		&d.Owner, &labels, &d.Version, &d.CreatedBy, &d.UpdatedBy, &createdAt, &updatedAt, &refs); err != nil {
		return nil, err
	}
	l, err := decodeJSONStringSlice(labels)
	if err != nil {
		return nil, fmt.Errorf("decode document labels: %w", err)
	}
	d.Labels = l
	r, err := decodeJSONStringSlice(refs)
	if err != nil {
		return nil, fmt.Errorf("decode document refs: %w", err)
	}
	d.Refs = r
	var err2 error
	if d.CreatedAt, err2 = parseText(createdAt); err2 != nil {
		return nil, err2
	}
	if d.UpdatedAt, err2 = parseText(updatedAt); err2 != nil {
		return nil, err2
	}
	return &d, nil
}

func scanDocumentRevision(s scanner) (*DocumentRevisionRow, error) {
	var (
		r         DocumentRevisionRow
		createdAt string
	)
	if err := s.Scan(&r.ID, &r.Board, &r.DocID, &r.Version, &r.Sha, &r.Actor, &r.Note, &createdAt); err != nil {
		return nil, err
	}
	var err error
	if r.At, err = parseText(createdAt); err != nil {
		return nil, err
	}
	return &r, nil
}

// docSearchCols is the documents column list in physical order (the v34
// refs_json column is the ALTER-appended tail); docSearchSelectCols
// qualifies every column to the documents alias — doc_search carries
// its own board and key columns, so a bare column list is ambiguous in
// the join (the task_search idiom, v14).
const docSearchCols = "id, board, key, title, body, sha, owner, labels_json, version, created_by, updated_by, created_at, updated_at, refs_json"

var docSearchSelectCols = "d." + strings.ReplaceAll(docSearchCols, ",", ", d.")

var docSearchQuery = `SELECT ` + docSearchSelectCols + ` FROM doc_search ds
  JOIN documents d ON d.id = ds.rowid
  WHERE ds.board = ? AND doc_search MATCH ?
  ORDER BY bm25(doc_search), d.id`

// SearchDocuments returns one page of board documents matching every
// term of q (the task_search phrase law: each whitespace-separated term
// matches as a phrase, all terms required), ranked by BM25, ties by
// document id; pagination is the ListDocuments idiom. An empty q
// returns an empty page (never a full scan).
func SearchDocuments(ctx context.Context, q Queryer, board, query string, limit, cursor int) ([]*DocumentRow, int, error) {
	match := searchMatchExpr(query)
	if match == "" {
		return []*DocumentRow{}, 0, nil // empty query = empty page (documented)
	}
	rows, err := q.QueryContext(ctx, docSearchQuery, board, match)
	if err != nil {
		return nil, 0, err
	}
	var all []*DocumentRow
	for rows.Next() {
		d, err := scanDocument(rows)
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		all = append(all, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	rows.Close()
	total := len(all)
	if cursor > total {
		cursor = total
	}
	end := cursor + limit
	if end > total {
		end = total
	}
	out := all[cursor:end]
	next := 0
	if end < total {
		next = end
	}
	return out, next, nil
}

// syncDocIndexTx rewrites a document's search-index row from its source
// text (title + body, newline-joined) in the caller's transaction: a
// delete + insert keyed by rowid (documents.id) — the index commits or
// rolls back with the source write, so it cannot drift (the
// task_search idiom, v14).
func syncDocIndexTx(ctx context.Context, tx *sql.Tx, id int64) error {
	var board, key, title, body string
	if err := tx.QueryRowContext(ctx,
		`SELECT board, key, title, body FROM documents WHERE id = ?`, id).Scan(&board, &key, &title, &body); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM doc_search WHERE rowid = ?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO doc_search (rowid, board, key, text) VALUES (?, ?, ?, ?)`,
		id, board, key, title+"\n"+body)
	return err
}
