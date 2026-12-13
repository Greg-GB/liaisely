// SPDX-License-Identifier: AGPL-3.0-only

// agents.go — the `liaisely agent` command (plan M7 §4.1, D0): capability
// registry management.
//
//	liaisely agent set <name> --cap go,review   set the capability set
//	liaisely agent show <name>                  one agent from the roster
//
//	liaisely agent delete <name>             delete the agent row (D5)
//
// Remote mode requires the SHARED token (enforced server-side: a personal
// token gets FORBIDDEN). Local mode talks to the DB file directly —
// filesystem access IS admin there — mirroring the token commands.
package cli

import (
	"flag"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

func (a *App) cmdAgent(args []string) int {
	if len(args) == 0 {
		return a.usageFail("agent: need a subcommand (set|show|delete)")
	}
	switch args[0] {
	case "help", "--help", "-h":
		return a.routerHelp()
	case "set":
		return a.cmdAgentSet(args[1:])
	case "show":
		return a.cmdAgentShow(args[1:])
	case "delete":
		return a.cmdAgentDelete(args[1:])
	default:
		return a.usageFail("agent: unknown subcommand %q%s", args[0], suggestSub(args[0], []string{"set", "show", "delete"}))
	}
}

// cmdAgentDelete — `agent delete <name>` (plan M7 §4.6, D5): delete an
// agent row (and its personal token, which lives on the row). Refused
// with CONFLICT while the agent is alive (M6 P4 liveness window) or
// holds a live claim; NOT_FOUND when never registered. Local mode
// checks liveness against the same logic.LivenessWindow the roster
// uses; remote mode requires the shared token.
func (a *App) cmdAgentDelete(args []string) int {
	fs := flag.NewFlagSet("agent delete", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		a.failf(model.CodeBadRequest, "usage: agent delete <name>")
		return 1
	}
	name := fs.Arg(0)
	if a.EnvURL != "" {
		if err := a.remoteTokenClient().DeleteAgent(ctx(), name); err != nil {
			return a.fail(err)
		}
		return 0
	}
	if err := a.openLocal(*db); err != nil {
		return a.fail(err)
	}
	defer a.local.Close()
	if err := store.DeleteAgentChecked(ctx(), a.local, name, time.Now(), logic.LivenessWindow, "cli"); err != nil {
		return a.fail(err)
	}
	return 0
}

// parseCaps splits a comma-separated capability list.
func parseCaps(v string) []string {
	var out []string
	for _, c := range strings.Split(v, ",") {
		if c != "" {
			out = append(out, c)
		}
	}
	return out
}

// cmdAgentSet — `agent set <name> --cap go,review [--role reviewer]`:
// set the capability set (required — the D0 law: the body always sets
// it) and, when --role is given, the role set (normalized here in local
// mode, the same model.NormalizeRoles the API uses; remote mode
// normalizes server-side, including the closed-vocabulary law).
func (a *App) cmdAgentSet(args []string) int {
	fs := flag.NewFlagSet("agent set", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	capFlag := fs.String("cap", "", "comma-separated capabilities (required)")
	roleFlag := fs.String("role", "", "comma-separated roles (optional; vocabulary: developer, reviewer)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		a.failf(model.CodeBadRequest, "usage: agent set <name> --cap go,review [--role reviewer]")
		return 1
	}
	name := fs.Arg(0)
	caps, err := model.NormalizeCapabilities(parseCaps(*capFlag))
	if err != nil {
		a.failf(model.CodeBadRequest, "capabilities: %v", err)
		return 1
	}
	var roles []string
	if *roleFlag != "" {
		if roles, err = model.NormalizeRoles(parseCaps(*roleFlag)); err != nil {
			a.failf(model.CodeBadRequest, "roles: %v", err)
			return 1
		}
	}
	if a.EnvURL != "" {
		out, err := a.remoteTokenClient().PatchAgentCapabilities(ctx(), name, caps, roles)
		if err != nil {
			return a.fail(err)
		}
		return a.emit(out)
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	if err := store.SetAgentCapabilities(ctx(), a.local, name, caps, time.Now()); err != nil {
		a.failf(model.CodeInternal, "set capabilities: %v", err)
		return 1
	}
	if roles != nil {
		if err := store.SetAgentRoles(ctx(), a.local, name, roles, time.Now()); err != nil {
			a.failf(model.CodeInternal, "set roles: %v", err)
			return 1
		}
	}
	row, err := store.GetAgent(ctx(), a.local, name)
	if err != nil {
		a.failf(model.CodeInternal, "load agent: %v", err)
		return 1
	}
	return a.emit(agentRowToModel(row))
}

// cmdAgentShow — `agent show <name>`: one agent from the roster (both
// modes list and filter: the REST face has no single-agent GET — `who` is
// the roster route).
func (a *App) cmdAgentShow(args []string) int {
	fs := flag.NewFlagSet("agent show", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		a.failf(model.CodeBadRequest, "usage: agent show <name>")
		return 1
	}
	name := fs.Arg(0)
	var row *store.AgentRow
	if a.EnvURL != "" {
		agents, err := a.remoteTokenClient().Who(ctx())
		if err != nil {
			return a.fail(err)
		}
		for _, ag := range agents {
			if ag.Name == name {
				row = &store.AgentRow{Name: ag.Name, Capabilities: ag.Capabilities, Roles: ag.Roles, FirstSeen: ag.FirstSeen, LastSeen: ag.LastSeen}
				break
			}
		}
	} else {
		if err := a.open(*db); err != nil {
			return a.fail(err)
		}
		var oerr error
		row, oerr = store.GetAgent(ctx(), a.local, name)
		if oerr != nil {
			a.failf(model.CodeInternal, "get agent: %v", oerr)
			return 1
		}
	}
	if row == nil {
		a.failf(model.CodeNotFound, "no such agent: %s", name)
		return 2
	}
	return a.emit(agentRowToModel(row))
}

// agentRowToModel renders a store row as the wire agent shape. Alive is
// derived against the same window the engine uses (local mode only: the
// remote path already carries the server's derivation).
func agentRowToModel(row *store.AgentRow) model.Agent {
	return model.Agent{
		Name:         row.Name,
		Capabilities: row.Capabilities,
		Roles:        row.Roles,
		FirstSeen:    row.FirstSeen,
		LastSeen:     row.LastSeen,
		Alive:        time.Since(row.LastSeen) <= logic.LivenessWindow,
	}
}
