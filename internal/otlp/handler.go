// SPDX-License-Identifier: AGPL-3.0-only

package otlp

import (
	"context"
	"log/slog"
	"time"
)

// convertAttrs flattens slog attributes into OTLP KeyValue attributes.
// Groups are flattened with a "." separator (OTel convention:
// WithGroup("http", "method", "GET") → attribute "http.method"); prefix
// carries the handler's active WithGroup. Unsupported values are dropped
// (counted in the return), never fatal.
func convertAttrs(prefix string, attrs []slog.Attr) (out []KeyValue, dropped int) {
	for _, a := range attrs {
		if a.Value.Kind() == slog.KindGroup {
			sub := a.Value.Resolve().Group()
			np := a.Key
			if np == "" {
				np = prefix
			} else if prefix != "" {
				np = prefix + "." + np
			}
			subOut, subDropped := convertAttrs(np, sub)
			out = append(out, subOut...)
			dropped += subDropped
			continue
		}
		key := a.Key
		if key == "" {
			key = "attr"
		}
		if prefix != "" {
			key = prefix + "." + key
		}
		v, ok := valueToAny(a.Value)
		if !ok {
			dropped++
			continue
		}
		out = append(out, KeyValue{Key: key, Value: v})
	}
	return out, dropped
}

// valueToAny maps a resolved slog value to its OTLP form. ok is false
// only for kinds with no OTLP equivalent.
func valueToAny(v slog.Value) (AnyValue, bool) {
	switch v.Kind() {
	case slog.KindString:
		return strv(v.String()), true
	case slog.KindInt64:
		return intv(v.Int64()), true
	case slog.KindUint64:
		return intv(int64(v.Uint64())), true
	case slog.KindFloat64:
		return doublev(v.Float64()), true
	case slog.KindBool:
		return boolv(v.Bool()), true
	case slog.KindDuration:
		// seconds as a double: the key names the quantity, Grafana
		// reads the value.
		return doublev(time.Duration(v.Duration()).Seconds()), true
	case slog.KindTime:
		return strv(v.Time().UTC().Format(time.RFC3339Nano)), true
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			if err == nil {
				return strv("nil"), true
			}
			return strv(err.Error()), true
		}
		// anything else: its string form (maps/structs print as %v)
		return strv(v.String()), true
	default:
		return AnyValue{}, false
	}
}

// Handler is a slog.Handler that tees every record to an OTLP Pusher in
// addition to the inner handler (the board's stdout JSON log). Records
// are exported with the handler's accumulated WithAttrs/WithGroup
// context, matching what the inner handler writes.
type Handler struct {
	inner slog.Handler
	p     *Pusher
	attrs []slog.Attr
	group string
	level slog.Level
}

// NewHandler wraps inner so records also reach the pusher.
func NewHandler(inner slog.Handler, p *Pusher, level slog.Level) *Handler {
	return &Handler{inner: inner, p: p, level: level}
}

// Enabled implements slog.Handler.
func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.level
}

// Handle implements slog.Handler: push to the endpoint, then to the
// inner handler. Enqueueing never fails the record (buffer overflow
// drops silently inside the Pusher).
func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	var recAttrs []slog.Attr
	r.Attrs(func(a slog.Attr) bool {
		recAttrs = append(recAttrs, a)
		return true
	})
	all := append(append([]slog.Attr{}, h.attrs...), recAttrs...)
	attrs, _ := convertAttrs(h.group, all)
	h.p.Log(r.Time, int(r.Level), r.Message, attrs)
	return h.inner.Handle(ctx, r)
}

// WithAttrs implements slog.Handler.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	nh := *h
	nh.attrs = append(append([]slog.Attr{}, h.attrs...), attrs...)
	nh.inner = h.inner.WithAttrs(attrs)
	return &nh
}

// WithGroup implements slog.Handler.
func (h *Handler) WithGroup(name string) slog.Handler {
	nh := *h
	if h.group != "" {
		nh.group = h.group + "." + name
	} else {
		nh.group = name
	}
	nh.inner = h.inner.WithGroup(name)
	return &nh
}
