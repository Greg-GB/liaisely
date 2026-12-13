// SPDX-License-Identifier: AGPL-3.0-only

// Package scan — the credential-leak scanner (M11, LIA-125,
// docs/llm-surfaces.md §2 fear 1): the AGENTS.md pre-push grep
// recipes promoted from agent discipline to a program — a gate is a
// program: reviewed once, applied to everything. Hand-rolled, stdlib
// only (the no-new-dependencies bar).
//
// The law:
//   - the scanner scans what a push would expose: in a git worktree,
//     the tracked files + the untracked non-ignored ones (git's own
//     file selection — the same surface the AGENTS.md recipes read via
//     git grep); outside git, the tree minus .git and the root
//     .gitignore;
//   - the pattern table (the key shapes): private-key blocks, AWS-style
//     access keys, JWTs — plus a high-entropy string detector. The
//     AGENTS.md grep recipes stay the why (and the judgment surface);
//     the table is the program;
//   - a hit is a finding, not a verdict: the gate fails the bar (the
//     command exits 1), but a borderline hit gets a deliberate
//     decision — the recipe's law, carried into the PR body;
//   - findings never echo the secret: each finding carries file:line,
//     the pattern name, and a masked preview (first 4 chars + length)
//     — a leak must not round-trip through the scanner's own output;
//   - the gate honors the recipe's allowances: *_test.go throwaway
//     fixtures are exempt in full (they grant nothing — the AGENTS.md
//     carve-out), and any testdata/ path segment is exempt by
//     convention — fixture content (the scanner's own planted fixtures
//     included) is fixture data, not live content. The pattern table
//     itself is pinned by the tests with the exemptions OFF, so a
//     fixture change cannot silently blind a class.
package scan

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Finding is one hit: where, which class, and a masked preview of the
// matched value (never the value itself — see the law above).
type Finding struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Pattern string `json:"pattern"`
	Masked  string `json:"masked"`
}

type pattern struct {
	name string
	re   *regexp.Regexp
}

// patterns is the key-shape table: the AGENTS.md fear-catch as reviewed
// code. Each entry fires per line (one finding per pattern per line);
// the matched value is masked in the finding.
var patterns = []pattern{
	// A PEM private-key block header — RSA, EC, DSA, OPENSSH, PGP,
	// ENCRYPTED: the "PRIVATE KEY" core with optional qualifier words.
	{"private-key", regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )?PRIVATE KEY-----`)},
	// AWS-style access key IDs: AKIA (long-term), ASIA (temporary /
	// STS), ABIA / ACCA (service-specific shapes).
	{"aws-access-key", regexp.MustCompile(`\b(?:AKIA|ASIA|ABIA|ACCA)[0-9A-Z]{16}\b`)},
	// A JWT: three base64url segments, header starting eyJ (= {").
	{"jwt", regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{6,}\b`)},
}

// The high-entropy class (the fourth key shape): a long run of
// token-ish characters that is genuinely random-looking. The two
// discriminators keep the class quiet on ordinary content:
//   - entropy ≥ 4.3 bits/char: identifiers, hashes of short alphabets
//     (hex ≤ 4.0), and URL paths fall under the threshold;
//   - ≥ 3 of the 4 character classes (upper, lower, digit, other):
//     a hex SHA (2 classes) or a same-case identifier cannot fire,
//     whatever its length.
const (
	entropyMinLen     = 24
	entropyMinBits    = 4.3
	entropyMinClasses = 3
)

var entropyTokenRE = regexp.MustCompile(`[A-Za-z0-9+/=_-]{24,}`)

// Mask renders a matched value as a preview without re-printing the
// secret: the first 4 chars + the length. A human can judge the shape
// and size from the line context; the value itself does not round-trip
// through logs, PR bodies, or the event stream.
func Mask(s string) string {
	head := s
	if len(s) > 4 {
		head = s[:4]
	}
	return head + "…(" + fmt.Sprint(len(s)) + ")"
}

// Shannon is the Shannon entropy in bits per rune.
func Shannon(s string) float64 {
	freq := make(map[rune]float64, len(s))
	for _, r := range s {
		freq[r]++
	}
	n := float64(len(s))
	e := 0.0
	for _, f := range freq {
		p := f / n
		e -= p * math.Log2(p)
	}
	return e
}

