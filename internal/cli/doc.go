// SPDX-License-Identifier: AGPL-3.0-only

// doc.go — the CLI face of the board-scoped document entity
// (docs/product-direction.md; phase 1, LIA-678, entity; phase 2,
// LIA-679, the reference and the faces). A document is a reference, not
// a work item: no claim, no status, no lifecycle — the verbs are the
// document's six engine operations plus the search (the task_search
// phrase law over title + body).
package cli

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
)

// docView is the CLI's document-envelope output (the document, nil once
// deleted, and its revision log).
type docView struct {
	Document  *model.Document          `json:"document,omitempty"`
	Revisions []model.DocumentRevision `json:"revisions,omitempty"`
}

// cmdDoc — `liaisely doc <subcommand>`.
func (a *App) cmdDoc(args []string) int {
	if len(args) == 0 {
		return a.usageFail("doc: need a subcommand (create|list|get|update|transfer|delete|search)")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "help", "--help", "-h":
		return a.routerHelp()
	case "create":
		return a.cmdDocCreate(rest)
	case "list":
		return a.cmdDocList(rest)
	case "get":
		return a.cmdDocGet(rest)
	case "update":
		return a.cmdDocUpdate(rest)
	case "transfer":
		return a.cmdDocTransfer(rest)
	case "delete":
		return a.cmdDocDelete(rest)
	case "search":
		return a.cmdDocSearch(rest)
	default:
		return a.usageFail("doc: unknown subcommand %q", sub)
	}
}

