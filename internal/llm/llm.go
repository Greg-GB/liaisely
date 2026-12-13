// SPDX-License-Identifier: AGPL-3.0-only

// Package llm is the minimal LLM substrate for the config-gated
// LLM surfaces (plan M7 §2.3): today, the optional E2 triage rationale.
//
// Policy (master plan §10, plan M7 §2.3):
//
//   - the deterministic path NEVER calls an LLM: every caller is
//     config-gated (LLM_BASE_URL set ⇒ client constructed; unset ⇒ the
//     deterministic output stands, zero calls, zero dependencies)
//   - an LLM failure degrades to the deterministic output: the caller
//     logs and continues; the LLM never decides, never blocks, and never
//     touches the engine or the audit log
//   - no external dependency: one stdlib-HTTP POST to an
//     OpenAI-compatible /chat/completions endpoint (a local LiteLLM
//     endpoint or local GPU server — no cloud keys required)
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client is one OpenAI-compatible endpoint.
type Client struct {
	baseURL string // e.g. http://litellm:4000 (no trailing slash)
	model   string
	http    *http.Client
}

// New builds a client for an OpenAI-compatible chat-completions endpoint
// (baseURL + "/chat/completions"). model is the model id the server
// expects (e.g. a LiteLLM route name). A non-positive timeout defaults to
// 30 s: a triage rationale must never hold a rule up.
func New(baseURL, model string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		model:   model,
		http:    &http.Client{Timeout: timeout},
	}
}

// Enabled reports whether a client was configured (LLM_BASE_URL set).
func (c *Client) Enabled() bool { return c != nil && c.baseURL != "" }

// chatMessage is the OpenAI message shape (subset).
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Chat sends one system+user exchange and returns the assistant's content.
// The response is the whole surface: any non-2xx, malformed body, or empty
// choice is an error — the caller degrades to its deterministic output.
func (c *Client) Chat(ctx context.Context, system, user string) (string, error) {
	if !c.Enabled() {
		return "", fmt.Errorf("llm: no endpoint configured")
	}
	body, err := json.Marshal(struct {
		Model    string        `json:"model"`
		Messages []chatMessage `json:"messages"`
	}{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
	})
	if err != nil {
		return "", fmt.Errorf("llm: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("llm: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("llm: request: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("llm: read response: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("llm: status %d: %s", res.StatusCode, truncate(raw, 200))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("llm: decode response: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", fmt.Errorf("llm: no choices in response: %s", truncate(raw, 200))
	}
	content := strings.TrimSpace(out.Choices[0].Message.Content)
	if content == "" {
		return "", fmt.Errorf("llm: empty assistant content")
	}
	return content, nil
}

func truncate(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// IsURL reports whether baseURL parses as an http(s) URL — the CLI
// validates the env var before constructing a client.
func IsURL(baseURL string) bool {
	u, err := url.Parse(baseURL)
	return err == nil && u.Scheme != "" && u.Host != ""
}
