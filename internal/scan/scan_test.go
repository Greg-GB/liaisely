// SPDX-License-Identifier: AGPL-3.0-only

// scan_test.go — pins the credential-leak scanner (M11, LIA-125):
//
//   - the pattern table: every planted leak in testdata/scan/leaks is
//     detected at the exact file:line, with the exemptions OFF, so a
//     fixture or pattern change cannot silently blind a class;
//   - the clean set: zero findings (exemptions OFF, over the non-test
//     files — the _test.go carve-out is pinned separately);
//   - the gate's exemptions: the repo's own fixture tree (testdata/)
//     and *_test.go files are exempt file-wide — the gate must pass on
//     its own fixtures;
//   - the file selection: git mode (what a push exposes) and the
//     non-git walk + minimal .gitignore;
//   - the units: Mask (no secret echo), Shannon, the entropy
//     discriminators.
package scan

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fixtureDir is the planted fixture tree, relative to this file.
const fixtureDir = "testdata/scan"

// leakFiles lists the planted-leak fixture files (sorted by walk).
func leakFiles(t *testing.T) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(filepath.Join(fixtureDir, "leaks"), func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk leaks: %v", err)
	}
	return out
}

// cleanFiles lists the clean-set fixture files EXCEPT *_test.go (that
// file pins the test-file exemption and would fire with the exemptions
// off).
func cleanFiles(t *testing.T) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(filepath.Join(fixtureDir, "clean"), func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && !strings.HasSuffix(p, "_test.go") {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk clean: %v", err)
	}
	return out
}

// findingKey renders a finding as "base:line pattern" for set comparison.
func findingKey(f Finding) string {
	return filepath.Base(f.Path) + ":" + strconv.Itoa(f.Line) + " " + f.Pattern
}

// TestPlantedLeaks — every planted leak is detected at the exact
// file:line, and only the expected findings fire (exemptions OFF, so
// the pattern table itself is pinned, not the allowances).
func TestPlantedLeaks(t *testing.T) {
	var wantKeys []string
	for _, line := range []string{
		"aws.env:1 aws-access-key",
		"high-entropy.conf:1 high-entropy",
		"jwt.txt:1 jwt",
		"planted_in_test.go:8 aws-access-key",
		"private-key-rsa.pem:1 private-key",
		"private-key-ssh.pem:1 private-key",
	} {
		wantKeys = append(wantKeys, line)
	}

	hits, err := scanFiles(leakFiles(t), exemptions{})
	if err != nil {
		t.Fatalf("scanFiles: %v", err)
	}
	got := map[string]bool{}
	for _, f := range hits {
		got[findingKey(f)] = true
	}
	if len(got) != len(wantKeys) {
		t.Fatalf("got %d findings, want %d:\n%s", len(got), len(wantKeys), dumpKeys(got))
	}
	for _, k := range wantKeys {
		if !got[k] {
			t.Fatalf("missing finding %q in:\n%s", k, dumpKeys(got))
		}
	}

	// The secret-echo check: no full planted value round-trips through
	// the findings (only the masked preview).
	secrets := []string{
		"AKIAQRAAAAAAAAAAAA11", // aws.env
		"AKIAQRAAAAAAAAAAAA22", // planted_in_test.go
		"K9mX2vQ7pL4nR8wT3yB6cF1dH5jG0aZsUe",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJsb2JlcnRoIn0.c2VjcmV0c2VjcmV0c2VjcmV0",
		"-----BEGIN RSA PRIVATE",
		"-----BEGIN OPENSSH",
	}
	for _, f := range hits {
		for _, s := range secrets {
			if strings.Contains(f.Masked, s) {
				t.Fatalf("finding %s masks %q but echoes the secret", findingKey(f), f.Masked)
			}
		}
	}
}

func dumpKeys(m map[string]bool) string {
	var b []string
	for k := range m {
		b = append(b, "  "+k)
	}
	return strings.Join(b, "\n")
}

