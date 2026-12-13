// SPDX-License-Identifier: AGPL-3.0-only

// documents_test.go — the document entity's store layer (schema v33,
// LIA-677, docs/product-direction.md): the row + the append-only
// revision log. The engine owns the law; these tests pin the store's
// shape: the key space, the sha, the log's append-only behavior, the
// key-never-reused property, and the board-delete cascade.
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func openDocsTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "docs.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	mustBoard(t, db, "t")
	return db
}

// createDoc is the store-level create: the key is DOC-<id> (the
// documents sequence, its own numbering), the sha is the body's
// sha256, and the first revision records the create.
func createDoc(t *testing.T, db *DB, board, key, title, body, owner string) *DocumentRow {
	t.Helper()
	row := &DocumentRow{
		Board:     board,
		Key:       key,
		Title:     title,
		Body:      body,
		Sha:       Sha256Hex([]byte(body)),
		Owner:     owner,
		Labels:    []string{"pin"},
		Version:   1,
		CreatedBy: owner,
		UpdatedBy: owner,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	err := WriteTx(context.Background(), db, func(tx *sql.Tx) error {
		id, err := CreateDocumentTx(context.Background(), tx, row)
		if err != nil {
			return err
		}
		row.ID = id
		return nil
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return row
}

// The create: the key is DOC-<n> (its own sequence, distinct from the
// task key space), the sha is the body's sha256, and the revision log
// starts with one create record.
func TestDocumentCreate(t *testing.T) {
	db := openDocsTestDB(t)
	ctx := context.Background()

	createDoc(t, db, "t", "DOC-1", "the doc", "# hello\nbody bytes", "pi")
	got, err := GetDocumentByBoardKey(ctx, db, "t", "DOC-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil {
		t.Fatal("document not found")
	}
	if got.Owner != "pi" || got.Version != 1 {
		t.Fatalf("owner=%q version=%d", got.Owner, got.Version)
	}
	if want := Sha256Hex([]byte("# hello\nbody bytes")); got.Sha != want {
		t.Fatalf("sha %q != %q", got.Sha, want)
	}
	if !strings.HasPrefix(got.Key, "DOC-") {
		t.Fatalf("key %q is not DOC-prefixed", got.Key)
	}
	if len(got.Labels) != 1 || got.Labels[0] != "pin" {
		t.Fatalf("labels: %v", got.Labels)
	}

	revs, err := RevisionsForDoc(ctx, db, got.ID)
	if err != nil {
		t.Fatalf("revisions: %v", err)
	}
	if len(revs) != 1 {
		t.Fatalf("revisions = %d, want 1", len(revs))
	}
	if revs[0].Version != 1 || revs[0].Sha != got.Sha || revs[0].Actor != "pi" {
		t.Fatalf("create revision: %+v", revs[0])
	}
}

// NextDocumentID is its own sequence: a deleted document's key is never
// reused (the AUTOINCREMENT law — deletion is a revision, and the key
// stays unusable).
func TestDocumentKeyNotReused(t *testing.T) {
	db := openDocsTestDB(t)
	ctx := context.Background()

	a := createDoc(t, db, "t", "DOC-1", "a", "body-a", "pi")
	createDoc(t, db, "t", "DOC-2", "b", "body-b", "pi")

	// Delete both.
	err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		if _, err := DeleteDocumentTx(ctx, tx, "t", "DOC-1", "pi", "gone", time.Now()); err != nil {
			return err
		}
		if _, err := DeleteDocumentTx(ctx, tx, "t", "DOC-2", "pi", "gone", time.Now()); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}

	// The next document is DOC-3 — not DOC-1, not DOC-2.
	var id int64
	err = WriteTx(ctx, db, func(tx *sql.Tx) error {
		var err error
		id, err = NextDocumentID(ctx, tx)
		return err
	})
	if err != nil {
		t.Fatalf("next id: %v", err)
	}
	if id != 3 {
		t.Fatalf("next document id = %d, want 3 (deleted keys must not be reused)", id)
	}

	// The deletion left the bodies in the log — the audit survives.
	revsA, err := RevisionsForDoc(ctx, db, a.ID)
	if err != nil {
		t.Fatalf("revisions a: %v", err)
	}
	if len(revsA) != 2 { // create + delete
		t.Fatalf("revisions a = %d, want 2", len(revsA))
	}
	if revsA[1].Sha != Sha256Hex([]byte("body-a")) {
		t.Fatalf("deleted body lost from the log: sha %q", revsA[1].Sha)
	}
}

// The update: the version bumps, the sha moves with the body — a
// title-only change (same body) keeps the sha, and each writes one
// revision.
func TestDocumentUpdateShaLaw(t *testing.T) {
	db := openDocsTestDB(t)
	ctx := context.Background()
	createDoc(t, db, "t", "DOC-1", "old title", "body-v1", "pi")

	// Body change: sha moves.
	err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err := UpdateDocumentTx(ctx, tx, "t", "DOC-1", "old title", "body-v2", nil, nil, "pi", "edit", time.Now())
		return err
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	got, _ := GetDocumentByBoardKey(ctx, db, "t", "DOC-1")
	if got.Version != 2 {
		t.Fatalf("version = %d, want 2", got.Version)
	}
	if got.Sha != Sha256Hex([]byte("body-v2")) {
		t.Fatalf("sha did not move with the body: %q", got.Sha)
	}

	// Title-only change (same body): the sha KEEPS.
	err = WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err := UpdateDocumentTx(ctx, tx, "t", "DOC-1", "new title", "body-v2", nil, nil, "pi", "title: old title -> new title", time.Now())
		return err
	})
	if err != nil {
		t.Fatalf("title-only update: %v", err)
	}
	got, _ = GetDocumentByBoardKey(ctx, db, "t", "DOC-1")
	if got.Version != 3 {
		t.Fatalf("version = %d, want 3", got.Version)
	}
	if got.Sha != Sha256Hex([]byte("body-v2")) {
		t.Fatalf("title-only change moved the sha: %q", got.Sha)
	}
	if got.Title != "new title" {
		t.Fatalf("title = %q", got.Title)
	}

	// Three revisions, the middle and last sharing a sha.
	revs, _ := RevisionsForDoc(ctx, db, got.ID)
	if len(revs) != 3 {
		t.Fatalf("revisions = %d, want 3", len(revs))
	}
	if revs[1].Sha != revs[2].Sha {
		t.Fatalf("title-only revision should share the sha: %q vs %q", revs[1].Sha, revs[2].Sha)
	}
}