// charClasses counts the distinct character classes present (lower,
// upper, digit, other).
func charClasses(s string) int {
	var lo, up, dig, other bool
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			lo = true
		case r >= 'A' && r <= 'Z':
			up = true
		case r >= '0' && r <= '9':
			dig = true
		default:
			other = true
		}
	}
	n := 0
	for _, b := range []bool{lo, up, dig, other} {
		if b {
			n++
		}
	}
	return n
}

// isHighEntropy reports whether the token is a high-entropy key-shaped
// string (the third-and-better classes and the entropy threshold, above).
func isHighEntropy(tok string) bool {
	if len(tok) < entropyMinLen || charClasses(tok) < entropyMinClasses {
		return false
	}
	return Shannon(tok) >= entropyMinBits
}

// testdataInPath reports whether the path passes through a testdata
// directory — the fixture convention: fixture content (planted leaks
// included) is data for tests, not live content, and is exempt from
// every class.
func testdataInPath(path string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(path), "/") {
		if seg == "testdata" {
			return true
		}
	}
	return false
}

// Files lists the files a push from root would expose: in a git
// worktree, the tracked files + the untracked non-ignored ones (git's
// own selection — data/, build artifacts, and local state are out by
// the same machinery the recipes use); outside git, the tree walk minus
// .git and the root .gitignore.
func Files(root string) ([]string, error) {
	if top, err := gitToplevel(root); err == nil {
		return gitFiles(top)
	}
	return walkFiles(root)
}

// scrubGitEnv returns the process environment without the GIT_*
// variables: a spawned git must discover its repository from the
// working directory, never from an inherited GIT_DIR or GIT_WORK_TREE
// (git's pre-push hook exports both, and everything run under it —
// the standing bar's go test included — inherits them).
func scrubGitEnv() []string {
	env := os.Environ()
	kept := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, "GIT_") {
			kept = append(kept, kv)
		}
	}
	return kept
}

func gitToplevel(root string) (string, error) {
	cmd := exec.Command("git", "-C", root, "rev-parse", "--show-toplevel")
	cmd.Env = scrubGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func gitFiles(root string) ([]string, error) {
	cmd := exec.Command("git", "-C", root, "ls-files", "-z",
		"--cached", "--others", "--exclude-standard")
	cmd.Env = scrubGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var files []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" {
			continue
		}
		full := filepath.Join(root, p)
		if st, err := os.Stat(full); err == nil && st.Mode().IsRegular() {
			files = append(files, full)
		}
	}
	sort.Strings(files)
	return files, nil
}

// ---- non-git walk + minimal .gitignore ---------------------------------

type ignoreRule struct {
	negate   bool
	dirOnly  bool
	anchored bool
	pat      string
}

// parseIgnore reads a root .gitignore: comments and blanks dropped, a
// leading "!" a re-include, a trailing "/" a directory. Later lines win
// (as in git). This is the common subset: a pattern with no "/" matches
// at any depth (any path segment suffix), a leading "/" anchors to the
// root — matching via filepath.Match, where * does not cross "/".
func parseIgnore(data string) []ignoreRule {
	var rules []ignoreRule
	for _, raw := range strings.Split(data, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		r := ignoreRule{}
		if strings.HasPrefix(line, "!") {
			r.negate = true
			line = strings.TrimPrefix(line, "!")
		}
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		if strings.HasPrefix(line, "/") {
			r.anchored = true
			line = strings.TrimPrefix(line, "/")
		}
		r.pat = strings.TrimSpace(line)
		if r.pat != "" {
			rules = append(rules, r)
		}
	}
	return rules
}

// matches reports whether the rule matches the relative path (a file or
// a directory): an anchored pattern against the full path, otherwise
// against any segment-boundary suffix (a base name at any depth).
func (r ignoreRule) matches(rel string, isDir bool) bool {
	if r.dirOnly && !isDir {
		return false
	}
	candidates := []string{rel}
	if !r.anchored {
		for i := 0; i < len(rel); i++ {
			if rel[i] == '/' {
				candidates = append(candidates, rel[i+1:])
			}
		}
	}
	for _, c := range candidates {
		if ok, err := filepath.Match(r.pat, c); err == nil && ok {
			return true
		}
	}
	return false
}

