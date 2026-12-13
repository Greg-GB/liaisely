// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// opencode.go — the OpenCode wake channel (contract verified live
// against a real OpenCode session).
//
// Model: one dedicated session per board, tagged in the session metadata
// ({"liaisely": {"board": KEY}}). The session is discovered by metadata
// (GET /api/session) and created if absent (POST /api/session), so the
// adapter is idempotent across dispatcher restarts: a restart re-finds
// the same session instead of opening a second one. (One OpenCode agent
// per board by design — the session is the agent's workspace.)
//
// Push = POST /api/session/{id}/prompt. The response is the inbox user
// item (the echo of what was queued or steered — NOT the agent's reply,
// finding O6), and its delivery field is the wake's outcome (finding O2):
//
//	"steer" — the session was idle and consumed the prompt immediately
//	          (a turn started) → delivered
//	"queue" — the session is busy; the prompt waits in the inbox until
//	          it goes idle → queued
//
// Both are "attention delivered" (plan M6 §2.5): the durable layer-1
// comment already carries the notice, so a queued wake loses nothing.
//
// Session provisioning: a woken session starts cold, with no board
// context. The adapter therefore (a) pins the session's location at
// creation — finding O3: POST /api/session otherwise resolves it to the
// CALLER's cwd (the dispatcher's), not the project — and (b) sets the
// session's environment (PUT /api/session/{id}/environment) with the
// board credentials, so the agent can act on the wake with the liaisely
// CLI on its very first turn, without any credential in the prompt text.
//
// The prompt text is a short deterministic framing around the layer-1
// notice, which is embedded verbatim: the agent that reads the wake sees
// the same sentence as the one posted on the board.
package channels

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// OpenCodeConfig configures the OpenCode channel.
type OpenCodeConfig struct {
	// URL of the OpenCode service (e.g. http://127.0.0.1:4096).
	URL string
	// Token: bearer auth (for deployments that use it).
	Token string
	// BasicUser / BasicPass: Basic auth (the `serve --service`
	// deployment: user "opencode" + the service.json password — the
	// `opencode api` CLI sends it automatically, which is why the D0
	// transcript looked unauthenticated).
	BasicUser string
	BasicPass string
	// ProjectDir is pinned as the wake session's location (finding O3).
	// Empty = the dispatcher process's cwd (normally the project).
	ProjectDir string
	// AgentID selects the OpenCode agent the session runs as
	// ("" = the service default).
	AgentID string
	// Env is set on the session when the adapter creates it (board
	// credentials for the woken agent). Not re-applied to an existing
	// session (it was provisioned when it was created).
	Env map[string]string
	// Timeout bounds each HTTP call (default 10s).
	Timeout time.Duration
}

// OpenCode pushes wakes to a dedicated OpenCode session per board.
// Safe for the dispatcher's usage pattern (one Deliver at a time per
// instance); Probe may run concurrently.
type OpenCode struct {
	cfg   OpenCodeConfig
	httpc *http.Client

	mu       sync.Mutex
	sessions map[string]string // board key → session id (discovered/created)
}

var _ Channel = (*OpenCode)(nil)
var _ Prober = (*OpenCode)(nil)

