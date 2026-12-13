// SPDX-License-Identifier: AGPL-3.0-only

// client_test.go — the poller's GitHub client (M10 Phase 2,
// docs/github-integration.md §2/§4/§5): the §6 state slice, the
// four failure classes, the rate header, and the no-secrets law (a
// failure is a class, never the message — messages carry URLs and token
// shapes).
package ghpoll

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
)

// stub builds a Client pointed Client answering one canned response.
// The token is the sentinel "secret-token" so the no-secrets law can be
// pinned against the error text.
func stub(t *testing.T, code int, hdr map[string]string, body string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k, v := range hdr {
			w.Header().Set(k, v)
		}
		w.WriteHeader(code)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	cl := NewClient("secret-token")
	cl.BaseURL = srv.URL
	return cl
}

// The opt-in gate: a zero Config is OFF (no token = no poller = no
// outbound calls).
func TestConfigEnabled(t *testing.T) {
	if (Config{}).Enabled() {
		t.Fatal("zero Config must be OFF")
	}
	if !(Config{Token: "tok"}).Enabled() {
		t.Fatal("a token must enable")
	}
}

// The state the design allows (§6): the state triple + the merged
// evidence, nothing else.
func TestGetPullStateMapping(t *testing.T) {
	cases := []struct {
		name string
		body string
		want Pull
	}{
		{
			name: "open",
			body: `{"number":42,"state":"open","merged":false}`,
			want: Pull{Number: 42, State: "open"},
		},
		{
			name: "merged",
			body: `{"number":42,"state":"closed","merged":true,"merged_at":"2026-11-06T10:00:00Z","merge_commit_sha":"c0ffee1"}`,
			want: Pull{Number: 42, State: "closed", Merged: true, MergeSHA: "c0ffee1"},
		},
		{
			name: "closed-unmerged",
			body: `{"number":42,"state":"closed","merged":false}`,
			want: Pull{Number: 42, State: "closed"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl := stub(t, http.StatusOK, map[string]string{"X-RateLimit-Remaining": "5000"}, c.body)
			p, rate, err := cl.GetPull(context.Background(), "o/r", 42)
			if err != nil {
				t.Fatalf("GetPull: %v", err)
			}
			if p.Number != c.want.Number || p.State != c.want.State ||
				p.Merged != c.want.Merged || p.MergeSHA != c.want.MergeSHA {
				t.Fatalf("got %+v, want %+v", *p, c.want)
			}
			if c.name == "merged" {
				if p.MergedAt == nil || !p.MergedAt.Equal(time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)) {
					t.Fatalf("merged_at: %v", p.MergedAt)
				}
			} else if p.MergedAt != nil {
				t.Fatalf("merged_at must be nil: %v", p.MergedAt)
			}
			if rate.Remaining != 5000 {
				t.Fatalf("rate: %+v", rate)
			}
		})
	}
}