// The transfer: the owner changes, the body (and its sha) do not move,
// and the revision records the handover.
func TestDocumentTransfer(t *testing.T) {
	db := openDocsTestDB(t)
	ctx := context.Background()
	createDoc(t, db, "t", "DOC-1", "t", "body", "pi")

	err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err := TransferDocumentTx(ctx, tx, "t", "DOC-1", "opencode", "pi", "handing over", time.Now())
		return err
	})
	if err != nil {
		t.Fatalf("transfer: %v", err)
	}
	got, _ := GetDocumentByBoardKey(ctx, db, "t", "DOC-1")
	if got.Owner != "opencode" {
		t.Fatalf("owner = %q, want opencode", got.Owner)
	}
	if got.Version != 2 {
		t.Fatalf("version = %d, want 2", got.Version)
	}
	if got.Sha != Sha256Hex([]byte("body")) {
		t.Fatalf("transfer moved the sha: %q", got.Sha)
	}
}

// ListDocuments pages a board's documents in id order (creation order),
// newest last, with the list's cursor law.
func TestListDocuments(t *testing.T) {
	db := openDocsTestDB(t)
	ctx := context.Background()
	createDoc(t, db, "t", "DOC-1", "a", "1", "pi")
	createDoc(t, db, "t", "DOC-2", "b", "2", "pi")
	createDoc(t, db, "t", "DOC-3", "c", "3", "pi")

	page, next, err := ListDocuments(ctx, db, "t", 2, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page) != 2 || page[0].Key != "DOC-1" || page[1].Key != "DOC-2" {
		t.Fatalf("page: %v", func() []string {
			var ks []string
			for _, d := range page {
				ks = append(ks, d.Key)
			}
			return ks
		}())
	}
	if next != 2 {
		t.Fatalf("next cursor = %d, want 2", next)
	}
	page, next, _ = ListDocuments(ctx, db, "t", 2, 2)
	if len(page) != 1 || page[0].Key != "DOC-3" {
		t.Fatalf("page 2: %+v", page)
	}
	if next != 0 {
		t.Fatalf("final page next = %d, want 0", next)
	}
}