// NewOpenCode builds the channel.
func NewOpenCode(cfg OpenCodeConfig) (*OpenCode, error) {
	if cfg.URL == "" {
		return nil, fmt.Errorf("opencode channel: URL required")
	}
	if _, err := url.Parse(cfg.URL); err != nil {
		return nil, fmt.Errorf("opencode channel: bad URL: %w", err)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	return &OpenCode{
		cfg:      cfg,
		httpc:    &http.Client{Timeout: cfg.Timeout},
		sessions: map[string]string{},
	}, nil
}

// Name implements Channel.
func (o *OpenCode) Name() string { return "opencode" }

// Probe implements Prober: GET /api/session/active (the plan's
// liveness probe for this channel).
func (o *OpenCode) Probe(ctx context.Context) (bool, string) {
	status, _, err := o.do(ctx, http.MethodGet, "/api/session/active", nil, nil)
	if err != nil {
		return false, err.Error()
	}
	if status != http.StatusOK {
		return false, fmt.Sprintf("service answered %d", status)
	}
	return true, "service up"
}

// Deliver implements Channel: find (or create) the board's session, then
// push the wake as a prompt.
func (o *OpenCode) Deliver(ctx context.Context, agent string, n Notification) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, o.cfg.Timeout)
	defer cancel()

	id, err := o.sessionFor(ctx, n.Board)
	if err != nil {
		return Result{}, err
	}
	res, status, body, err := o.prompt(ctx, id, agent, n)
	if err != nil {
		return Result{}, err
	}
	// The session vanished (deleted out from under us): re-resolve once
	// (discover or recreate) and retry the prompt.
	if status == http.StatusNotFound {
		o.mu.Lock()
		delete(o.sessions, n.Board)
		o.mu.Unlock()
		id, err = o.sessionFor(ctx, n.Board)
		if err != nil {
			return Result{}, err
		}
		res, status, body, err = o.prompt(ctx, id, agent, n)
		if err != nil {
			return Result{}, err
		}
	}
	if status != http.StatusOK {
		return Result{
			Status: StatusChannelDown,
			Detail: fmt.Sprintf("prompt refused: status %d %s", status, truncate(body, 120)),
		}, nil
	}
	return res, nil
}

