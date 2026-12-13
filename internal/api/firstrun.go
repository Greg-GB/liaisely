// SPDX-License-Identifier: AGPL-3.0-only

// firstrun.go — the first-run onboarding hint (M12, LIA-214): a serve
// deployment with zero registered agents prints one structured log record
// after the listening line, naming the pairing step with THIS deployment's
// URL. For an agent-first app the first run's own output is the onboarding:
// a fresh installer who follows the log reaches a paired agent without the
// manual. The hint must not nag: it fires only while the first-run
// condition holds (any registered agent turns it off), and it is evaluated
// once per startup — never re-emitted mid-run.
package api

import (
	"context"
	"net"
	"strings"

	"github.com/Greg-GB/liaisely/internal/store"
)

// firstRunHint returns the structured-log fields for the empty-deployment
// record, or nil when the first-run condition does not hold.
func (s *Server) firstRunHint(ctx context.Context) []any {
	agents, err := store.ListAgents(ctx, s.db)
	if err != nil || len(agents) > 0 {
		return nil
	}
	url := deploymentURL(s.cfg.Listen, s.cfg.BaseURL)
	return []any{
		"url", url,
		// The pairing step is the pair verb (LIA-211, on main): one
		// command prints the paste-ready block. The hint keeps THIS
		// deployment's URL inline — the installer reads the log, not the
		// pair output (the pre-pair-verb text was switched when LIA-211
		// merged, the recorded follow-up on LIA-214's thread).
		"pair", "liaisely pair <agent> (the shared token; prints the pairing block) — for this deployment: LIAISELY_URL=" + url + " LIAISELY_TOKEN=<printed once> LIAISELY_AGENT=<agent>",
		"doc", "docs/quickstart.md",
	}
}

// deploymentURL derives the installer-facing URL of a deployment from its
// listen address and explicit base URL:
//
//   - --base-url when set — the operator knows the external name; it wins.
//   - localhost for a loopback listen — the single-machine shape.
//   - the documented <board-host> placeholder otherwise — a wildcard or
//     network listen (the docker shape) has no external name the server
//     can know, and printing a real address would pin the log to one
//     machine (the repo's no-real-address law).
func deploymentURL(listen, baseURL string) string {
	if baseURL != "" {
		return strings.TrimRight(baseURL, "/")
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		return "http://<board-host>"
	}
	switch host {
	case "127.0.0.1", "localhost", "::1":
		return "http://localhost:" + port
	default:
		return "http://<board-host>:" + port
	}
}
