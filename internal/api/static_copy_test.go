// SPDX-License-Identifier: AGPL-3.0-only

// static_copy_test.go — the io.Copy error branch of handleStatic
// (M12, LIA-154): a client abort mid-download surfaces as a write
// error; the handler debug-logs and returns — no body, no panic.
// Over a live connection the abort is racy; a failing ResponseWriter
// is not. Internal package: the handler is unexported.
package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// failingWriter fails every Write, like a client that closes the
// connection mid-download.
type failingWriter struct {
	header http.Header
	wrote  int
}

func (f *failingWriter) Header() http.Header {
	if f.header == nil {
		f.header = http.Header{}
	}
	return f.header
}

func (f *failingWriter) Write([]byte) (int, error) {
	f.wrote++
	return 0, errors.New("client abort")
}

func (f *failingWriter) WriteHeader(int) {}

func TestHandleStaticCopyErrorIsDebugged(t *testing.T) {
	s := &Server{}
	req := httptest.NewRequest(http.MethodGet, "/static/main.js", nil)
	fw := &failingWriter{}
	s.handleStatic(fw, req) // must not panic
	if fw.wrote == 0 {
		t.Fatal("no write attempted — the copy path was not reached (did the asset open fail?)")
	}
}
