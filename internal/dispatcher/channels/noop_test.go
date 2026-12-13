// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

package channels

import (
	"context"
	"testing"
)

// The Noop records wakes and reports queued (the test default channel).
func TestNoop_RecordsWakes(t *testing.T) {
	n := &Noop{}
	if n.Name() != "noop" {
		t.Fatalf("name = %q, want noop", n.Name())
	}
	nt := Notification{Rule: "work-ready", Board: "d1", Task: "LIA-1", Agent: "a1", Body: "b"}
	res, err := n.Deliver(context.Background(), "a1", nt)
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if res.Status != StatusQueued {
		t.Fatalf("status = %q, want queued", res.Status)
	}
	if len(n.Recorded) != 1 || n.Recorded[0].Task != "LIA-1" || n.Recorded[0].Agent != "a1" {
		t.Fatalf("recorded = %+v", n.Recorded)
	}
}
