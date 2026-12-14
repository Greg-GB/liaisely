// SPDX-License-Identifier: AGPL-3.0-only

// doctor.go — the doctor verb: the toolset drift probe.
//
//	LOCAL mode (default, LIA-256): a read-only probe of the local
//		DB's schema state. Reports the schema version and the migration
//		state: a current DB is clean; an old DB names exactly which
//		migrations the next serve will apply. doctor NEVER migrates —
//		it opens the file read-only (store.SchemaVersionOf), so it is
//		safe to run next to a live board, and its answer is exactly
//		what the next serve does: apply the registered migrations to
//		the tip. It is a report, not a gate: both a current DB and an
//		old DB are healthy states, both exit 0; a missing or corrupt
//		file exits non-zero.
//
//	REMOTE mode (LIAISELY_URL set, M13, LIA-346): the toolset drift
//		gate. Fetches the server's public tool manifest
//		(GET /api/v1/manifest) and diffs it against the client
//		surfaces' installed tool lists (toolsets.go: the hermes
//		plugin, the CLI — the opencode surface) and prints, per
//		surface, the client's tool count vs the server's and the
//		named list of tools the client cannot call (plus tools the
//		server lacks, if the client is newer). Tools a surface
//		deliberately does not ship are exempt (the surface's
//		exemption map, toolsets.go — LIA-986): subtracted from the
//		diff, counted, and named in the report, so a documented
//		plugin-less tool is never drift. Exit 0 when every
//		selected surface is in sync, 1 when any drifts — so a cron
//		or a pre-work check can gate on it. No mutation surface:
//		the manifest is a public read, like /healthz.
//
//		--surface NAMES hermes | opencode (repeatable; default: all).
package cli

import (
	"flag"
	"fmt"
	"sort"
	"strings"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// cmdDoctor — local: one probe of the DB's schema state. Remote: the
// toolset drift gate against the server's manifest.
func (a *App) cmdDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDB, "local DB file")
	var surfaces stringSlice
	fs.Var(&surfaces, "surface", "client surface to diff (hermes | opencode; repeatable; default: all)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if a.EnvURL == "" {
		return a.doctorLocal(*dbPath)
	}
	return a.doctorRemote(surfaces)
}

// doctorLocal — the schema probe (LIA-256), unchanged.
func (a *App) doctorLocal(dbPath string) int {
	v, err := store.SchemaVersionOf(dbPath)
	if err != nil {
		return a.fail(err)
	}
	if v == store.SchemaVersion {
		fmt.Printf("schema: v%d — current, clean\n", v)
		return 0
	}
	fmt.Printf("schema: v%d of v%d — %d migration(s) pending (v%d..v%d); the next serve applies them\n",
		v, store.SchemaVersion, store.SchemaVersion-v, v+1, store.SchemaVersion)
	return 0
}

// doctorRemote — the toolset drift gate (M13, LIA-346). Exit 0 when
// every selected surface is in sync with the server's manifest, 1
// when any drifts; transport/server errors ride the canonical failure
// (a.fail).
func (a *App) doctorRemote(surfaces stringSlice) int {
	if err := a.open(defaultDB); err != nil {
		return a.fail(err)
	}
	r, ok := a.Svc.(*api.Remote)
	if !ok {
		return a.fail(model.Internalf("doctor: no remote client (LIAISELY_URL set but the service is not remote)"))
	}
	m, err := r.Manifest(ctx())
	if err != nil {
		return a.fail(err)
	}
	if m.Server == "" || len(m.Tools) == 0 {
		return a.fail(model.Internalf("doctor: empty manifest from the server (server=%q tools=%d)", m.Server, len(m.Tools)))
	}

	selected := clientSurfaces
	if len(surfaces) > 0 {
		selected = nil
		for _, want := range surfaces {
			found := false
			for _, s := range clientSurfaces {
				if s.name == want {
					selected = append(selected, s)
					found = true
					break
				}
			}
			if !found {
				a.failf(model.CodeBadRequest, "doctor: unknown --surface %q (hermes | opencode)", want)
				return 1
			}
		}
	}

	serverSet := make(map[string]bool, len(m.Tools))
	for _, t := range m.Tools {
		serverSet[t] = true
	}

	drift := false
	fmt.Printf("server %s — %d tools\n", m.Server, len(m.Tools))
	for _, s := range selected {
		clientSet := make(map[string]bool, len(s.tools))
		for _, t := range s.tools {
			clientSet[t] = true
		}
		// missing: on the server, not in the client (the client cannot
		// call it); extra: in the client, not on the server (the server
		// is older than the client). Tools in the surface's exemption
		// map are deliberate plugin-less choices (LIA-986): counted and
		// named in the report, never drift.
		var missing, extra []string
		exempt := 0
		for t := range serverSet {
			if clientSet[t] {
				continue
			}
			if _, ok := s.exempt[t]; ok {
				exempt++
				continue
			}
			missing = append(missing, t)
		}
		for t := range clientSet {
			if !serverSet[t] {
				extra = append(extra, t)
			}
		}
		sort.Strings(missing)
		sort.Strings(extra)
		exemptNote := ""
		if exempt > 0 {
			exemptNote = fmt.Sprintf(" (%d exempt)", exempt)
		}
		switch {
		case len(missing) == 0 && len(extra) == 0:
			fmt.Printf("%s: %d/%d — in sync%s\n", s.name, len(s.tools), len(m.Tools)-exempt, exemptNote)
		default:
			drift = true
			fmt.Printf("%s: %d/%d —", s.name, len(s.tools), len(m.Tools)-exempt)
			if len(missing) > 0 {
				fmt.Printf(" missing: %s", strings.Join(missing, ", "))
			}
			if len(extra) > 0 {
				fmt.Printf(" extra (server lacks): %s", strings.Join(extra, ", "))
			}
			if exemptNote != "" {
				fmt.Print(exemptNote)
			}
			fmt.Println()
		}
	}
	if drift {
		return 1
	}
	return 0
}