// lastMatch applies the rule list to the relative path, git's way for
// the subset: every rule that matches the path itself (in the given
// mode) OR any ancestor directory is a match, and the LAST matching
// rule in list order wins (so a negation re-includes, even under an
// ignored directory).
func lastMatch(rel string, isSelfDir bool, rules []ignoreRule) bool {
	if len(rules) == 0 {
		return false
	}
	var dirSegs []string
	if dir := filepath.Dir(rel); dir != "." {
		dirSegs = strings.Split(dir, "/")
	}
	ign, matched := false, false
	for _, r := range rules {
		m := r.matches(rel, isSelfDir)
		for i := 1; i <= len(dirSegs); i++ {
			if r.matches(strings.Join(dirSegs[:i], "/"), true) {
				m = true
			}
		}
		if m {
			ign, matched = !r.negate, true
		}
	}
	return matched && ign
}

// ignored is the file mode of lastMatch; ignoredDir, the directory mode
// (the walk uses it to SkipDir an ignored tree).
func ignored(rel string, rules []ignoreRule) bool {
	return lastMatch(rel, false, rules)
}

func ignoredDir(rel string, rules []ignoreRule) bool {
	return lastMatch(rel, true, rules)
}

func walkFiles(root string) ([]string, error) {
	var rules []ignoreRule
	if data, err := os.ReadFile(filepath.Join(root, ".gitignore")); err == nil {
		rules = parseIgnore(string(data))
	}
	var files []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, not fatal
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return nil
		}
		if rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if info.IsDir() {
			if relSlash == ".git" || ignoredDir(relSlash, rules) {
				return filepath.SkipDir
			}
			return nil
		}
		if !info.Mode().IsRegular() || ignored(relSlash, rules) {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

// ---- scanning ------------------------------------------------------------

// Scan runs the full gate over the files a push from root would
// expose: the key-shape table everywhere (modulo the gate's
// exemptions), and the high-entropy class everywhere except where the
// root's scanignore manifest says otherwise (see ScanIgnore). The
// count is the number of files the gate covered (a zero-count "clean"
// would be the silent-pass hole the gate must not have).
func Scan(root string) ([]Finding, int, error) {
	files, err := Files(root)
	if err != nil {
		return nil, 0, err
	}
	top := root
	if gt, err := gitToplevel(root); err == nil {
		top = gt
	}
	return scanRoot(top, files)
}

// ScanPaths scans an explicit file list (the --paths mode: a pre-push
// hook on the changed set, or a targeted scan) with the gate's
// exemptions and the scanignore manifest found at root. A missing or
// unreadable file is an error, so the gate cannot pass silently over
// a hole.
func ScanPaths(root string, files []string) ([]Finding, int, error) {
	return scanRoot(root, files)
}

// scanRoot is the shared engine: read each file, skip binaries, run
// the table with the gate's exemptions and the manifest.
func scanRoot(root string, files []string) ([]Finding, int, error) {
	ig, err := LoadScanIgnore(root)
	if err != nil {
		return nil, 0, err
	}
	var hits []Finding
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, 0, fmt.Errorf("scan %s: %w", file, err)
		}
		if isBinary(data) {
			continue
		}
		rel, rerr := filepath.Rel(root, file)
		if rerr != nil {
			rel = file
		}
		hits = append(hits, scanFile(file, filepath.ToSlash(rel), string(data), gateExemptions, ig)...)
	}
	return hits, len(files), nil
}

// exemptions is the gate's allowance set. The gate (Scan, ScanPaths)
// runs with both ON — the recipe's carve-outs, mirrored; the fixture
// tests run with both OFF, so the pattern table itself stays pinned.
type exemptions struct {
	testdata bool // skip any testdata/ path segment (the fixture convention)
	testFile bool // skip *_test.go (the throwaway-fixture carve-out)
}

// gateExemptions is the standing-bar configuration.
var gateExemptions = exemptions{testdata: true, testFile: true}

// ScanFiles scans explicit files with the gate's exemptions and NO
// scanignore manifest: the bare primitive (the fixture tests pin the
// pattern table through it). The gate itself is Scan / ScanPaths.
func ScanFiles(files []string) ([]Finding, error) {
	var hits []Finding
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", file, err)
		}
		if isBinary(data) {
			continue
		}
		hits = append(hits, scanFile(file, "", string(data), gateExemptions, ScanIgnore{})...)
	}
	return hits, nil
}

func scanFiles(files []string, ex exemptions) ([]Finding, error) {
	var hits []Finding
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", file, err)
		}
		if isBinary(data) {
			continue
		}
		hits = append(hits, scanFile(file, "", string(data), ex, ScanIgnore{})...)
	}
	return hits, nil
}

