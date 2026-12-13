// SPDX-License-Identifier: AGPL-3.0-only

// trailer.go — the no-Co-authored-by-trailer law's gate face (M13,
// LIA-553, AGENTS.md "How changes ship"): the CI check that scans the
// PR's title+body and the PR's commit messages for a Co-authored-by
// trailer line, promoted to a gate command. A gate is a program:
// reviewed once, applied to everything (the law lives in
// internal/trailer; this file is its face).
//
//	trailer check --base <sha> --head <sha> --body <file>
//
// The check: the messages of every commit the PR carries (`git log
// <base>..<head>` — the branch commits, until the squash-merge
// replaces them with the PR's title+body) plus the file's content
// (the PR's title and body, as the workflow writes them from the
// run's own event payload — no API call, no token). A trailer line
// anywhere is a hit.
//
// Exit law (the scope check's law): 0 = clean, 1 = hits (red — this
// is the LAW's gate, blocking on purpose, unlike scope-drift's
// non-blocking signal), 2 = operational error (the envelope on
// stderr). The command never opens a board: it is a pure git + file
// operation, so it works with or without $LIAISELY_URL.
package cli

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/trailer"
)

func (a *App) cmdTrailer(args []string) int {
	if len(args) == 0 || args[0] != "check" {
		a.failf(model.CodeBadRequest,
			"usage: liaisely trailer check --base <sha> --head <sha> --body <file>")
		return 2
	}
	return a.cmdTrailerCheck(args[1:])
}

func (a *App) cmdTrailerCheck(args []string) int {
	fs := flag.NewFlagSet("trailer check", flag.ContinueOnError)
	base := fs.String("base", "", "the PR's base commit sha (required)")
	head := fs.String("head", "", "the PR's head commit sha (required)")
	// bodyFile carries the PR's title and body — the squash commit's
	// message. The workflow writes it from the run's own event payload.
	bodyFile := fs.String("body", "", "a file with the PR's title and body (required)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if *base == "" || *head == "" || *bodyFile == "" {
		a.failf(model.CodeBadRequest, "trailer check: --base, --head and --body are required")
		return 2
	}

	body, err := os.ReadFile(*bodyFile)
	if err != nil {
		a.failf(model.CodeInternal, "trailer check: read the body file: %v", err)
		return 2
	}
	messages, err := commitMessages(*base, *head)
	if err != nil {
		a.failf(model.CodeInternal, "trailer check: %v", err)
		return 2
	}
	messages["body"] = string(body)

	hits := trailer.CheckMessages(messages)
	if len(hits) == 0 {
		fmt.Fprintf(os.Stderr, "trailer: clean (%d commit message(s) + the PR body, no trailer line)\n", len(messages)-1)
		return 0
	}
	for _, h := range hits {
		fmt.Fprintf(os.Stdout, "%s: %s\n", h.Source, h.Line)
	}
	return 1
}

// commitMessages returns the messages of every commit between base
// and head (base excluded, head included) keyed by sha. The record
// format is NUL-delimited — a message's newlines cannot confuse the
// split. The spawned git discovers its repository from the working
// directory; the process environment is not a trusted input to it
// (the GIT_* scrub law, the pre-push hook's env, LIA-540's second
// commit).
func commitMessages(base, head string) (map[string]string, error) {
	cmd := exec.Command("git", "log", "--format=%H%x00%B%x00", base+".."+head)
	cmd.Env = scrubGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git log %s..%s: %v", base, head, err)
	}
	messages := make(map[string]string)
	parts := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		sha := strings.TrimSpace(parts[i])
		if sha == "" {
			continue
		}
		messages[sha] = strings.TrimSuffix(parts[i+1], "\n")
	}
	return messages, nil
}