// Every failure is one of the four classes (design §5) — never the
// message.
func TestGetPullErrorClasses(t *testing.T) {
	cases := []struct {
		name string
		code int
		hdr  map[string]string
		body string
		want string
	}{
		{
			name: "unauthorized",
			code: http.StatusUnauthorized,
			body: `{"message":"Bad credentials"}`,
			want: model.PRErrorUnauthorized,
		},
		{
			name: "rate-limited-by-header",
			code: http.StatusForbidden,
			hdr:  map[string]string{"X-RateLimit-Remaining": "0"},
			body: `{"message":"API rate limit exceeded"}`,
			want: model.PRErrorRateLimited,
		},
		{
			name: "rate-limited-by-body",
			code: http.StatusForbidden,
			body: `{"message":"You have exceeded a secondary rate limit"}`,
			want: model.PRErrorRateLimited,
		},
		{
			name: "bad-credentials-403",
			code: http.StatusForbidden,
			hdr:  map[string]string{"X-RateLimit-Remaining": "4999"},
			body: `{"message":"Bad credentials"}`,
			want: model.PRErrorUnauthorized,
		},
		{
			name: "too-many-requests",
			code: http.StatusTooManyRequests,
			body: `{"message":"You have exceeded a secondary rate limit"}`,
			want: model.PRErrorRateLimited,
		},
		{
			name: "not-found",
			code: http.StatusNotFound,
			body: `{"message":"Not Found"}`,
			want: model.PRErrorNotFound,
		},
		{
			name: "server-error",
			code: http.StatusInternalServerError,
			body: `{"message":"Internal Server Error"}`,
			want: model.PRErrorUnreachable,
		},
		{
			name: "undecodable-body",
			code: http.StatusOK,
			body: `{not json`,
			want: model.PRErrorUnreachable,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl := stub(t, c.code, c.hdr, c.body)
			_, _, err := cl.GetPull(context.Background(), "o/r", 7)
			pe := IsPollError(err)
			if pe == nil || pe.Class != c.want {
				t.Fatalf("got %v (%+v), want class %s", err, pe, c.want)
			}
			if strings.Contains(pe.Error(), c.body) {
				t.Fatalf("error text carries the response body: %q", pe.Error())
			}
		})
	}

	// A transport failure (the connection never establishes) is
	// unreachable, not a fact about the PR.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	cl := NewClient("tok")
	cl.BaseURL = url
	_, _, err := cl.GetPull(context.Background(), "o/r", 3)
	if pe := IsPollError(err); pe == nil || pe.Class != model.PRErrorUnreachable {
		t.Fatalf("got %v, want unreachable", err)
	}
}

