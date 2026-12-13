// SPDX-License-Identifier: AGPL-3.0-only

// execute.go — the rule executor (M13, LIA-314). A validated Hit runs
// exactly one EXISTING read call, with args resolved from the match:
//
//	"$actor"  → the acting identity (a named refusal when empty)
//	"$name"   → the capture validated at match time
//	literal   → the rules-file value
//
// The answer is the underlying call's result — the intent layer adds no
// state and emits no events (all four actions are reads). The result
// rides AskResult as a JSON value (Result), keyed for the CLI renderer
// by Call; list intents additionally fill Items so the board page's
// ask box renders rule answers the way it renders LLM answers.
package intent

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
)

// Caller is the read surface a rule action executes against — the
// existing calls, verbatim. service.Service implements it (and so does
// the remote client), so every face runs rules through the same engine
// path: the face owns no board logic.
type Caller interface {
	ListTasks(ctx context.Context, board string, f model.TaskFilter, limit, cursor int) (*model.Page[model.Task], error)
	GetTask(ctx context.Context, board, key, actor string) (*model.TaskState, error)
	WhoBoard(ctx context.Context, board string) ([]model.Agent, error)
	Attention(ctx context.Context, board, actor string, limit, cursor int) (*model.Page[model.AttentionEntry], error)
}

// Execute runs a validated match. A non-nil error is the underlying
// call's own named error (e.g. a nonexistent key → the get call's
// NOT_FOUND) — the intent layer never masks it with a guess.
func Execute(caller Caller, ctx context.Context, board, actor, question string, m *Hit) (*model.AskResult, error) {
	args, err := resolveArgs(m, actor)
	if err != nil {
		return nil, err
	}
	res := &model.AskResult{
		Question: m.Question,
		Intent:   m.Rule.Name,
		Call:     m.Rule.Action,
		Args:     args,
	}
	switch m.Rule.Action {
	case "list":
		rows, err := listAll(caller, ctx, board, filterOf(args))
		if err != nil {
			return nil, err
		}
		res.Items = rows
		res.Result = rows
	case "get":
		// The ask's read is the asking agent's read (the watermark
		// stamps, LIA-681).
		st, err := caller.GetTask(ctx, board, args["key"], actor)
		if err != nil {
			return nil, err
		}
		res.Result = st
	case "who":
		agents, err := caller.WhoBoard(ctx, board)
		if err != nil {
			return nil, err
		}
		res.Result = agents
	case "attention":
		entries, err := attentionAll(caller, ctx, board, args["actor"])
		if err != nil {
			return nil, err
		}
		res.Result = entries
	default:
		// Unreachable: init rejects an action outside argClasses.
		return nil, model.BadRequest("intent " + m.Rule.Name + ": unknown action " + m.Rule.Action)
	}
	return res, nil
}

// resolveArgs resolves the hit's arg templates to concrete values.
// The "$actor" reference is the acting identity: an empty actor is a
// NAMED refusal (the actor-scoped intents cannot run without one) —
// not a no-match, because the question itself was a good one.
func resolveArgs(m *Hit, actor string) (map[string]string, error) {
	args := make(map[string]string, len(m.Rule.Args))
	for name, tmpl := range m.Rule.Args {
		switch {
		case tmpl == actorRef:
			if actor == "" {
				return nil, model.BadRequest("intent " + m.Rule.Name +
					" needs an actor identity (the X-Agent header on the REST face, the agent parameter on the MCP face, or --agent / LIAISELY_AGENT on the CLI)")
			}
			args[name] = actor
		case strings.HasPrefix(tmpl, "$"):
			args[name] = m.Captures[tmpl[1:]]
		default:
			args[name] = tmpl
		}
	}
	return args, nil
}

// filterOf maps a list action's validated args onto the TaskFilter —
// the same closed set the list verb takes.
func filterOf(args map[string]string) model.TaskFilter {
	return model.TaskFilter{
		Status:   args["status"],
		Assignee: args["assignee"],
		Reviewer: args["reviewer"],
		Label:    args["label"],
		Parent:   args["parent"],
	}
}

// listAll pages a list read to completion (the boardState pattern:
// default page size, cursor loop, no-progress guard). The answer is
// the rows as JSON objects — the shape the board page already renders.
func listAll(caller Caller, ctx context.Context, board string, f model.TaskFilter) ([]map[string]any, error) {
	var tasks []model.Task
	cursor := 0
	for {
		page, err := caller.ListTasks(ctx, board, f, 0, cursor)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, page.Items...)
		if page.NextCursor == nil {
			break
		}
		next, err := strconv.Atoi(*page.NextCursor)
		if err != nil || next <= cursor {
			return nil, model.Internalf("bad task cursor %q", *page.NextCursor)
		}
		cursor = next
	}
	out := make([]map[string]any, 0, len(tasks))
	for i := range tasks {
		b, err := json.Marshal(tasks[i])
		if err != nil {
			return nil, model.Internalf("marshal task %s: %v", tasks[i].Key, err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, model.Internalf("decode task %s: %v", tasks[i].Key, err)
		}
		out = append(out, m)
	}
	return out, nil
}

// attentionAll pages an attention read to completion (the same loop
// shape as listAll).
func attentionAll(caller Caller, ctx context.Context, board, actor string) ([]model.AttentionEntry, error) {
	var entries []model.AttentionEntry
	cursor := 0
	for {
		page, err := caller.Attention(ctx, board, actor, 0, cursor)
		if err != nil {
			return nil, err
		}
		entries = append(entries, page.Items...)
		if page.NextCursor == nil {
			break
		}
		next, err := strconv.Atoi(*page.NextCursor)
		if err != nil || next <= cursor {
			return nil, model.Internalf("bad attention cursor %q", *page.NextCursor)
		}
		cursor = next
	}
	return entries, nil
}
