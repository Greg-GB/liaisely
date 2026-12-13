// SPDX-License-Identifier: AGPL-3.0-only

// client_failures_test.go — the failure-truth law (LIA-705): a client
// error must say which side of the wire the failure happened on, because
// the retry decision follows from it:
//
//   - the request NEVER left (transport refused) → "safe to retry";
//   - the request LEFT and the response is unusable (the stream broke, or
//     the body does not parse — a truncated body takes the decode path, a
//     clean EOF ends the read) → "the operation MAY have been applied;
//     check the board before retrying".
//
// The incident this pins: filing LIA-686, the first task add created the
// row on the server and reported a bare parse failure to the client; the
// natural retry created LIA-687, a duplicate that had to be deleted. A
// bare error after a send is an invitation to a blind second write.
package api_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
)

func TestRemoteFailureTruth(t *testing.T) {
	ctx := context.Background()

	// 1. Never left: the transport is refused. The message must say so —
	// this is the only failure side where a retry is unambiguously safe.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens here any more
	c := api.NewRemote("http://"+addr, "tok", "it")
	_, err = c.GetBoard(ctx, "w1")
	if err == nil {
		t.Fatal("a refused connection must fail")
	}
	if !strings.Contains(err.Error(), "never reached the server") {
		t.Fatalf("refused connection must name the side: %v", err)
	}
	if !strings.Contains(err.Error(), "safe to retry") {
		t.Fatalf("a request that never left is safe to retry — say so: %v", err)
	}

	// 2. Left, truncated: the body ends mid-JSON. A clean EOF ends the
	// read without an error, so the failure surfaces at the decode — the
	// law is the same either way: it may have applied.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		io.WriteString(w, `{"name":"w1","workflow":{"roles":["start","`) // truncated
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
			}
		}
	}))
	defer srv.Close()
	c2 := api.NewRemote(srv.URL, "tok", "it")
	_, err = c2.GetBoard(ctx, "w1")
	if err == nil {
		t.Fatal("a truncated body must fail")
	}
	if !strings.Contains(err.Error(), "MAY have been applied") {
		t.Fatalf("a truncated response must say the operation may have applied: %v", err)
	}
	if !strings.Contains(err.Error(), "before retrying") {
		t.Fatalf("the message must gate the retry: %v", err)
	}

	// 3. Left, unparseable: a 200 with a body that is not JSON at all
	// (the observed incident shape: the server answered, the client
	// could not read the answer).
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		io.WriteString(w, "not-json{{")
	}))
	defer srv2.Close()
	c3 := api.NewRemote(srv2.URL, "tok", "it")
	_, err = c3.GetBoard(ctx, "w1")
	if err == nil {
		t.Fatal("an unparseable 200 must fail")
	}
	if !strings.Contains(err.Error(), "MAY have been applied") {
		t.Fatalf("an unparseable 200 must say the operation may have applied: %v", err)
	}
	if !strings.Contains(err.Error(), "before retrying") {
		t.Fatalf("the message must gate the retry: %v", err)
	}

	// 4. Left, hard reset: the stream breaks mid-read (the ReadAll path,
	// distinct from the decode path above). The reset is forced with
	// SO_LINGER 0; on a platform that delivers a clean EOF instead, the
	// decode path carries the same law — the assertion accepts either.
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		io.WriteString(w, `{"name":"w1"`)
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Skip("server does not hijack")
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Skip("hijack failed: " + err.Error())
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			tc.SetLinger(0)
		}
		conn.Close()
	}))
	defer srv3.Close()
	c4 := api.NewRemote(srv3.URL, "tok", "it")
	_, err = c4.GetBoard(ctx, "w1")
	if err == nil {
		t.Fatal("a reset stream must fail")
	}
	if !strings.Contains(err.Error(), "MAY have been applied") {
		t.Fatalf("a broken stream must say the operation may have applied: %v", err)
	}
}
