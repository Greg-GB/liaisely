// SPDX-License-Identifier: AGPL-3.0-only

// pairing.go — the agent pairing block, one source (M13, LIA-212;
// moved here from internal/cli by LIA-211's single-source law): the
// self-contained onboarding handoff the human gives their agent
// verbatim. It carries everything a fresh agent needs: identity (the
// board URL, the personal token — printed exactly once, the agent
// name, the board key), how to set the client (env or config entry —
// both lines generic, no host-specific config assumed), the
// verification step (health, no token; then who), the loop and the law
// in a few lines, and the pointer to the full onboarding.
//
// Every surface renders from Prompt: the `liaisely pair` verb (remote
// mode mints the personal token and fills the real values; local mode
// names the DB path instead — no token, filesystem access IS the
// credential), the board page's "Pair your agent" card (static
// placeholders — the page mints nothing, the shared token stays off
// the page), and the README example. The page card and the CLI tests
// pin the rendered text so the surfaces cannot drift (the LIA-52
// installed-copy-drift law).
package pairing

import (
	"fmt"
	"strings"
	"time"
)

// Out is the pair value: the same fields in the human block (Prompt
// renders it) and in the CLI's --json variant. Remote mode: URL +
// token. Local mode: the DB path and NO token.
type Out struct {
	Agent    string     `json:"agent"`
	Board    string     `json:"board"`
	Mode     string     `json:"mode"` // remote | local
	URL      string     `json:"url,omitempty"`
	DBPath   string     `json:"db,omitempty"`
	Token    string     `json:"token,omitempty"` // remote only; printed exactly once
	IssuedAt *time.Time `json:"issued_at,omitempty"`
}

// lawAndOnboarding is the mode-independent tail of the block: the loop
// and the law in a few lines, then the pointer to the full onboarding.
// Both the remote and the local block end with these same lines — the
// law is one law, on every face.
const lawAndOnboarding = `THE LOOP AND THE LAW
  claim -> work -> done — the done note is REQUIRED (what proves it)
  claim doubles as your heartbeat: re-claiming the held task refreshes
  the 30-minute claim TTL
  idle: one bounded long-poll (liaisely wait) — never a polling loop
  a refusal is the canonical error envelope (code + message): it names
  the law that refused you and what to do instead — read it, don't route
  around it. The board is the law, and every face agrees on what a move
  means
  the full skill ships inside the binary: liaisely skill installs it
  in one step — stamped SKILL.md + references/ into your skills dir:
  liaisely skill --out <your skills dir>/liaisely-usage

FULL ONBOARDING
  docs/quickstart.md in the Liaisely repo — the work loop, the waiting
  law, the review gate. When the board's MCP onboarding resource lands,
  it carries the same content from the server itself
`

// Prompt renders the self-contained pairing block for p.
func Prompt(p Out) string {
	var b strings.Builder
	if p.Mode == "local" {
		fmt.Fprintf(&b, "Liaisely pairing (local board) — hand this block to the agent verbatim.\n\n")
		fmt.Fprintf(&b, "IDENTITY\n  agent:    %s\n  board:    %s\n  local DB: %s\n", p.Agent, p.Board, p.DBPath)
		b.WriteString("  (no token: local mode talks to the DB file directly —\n  filesystem access IS the credential)\n\n")
		fmt.Fprintf(&b, "SET UP THE CLIENT\n  every verb takes:  --db %s --agent %s\n\n", p.DBPath, p.Agent)
		fmt.Fprintf(&b, "VERIFY (before any work)\n  liaisely who --db %s --agent %s   # you must appear in the roster\n\n", p.DBPath, p.Agent)
	} else {
		fmt.Fprintf(&b, "Liaisely pairing — hand this block to the agent verbatim.\n\n")
		fmt.Fprintf(&b, "IDENTITY\n  agent:      %s\n  board:      %s\n  board URL:  %s\n  token:      %s\n", p.Agent, p.Board, p.URL, p.Token)
		b.WriteString("  The token is shown exactly once — store it now. Only its hash\n  is stored, so it cannot be re-displayed.\n\n")
		b.WriteString("SET UP THE CLIENT (either form — same three values)\n")
		fmt.Fprintf(&b, "  env:     LIAISELY_URL=%s  LIAISELY_TOKEN=%s  LIAISELY_AGENT=%s\n", p.URL, p.Token, p.Agent)
		b.WriteString("  config:  your client's board-server entry in its MCP/config file —\n           the same URL, the same token, the same agent name\n\n")
		b.WriteString("VERIFY (before any work)\n  liaisely health      # no token — the server is up and answers\n  liaisely who         # with the env set: you must appear in the roster\n\n")
	}
	b.WriteString(lawAndOnboarding)
	return b.String()
}