// The board-delete cascade: the document rows go with the board; the
// revision logs stay (a document is an audit object — the same law as
// the events).
func TestBoardDeleteCascadeDocuments(t *testing.T) {
	db := openDocsTestDB(t)
	ctx := context.Background()
	createDoc(t, db, "t", "DOC-1", "a", "body", "pi")

	if err := DeleteBoard(ctx, db, "t", true, "pi"); err != nil {
		t.Fatalf("delete board: %v", err)
	}
	got, err := GetDocumentByBoardKey(ctx, db, "t", "DOC-1")
	if err != nil {
		t.Fatalf("get after cascade: %v", err)
	}
	if got != nil {
		t.Fatal("document row survived the board delete")
	}
	// The revision log outlives the board.
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM doc_revisions WHERE board = 't'`).Scan(&n); err != nil {
		t.Fatalf("count revisions: %v", err)
	}
	if n != 1 {
		t.Fatalf("revision rows after cascade = %d, want 1 (the log stays)", n)
	}
}

// The search index follows the source row (the task_search idiom,
// phase 2): a created document is searchable, an update moves the
// match (the old terms drop out, the new terms are found), and a
// delete removes the document from the index.
func TestDocumentSearchIndexSync(t *testing.T) {
	db := openDocsTestDB(t)
	ctx := context.Background()
	createDoc(t, db, "t", "DOC-1", "alpha guide", "the alpha body", "pi")

	got, next, err := SearchDocuments(ctx, db, "t", "alpha", 50, 0)
	if err != nil {
		t.Fatalf("search after create: %v", err)
	}
	if len(got) != 1 || got[0].Key != "DOC-1" || next != 0 {
		t.Fatalf("search after create = %v (next %d), want DOC-1 only", got, next)
	}

	// The update moves the index: "alpha" drops out, "beta" appears.
	if err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err := UpdateDocumentTx(ctx, tx, "t", "DOC-1", "beta guide", "the beta body", nil, nil, "pi", "edit", time.Now())
		return err
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, _, err = SearchDocuments(ctx, db, "t", "alpha", 50, 0)
	if err != nil {
		t.Fatalf("search old term: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("old term still matches after update: %v", got)
	}
	got, _, err = SearchDocuments(ctx, db, "t", "beta", 50, 0)
	if err != nil {
		t.Fatalf("search new term: %v", err)
	}
	if len(got) != 1 || got[0].Key != "DOC-1" {
		t.Fatalf("new term match = %v, want DOC-1", got)
	}

	// The delete removes the document from the index.
	if err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err := DeleteDocumentTx(ctx, tx, "t", "DOC-1", "pi", "gone", time.Now())
		return err
	}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	got, _, err = SearchDocuments(ctx, db, "t", "beta", 50, 0)
	if err != nil {
		t.Fatalf("search after delete: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("deleted document still in the index: %v", got)
	}
}

// The phrase law at the store level (phase 2, the task_search parity):
// every whitespace-separated term must match (each is a phrase), and an
// empty query returns an empty page — never a full scan.
func TestDocumentSearchPhraseLaw(t *testing.T) {
	db := openDocsTestDB(t)
	ctx := context.Background()
	createDoc(t, db, "t", "DOC-1", "alpha guide", "body one", "pi")
	createDoc(t, db, "t", "DOC-2", "alpha notes", "body two", "pi")
	createDoc(t, db, "t", "DOC-3", "beta guide", "body three", "pi")

	// All terms required: "alpha guide" matches only DOC-1 (the title
	// carries both terms).
	got, next, err := SearchDocuments(ctx, db, "t", "alpha guide", 50, 0)
	if err != nil {
		t.Fatalf("phrase search: %v", err)
	}
	if len(got) != 1 || got[0].Key != "DOC-1" || next != 0 {
		t.Fatalf("phrase search = %v (next %d), want DOC-1 only", got, next)
	}

	// The empty query: an empty page, never a full scan.
	got, next, err = SearchDocuments(ctx, db, "t", "", 50, 0)
	if err != nil {
		t.Fatalf("empty query: %v", err)
	}
	if len(got) != 0 || next != 0 {
		t.Fatalf("empty query = %v (next %d), want an empty page", got, next)
	}
}