// TestCleanSet — the clean-set fixtures (the shapes the scanner must
// NOT fire on: hex SHAs, placeholders, loopback URLs) produce zero
// findings with the exemptions off.
func TestCleanSet(t *testing.T) {
	hits, err := scanFiles(cleanFiles(t), exemptions{})
	if err != nil {
		t.Fatalf("scanFiles: %v", err)
	}
	for _, f := range hits {
		t.Fatalf("unexpected finding on the clean set: %s (%s)", findingKey(f), f.Masked)
	}
}

// TestGateExemptions — the gate's configuration (testdata/ and
// *_test.go exempt file-wide) must pass on the scanner's own fixture
// tree: the planted leaks are fixture data, not live content. This is
// what keeps the standing bar green in this very repo.
func TestGateExemptions(t *testing.T) {
	var all []string
	all = append(all, leakFiles(t)...)
	all = append(all, cleanFiles(t)...)
	// and the clean-set test file, which WOULD fire with the
	// exemptions off (it pins the carve-out):
	all = append(all, filepath.Join(fixtureDir, "clean", "fixtures_test.go"))

	hits, err := scanFiles(all, gateExemptions)
	if err != nil {
		t.Fatalf("scanFiles: %v", err)
	}
	for _, f := range hits {
		t.Fatalf("gate exemption leak: %s (%s)", findingKey(f), f.Masked)
	}
}

