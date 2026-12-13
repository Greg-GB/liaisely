// SPDX-License-Identifier: AGPL-3.0-only

// fallback.go — canonical 404/405 envelopes (plan §18.2).
//
// Go's ServeMux offers no per-mux 404/405 hook: its built-in fallback for an
// unknown route (404) or a method mismatch (405) writes a text/plain page.
// Every DOMAIN error in this server is already a canonical JSON envelope
// (writeError, application/json); only the mux's own fallback pages are
// non-canonical.
//
// canonicalFallback rewrites exactly those — and nothing else — into the
// canonical envelope. Detection relies on the one fact that separates the
// two: the fallback page is the only text/plain 404/405 this server
// produces. The wrapper therefore buffers only while a response is still
// that small fallback page; as soon as the status is anything else, every
// byte passes straight through, so the streaming faces (A2A SSE, MCP
// streamable-HTTP, the /events long-poll) are unaffected.
package api

import (
	"bytes"
	"net/http"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
)

// canonicalFallback wraps a handler and rewrites the stdlib mux's text/plain
// 404/405 fallback pages into the canonical JSON error envelope (plan
// §18.2). For a 405 the Allow header the mux set is preserved.
func canonicalFallback(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fw := &fallbackWriter{inner: w}
		next.ServeHTTP(fw, r)
		fw.finalize(r)
	})
}

// fallbackWriter is the buffering half of canonicalFallback. In its normal
// (pass-through) mode it is transparent: the first WriteHeader is forwarded
// and every Write goes straight to the real writer, which is what SSE and
// long-poll responses require. Only a captured fallback page buffers.
type fallbackWriter struct {
	inner      http.ResponseWriter
	status     int
	headerSent bool
	buffered   bool // capturing a fallback 404/405 page
	body       bytes.Buffer
}

// Header always returns the real header map. This is deliberate: the 405
// fallback's Allow header is set through it and must survive into the
// rewritten response (writeJSON only overrides Content-Type).
func (f *fallbackWriter) Header() http.Header { return f.inner.Header() }

// WriteHeader decides once, on the status code plus the Content-Type the
// writer already carries: a text/plain 404/405 is the mux fallback (buffer
// it for rewriting); anything else is forwarded immediately.
func (f *fallbackWriter) WriteHeader(code int) {
	if f.headerSent {
		return
	}
	f.headerSent = true
	f.status = code
	ct := f.inner.Header().Get("Content-Type")
	if (code == http.StatusNotFound || code == http.StatusMethodNotAllowed) &&
		strings.HasPrefix(ct, "text/plain") {
		f.buffered = true
		return // hold the page; finalize() rewrites it
	}
	f.inner.WriteHeader(code)
}

// Write buffers a captured fallback page, otherwise passes through.
func (f *fallbackWriter) Write(b []byte) (int, error) {
	if !f.headerSent {
		f.WriteHeader(http.StatusOK)
	}
	if f.buffered {
		return f.body.Write(b)
	}
	return f.inner.Write(b)
}

// Flush forwards for streaming responses. A captured fallback page never
// streams: the stdlib page is written in one call and finalized before the
// handler chain returns.
func (f *fallbackWriter) Flush() {
	if f.buffered {
		return
	}
	if fl, ok := f.inner.(http.Flusher); ok {
		fl.Flush()
	}
}

// finalize rewrites a captured fallback page into the canonical envelope.
func (f *fallbackWriter) finalize(r *http.Request) {
	if !f.buffered {
		return
	}
	if f.status == http.StatusMethodNotAllowed {
		writeJSON(f.inner, http.StatusMethodNotAllowed, model.ErrorEnvelope{Error: model.ErrorBody{
			Code:      model.CodeBadRequest,
			Message:   "method " + r.Method + " not allowed for " + r.URL.Path,
			Retryable: false,
		}})
		return
	}
	writeJSON(f.inner, http.StatusNotFound, model.ErrorEnvelope{Error: model.ErrorBody{
		Code:      model.CodeNotFound,
		Message:   "no route for " + r.Method + " " + r.URL.Path,
		Retryable: false,
	}})
}
