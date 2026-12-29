// SPDX-License-Identifier: AGPL-3.0-only

// Package skills embeds the repo's own skill files so the CLI can ship
// them inside the binary (LIA-216).
//
// The repo keeps a single copy of each skill: skills/<name>/ — the
// SKILL.md plus its references/ tree.
// The skill IS the copy — nothing here rewrites it. The embed exists so
// any host can install the skill in one step, without fetching the repo:
//
//	liaisely skill --out <your skills dir>/liaisely-usage
package skills

import (
	"embed"
	"io/fs"
)

// usage is the liaisely-usage skill tree, verbatim (frontmatter and
// references included).
//
//go:embed liaisely-usage
var usage embed.FS

// Usage reads the liaisely-usage skill exactly as it sits in the repo.
// It errors if the file goes missing — the embed guarantees it cannot.
func Usage() ([]byte, error) {
	return usage.ReadFile("liaisely-usage/SKILL.md")
}

// UsageFS returns the whole embedded skill tree, so a host can install
// the SKILL.md and its references/ in one step. The layout is the repo's:
// "liaisely-usage/SKILL.md" and "liaisely-usage/references/<name>".
func UsageFS() fs.FS {
	return usage
}
