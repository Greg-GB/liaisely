// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Greg-GB/liaisely/skills"
)

// cmdSkill installs the repo's own skill.
// The binary is the installer: one step, no repo fetch, no network —
//
//	liaisely skill --out <your skills dir>/liaisely-usage
//
// writes the whole tree (the stamped SKILL.md plus references/ verbatim);
// bare `liaisely skill` still prints the stamped SKILL.md to stdout.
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
	outDir := fs.String("out", "", "write the skill tree (SKILL.md + references/) into DIR instead of stdout")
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
	if *outDir != "" {
		if err := writeSkillTree(*outDir, data, a.Version, skills.UsageFS()); err != nil {
			fmt.Fprintf(os.Stderr, "skill: %v\n", err)
			return 1
		}
		return 0
	}
	os.Stdout.Write(stampSkill(data, a.Version))
	return 0
}

// writeSkillTree installs the skill as a directory tree: the stamped
// SKILL.md plus every reference file verbatim. The stamp marks the
// serving binary; the references carry no stamp — the freshness check
// (stamp vs /healthz) reads SKILL.md alone. The tree FS is a parameter
// so tests can inject failure shapes without touching the disk.
func writeSkillTree(dir string, data []byte, version string, tree fs.FS) error {
	if err := os.MkdirAll(filepath.Join(dir, "references"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), stampSkill(data, version), 0o644); err != nil {
		return err
	}
	entries, err := fs.ReadDir(tree, "liaisely-usage/references")
	if err != nil {
		return err
	}
	for _, e := range entries {
		b, err := fs.ReadFile(tree, "liaisely-usage/references/"+e.Name())
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "references", e.Name()), b, 0o644); err != nil {
			return err
		}
	}
	return nil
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
