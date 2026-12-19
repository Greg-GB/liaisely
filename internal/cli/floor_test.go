// SPDX-License-Identifier: AGPL-3.0-only

// floor_test.go — the per-package minimum coverage floor (M14,
// LIA-608): the standing bar's own check for the packages the PR-level
// delta gate (LIA-126, LIA-307) cannot protect — a delta floor is
// vacuous for a package that never regresses a touched file.
//
// The floors are the row's floor-set (mcp 40, cli 40, a2aserver 55,
// service 30) plus every other package at its measured value
// (2026-11-27, this branch) minus a modest 5pp headroom band — a floor
// is a floor, not a ceiling: it moves when the snapshot moves, by a
// reviewed change. The check re-measures each package with
// go test -coverprofile, one level deep: the inner measurement run
// carries LIA_COV_FLOOR_SKIP, so this test cannot re-measure itself.
package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// floors — package (by its internal/ basename) -> minimum statement
// coverage, in percent. The row's floor-set: mcp 40, cli 40,
// a2aserver 55, service 30. Every other package holds its measured
// value (2026-11-27, this branch) minus a modest 5pp headroom band —
// a floor is a floor, not a ceiling: it moves when the snapshot moves,
// by a reviewed change.
var floors = map[string]float64{
	"a2aserver": 55,
	"api":       70,
	"briefing":  95,
	"cli":       40,
	"cmd":       90,
	"digest":    92,
	"ghpoll":    79,
	"intent":    73,
	"llm":       84,
	"logic":     76,
	"markdown":  86,
	"metrics":   86,
	"model":     73,
	"mcp":       40,
	"otlp":      83,
	"ownerpush": 78,
	"pairing":   95,
	"query":     77,
	"report":    87,
	"resume":    82,
	"retention": 75,
	"scan":      82,
	"scope":     94,
	"service":   30,
	"store":     71,
	"summary":   95,
	"template":  92,
	"trailer":   95,
}

// pkgPaths maps a floor key to the go test package path (cmd lives at
// the repo root; the rest are internal/<key>). The dispatcher and its
// channels package are excluded from the untagged floor: they build
// only behind the dispatch tag (the tagged CI job measures them), and
// an untagged profile run cannot see them.
var pkgPaths = map[string]string{
	"cmd": "./cmd/liaisely",
}

// profileLine is one coverprofile record: file:startLine.col,endLine.col
// numStmts count.
var profileLineRe = regexp.MustCompile(`^(.+):\d+\.\d+,\d+\.\d+ (\d+) (\d+)$`)

// coveragePercent parses a go tool cover profile (the text format
// `go test -coverprofile` writes) into the package's statement
// coverage: the covered statements over the total. A statement block
// counts as covered when its count is > 0.
func coveragePercent(profile string) (float64, int, error) {
	total, covered := 0, 0
	for _, line := range strings.Split(profile, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "mode:") {
			continue
		}
		m := profileLineRe.FindStringSubmatch(line)
		if m == nil {
			return 0, 0, fmt.Errorf("unparseable coverprofile line: %q", line)
		}
		stmts, err := strconv.Atoi(m[2])
		if err != nil {
			return 0, 0, fmt.Errorf("bad statement count in %q: %v", line, err)
		}
		count, err := strconv.Atoi(m[3])
		if err != nil {
			return 0, 0, fmt.Errorf("bad count in %q: %v", line, err)
		}
		total += stmts
		if count > 0 {
			covered += stmts
		}
	}
	if total == 0 {
		return 0, 0, fmt.Errorf("empty coverprofile: no statements measured")
	}
	return 100.0 * float64(covered) / float64(total), total, nil
}

// checkFloor is the floor law, pure: got below floor is an error that
// names the package, the measured value, and the floor. The fixture
// pin (TestCoverageFloorLaw) exercises it both ways.
func checkFloor(pkg string, got, floor float64) error {
	if got < floor {
		return fmt.Errorf("coverage floor: %s at %.1f%% is below its floor %.1f%%", pkg, got, floor)
	}
	return nil
}

// repoRoot walks up from the test binary's working directory (the
// package's source dir) to the module root.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("cwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			t.Fatal("go.mod not found above the test working directory")
		}
		dir = up
	}
}

