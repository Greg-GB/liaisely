// SPDX-License-Identifier: AGPL-3.0-only

// ask.go — the natural-language question verb (plan M8 D3, LIA-22; the
// deterministic intent layer, M13, LIA-314):
//
//	liaisely ask "<question>" [--board KEY]
//
// Two layers, in the same order the REST face runs them:
//
//  1. The intent rules (internal/intent): a matched question runs the
//     underlying read call directly — no LLM, no state, no events. The
//     answer is plain text keyed on the call that ran.
//  2. The E5 LLM translation (query.Ask): a no-match question falls
//     through byte-for-byte — the LLM translates into the closed
//     AskQuery vocabulary and the deterministic executor runs it.
//
// The surface is env-gated in both modes: local mode reads this
// process's LLM_BASE_URL; remote mode asks the server, which gates on
// its own environment. A no-match question on an ABSENT LLM surface is
// answered with the verb list (exit 0) — never a guess.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/intent"
	"github.com/Greg-GB/liaisely/internal/llm"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/query"
)

func (a *App) cmdAsk(args []string) int {
	fs := flag.NewFlagSet("ask", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	question := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if question == "" {
		a.failf(model.CodeBadRequest, `usage: liaisely ask "<question>"`)
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	// Generous deadline: the LLM call caps at 30s, the rules and the
	// executor are fast.
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Layer 1 — the deterministic intent rules: the board resolves
	// before the match (the REST face's order) — an unknown board is a
	// named 404, never a match attempt.
	boardRow, err := a.Svc.GetBoard(ctx, key)
	if err != nil {
		return a.fail(err)
	}
	if hit := intent.Match(boardRow, question); hit != nil {
		res, err := intent.Execute(a.Svc, ctx, key, a.Agent, question, hit)
		if err != nil {
			return a.fail(err)
		}
		return a.emitAsk(res)
	}

	// Layer 2 — the E5 LLM translation (byte-for-byte the pre-intent
	// path): an absent LLM surface answers with the verb list.
	var res *model.AskResult
	if a.local != nil {
		// Local mode: run the query straight against the store — the
		// same engine code path as the REST surface — with the LLM
		// client built from this process's env.
		client, err := askLLMClient()
		if err != nil {
			return a.askFailOrVerbList(err)
		}
		res, err = query.Ask(ctx, a.local, key, client, question)
		if err != nil {
			return a.askFailOrVerbList(err)
		}
	} else {
		// Remote mode: the server owns the LLM endpoint and the gate.
		remote, ok := a.Svc.(*api.Remote)
		if !ok {
			return a.fail(model.Internalf("ask: remote service unavailable"))
		}
		res, err = remote.Ask(ctx, key, question)
		if err != nil {
			return a.askFailOrVerbList(err)
		}
	}
	return a.emitAsk(res)
}

// askLLMClient builds the env-gated LLM client for local mode (remote
// mode asks the server, which gates on its own env): unset LLM_BASE_URL
// means the surface does not exist (NotFound, not an error in the LLM).
func askLLMClient() (*llm.Client, error) {
	base := os.Getenv("LLM_BASE_URL")
	if base == "" {
		return nil, model.New(model.CodeNotFound,
			"ask is unavailable: LLM_BASE_URL is not set (the surface is env-gated; remote mode reads the server's env)")
	}
	if !llm.IsURL(base) {
		return nil, model.BadRequest("LLM_BASE_URL is not an http(s) URL: " + base)
	}
	return llm.New(base, os.Getenv("LLM_MODEL"), 30*time.Second), nil
}

// askSurfaceAbsent is the "surface absent, not broken" error of the E5
// LLM path (both modes, one message prefix): the question matched no
// rule and there is no LLM to answer it.
func askSurfaceAbsent(err error) bool {
	var e *model.Error
	return errors.As(err, &e) &&
		e.Code == model.CodeNotFound &&
		strings.HasPrefix(e.Message, "ask is unavailable")
}

// askFailOrVerbList is the LLM-path error contract: an absent surface
// is an ANSWER, not a failure (the verb list, exit 0); everything else
// is a failure envelope (exit 1).
func (a *App) askFailOrVerbList(err error) int {
	if askSurfaceAbsent(err) {
		a.askVerbList()
		return 0
	}
	return a.fail(err)
}

// askVerbList prints the fail-closed answer: the shipped intents.
func (a *App) askVerbList() {
	fmt.Fprintln(os.Stdout, intent.VerbList())
}

// emitAsk renders one answer: a rule answer (Call set) as plain text
// keyed on the call that ran; an LLM answer (Call empty) as the JSON
// envelope, byte-for-byte the pre-intent output.
func (a *App) emitAsk(res *model.AskResult) int {
	if res.Call == "" {
		return a.emit(res)
	}
	// Normalize the result to its JSON shape (the local path carries Go
	// values; the remote path is already JSON-decoded) so the renderer
	// is one, keyed on Call. The target must start as a NIL interface:
	// unmarshaling into an interface holding a pointer fills the
	// struct in place instead of producing the map shape.
	var v any
	if res.Result != nil {
		if b, err := json.Marshal(res.Result); err == nil {
			_ = json.Unmarshal(b, &v)
		}
	}
	var b strings.Builder
	switch res.Call {
	case "list":
		rows, _ := v.([]any)
		if len(rows) == 0 {
			b.WriteString("(no rows)\n")
		}
		for _, row := range rows {
			m, _ := row.(map[string]any)
			fmt.Fprintf(&b, "%s  %s  %s\n",
				strval(m, "key"), strval(m, "status"), strval(m, "title"))
		}
	case "get":
		state, _ := v.(map[string]any)
		t, _ := state["task"].(map[string]any)
		fmt.Fprintf(&b, "%s  %s  %s\n",
			strval(t, "key"), strval(t, "status"), strval(t, "title"))
		if av := strval(t, "assignee"); av != "" {
			fmt.Fprintf(&b, "  assignee: %s\n", av)
		}
		if rv := strval(t, "reviewer"); rv != "" {
			fmt.Fprintf(&b, "  reviewer: %s\n", rv)
		}
	case "who":
		agents, _ := v.([]any)
		if len(agents) == 0 {
			b.WriteString("(no agents)\n")
		}
		for _, row := range agents {
			m, _ := row.(map[string]any)
			alive := "no"
			if m["alive"] == true {
				alive = "yes"
			}
			held := "-"
			if h := strval(m, "held_task"); h != "" {
				held = h
			}
			fmt.Fprintf(&b, "%s  %s  %s  %s\n",
				strval(m, "name"), alive, strval(m, "state"), held)
		}
	case "attention":
		entries, _ := v.([]any)
		if len(entries) == 0 {
			b.WriteString("(nothing needs your attention)\n")
		}
		for _, row := range entries {
			m, _ := row.(map[string]any)
			task, _ := m["task"].(map[string]any)
			reasons := make([]string, 0)
			if rs, ok := m["reasons"].([]any); ok {
				for _, r := range rs {
					if rm, ok := r.(map[string]any); ok {
						reasons = append(reasons, strval(rm, "reason"))
					}
				}
			}
			fmt.Fprintf(&b, "%s  %s  %s\n",
				strval(m, "key"), strings.Join(reasons, ","), strval(task, "title"))
		}
	}
	fmt.Fprint(os.Stdout, b.String())
	return 0
}

// strval reads one string field of a JSON-decoded object ("" when
// absent or not a string).
func strval(m map[string]any, k string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[k].(string); ok {
		return s
	}
	return ""
}
