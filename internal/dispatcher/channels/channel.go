// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// Package channels holds the dispatcher's wake-layer adapters (plan M6
// §4.2). One file per channel, so wire-format churn stays isolated:
// an OpenCode API change touches only channels/opencode.go.
//
// A wake is best effort by design (plan M6 §2.5): the durable layer is the
// mention comment posted to the board, and a channel failure must never
// lose a notification — the agent's own pull loop still picks the work up
// on its next tick. Adapters therefore report outcomes (delivered / queued
// / channel_down); the dispatcher records them and moves on.
package channels

import "context"

// Notification is one wake: which rule fired, on which board and task, for
// which agent, and the body the channel should push verbatim.
type Notification struct {
	Rule  string // e.g. "review-requested"
	Board string
	Task  string
	Agent string
	Body  string
}

// Status is a wake outcome. "suppressed" and "failed" are dispatcher-side
// delivery-log statuses, not channel outcomes: adapters report only what
// the channel itself did.
type Status string

const (
	// StatusDelivered: the harness consumed the wake (it will act on it
	// immediately or in its current turn).
	StatusDelivered Status = "delivered"
	// StatusQueued: the channel accepted the wake; consumption is pending
	// (e.g. an OpenCode inbox item waiting for the session to go idle).
	StatusQueued Status = "queued"
	// StatusChannelDown: the channel refused the wake at protocol level
	// (bad session, auth, validation). Transport failures surface as the
	// Deliver error and the dispatcher maps them to the same status.
	StatusChannelDown Status = "channel_down"
)

// Result is one channel's verdict on a wake.
type Result struct {
	Status Status
	// Detail carries wire-specific evidence for the delivery log: a
	// session id, a run id, an inbox item id — whatever makes the row
	// traceable back to the harness.
	Detail string
}

// Channel wakes one agent's harness. Implementations must be safe for the
// dispatcher's usage pattern: one concurrent Deliver call at a time per
// channel instance (the dispatcher serializes notifications), and no
// blocking longer than the wake's own HTTP deadline.
type Channel interface {
	// Name identifies the channel in delivery rows ("noop", "opencode",
	// "hermes", ...).
	Name() string
	// Deliver pushes n to agent's harness. Return (Result, nil) for every
	// protocol-level outcome; return an error only for transport failures
	// (connection refused, timeout, bad response shape).
	Deliver(ctx context.Context, agent string, n Notification) (Result, error)
}

// Prober is implemented by channels with a cheap liveness probe (plan M6
// §4.2 lists one per channel: OpenCode GET /api/session/active, Hermes
// GET /health). The dispatcher's status command reports it; a failed
// probe never blocks delivery — it only shows up in the status output.
type Prober interface {
	// Probe reports whether the channel endpoint is reachable and
	// answering. detail carries a short evidence string for status.
	Probe(ctx context.Context) (ok bool, detail string)
}
