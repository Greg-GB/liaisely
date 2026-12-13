// SPDX-License-Identifier: AGPL-3.0-only

// loopback_test.go — the loopback classifier (M12, LIA-162): the rate
// limiter's per-IP buckets only matter for non-loopback peers, so the
// classifier's law is pinned here directly (white box): a bare host or
// a portless address is the SplitHostPort error path; an empty host
// (":8790") binds every interface and is NOT loopback, and an
// unresolvable host fails closed.
package api

import "testing"

func TestIsLoopback(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{":8790", false},        // empty host: every interface
		{"0.0.0.0:8790", false}, // explicit wildcard v4
		{"[::]:8790", false},    // explicit wildcard v6
		{"localhost:8790", true},
		{"127.0.0.1:8790", true},
		{"[::1]:8790", true},      // bracketed IPv6 loopback
		{"::1:8790", false},       // unbracketed: SplitHostPort errors
		{"192.0.2.5:8790", false}, // resolvable, not loopback
		{"no-such-host:8790", false},
		{"127.0.0.1", true}, // portless: the SplitHostPort error path
		{"localhost", true},
		{"::1", true}, // portless v6 loopback literal
		{"0.0.0.0", false},
		{"::", false},
	}
	for _, c := range cases {
		if got := isLoopback(c.addr); got != c.want {
			t.Errorf("isLoopback(%q) = %v, want %v", c.addr, got, c.want)
		}
	}
}