// measure runs the package's own tests with -coverprofile and parses
// the result. One level deep by construction: none of the measured
// packages imports this one, so the measurement cannot recurse. A
// measured-suite red is a red: no retry. The original one-retry
// existed to absorb load flakes in the measured suites — that flake was
// root-caused (patience budgets sized for an unloaded machine, fixed
// 2026-12-01), and a silent retry masks exactly the failures the bar
// exists to catch (the flake law: a red is root-caused, not re-run).
//
// A floor drop WITHOUT a red suite has one mechanism: the vacuous
// pass. A measured suite that passes under load while exercising
// nothing (the classic shape — start the producer, sleep, assert no
// side effect — when the producer never gets scheduled inside the
// window) keeps the suite green and silently drops the coverage of
// the paths that never ran. The 2026-12-19 bar transient (LIA-1219)
// was that class: the audit of the floored packages found exactly one
// such path — ownerpush's non-wake silence test, now a synchronous
// tick with a cursor-advance pin — and everything else measured is
// deterministic (pure logic) or fails loudly. A floor drop under load
// is a hunt for vacuous passes first, red suites second.
func measure(t *testing.T, pkg string) (float64, int) {
	t.Helper()
	dir, err := os.MkdirTemp("", "covfloor")
	if err != nil {
		t.Fatalf("tempdir: %v", err)
	}
	profile := filepath.Join(dir, "cover.out")
	target := "./internal/" + pkg + "/"
	if p, ok := pkgPaths[pkg]; ok {
		target = p
	}
	cmd := exec.Command("go", "test", "-coverprofile="+profile, "-count=1", target)
	cmd.Dir = repoRoot(t)
	cmd.Env = append(os.Environ(), "LIA_COV_FLOOR_SKIP=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		os.RemoveAll(dir)
		t.Fatalf("go test %s failed:\n%s", target, out)
	}
	raw, err := os.ReadFile(profile)
	os.RemoveAll(dir)
	if err != nil {
		t.Fatalf("read profile for %s: %v", pkg, err)
	}
	pct, total, err := coveragePercent(string(raw))
	if err != nil {
		t.Fatalf("parse profile for %s: %v", pkg, err)
	}
	return pct, total
}

// TestCoverageFloors — the floor itself, live: every floored package
// measured against its floor. This is the standing bar's machine check
// for the packages the delta gate cannot see.
func TestCoverageFloors(t *testing.T) {
	// Inner measurement run: the floor measures this package by
	// re-running its own tests; the re-run must not re-measure (one
	// level deep by construction).
	if os.Getenv("LIA_COV_FLOOR_SKIP") != "" {
		t.Skip("inner coverage measurement run")
	}
	for pkg, floor := range floors {
		pct, total := measure(t, pkg)
		t.Logf("coverage floor: %-12s %5.1f%% of %d statements (floor %d%%)", pkg, pct, total, int(floor))
		if err := checkFloor(pkg, pct, floor); err != nil {
			t.Errorf("%v", err)
		}
	}
}

// TestCoverageFloorLaw — the fixture pin: the floor law fails on a
// planted drop and passes on a held value, both sides. The fixture is
// a synthetic coverprofile (no measurement involved): two blocks of
// 10 statements, one covered (50%) against a floor of 40 (pass) and
// one uncovered (0%) against the same floor (must fail).
func TestCoverageFloorLaw(t *testing.T) {
	held := "mode: set\nexample/ok.go:1.1,2.2 10 1\nexample/ok.go:3.1,4.2 10 0\n"
	if got, total, err := coveragePercent(held); err != nil || total != 20 || got != 50 {
		t.Fatalf("held fixture: got %.1f%% of %d, err %v (want 50%% of 20)", got, total, err)
	}
	if err := checkFloor("held", 50, 40); err != nil {
		t.Fatalf("held fixture above the floor must pass: %v", err)
	}
	// The planted regression: the second block's coverage drops to 0 —
	// the floor must catch it.
	plant := "mode: set\nexample/regressed.go:1.1,2.2 10 0\nexample/regressed.go:3.1,4.2 10 0\n"
	if got, _, err := coveragePercent(plant); err != nil || got != 0 {
		t.Fatalf("planted fixture: got %.1f%%, err %v (want 0%%)", got, err)
	}
	if err := checkFloor("planted", 0, 40); err == nil {
		t.Fatal("planted regression below the floor must fail")
	}
}
