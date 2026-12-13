// SPDX-License-Identifier: AGPL-3.0-only

// report.go — the time-series report CLI surface (LIA-247):
//
//	report [--db PATH] [--board KEY] [--since DUR] [--json]
//
// The deterministic rollup is the output: per-done-task lead/cycle,
// p50/p90 per agent and board, done count per day (throughput), the
// oldest waiting row. No LLM by law (the report is the numbers, not a
// prose layer): --json is the machine output, the text mode the fixed
// line set.
//
// --since defaults to 0 (all history): the duration percentiles need
// the completions to be meaningful, and a narrow default window would
// answer "no data" where the owner asked "how is the board moving?".
// The window selects which completions count; each counted task's times
// are measured against its full history.
package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/report"
)

func (a *App) cmdReport(args []string) int {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (default: the single board)")
	since := fs.String("since", "0", "window: 0 = all history (default), a Go duration, Nd days, or Nw weeks")
	jsonOut := fs.Bool("json", false, "machine output: the deterministic report as JSON")
	forecast := fs.Bool("forecast", false, "add the completion forecast (the seeded Monte Carlo projection of the finish date)")
	fcWindow := fs.String("forecast-window", "28d", "the forecast's own window (default 28d; 0 is refused — a rate needs a finite window)")
	seed := fs.Uint("seed", 1, "the forecast's mulberry32 seed (recorded in the output)")
	includeBacklog := fs.Bool("include-backlog", false, "count the backlog into the forecast's W (the decision pool is not a commitment by default)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("report: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	d, err := parseRetention(*since)
	if err != nil {
		a.failf(model.CodeBadRequest, "report: --since: %v", err)
		return 1
	}
	d2, err := parseRetention(*fcWindow)
	if err != nil {
		a.failf(model.CodeBadRequest, "report: --forecast-window: %v", err)
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}

	ctx, cancel := context.WithTimeout(ctx(), 90*time.Second)
	defer cancel()
	b, err := a.Svc.GetBoard(ctx, key)
	if err != nil {
		return a.fail(err)
	}
	if b.Workflow == nil {
		a.failf(model.CodeBadRequest, "board %s has no workflow", key)
		return 1
	}
	tasks, err := listAllTasks(a, key)
	if err != nil {
		return a.fail(err)
	}
	events, err := listAllEvents(a, key)
	if err != nil {
		return a.fail(err)
	}

	now := time.Now().UTC()
	window := report.Window{Until: now}
	if d > 0 {
		s := now.Add(-d)
		window.Since = &s
	}
	r := report.Compose(key, b.Workflow, tasks, events, window)

	var fc *report.Forecast
	if *forecast {
		// The forecast's own window (default 28d): independent of the
		// report's window — "all" is poison for a rate, so an unbounded
		// --forecast-window is a named refusal, not a number.
		fcw, err := forecastWindow(now, d2)
		if err != nil {
			a.failf(model.CodeBadRequest, "report: --forecast-window: %v", err)
			return 1
		}
		fcReport := report.Compose(key, b.Workflow, tasks, events, fcw)
		f := report.ComposeForecast(key, fcReport.DonePerDay, workFromTasks(b.Workflow, tasks), *includeBacklog, report.ForecastConfig{
			Window: fcw,
			Seed:   uint32(*seed),
			Trials: 10000,
		})
		fc = &f
	}

	if *jsonOut {
		// --json is the machine surface: the report (plus the forecast
		// when asked), exactly, with no LLM call in the path (the
		// deterministic law).
		if fc != nil {
			a.emit(reportForecastOut{Report: r, Forecast: *fc})
			return 0
		}
		a.emit(r)
		return 0
	}
	fmt.Fprintln(os.Stdout, r.Text())
	if fc != nil {
		fmt.Fprintln(os.Stdout)
		fmt.Fprintln(os.Stdout, fc.Text())
	}
	return 0
}

// reportForecastOut — the --forecast --json shape: the report and the
// forecast side by side. Without --forecast, --json is the report
// alone, byte-identical to before.
type reportForecastOut struct {
	Report   report.Report   `json:"report"`
	Forecast report.Forecast `json:"forecast"`
}

// workFromTasks — the forecast's W breakdown by status role (the
// committed flow: ready + active + review + blocked; the backlog — the
// start role — is counted only when the caller opts in). A task in an
// unknown status is skipped (the workflow is the source of truth).
func workFromTasks(wf *model.Workflow, tasks []model.Task) report.Work {
	var w report.Work
	for i := range tasks {
		t := tasks[i]
		st, ok := wf.Status(t.Status)
		if !ok {
			continue
		}
		switch st.Role {
		case model.RoleReady:
			w.Ready++
		case model.RoleActive:
			w.Active++
		case model.RoleReview:
			w.Review++
		case model.RoleBlocked:
			w.Blocked++
			for _, l := range t.Labels {
				if l == "ops" {
					w.BlockedOps++
					break
				}
			}
		case model.RoleStart:
			w.Backlog++
		}
	}
	return w
}

// forecastWindow — the forecast's window from its duration. The rate
// divides by the day count, and the web mirror (forecastOf) reads
// exactly `days` calendar days ending at the window's end (the
// cross-language parity law) — so the window is in WHOLE days: Since
// sits at the UTC midnight of the oldest of them, and the buckets, the
// numerator, and the divisor all count the same d full days. A
// duration that is not a whole number of days has no day grid: a named
// refusal, not a number. A zero duration is the unbounded window —
// ComposeForecast refuses it (the rate needs a finite window).
func forecastWindow(now time.Time, d time.Duration) (report.Window, error) {
	w := report.Window{Until: now}
	if d <= 0 {
		return w, nil
	}
	if d%(24*time.Hour) != 0 {
		return report.Window{}, fmt.Errorf("the forecast window is in whole days (e.g. 28d); %v is not a whole number of days", d)
	}
	s := now.AddDate(0, 0, 1-int(d.Hours()/24))
	s = time.Date(s.UTC().Year(), s.UTC().Month(), s.UTC().Day(), 0, 0, 0, 0, time.UTC)
	w.Since = &s
	return w, nil
}
