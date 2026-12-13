// SPDX-License-Identifier: AGPL-3.0-only

// Package skills embeds the repo's own skill files so the CLI can ship
// them inside the binary (LIA-216).
//
// The repo keeps a single copy of each skill: skills/<name>/SKILL.md.
// The skill IS the copy — nothing here rewrites it. The embed exists so
// any host can install the skill in one step, without fetching the repo:
//
//	liaisely skill > <your skills dir>/liaisely-usage/SKILL.md
package skills

import "embed"

// usage is the liaisely-usage skill, verbatim (frontmatter included).
//
//go:embed liaisely-usage/SKILL.md
var usage embed.FS

// Usage reads the liaisely-usage skill exactly as it sits in the repo.
// It errors if the file goes missing — the embed guarantees it cannot.
func Usage() ([]byte, error) {
	return usage.ReadFile("liaisely-usage/SKILL.md")
}
