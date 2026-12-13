// SPDX-License-Identifier: AGPL-3.0-only

// health.go — the board health probe (LIA-465, docs/engine-features.md).
// One read with a verdict: five checks, each ok|degraded, verdict
// healthy|degraded. The probe is read-only — it writes no board state
// (no task, event, agent, or fact row); the only state it touches is
// its own clock.
package logic

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/retention"
	"github.com/Greg-GB/liaisely/internal/store"
)

// Health runs the board health probe: one read, a verdict, per-check
// detail. A check never returns a message — Status is the class,
// Detail is a fixed shape per check (a count, an age, or the offending
// value).
func (c *Core) BoardHealth(ctx context.Context, board string) (*model.HealthReport, error) {
	// The board must exist (a probe for an unknown board is a 404, not
	// a verdict).
	if _, err := c.GetBoard(ctx, board); err != nil {
		return nil, err
	}
	rep := &model.HealthReport{Board: board}
	add := func(name, status, detail string) {
		rep.Checks = append(rep.Checks, model.HealthCheck{Name: name, Status: status, Detail: detail})
	}

	// 1. db-integrity — PRAGMA quick_check (the LIA-255 class, at
	// runtime): a corrupt page degrades the whole board.
	if err := c.db.IntegrityCheck(ctx); err != nil {
		add(model.HealthCheckDBIntegrity, model.HealthDegraded, err.Error())
	} else {
		add(model.HealthCheckDBIntegrity, model.HealthOK, "quick_check clean")
	}

	// 2. event-log — the archive-aware gapless law (retention.Verify,
	// the M5/M6 "1..N" gate extended across the hot/archive boundary):
	// every seq 1..max exists exactly once (hot or non-pruned archive),
	// every manifest verifies, and the seq high-water counter matches
	// the tail. A violation returns an error naming it.
	if rep, err := retention.Verify(ctx, c.db, board); err != nil {
		add(model.HealthCheckEventLog, model.HealthDegraded, err.Error())
	} else {
		add(model.HealthCheckEventLog, model.HealthOK,
			fmt.Sprintf("1..%d gapless (hot %d, archived %d, %d archive(s))",
				rep.Max, rep.Hot, rep.Archived, rep.Archives))
	}

	// 3. reaper — the last successful tick within 2x its cadence.
	// 0 = never ticked (local CLI core, or serve < one cadence old):
	// not a failure — the lazy reap still runs inside write txs.
	if last := c.lastReap.Load(); last == 0 {
		add(model.HealthCheckReaper, model.HealthOK, "no tick yet (no serve goroutine, or fresh serve)")
	} else {
		age := c.clock.Now().UTC().Sub(time.Unix(0, last))
		if age <= 2*ReapInterval {
			add(model.HealthCheckReaper, model.HealthOK, fmt.Sprintf("last tick %s ago (cadence %s)", humanDur(age), ReapInterval))
		} else {
			add(model.HealthCheckReaper, model.HealthDegraded,
				fmt.Sprintf("last tick %s ago (cadence %s) — claims stop lapsing", humanDur(age), ReapInterval))
		}
	}

	// 4. retention — the effective window (board-level in SECONDS,
	// M13 LIA-338; 0 inherits the server flag, a Go duration) vs the
	// oldest hot event. 0 effective = compaction off = nothing to be
	// behind.
	b, err := c.GetBoard(ctx, board)
	if err != nil {
		return nil, err
	}
	window := time.Duration(b.Retention) * time.Second
	if window <= 0 {
		window = c.retentionDefault
	}
	if window <= 0 {
		add(model.HealthCheckRetention, model.HealthOK, "off (no window set)")
	} else {
		oldest, found, err := store.OldestEventAt(ctx, c.db)
		if err != nil {
			add(model.HealthCheckRetention, model.HealthDegraded, err.Error())
		} else if !found {
			add(model.HealthCheckRetention, model.HealthOK, "empty log")
		} else {
			age := c.clock.Now().UTC().Sub(oldest)
			if age <= window {
				add(model.HealthCheckRetention, model.HealthOK,
					fmt.Sprintf("oldest event %s ago (window %s)", humanDur(age), window))
			} else {
				add(model.HealthCheckRetention, model.HealthDegraded,
					fmt.Sprintf("oldest event %s ago, window %s — compaction behind", humanDur(age), window))
			}
		}
	}

	// 5. liveness — the roster summary; degradation is the one state
	// that is bad NOW: a dead agent holding a claim (a zombie claim —
	// the reaper frees it within a tick, the probe says so now). A
	// plain stale touch (nothing held) is the roster's narrative.
	agents, err := c.WhoBoard(ctx, board)
	if err != nil {
		add(model.HealthCheckLiveness, model.HealthDegraded, err.Error())
	} else {
		var (
			active, parked, idle, dead int
			zombies                    []string
		)
		for _, a := range agents {
			switch a.State {
			case AgentStateActive:
				active++
			case AgentStateParked:
				parked++
			case AgentStateIdle:
				idle++
			case AgentStateDead:
				dead++
			}
			if a.State == AgentStateDead && a.HeldTask != nil {
				zombies = append(zombies, *a.HeldTask)
			}
		}
		detail := fmt.Sprintf("active %d, parked %d, idle %d, dead %d", active, parked, idle, dead)
		if len(zombies) > 0 {
			add(model.HealthCheckLiveness, model.HealthDegraded, detail+
				fmt.Sprintf(" — dead holding: %v (zombie claims; the reaper frees them within a tick)", zombies))
		} else {
			add(model.HealthCheckLiveness, model.HealthOK, detail)
		}
	}

	// 6. version-lag — the deploy marker: the binary's build
	// commit vs the main SHA the deploy step recorded (the
	// LIAISELY_MAIN_REF env — the server never learns main itself; the
	// marker is set at deploy, the LIAISELY_OTEL precedent). A lag is a
	// deployment degradation: the board serves an old binary whose
	// behavior may not match the main the team reads.
	status, detail := c.versionLag()
	add(model.HealthCheckVersionLag, status, detail)

	for _, chk := range rep.Checks {
		if chk.Status == model.HealthDegraded {
			rep.Verdict = model.HealthVerdictDegraded
			return rep, nil
		}
	}
	rep.Verdict = model.HealthVerdictHealthy
	return rep, nil
}

