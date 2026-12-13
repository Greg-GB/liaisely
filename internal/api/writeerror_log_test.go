// SPDX-License-Identifier: AGPL-3.0-only

// writeerror_log_test.go — M13, LIA-334: the 500 error lines carry the
// request context. writeError's "internal error" and "unwrapped error"
// lines used to carry no request context: a 500 correlated with the
// request log line by timestamp only, never by id. The statusWriter (the
// instrument middleware's channel back to the outside) now carries the
// request id/agent/method/path, and the two error lines include them when
// the writer has them. No writeError signature change.
package api

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestWriteErrorCarriesRequestContext(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	srv, err := New(Config{
		RateLimit: &RateLimit{Capacity: 1_000_000, RefillPerMin: 1_000_000,
			TokenCapacity: 1_000_000, TokenRefillPerMin: 1_000_000},
		Database: filepath.Join(t.TempDir(), "we.db"),
		Listen:   "127.0.0.1:0",
		Token:    "we-token",
		Version:  "it",
	}, log)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer srv.Close()

	// The writer as the instrument middleware builds it: the request's
	// id/method/path plus the resolved agent.
	sw := &statusWriter{
		ResponseWriter: httptest.NewRecorder(),
		id:             "deadbeef-1",
		method:         "POST",
		path:           "/api/v1/boards/x/tasks",
		agent:          "alice",
	}

	// A CodeInternal error: the 500 "internal error" line.
	srv.writeError(sw, model.Internalf("boom"))
	// An unknown (non-canonical) error: the "unwrapped error" line.
	srv.writeError(sw, fmt.Errorf("kaboom"))

	logged := buf.String()
	for _, want := range []string{
		`"msg":"internal error"`,
		`"msg":"unwrapped error"`,
		`"id":"deadbeef-1"`,
		`"agent":"alice"`,
		`"method":"POST"`,
		`"path":"/api/v1/boards/x/tasks"`,
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("the error lines must carry %s:\n%s", want, logged)
		}
	}
}

// TestWriteErrorWithoutContext — a writer without a request id (or not a
// statusWriter at all): the lines stand alone, no context fields.
func TestWriteErrorWithoutContext(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	srv, err := New(Config{
		RateLimit: &RateLimit{Capacity: 1_000_000, RefillPerMin: 1_000_000,
			TokenCapacity: 1_000_000, TokenRefillPerMin: 1_000_000},
		Database: filepath.Join(t.TempDir(), "we.db"),
		Listen:   "127.0.0.1:0",
		Token:    "we-token",
		Version:  "it",
	}, log)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer srv.Close()

	// A statusWriter that never saw the instrument middleware (no id).
	srv.writeError(&statusWriter{ResponseWriter: httptest.NewRecorder()}, model.Internalf("boom"))
	logged := buf.String()
	if strings.Contains(logged, `"id"`) || strings.Contains(logged, `"agent"`) {
		t.Fatalf("a writer without an id must log no context fields:\n%s", logged)
	}
	if !strings.Contains(logged, `"msg":"internal error"`) {
		t.Fatalf("the internal error line must still be logged:\n%s", logged)
	}
}
