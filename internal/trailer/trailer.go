// SPDX-License-Identifier: AGPL-3.0-only

// Package trailer — the no-Co-authored-by-trailer law as a check
// (AGENTS.md "How changes ship"): a Co-authored-by line in the
// PR's title+body or in any commit message between the PR's base and
// head is a hit. A squash-merge folds the PR's title+body into the
// commit, so a trailer in either place lands in history.
//
// The check is a text check over the message text (like scope): a
// trailer is the git trailer form — a line that STARTS with the key
// (any case; git's canonical spelling is "Co-Authored-By") and a
// colon. A mid-line prose mention of the key (discussing the law) is
// not a trailer and is not a hit; neither is a blockquoted or
// indented line (git does not parse it as a trailer, and a squash
// does not carry it as one).
package trailer

import (
	"regexp"
	"sort"
	"strings"
)

// Hit is one finding: the source (a commit sha, or "body" for the
// PR's title+body) and the offending line, trimmed.
type Hit struct {
	Source string `json:"source"`
	Line   string `json:"line"`
}

// trailerLine is the law's pattern: the key at the start of a line, in
// any case, followed by a colon. A bare "Co-authored-by:" with no
// value is still a trailer line and still a hit.
var trailerLine = regexp.MustCompile(`(?i)^co-authored-by\s*:`)

// CheckMessages scans named messages — the commit shas, plus "body"
// for the PR's title+body text — for trailer lines. It returns the
// hits in a stable order (sources sorted, line order kept within a
// source, duplicates dropped): the gate's output is diffable.
func CheckMessages(messages map[string]string) []Hit {
	sources := make([]string, 0, len(messages))
	for s := range messages {
		sources = append(sources, s)
	}
	sort.Strings(sources)

	var hits []Hit
	for _, source := range sources {
		seen := make(map[string]bool)
		for _, line := range strings.Split(messages[source], "\n") {
			t := strings.TrimRight(line, " \t\r")
			if !trailerLine.MatchString(t) || seen[t] {
				continue
			}
			seen[t] = true
			hits = append(hits, Hit{Source: source, Line: t})
		}
	}
	return hits
}
