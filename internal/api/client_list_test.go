// SPDX-License-Identifier: AGPL-3.0-only

// client_list_test.go — the wire-shape pin for the two list read faces
// (Remote.ListTasks and Remote.ListTasksUnion): the client must put
// include_terminal on the wire when the caller opts out of the open-only
// default (OpenOnly=false), because the server derives
// OpenOnly = include_terminal != "true". Before this pin the client
// serialised every list filter except include_terminal, so the MCP host and
// the remote CLI silently got the open-only default no matter what they
// asked for — terminal rows never reached the agent faces.
package api_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// listWireServer answers every request with an empty page and pushes the
// query it was asked with onto seen, so a test can assert on the wire
// shape. The channel is buffered: the handler never blocks, and the
// send/receive pair is the happens-before edge the race detector needs.
func listWireServer(seen chan url.Values) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.URL.Query()
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"items":[]}`)
	}))
}

func TestRemoteListTasksIncludeTerminalWire(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name     string
		filter   model.TaskFilter
		wantSent bool   // include_terminal must be on the wire
		wantVal  string // ...with this value
		wantStat string // status, when the filter sets one
	}{
		{
			name:     "open-only default leaves the param off the wire",
			filter:   model.TaskFilter{OpenOnly: true},
			wantSent: false,
		},
		{
			name:     "opting out puts include_terminal=true on the wire",
			filter:   model.TaskFilter{OpenOnly: false},
			wantSent: true,
			wantVal:  "true",
		},
		{
			name:     "an explicit status read carries both params — the done-row case",
			filter:   model.TaskFilter{OpenOnly: false, Status: "done"},
			wantSent: true,
			wantVal:  "true",
			wantStat: "done",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(chan url.Values, 1)
			srv := listWireServer(seen)
			defer srv.Close()
			c := api.NewRemote(srv.URL, "tok", "it")
			if _, err := c.ListTasks(ctx, "w1", tc.filter, 50, 0); err != nil {
				t.Fatalf("ListTasks: %v", err)
			}
			q := <-seen
			if got := q.Has("include_terminal"); got != tc.wantSent {
				t.Fatalf("ListTasks include_terminal sent = %v, want %v", got, tc.wantSent)
			}
			if tc.wantSent && q.Get("include_terminal") != tc.wantVal {
				t.Fatalf("ListTasks include_terminal = %q, want %q", q.Get("include_terminal"), tc.wantVal)
			}
			if got := q.Get("status"); got != tc.wantStat {
				t.Fatalf("ListTasks status = %q, want %q", got, tc.wantStat)
			}
		})
	}
}

func TestRemoteListTasksUnionIncludeTerminalWire(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name     string
		filter   model.TaskFilter
		wantSent bool
		wantVal  string
	}{
		{
			name:     "open-only default leaves the param off the wire",
			filter:   model.TaskFilter{OpenOnly: true},
			wantSent: false,
		},
		{
			name:     "opting out puts include_terminal=true on the wire",
			filter:   model.TaskFilter{OpenOnly: false},
			wantSent: true,
			wantVal:  "true",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(chan url.Values, 1)
			srv := listWireServer(seen)
			defer srv.Close()
			c := api.NewRemote(srv.URL, "tok", "it")
			if _, err := c.ListTasksUnion(ctx, "it", tc.filter, 50, 0); err != nil {
				t.Fatalf("ListTasksUnion: %v", err)
			}
			q := <-seen
			if got := q.Has("include_terminal"); got != tc.wantSent {
				t.Fatalf("ListTasksUnion include_terminal sent = %v, want %v", got, tc.wantSent)
			}
			if tc.wantSent && q.Get("include_terminal") != tc.wantVal {
				t.Fatalf("ListTasksUnion include_terminal = %q, want %q", q.Get("include_terminal"), tc.wantVal)
			}
		})
	}
}
