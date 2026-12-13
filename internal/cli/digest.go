// SPDX-License-Identifier: AGPL-3.0-only

// digest.go — the E3 digest CLI surface (plan M8 §5 D1):
//
//	digest [--db PATH] [--board KEY] [--since DUR] [--json]
//
// The deterministic rollup is the output: exact counts for the window,
// always, in both modes. --json is the machine output (the rollup as
// JSON) and is LLM-free by contract; the human text mode appends one
// prose fragment when LLM_BASE_URL is configured (the M7 §2.3 gate:
// unset ⇒ zero calls; failure ⇒ the rollup stands, a warning on stderr,
// exit 0 — the report never blocks on the LLM).
package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/digest"
	"github.com/Greg-GB/liaisely/internal/llm"
	"github.com/Greg-GB/liaisely/internal/model"
)

func (a *App) cmdDigest(args []string) int {
	fs := flag.NewFlagSet("digest", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (default: the single board)")
	since := fs.String("since", "24h", "window: 0 = all history, a Go duration, Nd days, or Nw weeks")
	jsonOut := fs.Bool("json", false, "machine output: the deterministic rollup as JSON (never LLM)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("digest: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	d, err := parseRetention(*since)
	if err != nil {
		a.failf(model.CodeBadRequest, "digest: --since: %v", err)
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}

	ctx, cancel := context.WithTimeout(ctx(), 90*time.Second)
	defer cancel()
	b, err := a.Svc.GetBoard(ctx, key)
	if err != nil {
		return a.fail(err)
	}
	if b.Workflow == nil {
		a.failf(model.CodeBadRequest, "board %s has no workflow", key)
		return 1
	}
	tasks, err := listAllTasks(a, key)
	if err != nil {
		return a.fail(err)
	}
	events, err := listAllEvents(a, key)
	if err != nil {
		return a.fail(err)
	}

	now := time.Now().UTC()
	window := digest.Window{Until: now}
	if d > 0 {
		s := now.Add(-d)
		window.Since = &s
	}
	r := digest.Compose(key, b.Workflow, tasks, events, window)

	if *jsonOut {
		// --json is the machine surface: the rollup, exactly, with no LLM
		// call in the path (the zero-call gate in the CLI tests).
		a.emit(r)
		return 0
	}

	client, err := llmClientFromEnv()
	if err != nil {
		return a.fail(err)
	}
	text, prose, err := digest.Render(ctx, client, r)
	fmt.Fprintln(os.Stdout, text)
	if prose != "" {
		fmt.Fprintln(os.Stdout, "digest: "+prose)
	}
	if err != nil {
		// The LLM never blocks the report (plan M7 §2.3): the
		// deterministic rollup is already on stdout, the failure is
		// logged, and the command still succeeds.
		fmt.Fprintf(os.Stderr, "digest: LLM render failed (%v) — the deterministic rollup stands\n", err)
	}
	return 0
}

// llmClientFromEnv builds the config-gated client for the prose layer:
// LLM_BASE_URL unset ⇒ nil (zero calls, the rollup stands); set ⇒ it must
// be a valid http(s) URL or the command fails at the flag boundary.
// LLM_MODEL is the model id (the same env convention as the dispatcher's
// M7 D1 surface).
func llmClientFromEnv() (*llm.Client, error) {
	base := os.Getenv("LLM_BASE_URL")
	if base == "" {
		return nil, nil
	}
	if !llm.IsURL(base) {
		return nil, model.New(model.CodeBadRequest, "LLM_BASE_URL is set but is not a valid http(s) URL")
	}
	return llm.New(base, os.Getenv("LLM_MODEL"), 30*time.Second), nil
}
