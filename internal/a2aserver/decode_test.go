// SPDX-License-Identifier: AGPL-3.0-only

// decode_test.go — LIA-434: decodeHistory tolerates legacy double-encoded
// entries (a JSON string containing the message) written before the json(?)
// write-side fix, and still skips undecodable entries.
package a2aserver

import (
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

func TestDecodeHistoryLegacyDoubleEncoded(t *testing.T) {
	docs := []string{
		`{"role":"ROLE_AGENT"}`,
		`"{\"role\":\"ROLE_USER\"}"`,
		`not json at all`,
	}
	out := decodeHistory(docs)
	if len(out) != 2 {
		t.Fatalf("decoded %d entries, want 2 (object + legacy string; garbage skipped)", len(out))
	}
	if out[0].Role != a2a.MessageRoleAgent || out[1].Role != a2a.MessageRoleUser {
		t.Fatalf("roles = %v %v, want agent then user", out[0].Role, out[1].Role)
	}
}
