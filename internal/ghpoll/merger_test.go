// SPDX-License-Identifier: AGPL-3.0-only

// merger_test.go — MergePull failure detail (M12, LIA-238): the
// classification (the class vocabulary) is pinned by the status code
// and is unchanged; alongside it the operator-level detail rides the
// error — the HTTP status (0 = no response, a transport failure) and
// a redacted, capped snippet of the response body. The fixtures are
// the incident's diagnosis table: a GitHub-shaped 404 ({"message":
// "Not Found"}) vs a non-GitHub 404 (a different/absent message shape
// — the proxy/WAF that answered for the container's egress), plus the
// 403 / rate-limit shapes.
package ghpoll

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestMergePullFailureDetail pins the class + the captured detail for
// each failure shape. The httptest server plays GitHub (or, in the
// non-JSON case, the intermediary that stands in for it).
func TestMergePullFailureDetail(t *testing.T) {
	for _, c := range []struct {
		name    string
		code    int
		body    string
		class   string
		status  int
		message string
	}{
		{
			name:    "github 404",
			code:    http.StatusNotFound,
			body:    `{"message":"Not Found","documentation_url":"https://docs.github.com/rest/pulls/pulls#merge-a-pull-request"}`,
			class:   MergeNotFound,
			status:  404,
			message: "Not Found",
		},
		{
			// The incident's other 404: no JSON, no message field —
			// the raw body is the snippet (the shape that says
			// "not GitHub answering").
			name:    "non-json 404 (intermediary)",
			code:    http.StatusNotFound,
			body:    `<html><body>404 Not Found — no such route</body></html>`,
			class:   MergeNotFound,
			status:  404,
			message: `<html><body>404 Not Found — no such route</body></html>`,
		},
		{
			name:    "forbidden 403",
			code:    http.StatusForbidden,
			body:    `{"message":"Forbidden"}`,
			class:   MergeForbidden,
			status:  403,
			message: "Forbidden",
		},
		{
			name:    "unauthorized 401",
			code:    http.StatusUnauthorized,
			body:    `{"message":"Bad credentials"}`,
			class:   MergeForbidden,
			status:  401,
			message: "Bad credentials",
		},
		{
			name:    "rate limited 429",
			code:    http.StatusTooManyRequests,
			body:    `{"message":"secondary rate limit"}`,
			class:   MergeRateLimited,
			status:  429,
			message: "secondary rate limit",
		},
		{
			name:    "rate limit 403 body",
			code:    http.StatusForbidden,
			body:    `{"message":"API rate limit exceeded"}`,
			class:   MergeRateLimited,
			status:  403,
			message: "API rate limit exceeded",
		},
		{
			name:    "conflict 405",
			code:    http.StatusMethodNotAllowed,
			body:    `{"message":"Pull Request is not mergeable"}`,
			class:   MergeConflict,
			status:  405,
			message: "Pull Request is not mergeable",
		},
		{
			name:    "unexpected 5xx",
			code:    http.StatusServiceUnavailable,
			body:    `{"message":"Service Unavailable"}`,
			class:   MergeUnreachable,
			status:  503,
			message: "Service Unavailable",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/pulls/42/merge") {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(c.code)
				io.WriteString(w, c.body)
			}))
			defer srv.Close()
			m := NewMerger("tok")
			m.BaseURL = srv.URL
			_, err := m.MergePull(context.Background(), "o/r", 42)
			me := IsMergeError(err)
			if me == nil {
				t.Fatalf("err = %v, want *MergeError", err)
			}
			if me.Class != c.class {
				t.Errorf("class = %q, want %q", me.Class, c.class)
			}
			if me.PR != 42 {
				t.Errorf("PR = %d, want 42", me.PR)
			}
			if me.Status != c.status {
				t.Errorf("status = %d, want %d", me.Status, c.status)
			}
			if me.Message != c.message {
				t.Errorf("message = %q, want %q", me.Message, c.message)
			}
			// Err() stays the clean law: class + PR, never the body.
			if !strings.Contains(me.Error(), c.class) || strings.Contains(me.Error(), c.body) {
				t.Errorf("Error() = %q must carry the class, never the body", me.Error())
			}
		})
	}
}

