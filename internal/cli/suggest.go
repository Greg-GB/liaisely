// SPDX-License-Identifier: AGPL-3.0-only

// suggest.go — closest-match suggestions for usage errors (LIA-704): an
// unknown subcommand or flag prints the closest match(es), so the
// one-keyboard-error case points at the right form ('task done' -> the
// top-level done verb, '--description' -> --desc). The bare
// 'unknown subcommand' / 'flag provided but not defined' remain the
// no-match fallback.
//
// The match: a prefix in either direction (a prefix IS the common
// one-keyboard case — 'description' reaches for 'desc'; no edit-distance
// bound can see it) or a small edit distance (at most 2).
package cli

import (
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
)

// topLevelVerbs — the dispatch's case list (keep in sync with
// App.dispatch; the surface-parity test pins the verb surface).
var topLevelVerbs = []string{
	"init", "board", "task", "doc", "note", "done", "ceiling-reset", "handover",
	"claim", "next", "pair", "ask", "log", "watch", "wait", "who",
	"attention", "summary", "health", "metrics", "digest", "report",
	"export", "backup", "doctor", "board-health", "scan", "scope",
	"trailer", "skill", "config",
}

type scoredCandidate struct {
	name  string
	score int // 0 = exact, 1 = prefix, 2 = edit distance (capped)
	dist  int // the edit distance (prefix: the length gap)
}

// suggestClosest returns the closest candidates to query: an exact
// match wins outright (it is the answer, not one of several); else a
// prefix in either direction, or an edit distance of at most 2 — fewest
// score, then fewest distance, then alphabetical, capped at three. Empty
// when nothing is close (the caller keeps the bare error).
func suggestClosest(query string, candidates []string) []string {
	for _, c := range candidates {
		if c == query {
			return []string{c}
		}
	}
	var out []scoredCandidate
	for _, c := range candidates {
		if c == query {
			out = append(out, scoredCandidate{name: c, score: 0, dist: 0})
			continue
		}
		if strings.HasPrefix(query, c) || strings.HasPrefix(c, query) {
			gap := len(query) - len(c)
			if gap < 0 {
				gap = -gap
			}
			out = append(out, scoredCandidate{name: c, score: 1, dist: gap})
			continue
		}
		if d := levenshtein(query, c); d <= 2 {
			out = append(out, scoredCandidate{name: c, score: 2, dist: d})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score < out[j].score
		}
		if out[i].dist != out[j].dist {
			return out[i].dist < out[j].dist
		}
		return out[i].name < out[j].name
	})
	if len(out) > 3 {
		out = out[:3]
	}
	names := make([]string, len(out))
	for i, s := range out {
		names[i] = s.name
	}
	return names
}

// suggestSub renders the suggestion suffix for an unknown subcommand:
// the closest of the verb's own subs AND the top-level verbs (a
// top-level verb is the natural reach — 'task done': the done verb is
// top-level, not a task subcommand). Empty when nothing is close.
func suggestSub(sub string, subs []string) string {
	cands := append(append([]string{}, subs...), topLevelVerbs...)
	best := suggestClosest(sub, cands)
	if len(best) == 0 {
		return ""
	}
	label := func(n string) string {
		own := false
		for _, s := range subs {
			if s == n {
				own = true
				break
			}
		}
		if own {
			return `"` + n + `"`
		}
		return `the top-level verb "` + n + `"`
	}
	parts := make([]string, len(best))
	for i, n := range best {
		parts[i] = label(n)
	}
	return " (did you mean " + strings.Join(parts, ", ") + "?) "
}

// suggestFlag prints the suggestion line for an unknown flag: the
// closest of the flagset's defined flags (a prefix in either direction
// — --description reaches for --desc — or a small edit distance). The
// flag package has already printed the bare line and the usage; this
// line lands after them. Nothing is printed when nothing is close
// (the bare message stays the fallback).
func suggestFlag(fs *flag.FlagSet, name string) {
	var defined []string
	fs.VisitAll(func(f *flag.Flag) {
		defined = append(defined, f.Name)
	})
	best := suggestClosest(name, defined)
	if len(best) == 0 {
		return
	}
	parts := make([]string, len(best))
	for i, n := range best {
		parts[i] = "--" + n
	}
	fmt.Fprintf(os.Stderr, "(did you mean %s?)\n", strings.Join(parts, ", "))
}

// levenshtein is the edit distance between two strings (the capped
// variant: strings whose length differs by more than max are farther
// than max by construction).
func levenshtein(a, b string) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	d := la - lb
	if d < 0 {
		d = -d
	}
	if d > 2 {
		return d
	}
	prev := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		cur := make([]int, lb+1)
		cur[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = minOf3(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[lb]
}

func minOf3(a, b, c int) int {
	if b < a {
		a = b
	}
	if c < a {
		a = c
	}
	return a
}
