// SPDX-License-Identifier: AGPL-3.0-only

// scan.go — the credential-leak scanner surface (M11, LIA-125,
// docs/llm-surfaces.md §2 fear 1): the AGENTS.md pre-push grep
// recipes promoted to a gate command. A gate is a program: reviewed
// once, applied to everything.
//
//	scan [--root DIR] [--paths F1,F2,...] [--json]
//
// The scan covers what a push from the root would expose (a git
// worktree: tracked + untracked non-ignored files; outside git: the
// tree minus .git and the root .gitignore). --paths scans the explicit
// list instead of the selection (the pre-push hook's changed set).
//
// Findings never echo the secret: each carries file:line, the pattern
// name, and a masked preview (first 4 chars + length). A hit is a
// finding, not a verdict — the gate fails the bar (exit 1), and a
// borderline hit gets a deliberate decision, carried into the PR body
// (the AGENTS.md recipe's law).
//
// Exit law (grep's law): 0 = clean, 1 = findings (the gate fails),
// 2 = operational error (the envelope on stderr). The command never
// opens a board: it is a pure file operation, so it works with or
// without $LIAISELY_URL.
package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/scan"
)

func (a *App) cmdScan(args []string) int {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	root := fs.String("root", ".", "the tree to scan (default: the current directory)")
	paths := fs.String("paths", "", "comma-separated explicit file list (bypasses the file selection)")
	jsonOut := fs.Bool("json", false, "machine output: the findings as JSON ([] when clean)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}

	var hits []scan.Finding
	var nFiles int
	var err error
	if *paths != "" {
		var files []string
		for _, p := range strings.Split(*paths, ",") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if !filepath.IsAbs(p) {
				p = filepath.Join(*root, p)
			}
			files = append(files, p)
		}
		if len(files) == 0 {
			a.failf(model.CodeBadRequest, "scan: --paths names no files")
			return 2
		}
		hits, nFiles, err = scan.ScanPaths(*root, files)
	} else {
		hits, nFiles, err = scan.Scan(*root)
	}
	if err != nil {
		a.failf(model.CodeInternal, "scan: %v", err)
		return 2
	}

	// Presentation: paths relative to the root where that is a
	// forward view, else as scanned — stable for CI logs and hooks.
	out := make([]scan.Finding, len(hits))
	for i, f := range hits {
		f.Path = displayPath(*root, f.Path)
		out[i] = f
	}

	if *jsonOut {
		if out == nil {
			out = []scan.Finding{}
		}
		b, _ := json.Marshal(out)
		fmt.Fprintln(os.Stdout, string(b))
	} else {
		for _, f := range out {
			fmt.Fprintf(os.Stdout, "%s:%d: %s %s\n", f.Path, f.Line, f.Pattern, f.Masked)
		}
	}
	if len(out) == 0 {
		fmt.Fprintf(os.Stderr, "scan: clean (%d file(s))\n", nFiles)
		return 0
	}
	fmt.Fprintf(os.Stderr, "scan: %d file(s), %d finding(s)\n", nFiles, len(out))
	return 1
}

// displayPath renders a scanned path relative to root when that is a
// forward view (no ".."), else the path as scanned.
func displayPath(root, p string) string {
	rel, err := filepath.Rel(root, p)
	if err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(p)
}
