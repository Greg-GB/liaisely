// SPDX-License-Identifier: AGPL-3.0-only

// pair.go — the `liaisely pair` verb (M12, LIA-211): mint the agent's
// personal token AND print the self-contained pairing block — the text
// the human hands to their agent verbatim. The block carries everything
// a fresh agent needs: identity (the board URL, the personal token —
// printed exactly once, the agent name, the board key), how to set the
// client (env or config entry — both lines generic, no host-specific
// config assumed), the verification step (health, no token; then who),
// the loop and the law in a few lines, and the pointer to the full
// onboarding (docs/quickstart.md).
//
// Remote mode rides the same surface as `token add`: the SHARED/admin
// token (enforced server-side). Local mode talks to the DB file
// directly — no token; the block names the DB path instead.
//
// Single source: the block renders from pairing.Out through
// pairing.Prompt (internal/pairing, moved out of this file by
// LIA-212 so the board page's pair card can render the same source):
// the board page's "Pair your agent" card and the README example
// render from that same source, so the surfaces cannot drift (the
// LIA-52 installed-copy-drift law).
package cli

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/pairing"
	"github.com/Greg-GB/liaisely/internal/store"
)

// pairOut is the pair verb's value: the same fields in the human block
// (pairing.Prompt renders it) and in the --json variant. Remote mode:
// URL + token. Local mode: the DB path and NO token — filesystem access
// IS the credential there, so there is nothing to print-once to print.
// The type itself lives in internal/pairing (the one source the board
// page's pair card renders from, LIA-212).
type pairOut = pairing.Out

// remintRefusal is the refusal when name already holds a personal
// token. The store re-issues silently (SetAgentToken's ON CONFLICT DO
// UPDATE), and a re-mint would invalidate the running credential the
// agent is already using — pair refuses and names the escape: token
// revoke, then pair again.
func remintRefusal(agents []model.TokenInfo, name string) error {
	for _, ti := range agents {
		if ti.Agent == name && ti.HasToken {
			issued := "date unknown"
			if ti.IssuedAt != nil {
				issued = ti.IssuedAt.UTC().Format(time.RFC3339)
			}
			return model.New(model.CodeBadRequest,
				fmt.Sprintf("agent %q already holds a personal token (issued %s) — pair refuses to re-mint over it (a re-mint would silently invalidate the running credential): liaisely token revoke %q, then pair again", name, issued, name))
		}
	}
	return nil
}

// emitPair renders the value: the human block on stdout (the default)
// or the same fields as JSON (--json, for tooling).
func (a *App) emitPair(p pairOut, jsonOut bool) int {
	if jsonOut {
		return a.emit(p)
	}
	fmt.Fprintln(os.Stdout, pairing.Prompt(p))
	return 0
}

// cmdPair — `pair <agent>`: mint + print the self-contained pairing
// block. Remote mode requires the SHARED token (same surface as `token
// add`; the server refuses personal tokens with FORBIDDEN).
func (a *App) cmdPair(args []string) int {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (else $LIAISELY_BOARD, else the sole board)")
	jsonOut := fs.Bool("json", false, "machine output: the same fields as the block, as JSON")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		a.failf(model.CodeBadRequest, "usage: pair <agent>")
		return 1
	}
	agent := fs.Arg(0)

	if a.EnvURL != "" {
		cl := a.remoteTokenClient()
		if err := a.open(*db); err != nil {
			return a.fail(err)
		}
		key, err := a.resolveBoard(*board)
		if err != nil {
			return a.fail(err)
		}
		// Mode B (M12 #3, LIA-153): the per-board ownership ACL rides
		// the board parameter — on an owned board the caller must be
		// the owner account; the server enforces it (403 class).
		toks, err := cl.ListAgentTokens(ctx(), key)
		if err != nil {
			return a.fail(err)
		}
		if err := remintRefusal(toks, agent); err != nil {
			return a.fail(err)
		}
		res, err := cl.AddAgentToken(ctx(), agent, "", key)
		if err != nil {
			return a.fail(err)
		}
		return a.emitPair(pairOut{
			Agent: res.Agent, Board: key, Mode: "remote",
			URL: a.EnvURL, Token: res.Token, IssuedAt: res.IssuedAt,
		}, *jsonOut)
	}
	if err := a.openLocal(*db); err != nil {
		return a.fail(err)
	}
	defer a.local.Close()
	toks, err := store.ListAgentTokens(ctx(), a.local)
	if err != nil {
		a.failf(model.CodeInternal, "list tokens: %v", err)
		return 1
	}
	mtoks := make([]model.TokenInfo, 0, len(toks))
	for _, r := range toks {
		mtoks = append(mtoks, model.TokenInfo{Agent: r.Agent, HasToken: r.HasToken, IssuedAt: r.IssuedAt})
	}
	if err := remintRefusal(mtoks, agent); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	dbPath := *db
	if abs, aerr := filepath.Abs(*db); aerr == nil {
		dbPath = abs
	}
	return a.emitPair(pairOut{
		Agent: agent, Board: key, Mode: "local",
		DBPath: dbPath,
	}, *jsonOut)
}
