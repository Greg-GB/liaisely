// SPDX-License-Identifier: AGPL-3.0-only

// firstrun_test.go — the first-run hint's decision surface (M12, LIA-214):
// the URL derivation (base-url > loopback > the documented placeholder) and
// the trigger (fires exactly on the empty deployment, stops once an agent
// is registered). The end-to-end record — the line a fresh installer reads
// out of serve's log, and its two-state behavior through the real binary —
// is pinned in internal/cli/firstrun_test.go.
package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/store"
)

func TestDeploymentURL(t *testing.T) {
	for _, tc := range []struct{ listen, base, want string }{
		// --base-url wins, trailing slash trimmed.
		{"", "http://board.example/", "http://board.example"},
		{"127.0.0.1:8790", "http://board.example:9000", "http://board.example:9000"},
		// loopback listen: the single-machine shape, localhost concrete.
		{"127.0.0.1:8790", "", "http://localhost:8790"},
		{"localhost:8790", "", "http://localhost:8790"},
		{"[::1]:8790", "", "http://localhost:8790"},
		// wildcard / network listens: no external name the server can know —
		// the documented placeholder (the docker shape), never a real address.
		{":8790", "", "http://<board-host>:8790"},
		{"0.0.0.0:8790", "", "http://<board-host>:8790"},
		{"10.1.2.3:8790", "", "http://<board-host>:8790"},
		// a broken listen value: the placeholder without a port.
		{"bogus", "", "http://<board-host>"},
	} {
		if got := deploymentURL(tc.listen, tc.base); got != tc.want {
			t.Errorf("deploymentURL(%q, %q) = %q, want %q", tc.listen, tc.base, got, tc.want)
		}
	}
}

func TestFirstRunHintTrigger(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir + "/firstrun.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	s := &Server{cfg: Config{Listen: "127.0.0.1:8790"}, db: db}
	ctx := context.Background()

	// The empty deployment: the hint fires, with this deployment's URL.
	f := s.firstRunHint(ctx)
	if f == nil {
		t.Fatal("firstRunHint = nil on the empty deployment, want the hint fields")
	}
	fields := map[string]any{}
	for i := 0; i+1 < len(f); i += 2 {
		fields[f[i].(string)] = f[i+1]
	}
	if got := fields["url"]; got != "http://localhost:8790" {
		t.Errorf("hint url = %v, want http://localhost:8790", got)
	}
	pair, _ := fields["pair"].(string)
	for _, want := range []string{"liaisely pair <agent>", "LIAISELY_URL=http://localhost:8790", "LIAISELY_TOKEN", "LIAISELY_AGENT"} {
		if !strings.Contains(pair, want) {
			t.Errorf("hint pair step missing %q: %q", want, pair)
		}
	}
	if got := fields["doc"]; got != "docs/quickstart.md" {
		t.Errorf("hint doc = %v, want docs/quickstart.md", got)
	}

	// Once an agent is registered (the way pair / token add register one),
	// the hint is gone: it must not nag.
	if err := store.UpsertAgent(ctx, db, "first-agent", "", 0, time.Now().UTC()); err != nil {
		t.Fatalf("UpsertAgent: %v", err)
	}
	if f := s.firstRunHint(ctx); f != nil {
		t.Fatalf("firstRunHint still fires after an agent is registered: %v", f)
	}
}