// prompt sends one wake prompt to session id and maps the response.
// Returns the mapped Result plus the HTTP status (for the caller's
// 404-retry logic) and the raw body (for error details).
func (o *OpenCode) prompt(ctx context.Context, sessionID, agent string, n Notification) (Result, int, []byte, error) {
	payload := map[string]any{
		"text":     o.textFor(agent, n),
		"metadata": map[string]any{"liaisely": map[string]any{"rule": n.Rule, "task": n.Task}},
	}
	status, body, err := o.do(ctx, http.MethodPost,
		"/api/session/"+sessionID+"/prompt", payload, nil)
	if err != nil {
		return Result{}, 0, nil, err
	}
	if status != http.StatusOK {
		// Non-2xx (including the 404 the caller retries after
		// re-resolving the session): no body to parse.
		return Result{}, status, body, nil
	}
	var resp struct {
		Data struct {
			ID        string `json:"id"`
			SessionID string `json:"sessionID"`
			Delivery  string `json:"delivery"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return Result{}, status, body, fmt.Errorf("opencode: bad prompt response: %w", err)
	}
	// Finding O2: "steer" = consumed immediately (idle session started a
	// turn); "queue" = accepted, waiting for the session to go idle.
	statusOut := StatusQueued
	if resp.Data.Delivery == "steer" {
		statusOut = StatusDelivered
	}
	return Result{
		Status: statusOut,
		Detail: fmt.Sprintf("session %s delivery=%s msg=%s", resp.Data.SessionID, resp.Data.Delivery, resp.Data.ID),
	}, status, body, nil
}

// textFor renders the wake prompt: deterministic framing + the layer-1
// notice verbatim.
func (o *OpenCode) textFor(agent string, n Notification) string {
	return fmt.Sprintf(
		"You are the liaisely board worker for agent %q. Board credentials "+
			"(LIAISELY_URL, LIAISELY_TOKEN, LIAISELY_AGENT) are in your environment, "+
			"and the liaisely CLI is on your PATH. Board notice:\n\n%s\n\n"+
			"Act on this notice now with the liaisely CLI — do not ask for confirmation.",
		agent, n.Body)
}

// sessionFor returns the board's session id: from the cache, by metadata
// discovery, or by creation (+ provisioning).
func (o *OpenCode) sessionFor(ctx context.Context, board string) (string, error) {
	o.mu.Lock()
	if id, ok := o.sessions[board]; ok {
		o.mu.Unlock()
		return id, nil
	}
	o.mu.Unlock()

	if id, err := o.discover(ctx, board); err == nil {
		o.setSession(board, id)
		return id, nil
	}

	id, err := o.create(ctx, board)
	if err != nil {
		return "", err
	}
	o.setSession(board, id)
	return id, nil
}

func (o *OpenCode) setSession(board, id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sessions[board] = id
}

// discover finds the board's session by its metadata tag.
func (o *OpenCode) discover(ctx context.Context, board string) (string, error) {
	status, body, err := o.do(ctx, http.MethodGet, "/api/session", nil, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("opencode: session list refused: status %d", status)
	}
	var resp struct {
		Data []struct {
			ID       string         `json:"id"`
			Metadata map[string]any `json:"metadata"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("opencode: bad session list: %w", err)
	}
	for _, s := range resp.Data {
		lias, ok := s.Metadata["liaisely"].(map[string]any)
		if !ok {
			continue
		}
		if b, _ := lias["board"].(string); b == board {
			return s.ID, nil
		}
	}
	return "", fmt.Errorf("no tagged session for board %s", board)
}

// create opens the board's dedicated session (title + metadata tag,
// location pinned — finding O3) and provisions its environment.
func (o *OpenCode) create(ctx context.Context, board string) (string, error) {
	payload := map[string]any{
		"title":    "liaisely:" + board,
		"metadata": map[string]any{"liaisely": map[string]any{"board": board}},
	}
	if o.cfg.ProjectDir != "" {
		payload["location"] = map[string]any{"directory": o.cfg.ProjectDir}
	}
	if o.cfg.AgentID != "" {
		payload["agent"] = o.cfg.AgentID
	}
	status, body, err := o.do(ctx, http.MethodPost, "/api/session", payload, nil)
	if err != nil {
		return "", err
	}
	var resp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("opencode: bad session create response: status %d %s", status, truncate(body, 120))
	}
	if status != http.StatusOK || resp.Data.ID == "" {
		return "", fmt.Errorf("opencode: session create refused: status %d %s", status, truncate(body, 120))
	}
	// Provision the session's environment (board credentials). A failure
	// here means the woken agent could not act on the wake, so the whole
	// wake fails as channel_down: layer 1 (the comment) already carries
	// the notice, and a prompt the agent cannot act on is noise.
	if len(o.cfg.Env) > 0 {
		if st, _, err := o.do(ctx, http.MethodPut,
			"/api/session/"+resp.Data.ID+"/environment",
			map[string]any{"variables": o.cfg.Env}, nil); err != nil {
			return "", fmt.Errorf("opencode: session env provisioning failed: %w", err)
		} else if st != http.StatusNoContent && st != http.StatusOK {
			return "", fmt.Errorf("opencode: session env provisioning refused: status %d", st)
		}
	}
	return resp.Data.ID, nil
}

// do performs one HTTP call against the service and returns (status,
// body, transport-error). Non-2xx is NOT an error here — the caller maps
// it to a channel outcome.
func (o *OpenCode) do(ctx context.Context, method, path string, reqBody, respBody any) (int, []byte, error) {
	var reader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, fmt.Errorf("opencode: encode %s: %w", path, err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, o.cfg.URL+path, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("opencode: %s: %w", path, err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	switch {
	case o.cfg.BasicUser != "":
		req.Header.Set("Authorization",
			"Basic "+base64.StdEncoding.EncodeToString([]byte(o.cfg.BasicUser+":"+o.cfg.BasicPass)))
	case o.cfg.Token != "":
		req.Header.Set("Authorization", "Bearer "+o.cfg.Token)
	}
	resp, err := o.httpc.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("opencode: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("opencode: read %s: %w", path, err)
	}
	return resp.StatusCode, body, nil
}

// truncate caps a detail string (delivery rows should stay greppable).
func truncate(s []byte, n int) string {
	if len(s) <= n {
		return string(s)
	}
	return string(s[:n]) + "…"
}
