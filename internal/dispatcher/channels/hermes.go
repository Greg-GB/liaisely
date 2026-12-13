// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// hermes.go — the Hermes wake channel (contract from the official
// programmatic-integration docs; the live round-trip transcript is the
// owner's live gate).
//
// Hermes's API server is the language-agnostic front-end of the AIAgent
// core: OpenAI-compatible runs over HTTP (+SSE). The dispatcher's push
// is one run:
//
//	POST /v1/runs   (work-loop prompt text; X-Hermes-Session-Id /
//	                X-Hermes-Session-Key headers)  →  202 {run_id}
//
// The run IS the agent's work loop picking up the notice. The adapter
// records the run in the delivery detail (the traceable handle) plus one
// bounded status check (GET /v1/runs/{id}): a run that already finished
// reports its verdict, one still running maps to "queued" (accepted; it
// proceeds in the harness). The adapter never blocks on completion — the
// run can take minutes, and the wake's job is done when it is accepted.
package channels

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

// HermesConfig configures the Hermes channel.
type HermesConfig struct {
	// URL of the Hermes API server (e.g. http://host:port).
	URL string
	// SessionID / SessionKey are the session pair the API server
	// expects (X-Hermes-Session-Id / X-Hermes-Session-Key).
	SessionID  string
	SessionKey string
	// Token: optional bearer (the API server's auth, when set).
	Token string
	// Timeout bounds each HTTP call (default 10s).
	Timeout time.Duration
}

// Hermes pushes wakes as runs on the Hermes API server.
// Safe for the dispatcher's usage pattern (one Deliver at a time per
// instance); Probe may run concurrently.
type Hermes struct {
	cfg   HermesConfig
	httpc *http.Client
}

var _ Channel = (*Hermes)(nil)
var _ Prober = (*Hermes)(nil)

// NewHermes builds the channel.
func NewHermes(cfg HermesConfig) (*Hermes, error) {
	if cfg.URL == "" {
		return nil, fmt.Errorf("hermes channel: URL required")
	}
	if _, err := url.Parse(cfg.URL); err != nil {
		return nil, fmt.Errorf("hermes channel: bad URL: %w", err)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	return &Hermes{cfg: cfg, httpc: &http.Client{Timeout: cfg.Timeout}}, nil
}

// Name implements Channel.
func (h *Hermes) Name() string { return "hermes" }

// Probe implements Prober: GET /health (the plan's liveness probe for
// this channel).
func (h *Hermes) Probe(ctx context.Context) (bool, string) {
	status, _, err := h.do(ctx, http.MethodGet, "/health", nil, nil)
	if err != nil {
		return false, err.Error()
	}
	if status != http.StatusOK {
		return false, fmt.Sprintf("health answered %d", status)
	}
	return true, "service up"
}

// Deliver implements Channel: start a run with the wake text, then one
// bounded status check to record the run's verdict.
func (h *Hermes) Deliver(ctx context.Context, agent string, n Notification) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, h.cfg.Timeout)
	defer cancel()

	payload := map[string]any{
		"input": []map[string]any{
			{"role": "user", "content": h.textFor(agent, n)},
		},
	}
	status, body, err := h.do(ctx, http.MethodPost, "/v1/runs", payload, nil)
	if err != nil {
		return Result{}, err
	}
	if status != http.StatusAccepted {
		return Result{
			Status: StatusChannelDown,
			Detail: fmt.Sprintf("run refused: status %d %s", status, truncate(body, 120)),
		}, nil
	}
	var started struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(body, &started); err != nil || started.RunID == "" {
		return Result{
			Status: StatusChannelDown,
			Detail: fmt.Sprintf("run accepted (status %d) but no run_id in response", status),
		}, nil
	}
	// One bounded status check: record the run's verdict when it is
	// already final, otherwise the wake stands as "queued". The check
	// itself is best effort — a transient failure still leaves the run
	// accepted and recorded by id.
	statusStr, sErr := h.runStatus(ctx, started.RunID)
	if sErr != nil {
		return Result{
			Status: StatusQueued,
			Detail: fmt.Sprintf("run %s accepted (status check failed: %v)", started.RunID, sErr),
		}, nil
	}
	switch statusStr {
	case "complete":
		return Result{Status: StatusDelivered, Detail: "run " + started.RunID + " complete"}, nil
	case "error", "failed":
		return Result{Status: StatusChannelDown, Detail: "run " + started.RunID + " " + statusStr}, nil
	default:
		return Result{Status: StatusQueued, Detail: "run " + started.RunID + " " + statusStr}, nil
	}
}

// runStatus performs one GET /v1/runs/{id} and returns the run's status
// string (lower-cased). The API server's status field is per-server
// configurable; the documented set is running/complete/error — the
// parser looks for "status", then "state", and lower-cases the value.
func (h *Hermes) runStatus(ctx context.Context, runID string) (string, error) {
	status, body, err := h.do(ctx, http.MethodGet, "/v1/runs/"+runID, nil, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("run status refused: %d", status)
	}
	var run struct {
		RunID  string `json:"run_id"`
		Status string `json:"status"`
		State  string `json:"state"`
	}
	if err := json.Unmarshal(body, &run); err != nil {
		return "", fmt.Errorf("bad run response: %w", err)
	}
	v := run.Status
	if v == "" {
		v = run.State
	}
	return strings.ToLower(v), nil
}

// textFor renders the wake: the work-loop prompt framing + the layer-1
// notice verbatim (the Hermes work loop already knows the board; only
// the identity and the notice need to ride along).
func (h *Hermes) textFor(agent string, n Notification) string {
	return fmt.Sprintf(
		"You are the liaisely board worker for agent %q. Board notice:\n\n%s\n\n"+
			"Act on this notice now (work loop: check the task, then do what the notice asks).",
		agent, n.Body)
}

// do performs one HTTP call against the API server. Non-2xx is NOT an
// error here — the caller maps it to a channel outcome. (respBody is
// kept for symmetry with the OpenCode helper; unused here.)
func (h *Hermes) do(ctx context.Context, method, path string, reqBody, respBody any) (int, []byte, error) {
	var reader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, fmt.Errorf("hermes: encode %s: %w", path, err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.cfg.URL+path, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("hermes: %s: %w", path, err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Hermes-Session-Id", h.cfg.SessionID)
	req.Header.Set("X-Hermes-Session-Key", h.cfg.SessionKey)
	if h.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+h.cfg.Token)
	}
	resp, err := h.httpc.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("hermes: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("hermes: read %s: %w", path, err)
	}
	return resp.StatusCode, body, nil
}
