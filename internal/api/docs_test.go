// SPDX-License-Identifier: AGPL-3.0-only

// docs_test.go — the document entity's REST face (LIA-677,
// docs/product-direction.md): the six routes over the wire —
// create (201), list (creation order, cursor paging), get (the document
// + its revision log), update (the full replace; the same body is the
// title-only revision), transfer (the handover idiom), and delete
// (deletion is a revision). The engine owns the law; these tests pin
// the wire: the shapes, the status codes, and the refusal envelopes.
package api_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/store"
)

// docsEnv is the document face's test wire: a live server over a temp
// DB, one shared token, two agents (the owner and a non-owner).
type docsEnv struct {
	ts *httptest.Server
}

func (e *docsEnv) do(t *testing.T, method, path string, headers map[string]string, body []byte) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, data
}

func (e *docsEnv) decode(t *testing.T, data []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("decode %T: %v (body: %s)", v, err, data)
	}
}

// docsView is the document face's response envelope (the wire shape the
// face documents: the document + its revision log).
type docsView struct {
	Document *struct {
		Key     string   `json:"key"`
		Title   string   `json:"title"`
		Body    string   `json:"body"`
		Sha     string   `json:"sha"`
		Owner   string   `json:"owner"`
		Labels  []string `json:"labels"`
		Version int      `json:"version"`
	} `json:"document"`
	Revisions []struct {
		Doc     string `json:"doc"`
		Version int    `json:"version"`
		Sha     string `json:"sha"`
		Actor   string `json:"actor"`
		Note    string `json:"note"`
	} `json:"revisions"`
}

