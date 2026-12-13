// SPDX-License-Identifier: AGPL-3.0-only

// scan_test.go — the scan CLI surface (M11, LIA-125): the exit law
// (grep's law: 0 clean, 1 findings, 2 operational error), the output
// contract (findings on stdout, the summary on stderr, --json a JSON
// array that is [] when clean), the masked preview (no secret echo),
// and the acceptance pin: this repo scans clean.
package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestScanClean — a tree with only clean shapes: exit 0, no stdout in
// the human mode, [] in the JSON mode, the summary on stderr.
func TestScanClean(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "clean.txt"),
		[]byte("a hex sha: 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b\na placeholder: <generated token>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := run(t, nil, "scan", "--root", dir)
	if code != 0 {
		t.Fatalf("clean tree: exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if len(stdout) != 0 {
		t.Fatalf("clean tree: stdout must be empty in the human mode, got %q", stdout)
	}
	if !strings.Contains(string(stderr), "clean") {
		t.Fatalf("clean tree: stderr must carry the clean summary, got %q", stderr)
	}
	code, stdout, stderr = run(t, nil, "scan", "--root", dir, "--json")
	if code != 0 {
		t.Fatalf("clean tree --json: exit %d, want 0\nstderr: %s", code, stderr)
	}
	if strings.TrimSpace(string(stdout)) != "[]" {
		t.Fatalf("clean tree --json: stdout must be [], got %q", stdout)
	}
}

// TestScanFindings — a planted key: exit 1, the finding on stdout
// (both modes), the masked preview never echoes the secret.
func TestScanFindings(t *testing.T) {
	const key = "AKIAQRAAAAAAAAAAAA77"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "leak.txt"),
		[]byte("first line\nsecond\nAWS_KEY="+key+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := run(t, nil, "scan", "--root", dir)
	if code != 1 {
		t.Fatalf("planted key: exit %d, want 1\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	want := "leak.txt:3: aws-access-key AKIA…(20)"
	if strings.TrimSpace(string(stdout)) != want {
		t.Fatalf("human stdout = %q, want %q", stdout, want)
	}
	if strings.Contains(string(stdout), key) {
		t.Fatalf("stdout echoes the secret: %q", stdout)
	}
	if !strings.Contains(string(stderr), "1 finding") {
		t.Fatalf("stderr must count the finding, got %q", stderr)
	}

	code, stdout, stderr = run(t, nil, "scan", "--root", dir, "--json")
	if code != 1 {
		t.Fatalf("planted key --json: exit %d, want 1\nstderr: %s", code, stderr)
	}
	var hits []struct {
		Path    string `json:"path"`
		Line    int    `json:"line"`
		Pattern string `json:"pattern"`
		Masked  string `json:"masked"`
	}
	if err := json.Unmarshal(stdout, &hits); err != nil {
		t.Fatalf("stdout is not a JSON array: %v\n%s", err, stdout)
	}
	if len(hits) != 1 || hits[0].Path != "leak.txt" || hits[0].Line != 3 || hits[0].Pattern != "aws-access-key" {
		t.Fatalf("JSON finding = %+v, want leak.txt:3 aws-access-key", hits)
	}
	if hits[0].Masked != "AKIA…(20)" {
		t.Fatalf("masked = %q, want AKIA…(20)", hits[0].Masked)
	}
	if strings.Contains(string(stdout), key) {
		t.Fatalf("JSON stdout echoes the secret: %q", stdout)
	}
}

// TestScanPaths — the explicit-list mode (the pre-push hook's changed
// set): only the listed files are scanned — a leak sitting unlisted
// in the same tree must not be reported.
func TestScanPaths(t *testing.T) {
	const key = "AKIAQRAAAAAAAAAAAA88"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "leak.txt"),
		[]byte("key="+key+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "clean.txt"),
		[]byte("clean line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The leak exists in the tree but is not listed: exit 0.
	code, stdout, _ := run(t, nil, "scan", "--root", dir, "--paths", "clean.txt")
	if code != 0 {
		t.Fatalf("--paths on the clean file: exit %d, want 0 (the unlisted leak must not be scanned)\nstdout: %s", code, stdout)
	}
	// Both listed: the leak is reported, the clean file is not.
	code, stdout, _ = run(t, nil, "scan", "--root", dir, "--paths", "clean.txt,leak.txt")
	if code != 1 {
		t.Fatalf("--paths including the leak: exit %d, want 1\nstdout: %s", code, stdout)
	}
	if !strings.Contains(string(stdout), "leak.txt:1: aws-access-key") {
		t.Fatalf("the listed leak must be reported: %q", stdout)
	}
	if strings.Contains(string(stdout), "clean.txt") {
		t.Fatalf("the clean listed file must not be reported: %q", stdout)
	}
	// The default mode over the same tree DOES find the unlisted leak
	// (the selection is what --paths bypasses).
	code, stdout, _ = run(t, nil, "scan", "--root", dir)
	if code != 1 || !strings.Contains(string(stdout), "leak.txt:1: aws-access-key") {
		t.Fatalf("default mode must find the tree's leak: exit %d\nstdout: %s", code, stdout)
	}
}

// TestScanMissingPath — a listed file that does not exist is an
// operational error: exit 2, the envelope on stderr (the gate cannot
// pass silently over a hole).
func TestScanMissingPath(t *testing.T) {
	dir := t.TempDir()
	code, stdout, stderr := run(t, nil, "scan", "--root", dir, "--paths", "nope.txt")
	if code != 2 {
		t.Fatalf("missing path: exit %d, want 2\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if !strings.Contains(string(stderr), "error") {
		t.Fatalf("stderr must carry the error envelope, got %q", stderr)
	}
}

// TestScanRepoClean — the acceptance pin: this repo, as a push would
// expose it, scans clean (the clean-repo set passes; the manifest
// carries the recorded decisions for the known benign noise).
func TestScanRepoClean(t *testing.T) {
	code, stdout, stderr := run(t, nil, "scan", "--root", filepath.Join("..", ".."), "--json")
	if code != 0 {
		t.Fatalf("the repo must scan clean: exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if strings.TrimSpace(string(stdout)) != "[]" {
		t.Fatalf("the repo must scan clean: stdout = %q", stdout)
	}
}
