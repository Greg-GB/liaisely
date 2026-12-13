// SPDX-License-Identifier: AGPL-3.0-only

// Package docs embeds the repo's markdown docs into the binary where a
// face serves them without a checkout (the MCP onboarding and law
// resources, LIA-213 / LIA-916). The markdown file is the single source:
// what is embedded is the file itself — nothing generated or hand-maintained.
package docs

import _ "embed"

// Quickstart is docs/quickstart.md — the agent quickstart the
// liaisely://onboarding resource serves (board-agnostic, no identity).
//
//go:embed quickstart.md
var Quickstart string

// Law is docs/engine-law.md — the transition law in prose (roles, the
// legal-moves matrix, every guard and refusal code, claims/TTL/reaper,
// the operator's forced transition, the reflexes) the liaisely://law
// resource serves (LIA-916). Board-agnostic, no identity.
//
//go:embed engine-law.md
var Law string