// cmdDocCreate — `doc create <title> --body <text> [--labels a,b]
// [--refs k1,k2] [--agent a]`. The creating agent becomes the owner
// (one writer).
func (a *App) cmdDocCreate(args []string) int {
	fs := flag.NewFlagSet("doc create", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	body := fs.String("body", "", "the document body — markdown (required)")
	labels := fs.String("labels", "", "comma-separated labels")
	refs := fs.String("refs", "", "comma-separated same-board task keys (validated at write)")
	agent := fs.String("agent", "", "acting agent identity (becomes the owner)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return a.usageFail("usage: doc create <title> --body <text> [--labels a,b] [--refs k1,k2] [--agent a]")
	}
	if *body == "" {
		return a.usageFail("doc create: --body is required (a document is a reference with content)")
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	doc, revs, err := a.Svc.CreateDocument(ctx(), key, model.DocumentSpec{
		Title:  fs.Arg(0),
		Body:   *body,
		Labels: splitList(*labels),
		Refs:   splitList(*refs),
	}, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(docView{Document: doc, Revisions: revs})
}

// cmdDocList — `doc list [--limit N] [--cursor N]`: the board's
// documents in creation order.
func (a *App) cmdDocList(args []string) int {
	fs := flag.NewFlagSet("doc list", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	limit := fs.Int("limit", 0, "page size (default 50, max 200)")
	cursor := fs.String("cursor", "", "page cursor (from next_cursor)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	cur := 0
	if *cursor != "" {
		cur, err = strconv.Atoi(*cursor)
		if err != nil {
			return a.fail(model.New(model.CodeBadRequest, "bad cursor "+*cursor))
		}
	}
	page, err := a.Svc.ListDocuments(ctx(), key, *limit, cur)
	if err != nil {
		return a.fail(err)
	}
	if page.NextCursor != nil {
		fmt.Fprintf(os.Stderr, "note: %d rows shown, more available — next page: --cursor %s --limit %d\n",
			len(page.Items), *page.NextCursor, effLimit(*limit))
	}
	return a.emit(page)
}

// cmdDocGet — `doc get <dockey>`: the document with its full revision
// log (the audit trail).
func (a *App) cmdDocGet(args []string) int {
	fs := flag.NewFlagSet("doc get", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return a.usageFail("usage: doc get <dockey>")
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	doc, revs, err := a.Svc.GetDocument(ctx(), key, fs.Arg(0))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(docView{Document: doc, Revisions: revs})
}

// cmdDocUpdate — `doc update <dockey> --title <t> --body <text>
// [--labels a,b] [--refs k1,k2] [--note n] [--version N] [--agent a]`:
// a full replace of title + body (the same body is the title-only
// revision — the sha keeps, the version bumps). Owner-only.
func (a *App) cmdDocUpdate(args []string) int {
	fs := flag.NewFlagSet("doc update", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	title := fs.String("title", "", "the new title (required — a full replace)")
	body := fs.String("body", "", "the new body — markdown (required)")
	labels := fs.String("labels", "", "comma-separated labels (full replace)")
	refs := fs.String("refs", "", "comma-separated same-board task keys (full replace, validated at write)")
	note := fs.String("note", "", "optional: the revision's note (a title-only revision is expected to carry one)")
	version := fs.Int("version", -1, "expected document version (optimistic concurrency)")
	agent := fs.String("agent", "", "acting agent identity (must be the owner)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return a.usageFail("usage: doc update <dockey> --title <t> --body <text> [--labels a,b] [--refs k1,k2] [--note n] [--version N] [--agent a]")
	}
	if *title == "" || *body == "" {
		return a.usageFail("doc update: --title and --body are required (a full replace)")
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	var v *int
	if *version >= 0 {
		vv := *version
		v = &vv
	}
	doc, revs, err := a.Svc.UpdateDocument(ctx(), key, fs.Arg(0), model.DocumentSpec{
		Title:  *title,
		Body:   *body,
		Labels: splitList(*labels),
		Refs:   splitList(*refs),
	}, *note, v, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(docView{Document: doc, Revisions: revs})
}

// cmdDocTransfer — `doc transfer <dockey> --to <agent> --note <text>
// [--agent a]`: the handover idiom as a recorded revision (the body's
// sha does not move). Owner-only.
func (a *App) cmdDocTransfer(args []string) int {
	fs := flag.NewFlagSet("doc transfer", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	to := fs.String("to", "", "successor agent name (a named agent)")
	note := fs.String("note", "", "the handover note: why the ownership is moving (required)")
	agent := fs.String("agent", "", "acting agent identity (must be the current owner)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return a.usageFail("usage: doc transfer <dockey> --to <agent> --note <text> [--agent a]")
	}
	if *to == "" || *note == "" {
		return a.usageFail("doc transfer: --to and --note are required")
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	doc, revs, err := a.Svc.TransferDocument(ctx(), key, fs.Arg(0), *to, *note, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(docView{Document: doc, Revisions: revs})
}

// cmdDocDelete — `doc delete <dockey> --note <text> [--agent a]`:
// deletion is a revision, never erasure (the row goes, the key is
// unusable afterwards, the body stays in the log). Owner-only.
func (a *App) cmdDocDelete(args []string) int {
	fs := flag.NewFlagSet("doc delete", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	note := fs.String("note", "", "the deletion note: the audit's why (required)")
	agent := fs.String("agent", "", "acting agent identity (must be the owner)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return a.usageFail("usage: doc delete <dockey> --note <text> [--agent a]")
	}
	if *note == "" {
		return a.usageFail("doc delete: --note is required (deletion is a revision — the note is the audit's why)")
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	rev, err := a.Svc.DeleteDocument(ctx(), key, fs.Arg(0), *note, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(map[string]any{"revision": rev})
}

// cmdDocSearch — `doc search <text> [--limit N] [--cursor N]`: full-text
// over title + body, the task_search phrase law (each whitespace-
// separated term matches as a phrase, all must match), BM25 ranked, ties
// by document id.
func (a *App) cmdDocSearch(args []string) int {
	fs := flag.NewFlagSet("doc search", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	limit := fs.Int("limit", 0, "page size (default 50, max 200)")
	cursor := fs.String("cursor", "", "page cursor (from next_cursor)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return a.usageFail("usage: doc search <text> — whitespace-separated terms, all must match")
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	cur := 0
	if *cursor != "" {
		cur, err = strconv.Atoi(*cursor)
		if err != nil {
			return a.fail(model.New(model.CodeBadRequest, "bad cursor "+*cursor))
		}
	}
	page, err := a.Svc.SearchDocuments(ctx(), key, strings.TrimSpace(fs.Arg(0)), *limit, cur)
	if err != nil {
		return a.fail(err)
	}
	if page.NextCursor != nil {
		fmt.Fprintf(os.Stderr, "note: %d rows shown, more available — next page: --cursor %s --limit %d\n",
			len(page.Items), *page.NextCursor, effLimit(*limit))
	}
	return a.emit(page)
}

// splitList — a comma-separated list as a slice (empty = nil: the
// document's empty list, not a list containing an empty string).
func splitList(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// effLimit — the effective page size for the truncation hint (the
// engine's clamps, the cmdTaskList precedent).
func effLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	if limit > 200 {
		return 200
	}
	return limit
}
