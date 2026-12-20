// SPDX-License-Identifier: AGPL-3.0-only

// client.go — the remote implementation of service.Service: the REST face
// over HTTP (remote CLI mode, LIAISELY_URL). One client per (url, token,
// agent) triple; no shared mutable state, so it is safe for the CLI's
// single-call-per-process usage and for tests.
//
// Fidelity notes (REST is the frozen §18.3 surface; local mode is the full
// engine):
//   - The REST face still exposes the bare task (§18.3), but GetTask
//     returns the FULL context pack — the service contract is the pack, and
//     the remote implementation assembles it from the REST read surfaces
//     (task + comments page + task-filtered event snapshot + pr-facts
//     page), all fields non-nil, in the same field order as local mode
//     (M10, LIA-64: a remote pack must be indistinguishable from a local
//     one, so a null comments field can never be misread as "no comments").
//     The MCP resource liaisely://tasks/{key} and the remote task_get tool
//     ride this implementation, so remote mode keeps the pack promise.
//   - WaitEvents / WaitEventsAll map onto /api/v1/events with the board
//     query param (superset) or the global scope.
//
// Errors: every non-2xx response is decoded as the canonical error envelope
// (§18.2) and returned as *model.Error, so the CLI's exit-code mapping and
// error printing work identically in local and remote mode.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/service"
)

// waitDeadlineMargin bounds the HTTP deadline past the long-poll wait: a
// hung socket must not wedge the CLI's idle loop.
const waitDeadlineMargin = 10 * time.Second

// Remote drives the board over REST.
type Remote struct {
	base  string
	token string
	agent string
	// host and pid are this process's own liveness registration
	// (LIA-464): sent with every request so the board can probe the
	// process on its own host (a dead process lapses its claim on the
	// next tick instead of the TTL). Unresolvable host = no header
	// (unregistered: the touch-based law stands).
	host string
	pid  int
	http *http.Client
}

// Compile-time proof the client covers the full contract.
var _ service.Service = (*Remote)(nil)

// NewRemote builds a REST client. base is the server root (LIAISELY_URL,
// trailing slash optional), token the bearer token ("" for a token-less
// loopback server), agent the X-Agent identity.
//
// The client is UNREGISTERED for process liveness (LIA-464): one-shot
// CLI commands are short-lived (one process per invocation), so their
// own PID would read dead the moment the request returns and the board
// would reap their claims on the next tick. The long-lived host form —
// NewRemoteLiveness, used by the mcp host — is the registrant.
func NewRemote(base, token, agent string) *Remote {
	return &Remote{
		base:  strings.TrimRight(base, "/"),
		token: token,
		agent: agent,
		http:  &http.Client{},
	}
}

// NewRemoteLiveness builds the long-lived-host client (LIA-464): it
// registers this process's host:pid with the liveness traffic (the
// X-Liaisely-Host / X-Liaisely-PID headers). Only a process that
// outlives its individual requests may use it — the mcp host, which
// lives for the agent's session. Unresolvable host = unregistered
// (fail-closed: the touch-based law stands).
func NewRemoteLiveness(base, token, agent string) *Remote {
	host, _ := os.Hostname() // fail-closed: unregistered on error
	return &Remote{
		base:  strings.TrimRight(base, "/"),
		token: token,
		agent: agent,
		host:  host,
		pid:   os.Getpid(),
		http:  &http.Client{},
	}
}

// ---- transport ----------------------------------------------------------------

// do performs one REST call: marshal body (when non-nil), decode into out
// (when non-nil), map non-2xx to the canonical error envelope.
// actorKey carries the per-call actor (the X-Agent header value) in the
// context: per-request identity never mutates the shared client state —
// the event-wait face runs verbs concurrently on one client (LIA-681).
type actorKey struct{}

func ctxActor(ctx context.Context, actor string) context.Context {
	if actor == "" {
		return ctx
	}
	return context.WithValue(ctx, actorKey{}, actor)
}

