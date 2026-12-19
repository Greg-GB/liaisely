// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// LIA-1065: the who face must report the SERVER's build identity, not the
// bridge's. The server's /who answers WhoPage.Server with its build stamp;
// Who/WhoBoard drop that field (the roster is their payload), so the who
// face reads it through WhoPage, which keeps it. A bridge that discarded
// the field would report its own version as "the server's" and mislead
// every LIA-181 comparison — the exact misread this row records (a stale
// bridge reading who.server=60d4419 while /healthz showed the server at
// fb36b18).
func TestRemoteWhoPageKeepsServerIdentity(t *testing.T) {
	ctx := context.Background()
	const serverID = "v0.4.1+fb36b18"
	var gotBoard string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/who" {
			t.Errorf("path = %q, want /api/v1/who", r.URL.Path)
		}
		gotBoard = r.URL.Query().Get("board")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(model.WhoPage{
			Server: serverID,
			Items:  []model.Agent{{Name: "pi"}},
		})
	}))
	defer srv.Close()

	c := api.NewRemote(srv.URL, "tok", "it")

	// The global read keeps the server's identity.
	page, err := c.WhoPage(ctx, "")
	if err != nil {
		t.Fatalf("WhoPage: %v", err)
	}
	if page.Server != serverID {
		t.Fatalf("WhoPage.Server = %q, want %q (the server's identity, not the bridge's)",
			page.Server, serverID)
	}
	if len(page.Items) != 1 || page.Items[0].Name != "pi" {
		t.Fatalf("WhoPage.Items = %+v, want the roster", page.Items)
	}
	if gotBoard != "" {
		t.Fatalf("global WhoPage sent board=%q, want none", gotBoard)
	}

	// The board-scoped read keeps the identity too, and passes the board on.
	pageB, err := c.WhoPage(ctx, "w1")
	if err != nil {
		t.Fatalf("WhoPage board: %v", err)
	}
	if pageB.Server != serverID {
		t.Fatalf("WhoPage(board).Server = %q, want %q", pageB.Server, serverID)
	}
	if gotBoard != "w1" {
		t.Fatalf("board WhoPage sent board=%q, want w1", gotBoard)
	}
}

// The roster-only methods still drop the Server field (their payload is the
// roster) — WhoPage is the one that carries the identity. This pins the
// division so a future refactor does not silently merge them.
func TestRemoteWhoDropsServerButWhoPageKeeps(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(model.WhoPage{
			Server: "v9.9.9+deadbee",
			Items:  []model.Agent{{Name: "pi"}},
		})
	}))
	defer srv.Close()

	c := api.NewRemote(srv.URL, "tok", "it")
	agents, err := c.Who(ctx)
	if err != nil {
		t.Fatalf("Who: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("Who returned %d agents, want 1", len(agents))
	}
	// Who has no Server in its return shape ([]model.Agent) — the identity
	// is simply not carried. WhoPage is the carrier (pinned above).
	page, err := c.WhoPage(ctx, "")
	if err != nil {
		t.Fatalf("WhoPage: %v", err)
	}
	if page.Server != "v9.9.9+deadbee" {
		t.Fatalf("WhoPage.Server = %q, want the server's identity", page.Server)
	}
}
