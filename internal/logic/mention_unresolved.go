// SPDX-License-Identifier: AGPL-3.0-only

// mention_unresolved.go — the failing-wake audit trail (M13, LIA-348,
// the mark retired by LIA-713, docs/llm-surfaces.md §4b): a comment's
// @mention is the board's wake protocol — but when the name resolves to
// no agent (a typo, a retired agent, a decorative @ in prose) and no
// mode B account, the wake goes nowhere and nothing happens.
//
// The machinery:
//
//   - mention extraction: the explicit `at` name plus every @name in
//     the body. A mention is '@' + letter + up to 63 more letters,
//     digits, '_' or '-'; a match preceded by [A-Za-z0-9_.] is an email
//     local-part or a longer token, not a mention (RE2 has no
//     lookbehind, so the prefix is checked on the match index).
//   - resolution: a name resolves when it is on the board's roster
//     (per-board liveness: an agent that never touched this board
//     cannot be woken here) or is a registered account.
//   - the event: comment create writes ONE durable mention-unresolved
//     event naming the unresolved names (sorted) when any — the comment
//     itself is never refused (a typo must not break the comment), and
//     the wake path for resolved mentions is byte-for-byte today's.
//
// The event carries NO attention mark (LIA-713): an unresolved name is
// unresolvable history, not a pending decision. A name off the board's
// roster is either an agent that left (it will never read this board
// again — a mark on it lit forever, the LIA-676 instance) or a name
// never seen on this board (more likely decorative prose — a field name
// with a decorative @, a typo — the LIA-697 instance). The mark's law
// is a halt signal an actor can resolve; a name no live actor can
// resolve is not that. The event stays the durable audit trail of the
// failed wake; a row carrying a legacy mark has it cleared by the next
// sweep tick (the class no longer computes).
package logic

import (
	"context"
	"regexp"
	"sort"

	"github.com/Greg-GB/liaisely/internal/store"
)

// mentionRe matches an @mention in free text: '@' + a letter + up to 63
// more letters, digits, '_' or '-'.
var mentionRe = regexp.MustCompile(`@[A-Za-z][A-Za-z0-9_-]{0,63}`)

// mentionNames returns the comment's mention set: the explicit `at` name
// plus every @name in the body, deduped and sorted. The `at` field is a
// single name on every face (CLI --at, MCP at, REST body), so the body
// scan is what makes a two-name comment possible.
func mentionNames(at, body string) []string {
	set := map[string]bool{}
	if at != "" {
		set[at] = true
	}
	for _, m := range mentionRe.FindAllStringIndex(body, -1) {
		i := m[0]
		if i > 0 {
			switch p := body[i-1]; {
			case p >= 'a' && p <= 'z', p >= 'A' && p <= 'Z', p >= '0' && p <= '9',
				p == '.', p == '_':
				continue // email local-part / longer token, not a mention
			}
		}
		set[body[i+1:m[1]]] = true // the name is without the '@'
	}
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// boardMentionResolver returns the resolution predicate for one board:
// a name resolves when it is on the board's roster (per-board liveness)
// or is a registered mode B account.
func boardMentionResolver(ctx context.Context, q store.Queryer, board string) (func(string) bool, error) {
	roster, err := store.ListBoardAgents(ctx, q, board)
	if err != nil {
		return nil, err
	}
	resolved := make(map[string]bool, len(roster))
	for _, a := range roster {
		resolved[a.Name] = true
	}
	return func(name string) bool {
		return resolved[name] || store.IsAccount(ctx, q, name)
	}, nil
}
