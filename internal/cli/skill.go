// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/Greg-GB/liaisely/skills"
)

// cmdSkill prints the repo's own skill to stdout (LIA-216).
// The binary is the installer: one step, no repo fetch, no network —
//
//	liaisely skill > <your skills dir>/liaisely-usage/SKILL.md
//
// The output is the bytes of skills/liaisely-usage/SKILL.md (frontmatter
// included) with exactly one decoration: a `source: <stamp>` line in the
// frontmatter carrying the identity of the serving binary (the same
// buildinfo stamp the drift warning compares against /healthz). The repo
// file stays clean — the embed is the reviewed copy byte for byte
// (skills.TestUsageMatchesRepoFile); the stamp is added here, at serve
// time. The freshness check is then the one-step comparison the
// client-drift law already uses: the installed copy is current iff its
// stamp equals the server's version.
//
// The verb needs no state — the --db flag is parsed only so the verb
// composes with the router's flag convention like every other leaf.
func (a *App) cmdSkill(args []string) int {
	fs := flag.NewFlagSet("skill", flag.ContinueOnError)
	fs.String("db", defaultDB, "local DB file (unused: the skill ships inside the binary)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("skill: takes no positional arguments (got: %v)", fs.Args())
	}
	data, err := skills.Usage()
	if err != nil {
		fmt.Fprintf(os.Stderr, "skill: %v\n", err)
		return 1
	}
	os.Stdout.Write(stampSkill(data, a.Version))
	return 0
}

// stampSkill decorates the served skill with the identity of the serving
// binary: a `source: <stamp>` line inserted before the frontmatter's
// closing delimiter. A stamp-less build (no VCS information at build
// time) serves `source: dev` — an unverifiable install says so instead of
// pretending. A file without a frontmatter is served untouched.
func stampSkill(data []byte, stamp string) []byte {
	if stamp == "" {
		stamp = "dev"
	}
	s := string(data)
	open := strings.Index(s, "---\n")
	if open != 0 {
		return data
	}
	rest := s[len("---\n"):]
	closeRel := strings.Index(rest, "---\n")
	if closeRel < 0 {
		return data
	}
	line := "source: " + stamp + "\n"
	out := make([]byte, 0, len(data)+len(line))
	out = append(out, s[:len("---\n")+closeRel]...)
	out = append(out, line...)
	out = append(out, s[len("---\n")+closeRel:]...)
	return out
}