func (c *Remote) do(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return model.Internalf("encode request: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return model.Internalf("build request: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	agent := c.agent
	if a, _ := ctx.Value(actorKey{}).(string); a != "" {
		agent = a
	}
	if agent != "" {
		req.Header.Set("X-Agent", agent)
	}
	// LIA-464: the liveness registration (the board probes the PID only
	// on its own host; the fail-closed law leaves unregistered clients
	// byte-for-byte today's).
	if c.host != "" {
		req.Header.Set("X-Liaisely-Host", c.host)
	}
	if c.pid > 0 {
		req.Header.Set("X-Liaisely-PID", strconv.Itoa(c.pid))
	}
	res, err := c.http.Do(req)
	if err != nil {
		// Transport-level failure (connection refused, deadline): the
		// request never left the client — safe to retry. The failure side
		// is the truth the retry decision needs (LIA-705): this message
		// must stay distinct from the two below, where the request left
		// and the operation may have applied.
		return model.Internalf("the request never reached the server (safe to retry): %v", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		// The request left and the response stream broke: the server may
		// have applied the operation. A bare error invites a blind second
		// write (the LIA-686/687 duplicate was exactly this, LIA-705).
		return model.Internalf("the request reached the server (HTTP %d) but the response stream broke — the operation MAY have been applied; check the board before retrying: %v", res.StatusCode, err)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var env model.ErrorEnvelope
		if err := json.Unmarshal(data, &env); err == nil && env.Error.Code != "" {
			e := model.New(env.Error.Code, env.Error.Message)
			e.Key = env.Error.Key
			e.Retryable = env.Error.Retryable
			return e
		}
		return model.Internalf("server returned HTTP %d: %s",
			res.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			// A response the client cannot parse: the server received the
			// request, and for a write it MAY have been applied. Verify on
			// the board before any retry (LIA-705) — this is the path a
			// truncated body takes (a clean EOF ends the read, not the
			// decode), so it carries the same law as the stream-break above.
			return model.Internalf("the server answered (HTTP %d) but the response could not be parsed — the operation MAY have been applied; check the board before retrying: %v", res.StatusCode, err)
		}
	}
	return nil
}

// waitDeadline wraps ctx so a long-poll cannot outlive its own HTTP
// deadline (the server adds its own margin; this is the client's).
func (c *Remote) waitCtx(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	d := timeout + waitDeadlineMargin
	if timeout < 0 {
		d = waitDeadlineMargin
	}
	return context.WithTimeout(ctx, d)
}

// waitSeconds renders a duration as the integer-second wire value,
// rounding up so a sub-second wait never collapses to the "snapshot"
// meaning of 0.
func waitSeconds(timeout time.Duration) string {
	if timeout <= 0 {
		return "0"
	}
	return strconv.FormatInt(int64(math.Ceil(timeout.Seconds())), 10)
}

// ---- identity / observation ------------------------------------------------------

// Health — GET /healthz. The probe is public (no token required); its
// version field carries the server's build identity — the one-command
// answer to "which binary is the board running?" (LIA-15).
func (c *Remote) Health(ctx context.Context) (model.Health, error) {
	var h model.Health
	if err := c.do(ctx, "GET", "/healthz", nil, &h); err != nil {
		return h, err
	}
	return h, nil
}

// Manifest — GET /api/v1/manifest. The manifest is public (no token
// required — the client sends its token when it has one; the route
// ignores it). No board data in the response: the server's build
// identity + the registered tool names, the diff source for the doctor
// verb (M13, LIA-346).
func (c *Remote) Manifest(ctx context.Context) (model.Manifest, error) {
	var m model.Manifest
	if err := c.do(ctx, "GET", "/api/v1/manifest", nil, &m); err != nil {
		return m, err
	}
	return m, nil
}

// ServerBuild — the server's build stamp from its public /healthz (""
// when the server reports none): the other half of the client-drift
// check (M11, LIA-122).
func (c *Remote) ServerBuild(ctx context.Context) (string, error) {
	h, err := c.Health(ctx)
	if err != nil {
		return "", err
	}
	return h.Version, nil
}

// DriftCheck probes the server's public /healthz and returns the
// server's build stamp when it is known and differs from the client's
// own stamp, "" when the stamps match or the probe is inconclusive (the
// server is unreachable — the command's own call will surface that — or
// reports no stamp: a server that predates build identity).
//
// It never returns an error: drift warns, does not fail (M11, LIA-122).
// A working client keeps working against a newer (or older) server; the
// warning is the one-read glance. The law exists because the alternative
// is the incident: the M9 pre-#52 binary that 400'd on `task block`
// after the deploy, and the M8-era client that ran an M11 server for two
// milestones (15 of 17 MCP tools) without notice.
func DriftCheck(ctx context.Context, c *Remote, client string) string {
	server, err := c.ServerBuild(ctx)
	if err != nil || server == "" || server == client {
		return ""
	}
	return server
}

// DriftMessage renders the drift warning: both stamps and the fix
// (rebuild the client from the deployed base). Deterministic — pinned
// by the tests, cited by the skill.
func DriftMessage(client, server string) string {
	return "client drift: local build " + client + " does not match the server's build " + server +
		" — rebuild the local client from the deployed base (the deployed server is the law). " +
		"The call proceeds: drift warns, does not fail."
}

// Who — GET /api/v1/who. The response also carries the server's build
// identity (WhoPage.Server); the roster is the payload here.
func (c *Remote) Who(ctx context.Context) ([]model.Agent, error) {
	var out model.WhoPage
	if err := c.do(ctx, http.MethodGet, "/api/v1/who", nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// WhoBoard — GET /api/v1/who?board= (M11, LIA-129): one board's roster,
// liveness derived from the per-board touch.
func (c *Remote) WhoBoard(ctx context.Context, board string) ([]model.Agent, error) {
	var out model.WhoPage
	if err := c.do(ctx, http.MethodGet, "/api/v1/who?board="+url.QueryEscape(board), nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// WhoPage — GET /api/v1/who[?board=]: the roster AND the server's build
// identity (WhoPage.Server). Unlike Who/WhoBoard — which drop the Server
// field because the roster is their payload — this keeps it: on a bridge
// the who face must report the SERVER's identity, not the bridge's own
// (LIA-1065). The server's /who answers Server with its build stamp
// (rest.go: s.cfg.Version); a bridge that discarded it would report its
// own version and mislead every LIA-181 comparison.
func (c *Remote) WhoPage(ctx context.Context, board string) (model.WhoPage, error) {
	path := "/api/v1/who"
	if board != "" {
		path += "?board=" + url.QueryEscape(board)
	}
	var out model.WhoPage
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return model.WhoPage{}, err
	}
	return out, nil
}

// Roster — GET /api/v1/boards/{key}/roster (M13, LIA-324): the board's
// read-only token roster (per-board liveness + the token inventory's
// metadata; no token value or hash).
func (c *Remote) Roster(ctx context.Context, board string) ([]model.RosterItem, error) {
	var out model.RosterPage
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.QueryEscape(board)+"/roster", nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// BoardHealth — the board health probe (LIA-465, docs/engine-features.md):
// one read with a verdict (healthy | degraded) and the five per-check
// details.
func (c *Remote) BoardHealth(ctx context.Context, board string) (*model.HealthReport, error) {
	var out model.HealthReport
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.QueryEscape(board)+"/health", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Stats — GET /api/v1/stats.
func (c *Remote) Stats(ctx context.Context) (*model.Stats, error) {
	var out model.Stats
	if err := c.do(ctx, http.MethodGet, "/api/v1/stats", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// StatsBoard — GET /api/v1/stats?board= (the board-scoped stats read):
// every field scoped to that board.
func (c *Remote) StatsBoard(ctx context.Context, board string) (*model.Stats, error) {
	var out model.Stats
	if err := c.do(ctx, http.MethodGet, "/api/v1/stats?board="+url.QueryEscape(board), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// StatsAll — GET /api/v1/stats?all=1 (M13, LIA-347): the merged
// cross-board view (per-board attention arrays + the combined
// waiting_on, over the boards the caller can reach).
func (c *Remote) StatsAll(ctx context.Context, caller string) (*model.Stats, error) {
	var out model.Stats
	if err := c.do(ctx, http.MethodGet, "/api/v1/stats?all=1", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Export — GET /api/v1/export?board=.
func (c *Remote) Export(ctx context.Context, board string) (*model.Export, error) {
	path := "/api/v1/export"
	if board != "" {
		path += "?board=" + url.QueryEscape(board)
	}
	var out model.Export
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WaitEvents — GET /api/v1/events?board=&since=&timeout= (per-board scope).
func (c *Remote) WaitEvents(ctx context.Context, board string, since int64, timeout time.Duration) (*model.EventsPage, error) {
	wctx, cancel := c.waitCtx(ctx, timeout)
	defer cancel()
	q := url.Values{}
	q.Set("since", strconv.FormatInt(since, 10))
	q.Set("timeout", waitSeconds(timeout))
	q.Set("board", board)
	var out model.EventsPage
	if err := c.do(wctx, http.MethodGet, "/api/v1/events?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WaitEventsAll — GET /api/v1/events (global scope, no board param).
func (c *Remote) WaitEventsAll(ctx context.Context, since int64, timeout time.Duration) (*model.EventsPage, error) {
	wctx, cancel := c.waitCtx(ctx, timeout)
	defer cancel()
	q := url.Values{}
	q.Set("since", strconv.FormatInt(since, 10))
	q.Set("timeout", waitSeconds(timeout))
	var out model.EventsPage
	if err := c.do(wctx, http.MethodGet, "/api/v1/events?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WaitEventsFiltered — GET /api/v1/events with the kind/actor/task filter
// parameters (the M12, LIA-245 wait path): a filter without a tail or
// limit is a WAIT on the wire, so the timeout rides the request like the
// unfiltered wait. Board "" = the global log; the filter parameters ride
// only when set, so an empty filter is byte-for-byte the unfiltered
// wait's wire format.
func (c *Remote) WaitEventsFiltered(ctx context.Context, board string, since int64, timeout time.Duration, f model.EventFilter) (*model.EventsPage, error) {
	wctx, cancel := c.waitCtx(ctx, timeout)
	defer cancel()
	q := url.Values{}
	q.Set("since", strconv.FormatInt(since, 10))
	q.Set("timeout", waitSeconds(timeout))
	q.Set("board", board)
	if f.Kind != "" {
		q.Set("kind", f.Kind)
	}
	if f.Actor != "" {
		q.Set("actor", f.Actor)
	}
	if f.Task != "" {
		q.Set("task", f.Task)
	}
	var out model.EventsPage
	if err := c.do(wctx, http.MethodGet, "/api/v1/events?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// EventsSnapshot — GET /api/v1/events with the filter parameters (tail,
// kind, actor, limit). A filtered read is a snapshot: timeout=0, no wait.
func (c *Remote) EventsSnapshot(ctx context.Context, f model.EventFilter) (*model.EventsPage, error) {
	q := url.Values{}
	q.Set("since", strconv.FormatInt(f.Since, 10))
	q.Set("timeout", "0")
	if f.Tail > 0 {
		q.Set("tail", strconv.Itoa(f.Tail))
	}
	if f.Kind != "" {
		q.Set("kind", f.Kind)
	}
	if f.Actor != "" {
		q.Set("actor", f.Actor)
	}
	if f.Task != "" {
		q.Set("task", f.Task)
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	if f.Board != "" {
		q.Set("board", f.Board)
	}
	var out model.EventsPage
	if err := c.do(ctx, http.MethodGet, "/api/v1/events?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RegisterChannel / UnregisterChannel are NO-OPS on the remote face:
// the held-channel registry lives on the server (docs/engagement-
// design.md §1/§4, LIA-755), and this client's long-poll calls register
// and clear the channel there — the REST events route is the set/clear
// seam, and the channel's life is the HTTP connection's life. The
// contract method exists so the client covers the full interface.
func (c *Remote) RegisterChannel(board, agent string) {}

func (c *Remote) UnregisterChannel(board, agent string) {}

// ---- boards ------------------------------------------------------------------------

// CreateBoard — POST /api/v1/boards.
func (c *Remote) CreateBoard(ctx context.Context, spec model.BoardSpec, actor string) (*model.Board, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		Name     string          `json:"name"`
		Key      string          `json:"key,omitempty"`
		Workflow *model.Workflow `json:"workflow,omitempty"`
	}{Name: spec.Name, Key: spec.Key}
	if len(spec.Workflow.Statuses) > 0 {
		wf := spec.Workflow
		body.Workflow = &wf
	}
	var out model.Board
	if err := c.do(ctx, http.MethodPost, "/api/v1/boards", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListBoards — GET /api/v1/boards.
func (c *Remote) ListBoards(ctx context.Context) ([]model.Board, error) {
	var out model.Page[model.Board]
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards", nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// GetBoard — GET /api/v1/boards/{key}.
func (c *Remote) GetBoard(ctx context.Context, key string) (*model.Board, error) {
	var out model.Board
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(key), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetWorkflow — PUT /api/v1/boards/{key}/workflow. caller rides along
// for interface conformance (M12, LIA-142, docs/engine-law.md
// §4): the server resolves the caller class from the token itself — the
// wire body is unchanged.
func (c *Remote) SetWorkflow(ctx context.Context, key string, wf model.Workflow, actor string, caller model.CallerClass) (*model.Board, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		Workflow model.Workflow `json:"workflow"`
	}{Workflow: wf}
	var out model.Board
	if err := c.do(ctx, http.MethodPut, "/api/v1/boards/"+url.PathEscape(key)+"/workflow", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetAutoMergeBounds — PUT /api/v1/boards/{key}/automerge (M13,
// LIA-577). caller rides along for interface conformance: the server
// resolves the caller class from the token itself (the bounds are a
// gate decision — operator-class only).
func (c *Remote) SetAutoMergeBounds(ctx context.Context, board string, maxFiles, maxLines int, actor string, caller model.CallerClass) (*model.Board, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		MaxFiles int `json:"max_files"`
		MaxLines int `json:"max_lines"`
	}{MaxFiles: maxFiles, MaxLines: maxLines}
	var out model.Board
	if err := c.do(ctx, http.MethodPut, "/api/v1/boards/"+url.PathEscape(board)+"/automerge", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetStaleWindow — PUT /api/v1/boards/{key}/stale-window (roster
// hygiene). caller rides along for interface conformance: the server
// resolves the caller class from the token itself (the window is a
// reading law — operator-class only).
func (c *Remote) SetStaleWindow(ctx context.Context, board string, seconds int, actor string, caller model.CallerClass) (*model.Board, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		Seconds int `json:"seconds"`
	}{Seconds: seconds}
	var out model.Board
	if err := c.do(ctx, http.MethodPut, "/api/v1/boards/"+url.PathEscape(board)+"/stale-window", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetGitHubRepo — PUT /api/v1/boards/{key}/github-repo (LIA-1034).
// caller rides along for interface conformance: the server resolves the
// caller class from the token itself (the binding is an observation law
// — operator-class only).
func (c *Remote) SetGitHubRepo(ctx context.Context, board, repo, actor string, caller model.CallerClass) (*model.Board, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		Repo string `json:"repo"`
	}{Repo: repo}
	var out model.Board
	if err := c.do(ctx, http.MethodPut, "/api/v1/boards/"+url.PathEscape(board)+"/github-repo", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- tasks --------------------------------------------------------------------------

// dueIn renders the schedule's typed instant into its wire string
// (LIA-248): nil stays absent (JSON omitempty).
func dueIn(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// remoteCreateBody — the wire body of POST /api/v1/boards/{key}/tasks:
// the Remote client's mirror of the server's createTaskBody
// (internal/api/rest.go). Named (not anonymous) because Children
// recurses (LIA-450): a tree of child bodies created in the SAME
// transaction as the root, keys assigned depth-first.
//
// LIA-221 law: every field the server accepts at create must be carried
// here — a dropped field means a remote create silently loses the
// declaration (paths LIA-127, artifacts LIA-504, steps PR 1, recurrence
// LIA-452, children LIA-450 — the recurring class; the last two are
// LIA-1217).
type remoteCreateBody struct {
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Priority    *int     `json:"priority,omitempty"`
	Reviewer    string   `json:"reviewer,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	// Paths — the declared scope (M11, LIA-127): the REST face
	// accepts it at creation, so the remote client must carry it
	// (a dropped field here meant remote `task add --path` silently
	// created unscoped rows — LIA-221).
	Paths []string `json:"paths,omitempty"`
	// Artifacts — the deliverables declared at creation (LIA-504):
	// the same LIA-221 law — a dropped field here means a remote
	// create with a declared artifact silently drops it (the
	// review-row immunity never reaches the row).
	Artifacts []model.Artifact `json:"artifacts,omitempty"`
	// Steps — the checklist (the steps feature, PR 1): the same
	// LIA-221 law — a dropped field here means a remote create
	// with a declared checklist silently drops it (the row is
	// created without the checklist; the agent's declaration
	// never reaches the row).
	Steps     []model.Step `json:"steps,omitempty"`
	Parent    string       `json:"parent,omitempty"`
	BlockedBy []string     `json:"blocked_by,omitempty"`
	Status    string       `json:"status,omitempty"`
	// Due — the schedule (LIA-248), the wire string of spec.Due.
	Due *string `json:"due,omitempty"`
	// Template — the template name (M13, LIA-457): the server resolves
	// it, so the client carries the name (a dropped field here would
	// mean a remote create with a template silently drops it — the
	// LIA-221 law, same class as the paths field above).
	Template string `json:"template,omitempty"`
	// Risk — the risk level (M13, LIA-575): the LIA-221 law again —
	// a dropped field here would mean a remote create with a
	// declared risk silently drops it (the level never reaches the
	// gate).
	Risk string `json:"risk,omitempty"`
	// Recurrence — the engine-native recurrence declaration (LIA-452):
	// the LIA-221 law — a dropped field here means a remote create
	// with a declared recurrence silently drops it (the row is created
	// without the declaration and the spawner never arms; the
	// validation never sees it either — a silent drop, never a
	// refusal). The object {period, until|count}; nil = no declaration
	// (byte-for-byte today's wire). Validated on write; creation-time
	// only.
	Recurrence *model.Recurrence `json:"recurrence,omitempty"`
	// Children (LIA-450): the atomic multi-row create — a tree of
	// child bodies created in the SAME transaction as the root
	// (all-or-nothing), keys assigned depth-first. The LIA-221 law:
	// a dropped field here means a remote create with a declared tree
	// silently creates the root alone (the children never exist).
	Children []remoteCreateBody `json:"children,omitempty"`
}

// specToCreateBody — the recursive spec-to-body mapper (LIA-1217): the
// children tree recurses (a child's parent is its containing node; the
// server assigns the keys depth-first). dueIn maps spec.Due; Priority
// keeps the != 0 wire law (0 = absent, the face default applies).
func specToCreateBody(spec model.TaskSpec) remoteCreateBody {
	b := remoteCreateBody{
		Title: spec.Title, Description: spec.Description,
		Reviewer: spec.Reviewer, Labels: spec.Labels,
		Paths: spec.Paths, Artifacts: spec.Artifacts,
		Steps:  spec.Steps,
		Parent: spec.Parent, BlockedBy: spec.BlockedBy, Status: spec.Status,
		Due: dueIn(spec.Due), Template: spec.Template, Risk: spec.Risk,
		Recurrence: spec.Recurrence,
	}
	if spec.Priority != 0 {
		p := spec.Priority
		b.Priority = &p
	}
	for _, ch := range spec.Children {
		b.Children = append(b.Children, specToCreateBody(ch))
	}
	return b
}

// CreateTask — POST /api/v1/boards/{key}/tasks.
func (c *Remote) CreateTask(ctx context.Context, board string, spec model.TaskSpec, actor string) (*model.Task, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	var out model.Task
	if err := c.do(ctx, http.MethodPost, "/api/v1/boards/"+url.PathEscape(board)+"/tasks", specToCreateBody(spec), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetTask — the context pack over the REST face (M10, LIA-64): the service
// contract is the pack (task + last 20 comments + last 20 activity events
// + PR facts, the shape Core.GetTask produces in local mode), so the remote
// implementation assembles it from the REST read surfaces — the bare task
// (§18.3), the comments page (limit 20, newest first, the pack's window),
// the task-filtered event snapshot (tail 20 — the wire order is
// chronological, reversed to the pack's newest first), and the pr-facts
// page. Every field
// is non-nil ([] when empty), so a remote pack is indistinguishable from a
// local one — in particular, comments null is never "no comments"
// (the M9 misread that double-posted, LIA-64).
func (c *Remote) GetTask(ctx context.Context, board, key, actor string) (*model.TaskState, error) {
	// The named actor rides the X-Agent header via the per-call context
	// (the server derives the identity from a per-agent token; the
	// watermark stamps server-side, LIA-681).
	ctx = ctxActor(ctx, actor)
	var out model.Task
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key), nil, &out); err != nil {
		return nil, err
	}
	var cpage model.Page[model.Comment]
	if err := c.do(ctx, http.MethodGet,
		"/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/comments?limit=20",
		nil, &cpage); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("board", board)
	q.Set("task", key)
	q.Set("tail", "20")
	var epage model.EventsPage
	if err := c.do(ctx, http.MethodGet, "/api/v1/events?"+q.Encode(), nil, &epage); err != nil {
		return nil, err
	}
	var fpage model.Page[model.PRFact]
	if err := c.do(ctx, http.MethodGet,
		"/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/pr-facts",
		nil, &fpage); err != nil {
		return nil, err
	}
	comments := cpage.Items
	if comments == nil {
		comments = []model.Comment{}
	}
	activity := epage.Items
	if activity == nil {
		activity = []model.Event{}
	} else {
		// The tail window arrives chronological; the pack's activity list
		// is newest first (the store's EventsForTask order).
		for i, j := 0, len(activity)-1; i < j; i, j = i+1, j-1 {
			activity[i], activity[j] = activity[j], activity[i]
		}
	}
	facts := fpage.Items
	if facts == nil {
		facts = []model.PRFact{}
	}
	return &model.TaskState{Task: &out, Comments: comments, Activity: activity, PRFacts: facts}, nil
}

// TaskBriefing — the deterministic briefing read over the REST face
// (LIA-451): one dedicated read — the wire carries the composed pack
// (the server-side composer assembles it; the remote client stays thin).
func (c *Remote) TaskBriefing(ctx context.Context, board, key string) (*model.TaskBriefing, error) {
	var out model.TaskBriefing
	if err := c.do(ctx, http.MethodGet,
		"/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/briefing",
		nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DecisionTrace — the per-row "why" read over the REST face (the
// review-rules rollout, R1; LIA-724): one dedicated read — the wire
// carries the composed trace (the server-side composer assembles it;
// the remote client stays thin).
func (c *Remote) DecisionTrace(ctx context.Context, board, key string) (*model.DecisionTrace, error) {
	var out model.DecisionTrace
	if err := c.do(ctx, http.MethodGet,
		"/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/decision-trace",
		nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ReportPRFact — POST .../tasks/{taskkey}/pr-facts (M10, LIA-60). The
// caller identity (actor) is the reporting agent: a registered agent
// only. The ref must match a kind="pr" artifact on the task.
func (c *Remote) ReportPRFact(ctx context.Context, board, key string, rep model.PRFactReport, actor string) (*model.PRFact, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	var out model.PRFact
	if err := c.do(ctx, http.MethodPost,
		"/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/pr-facts", rep, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListPRFacts — GET .../tasks/{taskkey}/pr-facts → {items:[fact...]}
// (by PR ref; empty when the task has no facts).
func (c *Remote) ListPRFacts(ctx context.Context, board, key string) (*model.Page[model.PRFact], error) {
	var out model.Page[model.PRFact]
	if err := c.do(ctx, http.MethodGet,
		"/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/pr-facts", nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []model.PRFact{}
	}
	return &out, nil
}

// ListBoardPRFacts — GET .../pr-facts (board-wide, M11, LIA-128): every
// fact on the board, by task key then PR ref (the board page's read of the
// review-verdict mark beside the row).
func (c *Remote) ListBoardPRFacts(ctx context.Context, board string) (*model.Page[model.PRFact], error) {
	var out model.Page[model.PRFact]
	if err := c.do(ctx, http.MethodGet,
		"/api/v1/boards/"+url.PathEscape(board)+"/pr-facts", nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []model.PRFact{}
	}
	return &out, nil
}

// Ask — GET /api/v1/boards/{key}/ask?q=<question>: the E5 natural-language
// query (plan M8 D3). The server gates the surface on its own LLM_BASE_URL:
// an unconfigured server answers the NotFound envelope (the surface is
// absent, not broken).
func (c *Remote) Ask(ctx context.Context, board, question string) (*model.AskResult, error) {
	q := url.Values{}
	q.Set("q", question)
	out := &model.AskResult{}
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/ask?"+q.Encode(), nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListTasks — GET /api/v1/boards/{key}/tasks with the §18.3 query params.
func (c *Remote) ListTasks(ctx context.Context, board string, f model.TaskFilter, limit, cursor int) (*model.Page[model.Task], error) {
	q := url.Values{}
	if f.Status != "" {
		q.Set("status", f.Status)
	}
	if f.Assignee != "" {
		q.Set("assignee", f.Assignee)
	}
	if f.Reviewer != "" {
		q.Set("reviewer", f.Reviewer)
	}
	if f.Label != "" {
		q.Set("label", f.Label)
	}
	if f.Parent != "" {
		q.Set("parent", f.Parent)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if cursor > 0 {
		q.Set("cursor", strconv.Itoa(cursor))
	}
	var out model.Page[model.Task]
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/tasks?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListTasksUnion — GET /api/v1/boards/*/tasks (M13, LIA-347): the
// cross-board read. The wildcard is a literal path segment (a legal
// URL character; the server's mux matches it as the board key). The
// caller's reach (which boards land in the union, which are skipped)
// is the server's call — the mode B ownership law on the server side.
func (c *Remote) ListTasksUnion(ctx context.Context, caller string, f model.TaskFilter, limit, cursor int) (*model.TaskUnion, error) {
	q := url.Values{}
	if f.Status != "" {
		q.Set("status", f.Status)
	}
	if f.Assignee != "" {
		q.Set("assignee", f.Assignee)
	}
	if f.Reviewer != "" {
		q.Set("reviewer", f.Reviewer)
	}
	if f.Label != "" {
		q.Set("label", f.Label)
	}
	if f.Parent != "" {
		q.Set("parent", f.Parent)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if cursor > 0 {
		q.Set("cursor", strconv.Itoa(cursor))
	}
	var out model.TaskUnion
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/*/tasks?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Attention — GET /api/v1/boards/{key}/attention (M13, LIA-311): the
// per-actor pending-decision projection. actor is optional (the
// actor-independent reasons stand alone); paged like the list verbs.
func (c *Remote) Attention(ctx context.Context, board, actor string, limit, cursor int) (*model.Page[model.AttentionEntry], error) {
	q := url.Values{}
	if actor != "" {
		q.Set("actor", actor)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if cursor > 0 {
		q.Set("cursor", strconv.Itoa(cursor))
	}
	var out model.Page[model.AttentionEntry]
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/attention?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Summary — the one-call board read (M14, LIA-611): the actor's active
// rows, the pending-decision window, the roster, the board's counts.
func (c *Remote) Summary(ctx context.Context, board, actor string) (*model.Summary, error) {
	q := url.Values{}
	if actor != "" {
		q.Set("actor", actor)
	}
	var out model.Summary
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/summary?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SearchTasks — GET /api/v1/boards/{key}/tasks/search (the documented
// superset, LIA-249). q's whitespace-separated terms each match as a
// phrase, all required; results rank by BM25 (lower is better). Empty
// q = empty page (the server's documented law).
func (c *Remote) SearchTasks(ctx context.Context, board, q string, limit, cursor int) (*model.Page[model.Task], error) {
	uv := url.Values{}
	uv.Set("q", q)
	if limit > 0 {
		uv.Set("limit", strconv.Itoa(limit))
	}
	if cursor > 0 {
		uv.Set("cursor", strconv.Itoa(cursor))
	}
	var out model.Page[model.Task]
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/tasks/search?"+uv.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// MoveTask — PATCH with a status change (the REST spelling of a move; the
// note rides in the documented superset field). The read-back guard
// (M14, LIA-615): the move is an evidence-bearing surface, so the 200 is
// re-read before it is trusted — a success envelope the durable store
// does not back is refused as GHOST_WRITE.
func (c *Remote) MoveTask(ctx context.Context, board, key, to, note string, ifVersion *int, actor string) (*model.Task, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	t, err := c.patch(ctx, board, key, logic.TaskPatch{Status: to, Note: note}, ifVersion, actor)
	if err != nil {
		return nil, err
	}
	if err := c.verifyWriteReadBack(ctx, board, key, t, to); err != nil {
		return nil, err
	}
	return t, nil
}

// SubtreeMove — the subtree bulk move (LIA-251): POST to the batch route.
// The report is 200 even when rows were refused (per-row refusal is data);
// the HTTP error classes are the request's own (400 missing status, 404
// unknown root).
func (c *Remote) SubtreeMove(ctx context.Context, board, key, to, note string, actor string) (*model.SubtreeMoveReport, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		Status string `json:"status"`
		Note   string `json:"note,omitempty"`
	}{Status: to, Note: note}
	var out model.SubtreeMoveReport
	path := "/api/v1/boards/" + url.PathEscape(board) + "/tasks/" + url.PathEscape(key) + "/subtree/move"
	if err := c.do(ctx, http.MethodPost, path, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PatchTask — PATCH (fields and/or status).
func (c *Remote) PatchTask(ctx context.Context, board, key string, p logic.TaskPatch, ifVersion *int, actor string) (*model.Task, error) {
	return c.patch(ctx, board, key, p, ifVersion, actor)
}

func (c *Remote) patch(ctx context.Context, board, key string, p logic.TaskPatch, ifVersion *int, actor string) (*model.Task, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	if ifVersion == nil {
		// The engine's move law makes ifVersion optional (nil = no
		// concurrency check), and the CLI verbs spell it that way — but
		// the REST contract requires a version on the wire. The client
		// therefore reads the task's current version (one GET) instead of
		// refusing: a concurrent change between the read and the write
		// surfaces as the canonical VERSION_CONFLICT, the caller retries.
		// The version lookup is an internal read, not the agent's thread
		// read: anonymous (no watermark stamped, LIA-681).
		st, err := c.GetTask(ctx, board, key, "")
		if err != nil {
			return nil, err
		}
		v := st.Task.Version
		ifVersion = &v
	}
	body := struct {
		Status   string    `json:"status,omitempty"`
		Note     string    `json:"note,omitempty"`
		Priority *int      `json:"priority,omitempty"`
		Reviewer *string   `json:"reviewer,omitempty"`
		Labels   *[]string `json:"labels,omitempty"`
		// Paths — the declared scope (M11, LIA-127), carried exactly as
		// the engine's TaskPatch and the REST patchTaskBody spell it:
		// a pointer, nil = untouched (the REST face omits it otherwise).
		// A dropped field here meant remote `task patch --path` reached
		// the server as an empty patch — LIA-221.
		Paths     *[]string         `json:"paths,omitempty"`
		Artifacts *[]model.Artifact `json:"artifacts,omitempty"`
		// Steps — the checklist (the steps feature, PR 1): the same
		// LIA-221 law as the paths field above — a dropped field here
		// means a remote `task patch` carrying a checklist reaches the
		// server as an empty patch ("empty patch: nothing to change"),
		// and a steps+other-fields patch silently loses the checklist.
		Steps *[]model.Step `json:"steps,omitempty"`
		// Due — the schedule (LIA-248): pointer, nil = untouched.
		Due *string `json:"due,omitempty"`
		// Title / Description — the text amend (M13, LIA-345): pointer,
		// nil = untouched (a dropped field here would silently turn a
		// remote amend into an empty patch — the LIA-221 lesson).
		Title       *string `json:"title,omitempty"`
		Description *string `json:"description,omitempty"`
		// Risk — the risk level (M13, LIA-575): pointer, nil = untouched
		// (the LIA-221 law: a dropped field here would silently turn a
		// remote `task patch --risk` into an empty patch).
		Risk    *string `json:"risk,omitempty"`
		Version *int    `json:"version"`
	}{
		Status: p.Status, Note: p.Note,
		Priority: p.Priority, Reviewer: p.Reviewer, Labels: p.Labels,
		Paths: p.Paths, Artifacts: p.Artifacts,
		Steps: p.Steps, Due: p.Due,
		Title: p.Title, Description: p.Description,
		Risk: p.Risk, Version: ifVersion,
	}
	var out model.Task
	if err := c.do(ctx, http.MethodPatch, "/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key), body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// verifyWriteReadBack re-reads the row after a 200 write and refuses the
// write when the durable store does not back it (M14, LIA-615, the
// ghost-write class). The 2026-11-27 lost done write returned a success
// envelope (status done, a version, exit 0) from an instance that was not
// the live serve; the client code path was clean, so the defect class is a
// 200 the live engine never executed. The guard re-reads the row: it must
// carry the expected post-write status, and a version at or above the
// envelope's (a real write bumps the version; a ghost that answers from a
// stale or divergent store leaves the live row behind).
//
// Known ceiling (recorded, not fixable here): the re-read goes to the SAME
// URL, so a ghost that stays on the port answers the re-read too and
// passes the guard. The guard catches the flapping ghost (the observed
// shape: the ghost window closed at the redeploy), not a persistent one.
// The persistent case is the host-side fix, tracked in LIA-614.
func (c *Remote) verifyWriteReadBack(ctx context.Context, board, key string, written *model.Task, wantStatus string) error {
	var got model.Task
	if err := c.do(ctx, http.MethodGet,
		"/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key), nil, &got); err != nil {
		// The re-read itself cannot reach the store. That is a
		// transport-level failure of the verification, not a confirmed
		// ghost: surface it as-is (the CLI exits non-zero on it).
		return err
	}
	if got.Status != wantStatus {
		return model.New(model.CodeGhostWrite,
			fmt.Sprintf("write not backed by the live store: %s reports status %q, want %q (the 200 may have been served by an instance that is not the live serve)",
				key, got.Status, wantStatus))
	}
	if got.Version < written.Version {
		return model.New(model.CodeGhostWrite,
			fmt.Sprintf("write not backed by the live store: %s reports version %d, want >= %d (the 200 may have been served by an instance that is not the live serve)",
				key, got.Version, written.Version))
	}
	return nil
}

// Unblock — POST .../tasks/{taskkey}/unblock (superset endpoint). The
// optional note rides the unblock transition event (why the row re-armed).
func (c *Remote) Unblock(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		Note    string `json:"note,omitempty"`
		Version *int   `json:"version,omitempty"`
	}{Note: note, Version: ifVersion}
	var out model.Task
	if err := c.do(ctx, http.MethodPost, "/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/unblock", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ResetAttemptCeiling — POST .../tasks/{taskkey}/ceiling-reset (LIA-449).
// The operator's attempt-ceiling reset: the note is required (the reset
// event's reason), and the server applies the class law to the caller's
// token (an agent-class token is refused with FORBIDDEN).
func (c *Remote) ResetAttemptCeiling(ctx context.Context, board, key, reason string, actor string, caller model.CallerClass) (*model.Task, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		Note string `json:"note"`
	}{Note: reason}
	var out model.Task
	if err := c.do(ctx, http.MethodPost, "/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/ceiling-reset", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Release — POST .../tasks/{taskkey}/release (superset endpoint). The
// assignee's voluntary release of a held row back to the ready pool
// (M10, LIA-93); the optional note rides the event.
func (c *Remote) Release(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	return c.action(ctx, board, key, "release", note, ifVersion, actor)
}

// Approve — POST .../tasks/{taskkey}/approve.
func (c *Remote) Approve(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	return c.action(ctx, board, key, "approve", note, ifVersion, actor)
}

// Reject — POST .../tasks/{taskkey}/reject.
func (c *Remote) Reject(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	return c.action(ctx, board, key, "reject", note, ifVersion, actor)
}

func (c *Remote) action(ctx context.Context, board, key, verb, note string, ifVersion *int, actor string) (*model.Task, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		Note    string `json:"note,omitempty"`
		Version *int   `json:"version,omitempty"`
	}{Note: note, Version: ifVersion}
	var out model.Task
	if err := c.do(ctx, http.MethodPost, "/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/"+verb, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- comments ------------------------------------------------------------------------

// AddComment — POST .../tasks/{taskkey}/comments.
func (c *Remote) AddComment(ctx context.Context, board, key, body, at, actor string) (*model.Comment, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	req := struct {
		Body string `json:"body"`
		At   string `json:"at,omitempty"`
	}{Body: body, At: at}
	var out model.Comment
	if err := c.do(ctx, http.MethodPost, "/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/comments", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListComments — GET .../tasks/{taskkey}/comments.
func (c *Remote) ListComments(ctx context.Context, board, key string, limit, cursor int) (*model.Page[model.Comment], error) {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if cursor > 0 {
		q.Set("cursor", strconv.Itoa(cursor))
	}
	var out model.Page[model.Comment]
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/comments?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- the work loop ---------------------------------------------------------------------

// Claim — POST /api/v1/boards/{key}/claim?label=<l>&caps=<a,b>
// (superset endpoint). label is the optional selection filter (M12,
// LIA-246); caps is the optional capability filter (LIA-442). Absent,
// the bare path is sent (byte-for-byte the unfiltered claim).
func (c *Remote) Claim(ctx context.Context, board, actor, label string, caps []string) (*model.ClaimResult, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	path := "/api/v1/boards/" + url.PathEscape(board) + "/claim"
	var q []string
	if label != "" {
		q = append(q, "label="+url.QueryEscape(label))
	}
	if len(caps) > 0 {
		q = append(q, "caps="+url.QueryEscape(strings.Join(caps, ",")))
	}
	if len(q) > 0 {
		path += "?" + strings.Join(q, "&")
	}
	var out model.ClaimResult
	if err := c.do(ctx, http.MethodPost, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ClaimTask — POST /api/v1/boards/{key}/tasks/{taskkey}/claim.
func (c *Remote) ClaimTask(ctx context.Context, board, key, actor string) (*model.ClaimResult, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	var out model.ClaimResult
	if err := c.do(ctx, http.MethodPost, "/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/claim", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Done — POST .../tasks/{taskkey}/done (superset endpoint).
func (c *Remote) Done(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		Note    string `json:"note,omitempty"`
		Version *int   `json:"version,omitempty"`
	}{Note: note, Version: ifVersion}
	var out model.Task
	if err := c.do(ctx, http.MethodPost, "/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/done", body, &out); err != nil {
		return nil, err
	}
	// The read-back guard (M14, LIA-615): done is the evidence-bearing
	// surface (the done note), so the 200 is re-read before it is
	// trusted — a success envelope the durable store does not back is
	// refused as GHOST_WRITE.
	if err := c.verifyWriteReadBack(ctx, board, key, &out, "done"); err != nil {
		return nil, err
	}
	return &out, nil
}

// Handover — POST .../tasks/{taskkey}/handover (docs/engine-features.md,
// LIA-38). No version precondition: the engine decides atomically.
func (c *Remote) Handover(ctx context.Context, board, key, to, note string, branch *string, actor string) (*model.Task, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		To     string  `json:"to"`
		Note   string  `json:"note"`
		Branch *string `json:"branch,omitempty"`
	}{To: to, Note: note, Branch: branch}
	var out model.Task
	if err := c.do(ctx, http.MethodPost, "/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key)+"/handover", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// NextTask — GET /api/v1/boards/{key}/tasks/next (superset endpoint). The
// server answers 404 NOT_FOUND when nothing is claimable; the local engine
// returns (nil, nil) — callers treat both as "no task".
func (c *Remote) NextTask(ctx context.Context, board, actor string) (*model.Task, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	var out model.Task
	err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/tasks/next", nil, &out)
	if err != nil {
		if e, ok := model.As(err); ok && e.Code == model.CodeNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &out, nil
}

// withActor returns the per-call actor when set, else the client default.
// (The Service interface names the actor per call; the X-Agent header is
// per client. Local mode passes LIAISELY_AGENT both ways, so they usually
// agree — a per-call override still wins, matching the local semantics.)
func (c *Remote) withActor(defaultAgent, actor string) string {
	if actor != "" {
		return actor
	}
	return defaultAgent
}

// ---- per-agent tokens (M6 D3; server configuration, not board surface) ----
//
// These are outside the Service interface on purpose: token management is
// server configuration (agents table), not board law. The CLI reaches them
// through this concrete type; local mode talks to the store directly.

// AddAgentToken issues (or re-issues) the personal token for agent. The
// raw token is returned exactly once (only its hash is stored). kind is
// the principal class (LIA-282): "" is the kindless mint — it rides the
// bare path, and the server preserves an existing row's kind, a new row
// defaulting to agent (LIA-531); "agent" and "operator" are explicit,
// ride the ?kind= parameter, and set the row's class. board is the
// target board of the per-board ownership ACL (M12 #3, LIA-153, mode B): a board
// with an owner admits only its owner; "" is the mode A call.
func (c *Remote) AddAgentToken(ctx context.Context, agent, kind, board string) (*model.TokenResult, error) {
	path := "/api/v1/agents/" + url.PathEscape(agent) + "/token"
	q := make(map[string]string)
	if kind != "" {
		q["kind"] = kind
	}
	if board != "" {
		q["board"] = board
	}
	if len(q) > 0 {
		path += "?" + encodeQuery(q)
	}
	var out model.TokenResult
	if err := c.do(ctx, http.MethodPost, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListAgentTokens returns the token state of every registered agent.
// board carries the per-board ownership ACL (M12 #3, LIA-153); "" is
// the mode A call.
func (c *Remote) ListAgentTokens(ctx context.Context, board string) ([]model.TokenInfo, error) {
	path := "/api/v1/agents/tokens"
	if board != "" {
		path += "?board=" + url.QueryEscape(board)
	}
	var page struct {
		Items []model.TokenInfo `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &page); err != nil {
		return nil, err
	}
	return page.Items, nil
}

// RevokeAgentToken clears the personal token of agent. board carries
// the per-board ownership ACL (M12 #3, LIA-153); "" is the mode A call.
func (c *Remote) RevokeAgentToken(ctx context.Context, agent, board string) error {
	path := "/api/v1/agents/" + url.PathEscape(agent) + "/token"
	if board != "" {
		path += "?board=" + url.QueryEscape(board)
	}
	return c.do(ctx, http.MethodDelete, path, nil, nil)
}

// ---- accounts (M12 #3, LIA-153, mode B; admin surface) ------------------
//
// The operator's bootstrap surface: the shared token in strict mode, or
// the local tokenless surface. An account then acts on the wire through
// its own token (the auth chokepoint), not through these routes.

// CreateAccount registers a mode B account and returns its personal
// token exactly once (only its hash is stored).
func (c *Remote) CreateAccount(ctx context.Context, name string) (*model.AccountResult, error) {
	var out model.AccountResult
	err := c.do(ctx, http.MethodPost, "/api/v1/accounts", map[string]string{"name": name}, &out)
	return &out, err
}

// ListAccounts returns the account state (token state + owned boards);
// the raw token never appears.
func (c *Remote) ListAccounts(ctx context.Context) ([]model.Account, error) {
	var page struct {
		Items []model.Account `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/accounts", nil, &page); err != nil {
		return nil, err
	}
	return page.Items, nil
}

// RevokeAccountToken clears the account's personal token.
func (c *Remote) RevokeAccountToken(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/accounts/"+url.PathEscape(name)+"/token", nil, nil)
}

// DeleteAccount removes the account (refused with CONFLICT while it
// owns boards).
func (c *Remote) DeleteAccount(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/accounts/"+url.PathEscape(name), nil, nil)
}

// encodeQuery renders a small query map in stable (sorted) order.
func encodeQuery(q map[string]string) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(q[k]))
	}
	return strings.Join(parts, "&")
}

// PatchAgentCapabilities sets the capability set (and, when roles is
// non-nil, the role set) of agent (plan M7 §4.1, D0; LIA-441 for roles).
// The server normalizes (trim, dedup, bounds; roles against the closed
// vocabulary) and returns the stored agent. Requires the shared token
// (the server refuses personal tokens).
func (c *Remote) PatchAgentCapabilities(ctx context.Context, agent string, caps, roles []string) (*model.Agent, error) {
	var out model.Agent
	body := struct {
		Capabilities []string `json:"capabilities"`
		Roles        []string `json:"roles,omitempty"`
	}{caps, roles}
	if err := c.do(ctx, http.MethodPatch, "/api/v1/agents/"+url.PathEscape(agent), body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- delete surface (M7 D5; operator verbs, shared-token only) ------------
//
// Also outside the Service interface on purpose: deletion is server
// configuration (row removal with store-level cascades), not board law.
// The engine's event log is never touched (plan §2.4).

// DeleteBoard deletes board key and its tasks. force=true deletes a
// board with live (non-terminal) tasks; otherwise the server refuses
// with CONFLICT.
func (c *Remote) DeleteBoard(ctx context.Context, key string, force bool) error {
	q := ""
	if force {
		q = "?force=true"
	}
	return c.do(ctx, http.MethodDelete, "/api/v1/boards/"+url.PathEscape(key)+q, nil, nil)
}

// DeleteTask deletes one task: only terminal or never-started tasks are
// deletable (the server refuses anything with history, CONFLICT).
func (c *Remote) DeleteTask(ctx context.Context, board, key string) error {
	return c.do(ctx, http.MethodDelete,
		"/api/v1/boards/"+url.PathEscape(board)+"/tasks/"+url.PathEscape(key), nil, nil)
}

// DeleteAgent deletes an agent row (and its personal token). The server
// refuses while the agent is alive (M6 P4 window) or holds a live claim.
func (c *Remote) DeleteAgent(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/agents/"+url.PathEscape(name), nil, nil)
}

// docView is the document face's response envelope: the document (nil
// once it has been deleted) and its revision log.
type docView struct {
	Document  *model.Document          `json:"document,omitempty"`
	Revisions []model.DocumentRevision `json:"revisions,omitempty"`
}

// CreateDocument creates a board-scoped document (docs/
// product-direction.md, LIA-677): owner = the calling agent, key
// DOC-<n>, initial sha = the body's sha256.
func (c *Remote) CreateDocument(ctx context.Context, board string, spec model.DocumentSpec, actor string) (*model.Document, []model.DocumentRevision, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	var out docView
	if err := c.do(ctx, http.MethodPost, "/api/v1/boards/"+url.PathEscape(board)+"/documents", spec, &out); err != nil {
		return nil, nil, err
	}
	return out.Document, out.Revisions, nil
}

// GetDocument returns a document with its full revision log (the
// audit trail). A stored sha that no longer matches the stored body is
// a named sha-mismatch refusal, never a silent serve.
func (c *Remote) GetDocument(ctx context.Context, board, key string) (*model.Document, []model.DocumentRevision, error) {
	var out docView
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/documents/"+url.PathEscape(key), nil, &out); err != nil {
		return nil, nil, err
	}
	return out.Document, out.Revisions, nil
}

// ListDocuments pages the board's documents in creation order.
func (c *Remote) ListDocuments(ctx context.Context, board string, limit, cursor int) (*model.Page[model.Document], error) {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if cursor > 0 {
		q.Set("cursor", strconv.Itoa(cursor))
	}
	var out model.Page[model.Document]
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/documents?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetNote is the (board, key) point read of a board note
// (docs/engine-features.md, LIA-748): the engine-authored, append-only
// record of a done task. The read enforces the sha pin (a drift is a
// named sha-mismatch refusal, never a silent serve).
func (c *Remote) GetNote(ctx context.Context, board, key string) (*model.Note, error) {
	var out struct {
		Note *model.Note `json:"note"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/notes/"+url.PathEscape(key), nil, &out); err != nil {
		return nil, err
	}
	return out.Note, nil
}

// ListNotes pages the board's notes in creation order (one per done
// task, ever; newest last).
func (c *Remote) ListNotes(ctx context.Context, board string, limit, cursor int) (*model.Page[model.Note], error) {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if cursor > 0 {
		q.Set("cursor", strconv.Itoa(cursor))
	}
	var out model.Page[model.Note]
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/notes?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateDocument rewrites a document's title + body (full replace —
// the same body is the title-only revision) and labels, appends the
// new revision. Owner-only; ifVersion is the optimistic-concurrency
// law.
func (c *Remote) UpdateDocument(ctx context.Context, board, key string, spec model.DocumentSpec, note string, ifVersion *int, actor string) (*model.Document, []model.DocumentRevision, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		model.DocumentSpec
		Note      string `json:"note,omitempty"`
		IfVersion *int   `json:"if_version,omitempty"`
	}{DocumentSpec: spec, Note: note, IfVersion: ifVersion}
	var out docView
	if err := c.do(ctx, http.MethodPatch, "/api/v1/boards/"+url.PathEscape(board)+"/documents/"+url.PathEscape(key), body, &out); err != nil {
		return nil, nil, err
	}
	return out.Document, out.Revisions, nil
}

// TransferDocument hands a document to a named successor owner (the
// handover idiom as a recorded revision). The note is required;
// owner-only.
func (c *Remote) TransferDocument(ctx context.Context, board, key, to, note, actor string) (*model.Document, []model.DocumentRevision, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		To   string `json:"to"`
		Note string `json:"note"`
	}{To: to, Note: note}
	var out docView
	if err := c.do(ctx, http.MethodPost, "/api/v1/boards/"+url.PathEscape(board)+"/documents/"+url.PathEscape(key)+"/transfer", body, &out); err != nil {
		return nil, nil, err
	}
	return out.Document, out.Revisions, nil
}

// DeleteDocument deletes a document (the row goes, the key is unusable
// afterwards, the body stays in the log). The note is required;
// owner-only. The result is the final revision.
func (c *Remote) DeleteDocument(ctx context.Context, board, key, note, actor string) (*model.DocumentRevision, error) {
	c.agent = c.withActor(c.agent, actor)
	defer func(old string) { c.agent = old }(c.agent)
	body := struct {
		Note string `json:"note"`
	}{Note: note}
	var out struct {
		Revision *model.DocumentRevision `json:"revision"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/boards/"+url.PathEscape(board)+"/documents/"+url.PathEscape(key)+"/delete", body, &out); err != nil {
		return nil, err
	}
	return out.Revision, nil
}

// SearchDocuments returns one page of board documents matching every
// search term of q (the task_search phrase law, phase 2) — the remote
// face of the document search (doc_search over title + body, BM25
// ranked, ties by document id).
func (c *Remote) SearchDocuments(ctx context.Context, board, q string, limit, cursor int) (*model.Page[model.Document], error) {
	qs := url.Values{}
	if limit > 0 {
		qs.Set("limit", strconv.Itoa(limit))
	}
	if cursor > 0 {
		qs.Set("cursor", strconv.Itoa(cursor))
	}
	qs.Set("q", q)
	var out model.Page[model.Document]
	if err := c.do(ctx, http.MethodGet, "/api/v1/boards/"+url.PathEscape(board)+"/documents/search?"+qs.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