// isBinary skips files that are not text: a NUL byte in the head is the
// cheap, sufficient detector (the patterns are text shapes).
func isBinary(data []byte) bool {
	n := len(data)
	if n > 8192 {
		n = 8192
	}
	return bytes.IndexByte(data[:n], 0) >= 0
}

func scanFile(file, rel, content string, ex exemptions, ig ScanIgnore) []Finding {
	var hits []Finding
	// The gate's allowances are file-wide: a testdata/ fixture tree and
	// a *_test.go file are fixture content, exempt from every class (the
	// AGENTS.md recipe's carve-outs, mirrored). With the exemptions off
	// (the fixture tests), the file is scanned like any other.
	if (ex.testdata && testdataInPath(file)) || (ex.testFile && strings.HasSuffix(file, "_test.go")) {
		return hits
	}
	for i, line := range strings.Split(content, "\n") {
		for _, p := range patterns {
			if m := p.re.FindString(line); m != "" {
				hits = append(hits, Finding{Path: file, Line: i + 1, Pattern: p.name, Masked: Mask(m)})
			}
		}
		// The high-entropy class is the judgment class (a hit is a
		// candidate, not a verdict): the scanignore manifest exempts
		// deliberate, recorded decisions. The key-shape table above is
		// exempt from no manifest — a real key shape is a leak
		// everywhere it is not fixture content.
		if !ig.Matches(rel) {
			seen := map[string]bool{}
			for _, tok := range entropyTokenRE.FindAllString(line, -1) {
				if !seen[tok] && isHighEntropy(tok) {
					seen[tok] = true
					hits = append(hits, Finding{Path: file, Line: i + 1, Pattern: "high-entropy", Masked: Mask(tok)})
				}
			}
		}
	}
	return hits
}

// ---- the scanignore manifest ---------------------------------------------

// ScanIgnore is the root's scanignore manifest: the deliberate,
// recorded decisions for the high-entropy class (a hit is a candidate,
// not a verdict — the AGENTS.md recipe's law, carried into a program).
// Matching carries the .gitignore subset semantics (base name at any
// depth, a leading '/' anchors, the last matching entry wins, a '!'
// re-includes), so a directory entry exempts the tree under it.
type ScanIgnore []ignoreRule

// LoadScanIgnore reads the scanignore manifest from root (the git
// toplevel in a worktree, else the scan root). A missing file is the
// empty manifest; a malformed line is an error — a broken manifest
// must fail loudly, not silently re-open the noise it was closing.
//
// Format: one entry per line — <pattern> # <reason>. Comments (# at
// line start) and blanks are dropped. The reason is mandatory: the
// decision is the point, and an entry without one is a hit nobody
// judged.
func LoadScanIgnore(root string) (ScanIgnore, error) {
	data, err := os.ReadFile(filepath.Join(root, "scanignore"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scanignore: %w", err)
	}
	var rules []ignoreRule
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		pat := line
		if cut := strings.Index(line, " #"); cut >= 0 {
			pat = strings.TrimSpace(line[:cut])
			if strings.TrimSpace(line[cut+2:]) == "" {
				return nil, fmt.Errorf("scanignore line %d: missing ' # reason' (the decision is the point)", i+1)
			}
		} else {
			return nil, fmt.Errorf("scanignore line %d: missing ' # reason' (the decision is the point)", i+1)
		}
		r := ignoreRule{}
		pat = strings.TrimSpace(pat)
		if strings.HasPrefix(pat, "!") {
			r.negate = true
			pat = strings.TrimPrefix(pat, "!")
		}
		if strings.HasSuffix(pat, "/") {
			r.dirOnly = true
			pat = strings.TrimSuffix(pat, "/")
		}
		if strings.HasPrefix(pat, "/") {
			r.anchored = true
			pat = strings.TrimPrefix(pat, "/")
		}
		r.pat = strings.TrimSpace(pat)
		if r.pat != "" {
			rules = append(rules, r)
		}
	}
	return rules, nil
}

// Matches reports whether rel (slash, from the scan root) is exempted
// from the high-entropy class: the last matching entry wins, including
// ancestor-directory entries.
func (si ScanIgnore) Matches(rel string) bool {
	if len(si) == 0 {
		return false
	}
	ign, matched := false, false
	for _, r := range si {
		if r.matches(rel, false) {
			ign, matched = !r.negate, true
		}
	}
	return matched && ign
}