// The request carries the token (and the UA GitHub requires), and a
// failure NEVER leaks either the token or the response message into the
// error text — the class is what travels to logs and the fact row.
func TestGetPullNoSecrets(t *testing.T) {
	var auth, ua string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		ua = r.Header.Get("User-Agent")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"message":"Bad credentials for token ghp_0123456789abcdef"}`)
	}))
	t.Cleanup(srv.Close)
	cl := NewClient("secret-token")
	cl.BaseURL = srv.URL
	_, _, err := cl.GetPull(context.Background(), "Greg-GB/liaisely", 1)
	if auth != "Bearer secret-token" {
		t.Fatalf("authorization header: %q", auth)
	}
	if ua != "liaisely-board-poller" {
		t.Fatalf("user agent: %q", ua)
	}
	if err == nil {
		t.Fatal("want an error")
	}
	for _, s := range []string{"secret-token", "ghp_0123456789abcdef", "Bad credentials"} {
		if strings.Contains(err.Error(), s) {
			t.Fatalf("error text leaks %q: %q", s, err)
		}
	}
	if pe := IsPollError(err); pe == nil || pe.Class != model.PRErrorUnauthorized {
		t.Fatalf("got %v, want unauthorized", err)
	}
}

// The X-RateLimit-Remaining header the backoff keys off: absent or
// invalid = unknown (-1).
func TestParseRate(t *testing.T) {
	cases := []struct {
		hdr  string
		want int
	}{
		{"", -1},
		{"0", 0},
		{"42", 42},
		{"garbage", -1},
	}
	for _, c := range cases {
		h := http.Header{}
		if c.hdr != "" {
			h.Set("X-RateLimit-Remaining", c.hdr)
		}
		if got := parseRate(h); got.Remaining != c.want {
			t.Errorf("parseRate(%q) = %d, want %d", c.hdr, got.Remaining, c.want)
		}
	}
}

// ListOpenPulls (LIA-235, the auto-link's discovery read): the state
// slice the list GET answers, parsed into the same Pull shape — the
// body (the citation source) among them.
func TestListOpenPullsParse(t *testing.T) {
	body := `[{"number":11,"state":"open","merged":false,"body":"Task: LIA-9\n\nthe rest","head":{"sha":"aaa"},"mergeable":true,"changed_files":3,"additions":10,"deletions":2,"labels":[{"name":"no-auto"},{"name":"m13"}]},
	{"number":12,"state":"open","merged":false,"body":"","head":{"sha":"bbb"}}]`
	var path, query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		query = r.URL.RawQuery
		w.Header().Set("X-RateLimit-Remaining", "777")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	cl := NewClient("secret-token")
	cl.BaseURL = srv.URL

	pulls, rate, err := cl.ListOpenPulls(context.Background(), "o/r")
	if err != nil {
		t.Fatalf("ListOpenPulls: %v", err)
	}
	if path != "/repos/o/r/pulls" {
		t.Fatalf("path: %q", path)
	}
	q := map[string]string{}
	for _, kv := range strings.Split(query, "&") {
		k, v, _ := strings.Cut(kv, "=")
		q[k] = v
	}
	if q["state"] != "open" || q["per_page"] != "100" {
		t.Fatalf("query: %q (want state=open, per_page=100)", query)
	}
	if len(pulls) != 2 {
		t.Fatalf("pulls: %+v", pulls)
	}
	p := pulls[0]
	if p.Number != 11 || p.State != "open" || p.Body != "Task: LIA-9\n\nthe rest" ||
		p.HeadSHA != "aaa" || p.Mergeable == nil || !*p.Mergeable ||
		p.ChangedFiles != 3 || p.Additions != 10 || p.Deletions != 2 ||
		len(p.Labels) != 2 || p.Labels[0] != "no-auto" || p.Labels[1] != "m13" {
		t.Fatalf("pull 0: %+v", p)
	}
	if pulls[1].Number != 12 || pulls[1].Body != "" || pulls[1].HeadSHA != "bbb" || len(pulls[1].Labels) != 0 {
		t.Fatalf("pull 1: %+v", pulls[1])
	}
	if rate.Remaining != 777 {
		t.Fatalf("rate: %+v", rate)
	}
}

// The list GET fails in the same four classes as the single-PR GET
// (design §5) — the class, never the message.
func TestListOpenPullsErrorClasses(t *testing.T) {
	cases := []struct {
		name string
		code int
		hdr  map[string]string
		body string
		want string
	}{
		{
			name: "unauthorized",
			code: http.StatusUnauthorized,
			body: `{"message":"Bad credentials"}`,
			want: model.PRErrorUnauthorized,
		},
		{
			name: "rate-limited-by-header",
			code: http.StatusForbidden,
			hdr:  map[string]string{"X-RateLimit-Remaining": "0"},
			body: `{"message":"API rate limit exceeded"}`,
			want: model.PRErrorRateLimited,
		},
		{
			name: "rate-limited-by-body",
			code: http.StatusForbidden,
			body: `{"message":"You have exceeded a secondary rate limit"}`,
			want: model.PRErrorRateLimited,
		},
		{
			name: "bad-credentials-403",
			code: http.StatusForbidden,
			hdr:  map[string]string{"X-RateLimit-Remaining": "4999"},
			body: `{"message":"Bad credentials"}`,
			want: model.PRErrorUnauthorized,
		},
		{
			name: "not-found",
			code: http.StatusNotFound,
			body: `{"message":"Not Found"}`,
			want: model.PRErrorNotFound,
		},
		{
			name: "server-error",
			code: http.StatusInternalServerError,
			body: `{"message":"Internal Server Error"}`,
			want: model.PRErrorUnreachable,
		},
		{
			name: "undecodable-body",
			code: http.StatusOK,
			body: `{not json`,
			want: model.PRErrorUnreachable,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl := stub(t, c.code, c.hdr, c.body)
			_, _, err := cl.ListOpenPulls(context.Background(), "o/r")
			pe := IsPollError(err)
			if pe == nil || pe.Class != c.want {
				t.Fatalf("got %v (%+v), want class %s", err, pe, c.want)
			}
			if strings.Contains(pe.Error(), c.body) {
				t.Fatalf("error text carries the response body: %q", pe.Error())
			}
		})
	}

	// A list-level failure names no PR: a transport failure is
	// unreachable, and the error renders the class alone.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	cl := NewClient("tok")
	cl.BaseURL = url
	_, _, err := cl.ListOpenPulls(context.Background(), "o/r")
	pe := IsPollError(err)
	if pe == nil || pe.Class != model.PRErrorUnreachable {
		t.Fatalf("got %v, want unreachable", err)
	}
	if strings.Contains(pe.Error(), url) {
		t.Fatalf("error text carries the request URL: %q", pe.Error())
	}
}

// GetPullFiles (the line-bound count's per-file shares; the
// sensitive-paths gate's names): the files endpoint's per-file shape
// parsed into FileDelta (the path + the file's own
// additions/deletions), the page size pinned, the rate header carried.
func TestGetPullFilesParse(t *testing.T) {
	body := `[{"filename":"a.go","additions":10,"deletions":2},
	{"filename":"b_test.go","additions":100,"deletions":50},
	{"filename":"c.go"}]`
	var path, query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		query = r.URL.RawQuery
		w.Header().Set("X-RateLimit-Remaining", "777")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	cl := NewClient("secret-token")
	cl.BaseURL = srv.URL

	files, rate, err := cl.GetPullFiles(context.Background(), "o/r", 42)
	if err != nil {
		t.Fatalf("GetPullFiles: %v", err)
	}
	if path != "/repos/o/r/pulls/42/files" {
		t.Fatalf("path: %q", path)
	}
	if query != "per_page=30" {
		t.Fatalf("query: %q (want per_page=30)", query)
	}
	if len(files) != 3 {
		t.Fatalf("files: %+v", files)
	}
	if files[0] != (logic.FileDelta{Path: "a.go", Additions: 10, Deletions: 2}) {
		t.Fatalf("file 0: %+v", files[0])
	}
	if files[1] != (logic.FileDelta{Path: "b_test.go", Additions: 100, Deletions: 50}) {
		t.Fatalf("file 1: %+v", files[1])
	}
	// Absent additions/deletions are zero: a file with no line share
	// contributes nothing to the count.
	if files[2] != (logic.FileDelta{Path: "c.go"}) {
		t.Fatalf("file 2: %+v", files[2])
	}
	if rate.Remaining != 777 {
		t.Fatalf("rate: %+v", rate)
	}
}

// The files GET fails in the same four classes as the single-PR GET
// (design §5) — the class, never the message.
func TestGetPullFilesErrorClasses(t *testing.T) {
	cases := []struct {
		name string
		code int
		hdr  map[string]string
		body string
		want string
	}{
		{
			name: "unauthorized",
			code: http.StatusUnauthorized,
			body: `{"message":"Bad credentials"}`,
			want: model.PRErrorUnauthorized,
		},
		{
			name: "rate-limited-by-header",
			code: http.StatusForbidden,
			hdr:  map[string]string{"X-RateLimit-Remaining": "0"},
			body: `{"message":"API rate limit exceeded"}`,
			want: model.PRErrorRateLimited,
		},
		{
			name: "rate-limited-by-body",
			code: http.StatusForbidden,
			body: `{"message":"You have exceeded a secondary rate limit"}`,
			want: model.PRErrorRateLimited,
		},
		{
			name: "bad-credentials-403",
			code: http.StatusForbidden,
			hdr:  map[string]string{"X-RateLimit-Remaining": "4999"},
			body: `{"message":"Bad credentials"}`,
			want: model.PRErrorUnauthorized,
		},
		{
			name: "not-found",
			code: http.StatusNotFound,
			body: `{"message":"Not Found"}`,
			want: model.PRErrorNotFound,
		},
		{
			name: "server-error",
			code: http.StatusInternalServerError,
			body: `{"message":"Internal Server Error"}`,
			want: model.PRErrorUnreachable,
		},
		{
			name: "undecodable-body",
			code: http.StatusOK,
			body: `{not json`,
			want: model.PRErrorUnreachable,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl := stub(t, c.code, c.hdr, c.body)
			_, _, err := cl.GetPullFiles(context.Background(), "o/r", 7)
			pe := IsPollError(err)
			if pe == nil || pe.Class != c.want {
				t.Fatalf("got %v (%+v), want class %s", err, pe, c.want)
			}
			if strings.Contains(pe.Error(), c.body) {
				t.Fatalf("error text carries the response body: %q", pe.Error())
			}
		})
	}
}