// TestMergePullTransportFailure: no response at all (the server
// refuses the connection) — class unreachable, status 0.
func TestMergePullTransportFailure(t *testing.T) {
	m := NewMerger("tok")
	// A closed port: the dial fails before any response.
	m.BaseURL = "http://127.0.0.1:1"
	_, err := m.MergePull(context.Background(), "o/r", 7)
	me := IsMergeError(err)
	if me == nil {
		t.Fatalf("err = %v, want *MergeError", err)
	}
	if me.Class != MergeUnreachable || me.Status != 0 {
		t.Fatalf("class=%q status=%d, want unreachable/0", me.Class, me.Status)
	}
	if me.Message == "" {
		t.Error("transport failure carries no message")
	}
}

// TestMergePullMalformed200: a 200 that is not a merged response is a
// shape anomaly — unreachable (retryable), status 200, and the snippet
// says WHAT the response was.
func TestMergePullMalformed200(t *testing.T) {
	for _, c := range []struct {
		name    string
		body    string
		message string
	}{
		{"json but not merged", `{"sha":"","merged":false}`,
			`malformed merge response: {"sha":"","merged":false}`},
		{"not json", `<html>weird</html>`, "malformed merge response: <html>weird</html>"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				io.WriteString(w, c.body)
			}))
			defer srv.Close()
			m := NewMerger("tok")
			m.BaseURL = srv.URL
			_, err := m.MergePull(context.Background(), "o/r", 42)
			me := IsMergeError(err)
			if me == nil {
				t.Fatalf("err = %v, want *MergeError", err)
			}
			if me.Class != MergeUnreachable || me.Status != 200 {
				t.Fatalf("class=%q status=%d, want unreachable/200", me.Class, me.Status)
			}
			if me.Message != c.message {
				t.Errorf("message = %q, want %q", me.Message, c.message)
			}
		})
	}
}

// TestRedactTokenShapes: the no-secrets-in-logs law — an intermediary's
// error page can echo the request's Authorization header; nothing that
// looks like a credential may survive into the snippet.
func TestRedactTokenShapes(t *testing.T) {
	for _, c := range []struct {
		name  string
		in    string
		want  string
		leaks []string // substrings that must NOT survive
	}{
		{
			name:  "classic PAT",
			in:    `echoed: Authorization: Bearer ghp_aBcDeFgHiJkLmNoPqRsTuVwXyZ123456`,
			want:  "echoed: Authorization: Bearer [redacted]",
			leaks: []string{"ghp_"},
		},
		{
			name:  "fine-grained PAT",
			in:    `token=github_pat_11ABCDEFG0123456789Hijklmn0123456789`,
			want:  "token=[redacted]",
			leaks: []string{"github_pat_11"},
		},
		{
			name:  "JWT (installation token)",
			in:    `Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk`,
			want:  "Authorization: Bearer [redacted]",
			leaks: []string{"eyJhbGci"},
		},
		{
			name: "no token, untouched",
			in:   `{"message":"Not Found"}`,
			want: `{"message":"Not Found"}`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := redactTokenShapes(c.in)
			if got != c.want {
				t.Errorf("redact(%q) = %q, want %q", c.in, got, c.want)
			}
			for _, l := range c.leaks {
				if strings.Contains(got, l) {
					t.Errorf("redact(%q) leaks %q: %q", c.in, l, got)
				}
			}
		})
	}
}

// TestMessageSnippetCapped: a long body (a WAF page) is capped at
// 200 chars AFTER redaction — the token sits inside the first 200
// chars, so it is the redaction (not the cap) that removes it.
func TestMessageSnippetCapped(t *testing.T) {
	body := "Authorization: Bearer ghp_aBcDeFgHiJkLmNoPqRsTuVwXyZ123456 " + strings.Repeat("x", 1000)
	s := messageSnippet([]byte(body))
	if len(s) > 200 {
		t.Errorf("snippet length = %d, want <= 200", len(s))
	}
	if strings.Contains(s, "ghp_") {
		t.Errorf("snippet leaks a token shape: %q", s)
	}
	if !strings.HasPrefix(s, "Authorization: Bearer [redacted] ") {
		t.Errorf("snippet = %q, want the redacted bearer prefix", s)
	}
}
