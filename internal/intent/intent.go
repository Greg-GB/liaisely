// SPDX-License-Identifier: AGPL-3.0-only

// Package intent is the deterministic intent layer of the ask surface
// (M13, LIA-314): a natural-language question matched against a
// versioned, embedded rules file. A match is a validated translation of
// the question into one of the board's EXISTING read calls (list, get,
// who, attention) — the same deterministic path the verbs hit directly.
// No LLM, no state, no events: Execute only reads.
//
// Fail-closed law. A question that matches no rule is not answered here
// — the caller falls through to the E5 LLM surface, or to the verb list
// where that surface is absent (never a guess). A rule whose captures or
// literal args do not validate against the board's own vocabulary (its
// workflow statuses, its key prefix) does not match.
package intent

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
)

// rulesJSON is the versioned rules data — owner-extensible: adding a
// rule is a data change (a data-only PR), zero engine change.
//
//go:embed rules.json
var rulesJSON []byte

// Rule is one row of the rules file. Pattern is a Go regexp matched
// unanchored over the whole question (flags live in the pattern
// itself). Action is the name of an existing read call; Args maps that
// call's arguments to templates: a literal, "$actor" (the acting
// identity, resolved at execute time), or "$name" (a named capture).
type Rule struct {
	Name    string            `json:"name"`
	Pattern string            `json:"pattern"`
	Action  string            `json:"action"`
	Args    map[string]string `json:"args"`
}

type rulesFile struct {
	Version int    `json:"version"`
	Rules   []Rule `json:"rules"`
}

// Hit is a validated rule match: the rule, its named captures, and the
// trimmed question.
type Hit struct {
	Rule     *Rule
	Captures map[string]string
	Question string
}

// actorRef is the arg template for the acting identity. It is resolved
// at EXECUTE time: an empty actor is a named refusal there, not a
// no-match here (the question itself is a good one).
const actorRef = "$actor"

// argClasses is the closed vocabulary of (action, arg) → validation
// class — the only calls and the only arguments a rule may name. A
// rules file outside this vocabulary fails at load (the data is
// versioned; its shape is law):
//
//	status — a key of the board's workflow statuses
//	key    — the board's key shape <prefix>-<n> (case-sensitive)
//	name   — a plain token (no whitespace; agent names, labels)
//	actor  — the "$actor" reference (execute-time)
var argClasses = map[string]map[string]string{
	"list":      {"status": "status", "assignee": "name", "reviewer": "name", "label": "name", "parent": "key"},
	"get":       {"key": "key"},
	"who":       {},
	"attention": {"actor": "actor"},
}

// verbLine renders one rule in the verb list (the fail-closed answer).
type verbLine struct {
	example string
	call    string
}

var verbLines = map[string]verbLine{
	"blocked":       {`"what's blocked"`, "list status=blocked"},
	"ready":         {`"what's ready"`, "list status=ready"},
	"alive":         {`"who's alive" / "who's working"`, "who"},
	"status-of-key": {`"status of <KEY>"`, "get <KEY>"},
	"review":        {`"what's in review"`, "list status=review"},
	"myqueue":       {`"what's in my queue"`, "list assignee=$actor"},
	"attention":     {`"what needs my attention"`, "attention actor=$actor"},
	"inprogress":    {`"what's in progress"`, "list status=in_progress"},
}

type compiled struct {
	def Rule
	re  *regexp.Regexp
}

var rules []compiled

// init loads and validates the rules file. The file is a build input:
// a broken file is a build error (the test suite pins the load), so a
// panic here is a programming bug, never a runtime path.
func init() {
	var f rulesFile
	if err := json.Unmarshal(rulesJSON, &f); err != nil {
		panic("intent: rules.json: " + err.Error())
	}
	if f.Version != 1 {
		panic("intent: unsupported rules version " + strconv.Itoa(f.Version))
	}
	seen := map[string]bool{}
	for i := range f.Rules {
		r := f.Rules[i]
		if r.Name == "" {
			panic(fmt.Sprintf("intent: rule %d: name required", i))
		}
		if seen[r.Name] {
			panic("intent: duplicate rule name " + r.Name)
		}
		seen[r.Name] = true
		if _, ok := verbLines[r.Name]; !ok {
			panic("intent: rule " + r.Name + " has no verb-line entry")
		}
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			panic("intent: rule " + r.Name + ": pattern: " + err.Error())
		}
		classes, ok := argClasses[r.Action]
		if !ok {
			panic("intent: rule " + r.Name + ": unknown action " + r.Action)
		}
		for arg, tmpl := range r.Args {
			class, ok := classes[arg]
			if !ok {
				panic(fmt.Sprintf("intent: rule %s: arg %q is not valid for action %s", r.Name, arg, r.Action))
			}
			switch {
			case tmpl == actorRef:
				// The acting identity may stand in an identity slot:
				// the dedicated actor arg or a name-class arg (myqueue:
				// assignee=$actor).
				if class != "actor" && class != "name" {
					panic("intent: rule " + r.Name + ": arg " + arg +
						" must be a literal or a capture")
				}
			case strings.HasPrefix(tmpl, "$"):
				if re.SubexpIndex(tmpl[1:]) < 0 {
					panic("intent: rule " + r.Name + ": arg " + arg + " references no named capture " + tmpl)
				}
			default:
				if class == "actor" {
					panic("intent: rule " + r.Name + ": arg " + arg + " must be the $actor reference")
				}
				if !isToken(tmpl) {
					panic("intent: rule " + r.Name + ": arg " + arg + " literal " + tmpl + " is not a token")
				}
			}
		}
		rules = append(rules, compiled{def: r, re: re})
	}
}

