// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

package channels

import (
	"context"
	"fmt"
)

// Noop is the always-available channel: it records each wake in memory and
// reports "queued". It serves two roles: the test default, and the adapter
// for agents with no real channel configured (the dispatcher separately
// logs such wakes as suppressed/no_channel in the delivery log, so the
// Noop's recording is a double audit trail).
//
// Noop is NOT safe for concurrent use; the dispatcher serializes Deliver
// calls, and tests read Recorded after the dispatcher has stopped.
type Noop struct {
	// Recorded wakes, in delivery order.
	Recorded []Notification
}

var _ Channel = (*Noop)(nil)

// Name implements Channel.
func (n *Noop) Name() string { return "noop" }

// Deliver implements Channel.
func (n *Noop) Deliver(ctx context.Context, agent string, nt Notification) (Result, error) {
	n.Recorded = append(n.Recorded, nt)
	return Result{
		Status: StatusQueued,
		Detail: fmt.Sprintf("noop: wake recorded for %s", agent),
	}, nil
}
