// SPDX-License-Identifier: AGPL-3.0-only

// note.go — the CLI face of the board-scoped note entity
// (docs/engine-features.md, LIA-748). A note is an engine-authored,
// append-only record of a done task: the face is the two reads
// (list/get) — there is no write verb, because the provenance law
// (the note is written by the board actor inside the done move's
// transaction) admits no writer at any face.
package cli

import (
	"flag"
	"fmt"
	"os"
	"strconv"

	"github.com/Greg-GB/liaisely/internal/model"
)

// noteView is the CLI's note-envelope output.
type noteView struct {
	Note *model.Note `json:"note,omitempty"`
}

// cmdNote — `liaisely note <subcommand>`.
func (a *App) cmdNote(args []string) int {
	if len(args) == 0 {
		return a.usageFail("note: need a subcommand (list|get)")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "help", "--help", "-h":
		return a.routerHelp()
	case "list":
		return a.cmdNoteList(rest)
	case "get":
		return a.cmdNoteGet(rest)
	default:
		return a.usageFail("note: unknown subcommand %q", sub)
	}
}

// cmdNoteList — `note list [--limit N] [--cursor N]`: the board's
// notes in creation order (one per done task, ever).
func (a *App) cmdNoteList(args []string) int {
	fs := flag.NewFlagSet("note list", flag.ContinueOnError)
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
	page, err := a.Svc.ListNotes(ctx(), key, *limit, cur)
	if err != nil {
		return a.fail(err)
	}
	if page.NextCursor != nil {
		fmt.Fprintf(os.Stderr, "note: %d rows shown, more available — next page: --cursor %s --limit %d\n",
			len(page.Items), *page.NextCursor, effLimit(*limit))
	}
	return a.emit(page)
}

// cmdNoteGet — `note get <notekey>`: the note (the sha pin is
// re-verified on the read — a drift is a named refusal).
func (a *App) cmdNoteGet(args []string) int {
	fs := flag.NewFlagSet("note get", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return a.usageFail("usage: note get <notekey>")
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	note, err := a.Svc.GetNote(ctx(), key, fs.Arg(0))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(noteView{Note: note})
}