// Match tries every rule (rules-file order) against the question and
// returns the first whose pattern matches AND whose args all validate
// against the board's own vocabulary. Nil = no match: the question is
// not an intent, and the caller decides the fall-through (the E5 LLM
// surface, or the verb list where that surface is absent).
func Match(board *model.Board, question string) *Hit {
	q := strings.TrimSpace(question)
	if q == "" || board == nil {
		return nil
	}
	for i := range rules {
		r := &rules[i]
		sm := r.re.FindStringSubmatch(q)
		if sm == nil {
			continue
		}
		caps := map[string]string{}
		for idx, name := range r.re.SubexpNames() {
			if name != "" && idx < len(sm) && sm[idx] != "" {
				caps[name] = sm[idx]
			}
		}
		if !validateArgs(board, r.def, caps) {
			continue
		}
		return &Hit{Rule: &r.def, Captures: caps, Question: q}
	}
	return nil
}

// validateArgs checks every arg template of one pattern-matched rule
// against the board's vocabulary:
//
//	"$actor"  — an identity slot (the actor class or a name-class
//	            arg); resolved at EXECUTE time (an empty actor is a
//	            named refusal there, not a no-match)
//	"$name"   — a named capture: it must have matched (a missing or
//	            empty capture is a no-match) and pass its class
//	anything  — a literal: it must pass its class
func validateArgs(board *model.Board, def Rule, sub map[string]string) bool {
	classes := argClasses[def.Action]
	for arg, tmpl := range def.Args {
		class := classes[arg]
		var val string
		switch {
		case tmpl == actorRef:
			if class != "actor" && class != "name" {
				return false
			}
			continue
		case strings.HasPrefix(tmpl, "$"):
			val = sub[tmpl[1:]]
		default:
			val = tmpl
		}
		if val == "" {
			return false
		}
		if !checkClass(class, board, val) {
			return false
		}
	}
	return true
}

// checkClass validates one arg value against its class on one board.
func checkClass(class string, board *model.Board, val string) bool {
	switch class {
	case "status":
		if board.Workflow == nil {
			return false
		}
		for _, s := range board.Workflow.Statuses {
			if s.Key == val {
				return true
			}
		}
		return false
	case "key":
		if board.KeyPrefix == "" {
			return false
		}
		return regexp.MustCompile(`^` + regexp.QuoteMeta(board.KeyPrefix) + `-([0-9]+)$`).MatchString(val)
	case "name", "actor":
		return isToken(val)
	default:
		return false
	}
}

// isToken is the plain-token check (agent names, labels, and literal
// args alike): non-empty, at most 64 bytes, no whitespace, no control
// bytes. No shell strings anywhere — a rule arg is a value for the
// existing call's filter, never a command line.
func isToken(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\n' || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// VerbList is the fail-closed answer for a question that matched no
// rule where no LLM surface exists: the shipped intents in rules-file
// order (the CLI prints it and exits 0; the MCP face returns it as the
// answer text — never a guess).
func VerbList() string {
	width := 0
	for i := range rules {
		if l := len(verbLines[rules[i].def.Name].example); l > width {
			width = l
		}
	}
	var b strings.Builder
	b.WriteString("no intent matched — the ask surface answers (v1, read-only):\n")
	for i := range rules {
		v := verbLines[rules[i].def.Name]
		fmt.Fprintf(&b, "  %-*s  %s\n", width, v.example, v.call)
	}
	return strings.TrimRight(b.String(), "\n")
}
