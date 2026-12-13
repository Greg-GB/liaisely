// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// fakes_test.go — the D3 stdio fake (testdata/fake_gateway.go.txt) is a
// scripted process: the adapter spawns a real child and speaks JSON-RPC
// over its stdio, so the fake must be a real binary. The .txt source is a
// standalone main package (stdlib only); it is copied to a temp dir and
// `go build`-ed once per test binary, shared by every test in the package.
// The temp dir is removed when the test binary exits (TestMain).
package channels

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

var (
	fakeOnce sync.Once
	fakeErr  error
	fakeDir  string
	fakeGate string
)

// TestMain removes the shared fake build dir when the tests finish.
func TestMain(m *testing.M) {
	code := m.Run()
	if fakeDir != "" {
		os.RemoveAll(fakeDir)
	}
	os.Exit(code)
}

// buildFake writes src to dir/name.go and builds it into dir/binary,
// returning the binary path.
func buildFake(dir, name, src string) (string, error) {
	srcPath := filepath.Join(dir, name+".go")
	binPath := filepath.Join(dir, name)
	if err := os.WriteFile(srcPath, []byte(src), 0o644); err != nil {
		return "", err
	}
	out, err := exec.Command("go", "build", "-o", binPath, srcPath).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("go build %s: %v: %s", srcPath, err, out)
	}
	return binPath, nil
}

func buildFakes() {
	fakeOnce.Do(func() {
		var err error
		if fakeDir, err = os.MkdirTemp("", "liaisely-fakes-*"); err != nil {
			fakeErr = err
			return
		}
		gsrc, err := os.ReadFile(filepath.Join("testdata", "fake_gateway.go.txt"))
		if err != nil {
			fakeErr = fmt.Errorf("read gateway fake: %w", err)
			return
		}
		if fakeGate, err = buildFake(fakeDir, "fake_gateway", string(gsrc)); err != nil {
			return
		}
	})
}

// fakeGateway returns the built fake-gateway binary (the D3 tuiws fake).
func fakeGateway(t *testing.T) string {
	t.Helper()
	buildFakes()
	if fakeErr != nil {
		t.Fatalf("build fakes: %v", fakeErr)
	}
	return fakeGate
}
