// SPDX-License-Identifier: AGPL-3.0-only

// llm_test.go — the M7 LLM substrate (plan M7 §2.3): the
// OpenAI-compatible request/response shape against a fake endpoint, and
// the whole failure surface (non-2xx, malformed body, empty choices,
// unreachable). The substrate's contract: any failure is an error; the
// caller degrades to its deterministic output.
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// fakeLLM serves one canned response and captures the request.
func fakeLLM(t *testing.T, status int, body string, reqOut *http.Request, bodyOut *[]byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if reqOut != nil {
			*reqOut = *r
		}
		if bodyOut != nil {
			*bodyOut = raw
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestChat_RequestAndResponseShape(t *testing.T) {
	var req http.Request
	var raw []byte
	srv := fakeLLM(t, http.StatusOK, `{"choices":[{"message":{"content":"  the answer  "}}]}`, &req, &raw)
	c := New(srv.URL, "test-model", time.Second)
	out, err := c.Chat(context.Background(), "sys", "user")
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if out != "the answer" {
		t.Fatalf("out = %q, want the trimmed assistant content", out)
	}
	if req.Method != http.MethodPost || req.URL.Path != "/chat/completions" {
		t.Fatalf("request = %s %s, want POST /chat/completions", req.Method, req.URL)
	}
	if ct := req.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type = %q, want application/json", ct)
	}
	t.Run("request body", func(t *testing.T) {
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("request body is not JSON: %v (%s)", err, raw)
		}
		if body.Model != "test-model" {
			t.Fatalf("model = %q, want test-model", body.Model)
		}
		if len(body.Messages) != 2 || body.Messages[0].Role != "system" || body.Messages[0].Content != "sys" ||
			body.Messages[1].Role != "user" || body.Messages[1].Content != "user" {
			t.Fatalf("messages = %+v, want [system:sys user:user]", body.Messages)
		}
	})
}

// A trailing slash in the base URL must not produce //chat/completions.
func TestChat_TrailingSlashBase(t *testing.T) {
	var req http.Request
	srv := fakeLLM(t, http.StatusOK, `{"choices":[{"message":{"content":"ok"}}]}`, &req, nil)
	c := New(srv.URL+"/", "m", time.Second)
	if _, err := c.Chat(context.Background(), "s", "u"); err != nil {
		t.Fatalf("chat: %v", err)
	}
	if req.URL.Path != "/chat/completions" {
		t.Fatalf("path = %q, want /chat/completions", req.URL.Path)
	}
}

func TestChat_FailureSurface(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"non-2xx", http.StatusInternalServerError, `{"error":"boom"}`},
		{"malformed body", http.StatusOK, `not json`},
		{"empty choices", http.StatusOK, `{"choices":[]}`},
		{"empty content", http.StatusOK, `{"choices":[{"message":{"content":"   "}}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := fakeLLM(t, tc.status, tc.body, nil, nil)
			c := New(srv.URL, "m", time.Second)
			if _, err := c.Chat(context.Background(), "s", "u"); err == nil {
				t.Fatalf("want an error for %s", tc.name)
			}
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		url := srv.URL
		srv.Close()
		c := New(url, "m", time.Second)
		if _, err := c.Chat(context.Background(), "s", "u"); err == nil {
			t.Fatalf("want an error for an unreachable endpoint")
		}
	})
}

func TestChat_UnconfiguredClient(t *testing.T) {
	var c *Client
	if _, err := c.Chat(context.Background(), "s", "u"); err == nil {
		t.Fatalf("nil client must error")
	}
	c2 := New("", "m", time.Second)
	if _, err := c2.Chat(context.Background(), "s", "u"); err == nil {
		t.Fatalf("empty-base client must error")
	}
}

func TestEnabled(t *testing.T) {
	var nilC *Client
	if nilC.Enabled() {
		t.Fatalf("nil client must be disabled")
	}
	if New("", "m", 0).Enabled() {
		t.Fatalf("empty base must be disabled")
	}
	if !New("http://litellm:4000", "m", 0).Enabled() {
		t.Fatalf("configured client must be enabled")
	}
}

func TestIsURL(t *testing.T) {
	cases := map[string]bool{
		"http://litellm:4000":  true,
		"https://gpu.local/v1": true,
		"":                     false,
		"notaurl":              false,
		"http://":              false,
		"//host":               false,
	}
	for in, want := range cases {
		if got := IsURL(in); got != want {
			t.Errorf("IsURL(%q) = %v, want %v", in, got, want)
		}
	}
}
