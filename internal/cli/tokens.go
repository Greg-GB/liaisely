// SPDX-License-Identifier: AGPL-3.0-only

// tokens.go — the `liaisely token` command (plan M6 §4.3, D3): per-agent
// token management.
//
//	liaisely token add <agent> [--db PATH]    mint (printed exactly once)
//	liaisely token list [--db PATH]           token state of all agents
//	liaisely token revoke <agent> [--db PATH] clear the personal token
//
// Remote mode requires the SHARED token (enforced server-side: a caller on
// a personal token gets FORBIDDEN). In local mode the CLI talks to the DB
// file directly — filesystem access IS admin there — so no credential is
// involved.
package cli

import (
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

func (a *App) cmdToken(args []string) int {
	if len(args) == 0 {
		return a.usageFail("token: need a subcommand (add|list|revoke|new)")
	}
	switch args[0] {
	case "help", "--help", "-h":
		return a.routerHelp()
	case "add":
		return a.cmdTokenAdd(args[1:])
	case "list":
		return a.cmdTokenList(args[1:])
	case "revoke":
		return a.cmdTokenRevoke(args[1:])
	case "new":
		return a.cmdTokenNew(args[1:])
	default:
		return a.usageFail("token: unknown subcommand %q (want add|list|revoke|new)", args[0])
	}
}

// tokenListOut is the list output: one row per registered agent.
type tokenListOut struct {
	Items []model.TokenInfo `json:"items"`
}

// remoteTokenClient builds the REST client for token management. The
// bearer token must be the shared one in remote mode (the server refuses
// personal tokens with FORBIDDEN); identity rides the usual LIAISELY_AGENT.
func (a *App) remoteTokenClient() *api.Remote {
	return api.NewRemote(a.EnvURL, os.Getenv("LIAISELY_TOKEN"), a.Agent)
}

// openLocalForToken opens the local-mode DB and returns it; the --db flag
// is interleaved in the remaining args like every other command.
func (a *App) openLocalForToken(name string, args []string) (*store.DB, error) {
	dbPath := defaultDB
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.StringVar(&dbPath, "db", defaultDB, "local DB file")
	if err := parseInterleaved(fs, args); err != nil {
		return nil, err
	}
	if err := a.openLocal(dbPath); err != nil {
		return nil, err
	}
	return a.local, nil
}

// cmdTokenAdd — `token add <agent>`: mint, print once, store the hash.
// Flags parse before the positional is read: `--help` must print the usage
// and exit 0, not mint a token named "--help".
func (a *App) cmdTokenAdd(args []string) int {
	fs := flag.NewFlagSet("token add", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	kind := fs.String("kind", "",
		"principal kind (LIA-282): agent | operator, set explicitly; empty (the default) is the kindless mint — an existing row's kind is preserved, a new row defaults to agent (a kindless mint never revokes a grant, LIA-531)")
	board := fs.String("board", "",
		"target board of the mode B ownership ACL (M12 #3, LIA-153): an owned board admits only its owner; absent = the mode A call (local mode ignores the flag)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		a.failf(model.CodeBadRequest, "usage: token add <agent>")
		return 1
	}
	agent := fs.Arg(0)
	if a.EnvURL != "" {
		res, err := a.remoteTokenClient().AddAgentToken(ctx(), agent, *kind, *board)
		if err != nil {
			return a.fail(err)
		}
		return a.emit(res)
	}
	if err := a.openLocal(*db); err != nil {
		return a.fail(err)
	}
	defer a.local.Close()
	token, err := store.MintToken()
	if err != nil {
		a.failf(model.CodeInternal, "mint token: %v", err)
		return 1
	}
	info, err := store.SetAgentToken(ctx(), a.local, agent, *kind, token, time.Now())
	if err != nil {
		a.failf(model.CodeInternal, "store token: %v", err)
		return 1
	}
	return a.emit(model.TokenResult{Agent: info.Agent, Kind: info.Kind, Token: token, IssuedAt: info.IssuedAt})
}

// cmdTokenList — `token list`: the token state of every registered agent.
func (a *App) cmdTokenList(args []string) int {
	fs := flag.NewFlagSet("token list", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "",
		"target board of the mode B ownership ACL (M12 #3, LIA-153): an owned board admits only its owner; absent = the mode A call")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	var (
		items []model.TokenInfo
		err   error
	)
	if a.EnvURL != "" {
		items, err = a.remoteTokenClient().ListAgentTokens(ctx(), *board)
	} else {
		if err := a.openLocal(*db); err != nil {
			return a.fail(err)
		}
		defer a.local.Close()
		var rows []store.TokenInfo
		rows, err = store.ListAgentTokens(ctx(), a.local)
		items = make([]model.TokenInfo, 0, len(rows))
		for _, r := range rows {
			items = append(items, model.TokenInfo{Agent: r.Agent, Kind: r.Kind, HasToken: r.HasToken, IssuedAt: r.IssuedAt})
		}
	}
	if err != nil {
		a.failf(model.CodeInternal, "list tokens: %v", err)
		return 1
	}
	return a.emit(tokenListOut{Items: items})
}

// cmdTokenRevoke — `token revoke <agent>`. Flags parse before the
// positional is read, as in cmdTokenAdd.
func (a *App) cmdTokenRevoke(args []string) int {
	fs := flag.NewFlagSet("token revoke", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "",
		"target board of the mode B ownership ACL (M12 #3, LIA-153): an owned board admits only its owner; absent = the mode A call (local mode ignores the flag)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		a.failf(model.CodeBadRequest, "usage: token revoke <agent>")
		return 1
	}
	agent := fs.Arg(0)
	out := struct {
		Agent   string `json:"agent"`
		Revoked bool   `json:"revoked"`
	}{agent, true}
	if a.EnvURL != "" {
		if err := a.remoteTokenClient().RevokeAgentToken(ctx(), agent, *board); err != nil {
			return a.fail(err)
		}
		return a.emit(out)
	}
	if err := a.openLocal(*db); err != nil {
		return a.fail(err)
	}
	defer a.local.Close()
	ok, err := store.RevokeAgentToken(ctx(), a.local, agent)
	if err != nil {
		a.failf(model.CodeInternal, "revoke token: %v", err)
		return 1
	}
	if !ok {
		a.failf(model.CodeNotFound, "no such agent: %s", agent)
		return 2
	}
	return a.emit(out)
}

// cmdTokenNew — `token new`: print a fresh bootstrap (shared) token —
// 32 random bytes, hex, no lia_ prefix (that marks a personal token).
// Nothing is stored: the operator passes it to serve --token once.
func (a *App) cmdTokenNew(args []string) int {
	fs := flag.NewFlagSet("token new", flag.ContinueOnError)
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		a.failf(model.CodeInternal, "token new: %v", err)
		return 1
	}
	fmt.Println(hex.EncodeToString(b))
	return 0
}
