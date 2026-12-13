// SPDX-License-Identifier: AGPL-3.0-only

// eventlog.go — the board's narrative as an OTLP log stream (plan M8,
// LIA-32). The engine's post-commit EventSink hook (internal/logic) hands
// every committed activity-log entry to this adapter, which renders one
// structured log record per event:
//
//   - the body is the human-readable line (what Grafana's Logs tab shows);
//   - the attributes carry the structured fields (kind, actor, board,
//     task, from/to, note, seq).
//
// Label policy (decided with the owner, 2026-11-04): kind and actor are the
// queryable, low-cardinality fields a stack is meant to promote to Loki
// labels; task/from/to/note are data — the note is untrusted board text,
// truncated to eventNoteMax to bound blast radius (the "no secrets in
// logs" engine rule: the field bound limits what can leak, it does not
// redact). The engine passes the full note; this adapter owns the bound.
package api

import (
	"strconv"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/otlp"
)

// eventNoteMax bounds the note attribute of an event log record. Longer
// notes keep their first eventNoteMax runes plus the ellipsis marker.
const eventNoteMax = 200

// eventLogSink is the OTLP face of the engine's EventSink contract:
// non-blocking (the pusher enqueues and drops when its buffer is full)
// and goroutine-safe (the pusher owns its own synchronization).
type eventLogSink struct {
	p *otlp.Pusher
}

func (s *eventLogSink) OnEvent(r logic.EventRecord) {
	attrs := []otlp.KeyValue{
		kvStr("kind", r.Kind),
		kvStr("actor", r.Actor),
		kvStr("board", r.Board),
		kvInt("seq", r.Seq),
	}
	if r.Task != "" {
		attrs = append(attrs, kvStr("task", r.Task))
	}
	if r.From != "" {
		attrs = append(attrs, kvStr("from", r.From))
	}
	if r.To != "" {
		attrs = append(attrs, kvStr("to", r.To))
	}
	if n := truncateRunes(r.Note, eventNoteMax); n != "" {
		attrs = append(attrs, kvStr("note", n))
	}

	msg := r.Board + " " + r.Kind
	if r.Task != "" {
		msg = r.Task + " " + r.Kind
	}
	if r.From != "" && r.To != "" {
		msg += " " + r.From + "→" + r.To
	}
	s.p.Log(r.At, 0 /* slog.LevelInfo */, msg, attrs)
}

func kvStr(k, v string) otlp.KeyValue {
	return otlp.KeyValue{Key: k, Value: otlp.AnyValue{StringValue: &v}}
}

func kvInt(k string, v int64) otlp.KeyValue {
	s := strconv.FormatInt(v, 10)
	return otlp.KeyValue{Key: k, Value: otlp.AnyValue{IntValue: &s}}
}

func truncateRunes(s string, n int) string {
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
