// SPDX-License-Identifier: AGPL-3.0-only

// accounts.go — the `liaisely account` command (M12 #3, LIA-153, mode
// B): the owner/operator principal surface.
//
//	liaisely account add <name>              create (token printed exactly once)
//	liaisely account list                    account state + owned boards
//	liaisely account revoke <name>           clear the account's token
//	liaisely account delete <name>           remove (refused while it owns boards)
//
// Remote mode is the operator's bootstrap surface: the SHARED token
// (enforced server-side — a locked personal or account token gets
// FORBIDDEN). Local mode talks to the DB file directly — filesystem
// access IS admin there — so no credential is involved (the token
// verbs' pattern).
package cli

import (
	"flag"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

func (a *App) cmdAccount(args []string) int {
	if len(args) == 0 {
		return a.usageFail("account: need a subcommand (add|list|revoke|delete)")
	}
	switch args[0] {
	case "help", "--help", "-h":
		return a.routerHelp()
	case "add":
		return a.cmdAccountAdd(args[1:])
	case "list":
		return a.cmdAccountList(args[1:])
	case "revoke":
		return a.cmdAccountRevoke(args[1:])
	case "delete":
		return a.cmdAccountDelete(args[1:])
	default:
		return a.usageFail("account: unknown subcommand %q%s", args[0], suggestSub(args[0], []string{"add", "list", "revoke", "delete"}))
	}
}

// accountListOut is the list output: one row per account.
type accountListOut struct {
	Items []model.Account `json:"items"`
}

// toModelAccount maps the store row to the wire model (one source for
// both modes, so the shapes cannot drift).
func toModelAccount(row store.AccountInfo) model.Account {
	return model.Account{
		Name: row.Name, HasToken: row.HasToken, IssuedAt: row.IssuedAt,
		CreatedAt: row.CreatedAt, Boards: row.Boards,
	}
}

// cmdAccountAdd — `account add <name>`: create, print the token once.
func (a *App) cmdAccountAdd(args []string) int {
	fs := flag.NewFlagSet("account add", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		a.failf(model.CodeBadRequest, "usage: account add <name>")
		return 1
	}
	name := fs.Arg(0)
	if a.EnvURL != "" {
		res, err := a.remoteTokenClient().CreateAccount(ctx(), name)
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
	info, err := store.CreateAccount(ctx(), a.local, name, token, time.Now())
	if err != nil {
		a.failf(model.CodeInternal, "create account: %v", err)
		return 1
	}
	return a.emit(model.AccountResult{Name: info.Name, Token: token, CreatedAt: info.CreatedAt})
}

// cmdAccountList — `account list`: the account state + owned boards.
func (a *App) cmdAccountList(args []string) int {
	var items []model.Account
	if a.EnvURL != "" {
		var err error
		items, err = a.remoteTokenClient().ListAccounts(ctx())
		if err != nil {
			a.failf(model.CodeInternal, "list accounts: %v", err)
			return 1
		}
	} else {
		db, err := a.openLocalForToken("account list", args)
		if err != nil {
			return a.fail(err)
		}
		defer db.Close()
		rows, err := store.ListAccounts(ctx(), db)
		if err != nil {
			a.failf(model.CodeInternal, "list accounts: %v", err)
			return 1
		}
		items = make([]model.Account, 0, len(rows))
		for _, r := range rows {
			items = append(items, toModelAccount(r))
		}
	}
	return a.emit(accountListOut{Items: items})
}

// cmdAccountRevoke — `account revoke <name>`: clear the account's token.
func (a *App) cmdAccountRevoke(args []string) int {
	fs := flag.NewFlagSet("account revoke", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		a.failf(model.CodeBadRequest, "usage: account revoke <name>")
		return 1
	}
	name := fs.Arg(0)
	if a.EnvURL != "" {
		if err := a.remoteTokenClient().RevokeAccountToken(ctx(), name); err != nil {
			return a.fail(err)
		}
		return a.emit(struct {
			Name    string `json:"name"`
			Revoked bool   `json:"revoked"`
		}{name, true})
	}
	if err := a.openLocal(*db); err != nil {
		return a.fail(err)
	}
	defer a.local.Close()
	ok, err := store.RevokeAccountToken(ctx(), a.local, name)
	if err != nil {
		a.failf(model.CodeInternal, "revoke account token: %v", err)
		return 1
	}
	if !ok {
		a.failf(model.CodeNotFound, "no such account: %s", name)
		return 2
	}
	return a.emit(struct {
		Name    string `json:"name"`
		Revoked bool   `json:"revoked"`
	}{name, true})
}

// cmdAccountDelete — `account delete <name>`: remove the account (the
// server refuses with CONFLICT while it owns boards).
func (a *App) cmdAccountDelete(args []string) int {
	fs := flag.NewFlagSet("account delete", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		a.failf(model.CodeBadRequest, "usage: account delete <name>")
		return 1
	}
	name := fs.Arg(0)
	if a.EnvURL != "" {
		if err := a.remoteTokenClient().DeleteAccount(ctx(), name); err != nil {
			return a.fail(err)
		}
		return a.emit(struct {
			Name    string `json:"name"`
			Deleted bool   `json:"deleted"`
		}{name, true})
	}
	if err := a.openLocal(*db); err != nil {
		return a.fail(err)
	}
	defer a.local.Close()
	if !store.IsAccount(ctx(), a.local, name) {
		// The wire face returns 404 for a never-registered account;
		// the local path mirrors it (the store's delete is a no-op
		// on a missing row).
		a.failf(model.CodeNotFound, "account %s is not registered", name)
		return 2
	}
	if err := store.DeleteAccount(ctx(), a.local, name); err != nil {
		// The store's refusal is the ownership refusal (the same
		// surface the server routes through); anything else is a
		// genuine store error.
		if strings.Contains(err.Error(), "owns board(s)") {
			a.failf(model.CodeConflict, "%v", err)
			return 4
		}
		a.failf(model.CodeInternal, "%v", err)
		return 1
	}
	return a.emit(struct {
		Name    string `json:"name"`
		Deleted bool   `json:"deleted"`
	}{name, true})
}