func newDocsEnv(t *testing.T) *docsEnv {
	t.Helper()
	dir := t.TempDir()
	srv, err := api.New(api.Config{
		Database: filepath.Join(dir, "docs.db"),
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Agent:    itAgent,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return &docsEnv{ts: ts}
}

func TestDocumentRoutes(t *testing.T) {
	e := newDocsEnv(t)

	// A board first (the documents route is board-scoped).
	st, body := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		[]byte(`{"key":"t","name":"t"}`))
	if st != 201 && st != 200 {
		t.Fatalf("create board: %d %s", st, body)
	}

	// Unauthenticated: refused before anything else.
	st, body = e.do(t, "POST", "/api/v1/boards/t/documents", nil,
		[]byte(`{"title":"t","body":"b"}`))
	if st != 401 {
		t.Fatalf("unauthenticated create = %d, want 401 (%s)", st, body)
	}

	// The create: 201, the envelope carries the document (owner = the
	// creating agent, the sha = the body's sha256) and one revision.
	st, body = e.do(t, "POST", "/api/v1/boards/t/documents", itHeaders("pi"),
		[]byte(`{"title":"the doc","body":"# hello\nbody bytes","labels":["pin"]}`))
	if st != 201 {
		t.Fatalf("create = %d, want 201 (%s)", st, body)
	}
	var v docsView
	e.decode(t, body, &v)
	if v.Document == nil || v.Document.Key != "DOC-1" || v.Document.Owner != "pi" || v.Document.Version != 1 {
		t.Fatalf("created envelope: %s", body)
	}
	if len(v.Revisions) != 1 || v.Revisions[0].Actor != "pi" || v.Revisions[0].Version != 1 {
		t.Fatalf("create revisions: %s", body)
	}
	if v.Document.Sha != store.Sha256Hex([]byte("# hello\nbody bytes")) {
		t.Fatalf("sha %q", v.Document.Sha)
	}

	// A second document (the list has two rows, creation order).
	e.do(t, "POST", "/api/v1/boards/t/documents", itHeaders("pi"),
		[]byte(`{"title":"the other","body":"b2"}`))

	// The list: creation order (DOC-1 first), the page shape.
	st, body = e.do(t, "GET", "/api/v1/boards/t/documents?limit=1&cursor=0", itHeaders("pi"), nil)
	if st != 200 {
		t.Fatalf("list = %d (%s)", st, body)
	}
	var page struct {
		Items      []docsViewView `json:"items"`
		NextCursor *string        `json:"next_cursor"`
	}
	e.decode(t, body, &page)
	if len(page.Items) != 1 || page.Items[0].Key != "DOC-1" {
		t.Fatalf("list page: %s", body)
	}
	if page.NextCursor == nil {
		t.Fatal("expected a next cursor on a full page")
	}

	// The get: the document + its revision log.
	st, body = e.do(t, "GET", "/api/v1/boards/t/documents/DOC-1", itHeaders("pi"), nil)
	if st != 200 {
		t.Fatalf("get = %d (%s)", st, body)
	}
	e.decode(t, body, &v)
	if v.Document == nil || len(v.Revisions) != 1 {
		t.Fatalf("get envelope: %s", body)
	}

	// A missing document: 404.
	st, body = e.do(t, "GET", "/api/v1/boards/t/documents/DOC-99", itHeaders("pi"), nil)
	if st != 404 {
		t.Fatalf("missing get = %d, want 404 (%s)", st, body)
	}

	// The update, owner-only: the non-owner is refused (403), the
	// owner's body change moves the sha, the title-only change (same
	// body) keeps it.
	st, body = e.do(t, "PATCH", "/api/v1/boards/t/documents/DOC-1", itHeaders("opencode"),
		[]byte(`{"title":"the doc","body":"hax"}`))
	if st != 403 {
		t.Fatalf("non-owner update = %d, want 403 (%s)", st, body)
	}
	st, body = e.do(t, "PATCH", "/api/v1/boards/t/documents/DOC-1", itHeaders("pi"),
		[]byte(`{"title":"the doc","body":"body-v2","note":"edit"}`))
	if st != 200 {
		t.Fatalf("owner update = %d (%s)", st, body)
	}
	e.decode(t, body, &v)
	if v.Document == nil || v.Document.Version != 2 || v.Document.Sha != store.Sha256Hex([]byte("body-v2")) {
		t.Fatalf("updated: %s", body)
	}
	st, body = e.do(t, "PATCH", "/api/v1/boards/t/documents/DOC-1", itHeaders("pi"),
		[]byte(`{"title":"the doc, renamed","body":"body-v2","note":"title: the doc -> the doc, renamed"}`))
	if st != 200 {
		t.Fatalf("title-only update = %d (%s)", st, body)
	}
	e.decode(t, body, &v)
	if v.Document == nil || v.Document.Version != 3 || v.Document.Sha != store.Sha256Hex([]byte("body-v2")) {
		t.Fatalf("title-only update moved the sha: %s", body)
	}

	// The transfer: the note is required (409), the owner hands over
	// (200, the sha does not move).
	st, body = e.do(t, "POST", "/api/v1/boards/t/documents/DOC-1/transfer", itHeaders("pi"),
		[]byte(`{"to":"opencode"}`))
	if st != 409 {
		t.Fatalf("transfer without note = %d, want 409 (%s)", st, body)
	}
	st, body = e.do(t, "POST", "/api/v1/boards/t/documents/DOC-1/transfer", itHeaders("pi"),
		[]byte(`{"to":"opencode","note":"handing the doc over"}`))
	if st != 200 {
		t.Fatalf("transfer = %d (%s)", st, body)
	}
	e.decode(t, body, &v)
	if v.Document == nil || v.Document.Owner != "opencode" || v.Document.Version != 4 {
		t.Fatalf("transferred: %s", body)
	}

	// The delete: the note is required (409); the new owner deletes
	// (200, the final revision); the row is gone (404).
	st, body = e.do(t, "POST", "/api/v1/boards/t/documents/DOC-1/delete", itHeaders("opencode"),
		[]byte(`{}`))
	if st != 409 {
		t.Fatalf("delete without note = %d, want 409 (%s)", st, body)
	}
	st, body = e.do(t, "POST", "/api/v1/boards/t/documents/DOC-1/delete", itHeaders("opencode"),
		[]byte(`{"note":"superseded"}`))
	if st != 200 {
		t.Fatalf("delete = %d (%s)", st, body)
	}
	var del struct {
		Revision *struct {
			Doc     string `json:"doc"`
			Version int    `json:"version"`
			Sha     string `json:"sha"`
			Note    string `json:"note"`
		} `json:"revision"`
	}
	e.decode(t, body, &del)
	if del.Revision == nil || del.Revision.Doc != "DOC-1" || del.Revision.Note != "superseded" {
		t.Fatalf("delete confirmation: %s", body)
	}
	st, body = e.do(t, "GET", "/api/v1/boards/t/documents/DOC-1", itHeaders("pi"), nil)
	if st != 404 {
		t.Fatalf("deleted document read = %d, want 404 (%s)", st, body)
	}
}

// docsViewView is the list item's wire shape (the Document object).
type docsViewView struct {
	Key string `json:"key"`
}

// TestDocumentSearchRoute — GET .../documents/search (phase 2,
// LIA-679): the task_search phrase law over title + body — all terms
// required, BM25 ranked, cursor paginated; an empty q returns an empty
// page (never a full scan); unauthenticated is refused.
func TestDocumentSearchRoute(t *testing.T) {
	e := newDocsEnv(t)

	st, body := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		[]byte(`{"key":"t","name":"t"}`))
	if st != 201 && st != 200 {
		t.Fatalf("create board: %d %s", st, body)
	}
	for _, doc := range []string{
		`{"title":"alpha guide","body":"the alpha body"}`,
		`{"title":"alpha notes","body":"body two"}`,
		`{"title":"beta guide","body":"the beta body"}`,
	} {
		st, body = e.do(t, "POST", "/api/v1/boards/t/documents", itHeaders("pi"), []byte(doc))
		if st != 201 {
			t.Fatalf("create %s = %d, want 201 (%s)", doc, st, body)
		}
	}

	type page struct {
		Items      []map[string]any `json:"items"`
		NextCursor *string          `json:"next_cursor"`
	}

	// Unauthenticated: 401, before the search runs.
	st, _ = e.do(t, "GET", "/api/v1/boards/t/documents/search?q=alpha", nil, nil)
	if st != 401 {
		t.Fatalf("unauthenticated search = %d, want 401", st)
	}

	// The empty query: an empty page (never a full scan).
	st, body = e.do(t, "GET", "/api/v1/boards/t/documents/search?q=", itHeaders("pi"), nil)
	if st != 200 {
		t.Fatalf("empty q = %d, want 200 (%s)", st, body)
	}
	pg := page{}
	e.decode(t, body, &pg)
	if len(pg.Items) != 0 || pg.NextCursor != nil {
		t.Fatalf("empty q = %d items (next %v), want an empty page", len(pg.Items), pg.NextCursor)
	}

	// The phrase law: "alpha guide" matches only the first document.
	st, body = e.do(t, "GET", "/api/v1/boards/t/documents/search?q=alpha+guide", itHeaders("pi"), nil)
	if st != 200 {
		t.Fatalf("phrase search = %d, want 200 (%s)", st, body)
	}
	pg = page{}
	e.decode(t, body, &pg)
	if len(pg.Items) != 1 || pg.Items[0]["key"] != "DOC-1" {
		t.Fatalf("phrase search = %v, want DOC-1 only", body)
	}

	// Pagination: "alpha" matches two documents, one per page, the
	// first carrying the next_cursor.
	st, body = e.do(t, "GET", "/api/v1/boards/t/documents/search?q=alpha&limit=1", itHeaders("pi"), nil)
	if st != 200 {
		t.Fatalf("page 1 = %d, want 200 (%s)", st, body)
	}
	pg = page{}
	e.decode(t, body, &pg)
	if len(pg.Items) != 1 || pg.NextCursor == nil {
		t.Fatalf("page 1 = %d items (next %v), want 1 + a next cursor", len(pg.Items), pg.NextCursor)
	}
	st, body = e.do(t, "GET", "/api/v1/boards/t/documents/search?q=alpha&limit=1&cursor=1", itHeaders("pi"), nil)
	if st != 200 {
		t.Fatalf("page 2 = %d, want 200 (%s)", st, body)
	}
	pg = page{}
	e.decode(t, body, &pg)
	if len(pg.Items) != 1 || pg.NextCursor != nil {
		t.Fatalf("page 2 = %d items (next %v), want 1 and no next cursor", len(pg.Items), pg.NextCursor)
	}
}