// TestTestFileExemption — isolates the *_test.go carve-out (not the
// testdata/ one): a test file outside any testdata/ directory is
// exempt under the gate's exemptions, and detected without them.
func TestTestFileExemption(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "thing_test.go")
	const secret = "Q7kP2mX9vL4nR8wT3yB6cF1dH5jG0aZsUeMn"
	if err := os.WriteFile(f, []byte("package x\n\nconst k = \""+secret+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hits, err := scanFiles([]string{f}, gateExemptions)
	if err != nil {
		t.Fatalf("gate: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("gate exemptions: *_test.go must be exempt, got %s", findingKey(hits[0]))
	}
	hits, err = scanFiles([]string{f}, exemptions{})
	if err != nil {
		t.Fatalf("no exemptions: %v", err)
	}
	if len(hits) != 1 || hits[0].Pattern != "high-entropy" {
		t.Fatalf("exemptions off: want the high-entropy finding, got %+v", hits)
	}
}

// TestMask — the masked preview: first 4 chars + the length, never the
// value.
func TestMask(t *testing.T) {
	if got := Mask("AKIAQRAAAAAAAAAAAA11"); got != "AKIA…(20)" {
		t.Fatalf("Mask(20-char key) = %q, want AKIA…(20)", got)
	}
	if got := Mask("abc"); got != "abc…(3)" {
		t.Fatalf("Mask(short) = %q, want abc…(3)", got)
	}
}

// TestShannon — the entropy unit: uniform over two symbols is 1 bit,
// a single repeated symbol is 0.
func TestShannon(t *testing.T) {
	if e := Shannon("abababab"); e < 0.999 || e > 1.001 {
		t.Fatalf("Shannon(abababab) = %v, want 1.0", e)
	}
	if e := Shannon("aaaa"); e != 0 {
		t.Fatalf("Shannon(aaaa) = %v, want 0", e)
	}
}

// TestEntropyDiscriminators — the two discriminators keep the
// high-entropy class quiet on ordinary content:
//
//   - a 40-char hex SHA: only 2 character classes → never fires;
//   - a 40-char random-looking mixed string: fires;
//   - a same-case identifier, whatever its length: never fires.
func TestEntropyDiscriminators(t *testing.T) {
	if isHighEntropy("9f86d081884c7d659a2feaa0c55ad015a3bf4f1b") {
		t.Fatal("40-char hex SHA must not fire (2 classes, < 4.3 bits)")
	}
	if isHighEntropy("da20d20bb617") {
		t.Fatal("short stamp must not fire (< 24 chars)")
	}
	if isHighEntropy("thisisaverylongidentifiernamesample") {
		t.Fatal("same-case identifier must not fire (1 class)")
	}
	if !isHighEntropy("K9mX2vQ7pL4nR8wT3yB6cF1dH5jG0aZsUe") {
		t.Fatal("32-char mixed random token must fire")
	}
}

// TestWalkIgnore — the non-git walk + the minimal .gitignore:
// directory rules, base-name rules at any depth, anchoring, and
// negation (the last matching rule wins).
func TestWalkIgnore(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(".gitignore", "# comment line\n\nout/\n*.log\n!keep.log\n/rooted\nanydepth\n")
	mustWrite("out/build.log", "x")
	mustWrite("keep.log", "x")
	mustWrite("drop.log", "x")
	mustWrite("sub/anydepth", "x")
	mustWrite("rooted", "x")
	mustWrite("sub2/rooted", "x")
	mustWrite("README.md", "x")

	files, err := Files(dir)
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	got := relSet(t, dir, files)
	want := map[string]bool{
		".gitignore":  true,
		"keep.log":    true, // re-included by !keep.log (last rule wins)
		"sub2/rooted": true,
		"README.md":   true,
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", sorted(got), sorted(want))
	}
	for k := range want {
		if !got[k] {
			t.Fatalf("missing %q in %v", k, sorted(got))
		}
	}
	for _, gone := range []string{"out/build.log", "drop.log", "sub/anydepth", "rooted"} {
		if got[gone] {
			t.Fatalf("%q must be ignored", gone)
		}
	}
}

// relSet maps the walked files to slash relative paths.
func relSet(t *testing.T, dir string, files []string) map[string]bool {
	t.Helper()
	out := make(map[string]bool, len(files))
	for _, f := range files {
		rel, rerr := filepath.Rel(dir, f)
		if rerr != nil {
			t.Fatal(rerr)
		}
		out[filepath.ToSlash(rel)] = true
	}
	return out
}

func sorted(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// TestGitFiles — in a git worktree, Files returns exactly what a push
// would expose: the tracked files + the untracked non-ignored ones.
func TestGitFiles(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = scrubGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	mustWrite := func(rel, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(".gitignore", "ignored.txt\n")
	mustWrite("tracked.txt", "x")
	mustWrite("untracked.txt", "x")
	mustWrite("ignored.txt", "x")

	git("init", "-q")
	git("add", ".gitignore", "tracked.txt")
	git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "init")

	files, err := Files(dir)
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	got := relSet(t, dir, files)
	if len(got) != 3 || !got[".gitignore"] || !got["tracked.txt"] || !got["untracked.txt"] {
		t.Fatalf("got %v, want {.gitignore tracked.txt untracked.txt}", sorted(got))
	}
}

// TestScanMissingFile — a missing file is an error: the gate cannot
// pass silently over a hole.
func TestScanMissingFile(t *testing.T) {
	if _, err := scanFiles([]string{filepath.Join(t.TempDir(), "nope.txt")}, exemptions{}); err == nil {
		t.Fatal("missing file: want an error, got nil")
	}
}

// TestScanIgnoreManifest — the recorded-decisions manifest for the
// high-entropy class: a listed file is exempt, an unlisted one still
// fires, the key-shape table takes no manifest exemptions (a real key
// shape is a leak in a listed file), and a malformed manifest fails
// loudly (a broken manifest must not silently re-open the noise).
func TestScanIgnoreManifest(t *testing.T) {
	const secret = "K9mX2vQ7pL4nR8wT3yB6cF1dH5jG0aZsUe"
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("scanignore", "listed.txt  # a recorded decision: fixture-like data, not a credential\nkeylisted.txt  # another decision\n")
	mustWrite("listed.txt", "value = \""+secret+"\"\n")
	mustWrite("other.txt", "value = \""+secret+"\"\n")
	mustWrite("keylisted.txt", "key = AKIAQRAAAAAAAAAAAA66\n")

	// Listed high-entropy: exempt.
	hits, n, err := scanRoot(dir, []string{filepath.Join(dir, "listed.txt")})
	if err != nil {
		t.Fatalf("scanRoot: %v", err)
	}
	if n != 1 || len(hits) != 0 {
		t.Fatalf("listed.txt: want the high-entropy exemption, got %+v", hits)
	}
	// Unlisted high-entropy: still fires.
	hits, _, err = scanRoot(dir, []string{filepath.Join(dir, "other.txt")})
	if err != nil {
		t.Fatalf("scanRoot: %v", err)
	}
	if len(hits) != 1 || hits[0].Pattern != "high-entropy" {
		t.Fatalf("other.txt: want the high-entropy finding, got %+v", hits)
	}
	// Key shape in a listed file: still fires — the manifest exempts
	// the judgment class only.
	hits, _, err = scanRoot(dir, []string{filepath.Join(dir, "keylisted.txt")})
	if err != nil {
		t.Fatalf("scanRoot: %v", err)
	}
	if len(hits) != 1 || hits[0].Pattern != "aws-access-key" {
		t.Fatalf("keylisted.txt: the key shape must fire, got %+v", hits)
	}
}

// TestScanIgnoreMalformed — an entry without a reason is an error:
// the decision is the point, and a manifest that cannot record it must
// fail the gate, not pass it.
func TestScanIgnoreMalformed(t *testing.T) {
	dir := t.TempDir()
	for _, bad := range []string{
		"noshereason\n",              // no ' # reason'
		"emptyreason.txt  # \n",      // empty reason
		"# comment\nok.txt # fine\n", // fine — must NOT error
	} {
		if err := os.WriteFile(filepath.Join(dir, "scanignore"), []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := LoadScanIgnore(dir)
		if strings.Contains(bad, "ok.txt") {
			if err != nil {
				t.Fatalf("well-formed manifest: %v", err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("malformed manifest %q: want an error, got nil", bad)
		}
	}
	// A missing manifest is the empty manifest, not an error.
	empty := t.TempDir()
	ig, err := LoadScanIgnore(empty)
	if err != nil || len(ig) != 0 {
		t.Fatalf("missing manifest: ig=%v err=%v, want empty and nil", ig, err)
	}
}

// TestScanIgnoreGitToplevel — in a worktree, the manifest is found at
// the git toplevel even when the scan is rooted in a subdirectory,
// and its patterns are toplevel-relative.
func TestScanIgnoreGitToplevel(t *testing.T) {
	const secret = "Q7kP2mX9vL4nR8wT3yB6cF1dH5jG0aZsUeMn"
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = scrubGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("scanignore", "sub/listed.txt # a recorded decision\n")
	mustWrite("sub/listed.txt", "value = \""+secret+"\"\n")
	mustWrite("sub/other.txt", "value = \""+secret+"\"\n")
	git("init", "-q")
	git("add", "scanignore")
	git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "init")

	sub := filepath.Join(dir, "sub")
	hits, _, err := Scan(sub)
	if err != nil {
		t.Fatalf("Scan(sub): %v", err)
	}
	// The manifest (at the toplevel) exempts sub/listed.txt; the
	// unlisted sibling still fires.
	var got []string
	for _, f := range hits {
		got = append(got, filepath.Base(f.Path))
	}
	if len(got) != 1 || got[0] != "other.txt" {
		t.Fatalf("want only other.txt to fire (the manifest is toplevel-relative), got %v", got)
	}
}

// TestBinarySkipped — a binary file (NUL in the head) is skipped: no
// finding, no error.
func TestBinarySkipped(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "bin.dat")
	if err := os.WriteFile(f, []byte{0x00, 0x01, 'A', 'K', 'I', 'A', 0x00}, 0o644); err != nil {
		t.Fatal(err)
	}
	hits, err := scanFiles([]string{f}, exemptions{})
	if err != nil {
		t.Fatalf("binary: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("binary file must be skipped, got %+v", hits)
	}
}