// shaRe is the git-SHA shape the version-lag law speaks: 12–40 hex
// chars (the repo's stamp convention is 12; a full 40-char SHA is the
// same commit). Lowercase only — the comparison normalizes.
var shaRe = regexp.MustCompile(`^[0-9a-f]{12,40}$`)

// buildSHA extracts the verifiable commit from a build identity:
// "dev" → "" (a build with no VCS information — the marker cannot be
// checked); "4e1593d1a2b3" → itself; "v0.1.0+4e1593d1a2b3" → the part
// after the release tag's "+" (release CI stamps the tag prefix);
// a trailing "-dirty" is stripped (a dirty build's COMMIT is still
// that commit). A result that is not a 12–40 hex SHA is "".
func buildSHA(v string) string {
	s := strings.TrimSpace(v)
	if i := strings.LastIndex(s, "+"); i >= 0 {
		s = s[i+1:]
	}
	s = strings.TrimSuffix(s, "-dirty")
	if shaRe.MatchString(s) {
		return s
	}
	return ""
}

// versionLag is the probe's version-lag check, as a
// (status, detail) pair. The law, fail-closed at the check (a marker
// the probe cannot verify degrades; it never fails the serve):
//   - no marker (the deploy step recorded none) → ok, "no marker";
//   - a marker that is not a 12–40 hex SHA (a typo, a "-dirty" — a
//     dirty deploy is an operator error, not a ref) → degraded;
//   - a build identity with no verifiable commit ("dev", an
//     unstamped build) beside a marker → degraded: the comparison
//     cannot run, and an unverifiable binary IS the lag the marker
//     exists to name;
//   - the build's commit (first 12 hex) == the marker's → ok;
//   - otherwise → degraded: the deployment lags main.
func (c *Core) versionLag() (string, string) {
	marker := strings.ToLower(strings.TrimSpace(c.mainRef))
	if marker == "" {
		return model.HealthOK, "no marker (the deploy step recorded no LIAISELY_MAIN_REF)"
	}
	if !shaRe.MatchString(marker) {
		return model.HealthDegraded, fmt.Sprintf(
			"malformed main ref %q (want a 12–40 hex git SHA — a dirty deploy is an operator error)", c.mainRef)
	}
	bsha := buildSHA(c.version)
	if bsha == "" {
		return model.HealthDegraded, fmt.Sprintf(
			"build %q carries no verifiable commit — the main ref %s cannot be checked (stamp the build with the main SHA)", c.version, marker[:12])
	}
	if len(bsha) >= 12 && len(marker) >= 12 && bsha[:12] == marker[:12] {
		return model.HealthOK, fmt.Sprintf("build %s is at main ref %s", c.version, marker[:12])
	}
	return model.HealthDegraded, fmt.Sprintf(
		"build %s lags main ref %s — redeploy from green main", c.version, marker[:12])
}

// humanDur renders a duration for a Detail string (the fixed shape: an
// age). Minutes below an hour, hours below a day, days above.
func humanDur(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%.0fm", d.Minutes())
	case d < 24*time.Hour:
		return fmt.Sprintf("%.1fh", d.Hours())
	default:
		return fmt.Sprintf("%.1fd", d.Hours()/24)
	}
}
