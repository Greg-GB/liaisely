// SPDX-License-Identifier: AGPL-3.0-only

// resources.go — the five resource templates (plan §18.4):
//
//	liaisely://boards/{key}   → the board (incl. workflow)
//	liaisely://tasks/{key}    → the task context pack (task + last 20 comments
//	                            + last 20 activity events) — the UC5 resume read
//	liaisely://workflow/{key} → the board's workflow definition
//	liaisely://onboarding    → the agent quickstart (docs/quickstart.md
//	                            embedded at build time, LIA-213) —
//	                            board-agnostic, fixed URI
//	liaisely://law           → the transition law (docs/engine-law.md
//	                            embedded at build time, LIA-916) —
//	                            board-agnostic, fixed URI
//
// Resources are reads: they take no identity and register no liveness.
package mcp

import (
	"context"
	"errors"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Greg-GB/liaisely/docs"
	"github.com/Greg-GB/liaisely/internal/model"
)

// addResources registers the five templates. URIs are parsed by prefix:
// the SDK hands the handler the concrete URI matched against the template
// (the onboarding template is a fixed URI — a variable-free template
// matches its literal form).
func (h *Host) addResources(s *mcp.Server) {
	s.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "liaisely://boards/{key}",
		Name:        "board",
		Description: "A board: key, name, task-key prefix, and its full workflow definition.",
		MIMEType:    "application/json",
	}, h.readBoard)

	s.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "liaisely://tasks/{key}",
		Name:        "task",
		Description: "A task's full context: the task plus its last 20 comments and last 20 activity events (the resume surface).",
		MIMEType:    "application/json",
	}, h.readTask)

	s.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "liaisely://workflow/{key}",
		Name:        "workflow",
		Description: "A board's workflow: statuses with roles, claim config, review gate.",
		MIMEType:    "application/json",
	}, h.readWorkflow)

	s.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "liaisely://onboarding",
		Name:        "onboarding",
		Description: "The agent quickstart (docs/quickstart.md, embedded at build time): the work loop, the claim rules, the idle loop, the error convention, resuming. Board-agnostic.",
		MIMEType:    "text/markdown",
	}, h.readOnboarding)

	s.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "liaisely://law",
		Name:        "law",
		Description: "The transition law (docs/engine-law.md, embedded at build time): roles, the legal-moves matrix, every guard and refusal code, claims/TTL/reaper, the operator's forced transition, the board's reflexes. Board-agnostic.",
		MIMEType:    "text/markdown",
	}, h.readLaw)
}

// jsonResource renders a value as one JSON text resource.
func jsonResource(uri string, v any) (*mcp.ReadResourceResult, error) {
	text, err := canonicalJSON(v)
	if err != nil {
		return nil, err
	}
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: "application/json", Text: text}},
	}, nil
}

func (h *Host) readBoard(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	board, err := h.boardPath(req)
	if err != nil {
		return nil, err
	}
	b, err := h.svc.GetBoard(ctx, board)
	if err != nil {
		return nil, err
	}
	return jsonResource(req.Params.URI, b)
}

// readTask resolves a task by key. Task keys are unique per board prefix, so
// a key names the board: scan the boards (small by design) and take the first
// that owns the key — no board parameter needed at the URI.
func (h *Host) readTask(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	key, err := h.pathAfter(req, "liaisely://tasks/")
	if err != nil {
		return nil, err
	}
	boards, err := h.svc.ListBoards(ctx)
	if err != nil {
		return nil, err
	}
	var notFound *model.Error
	for _, b := range boards {
		st, err := h.svc.GetTask(ctx, b.Key, key, "") // the resource read is anonymous (no watermark, LIA-681)
		if err != nil {
			if e, ok := model.As(err); ok && e.Code == model.CodeNotFound {
				notFound = e
				continue
			}
			return nil, err
		}
		return jsonResource(req.Params.URI, st)
	}
	if notFound != nil {
		return nil, notFound
	}
	return nil, model.NotFound("task " + key)
}

func (h *Host) readWorkflow(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	board, err := h.boardPath(req)
	if err != nil {
		return nil, err
	}
	b, err := h.svc.GetBoard(ctx, board)
	if err != nil {
		return nil, err
	}
	return jsonResource(req.Params.URI, b.Workflow)
}

// readOnboarding serves the agent quickstart (LIA-213). The single source
// is docs/quickstart.md, embedded at build time (docs.Quickstart) — an
// agent without a checkout gets the same text a reader gets from the repo,
// and the two cannot drift (TestQuickstartEmbedMatchesFile).
// Board-agnostic: a fixed URI, no identity, like the other resources.
func (h *Host) readOnboarding(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "text/markdown", Text: docs.Quickstart}},
	}, nil
}

// readLaw serves the transition law (LIA-916). The single source is
// docs/engine-law.md, embedded at build time (docs.Law) — an agent
// without a checkout gets the same text a reader gets from the repo, and
// the two cannot drift (TestLawEmbedMatchesFile). Board-agnostic: a fixed
// URI, no identity, like the onboarding resource.
func (h *Host) readLaw(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "text/markdown", Text: docs.Law}},
	}, nil
}

// boardPath extracts the board key from a liaisely://boards/{key} or
// liaisely://workflow/{key} URI.
func (h *Host) boardPath(req *mcp.ReadResourceRequest) (string, error) {
	for _, prefix := range []string{"liaisely://boards/", "liaisely://workflow/"} {
		if k, err := h.pathAfter(req, prefix); err == nil {
			return k, nil
		}
	}
	return "", errors.New("resource URI does not match a board template")
}

// pathAfter returns the path segment after a fixed prefix ("" → BAD_REQUEST).
func (h *Host) pathAfter(req *mcp.ReadResourceRequest, prefix string) (string, error) {
	uri := req.Params.URI
	key := strings.TrimPrefix(uri, prefix)
	if key == "" || strings.ContainsAny(key, "/{} ") {
		return "", model.New(model.CodeBadRequest, "bad resource URI: "+uri)
	}
	return key, nil
}
