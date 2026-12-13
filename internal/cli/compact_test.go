// SPDX-License-Identifier: AGPL-3.0-only

// compact_test.go — the D4 CLI surface (plan M7 §4.5, D4): the retention
// window parser (0 = off, Go durations, Nd days, Nw weeks; negatives
// refused). The compact/replay verbs themselves are thin wrappers over
// retention.Compact/Verify (covered in internal/retention) plus the
// local-only guard (remote mode refused before any DB access).
package cli

import (
	"testing"
	"time"
)

func TestParseRetention(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"", 0, true},
		{"0", 0, true},
		{"30d", 30 * 24 * time.Hour, true},
		{"1d", 24 * time.Hour, true},
		{"2w", 14 * 24 * time.Hour, true},
		{"24h", 24 * time.Hour, true},
		{"90m", 90 * time.Minute, true},
		{"48h", 48 * time.Hour, true},
		{"30", 0, false},
		{"-5d", 0, false},
		{"-1h", 0, false},
		{"1x", 0, false},
		{"d", 0, false},
		{"1.5d", 0, false},
	}
	for _, c := range cases {
		got, err := parseRetention(c.in)
		if (err != nil) != !c.ok {
			t.Fatalf("parseRetention(%q) error = %v, want ok=%v", c.in, err, c.ok)
		}
		if c.ok && got != c.want {
			t.Fatalf("parseRetention(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}
