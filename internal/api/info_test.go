// SPDX-License-Identifier: AGPL-3.0-only

// info_test.go — the deployment-config read (M13, LIA-373):
// GET /api/v1/info returns the effective deployment layer to the
// operator class only (the shared token, the tokenless local surface,
// the locked operator-kind token) and refuses the agent class
// (agent-kind and account-kind tokens) — and no secret value leaves
// the store (the shared token is set/unset only; the roster is
// name + kind, never a token value).
package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/ghpoll"
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
)

// itInfo performs the read and decodes the response.
func itInfo(t *testing.T, e *itEnv, headers map[string]string) model.Info {
	t.Helper()
	st, data := itInfoStatus(t, e, headers)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/info: %d %s", st, data)
	}
	var info model.Info
	if err := json.Unmarshal(data, &info); err != nil {
		t.Fatalf("info body: %v\n%s", err, data)
	}
	return info
}

func itInfoStatus(t *testing.T, e *itEnv, headers map[string]string) (int, []byte) {
	t.Helper()
	return e.do(t, "GET", "/api/v1/info", headers, nil)
}

// bearerOnly builds a header set with only the bearer token (no X-Agent):
// a locked token's identity must not depend on the header.
func bearerOnly(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

func TestInfoDeploymentRead(t *testing.T) {
	e := newItEnv(t)
	info := itInfo(t, e, itHeaders("tok-setup"))

	if info.Server != "it" {
		t.Errorf("server = %q, want the build identity %q", info.Server, "it")
	}
	if info.Listen != "127.0.0.1:0" {
		t.Errorf("listen = %q, want the Config's listen", info.Listen)
	}
	if info.DBPath == "" {
		t.Error("db_path empty")
	}
	if !info.TokenSet {
		t.Error("token_set false on a token server")
	}
	if info.StrictTokens {
		t.Error("strict_tokens true on a non-strict env")
	}
	if info.Caller != "shared" {
		t.Errorf("caller = %q, want shared (the shared token)", info.Caller)
	}
	// The roster: the liveness upsert registered the X-Agent identity.
	var found bool
	for _, a := range info.Agents {
		if a.Name == "tok-setup" && a.Kind == string(model.AgentKindAgent) {
			found = true
		}
	}
	if !found {
		t.Errorf("roster missing tok-setup/agent: %+v", info.Agents)
	}
	// The roster carries the current configuration (LIA-691): after a
	// PATCH sets caps + roles, the /info roster reflects them — the admin
	// editor pre-populates from this read, so a save never clears what the
	// operator can see.
	if st, data := e.do(t, "PATCH", "/api/v1/agents/tok-setup", itHeaders("tok-setup"),
		[]byte(`{"capabilities":["coding","testing"],"roles":["reviewer"]}`)); st != http.StatusOK {
		t.Fatalf("PATCH agent config: %d %s", st, data)
	}
	info2 := itInfo(t, e, itHeaders("tok-setup"))
	for _, a := range info2.Agents {
		if a.Name != "tok-setup" {
			continue
		}
		if got := strings.Join(a.Capabilities, ","); got != "coding,testing" {
			t.Errorf("roster capabilities = %q, want coding,testing", got)
		}
		if got := strings.Join(a.Roles, ","); got != "reviewer" {
			t.Errorf("roster roles = %q, want reviewer", got)
		}
	}
	// The secret law: the shared token's VALUE never appears in the
	// body — set/unset only.
	st, data := itInfoStatus(t, e, itHeaders("tok-setup"))
	_ = st
	if bytes.Contains(data, []byte(itToken)) {
		t.Error("the response body carries the shared token value")
	}
	// The running state (M13, LIA-391): both limiters in the test
	// env's units (integration_test sets 1_000_000/min each), the
	// engine's attention defaults, and a non-negative uptime.
	if info.Rate.IP.Capacity != 1_000_000 || info.Rate.Token.Capacity != 1_000_000 {
		t.Errorf("rate capacity = %+v, want 1000000 on both limiters", info.Rate)
	}
	want := 1_000_000.0 / 60 // the limiter's per-second unit
	if info.Rate.IP.RefillPerS != want || info.Rate.Token.RefillPerS != want {
		t.Errorf("rate refill_per_s = %+v, want %v (1M/min converted)", info.Rate, want)
	}
	if info.AttentionDefaults.ActiveStaleMin != logic.DefaultActiveStaleMin ||
		info.AttentionDefaults.BlockedStaleMin != logic.DefaultBlockedStaleMin ||
		info.AttentionDefaults.ReviewStaleMin != logic.DefaultReviewStaleMin {
		t.Errorf("attention_defaults = %+v, want the engine constants", info.AttentionDefaults)
	}
	if info.UptimeS < 0 {
		t.Errorf("uptime_s = %d, want >= 0", info.UptimeS)
	}
}

func TestInfoRefusesAgentClassTokens(t *testing.T) {
	e := newItEnv(t)

	// Agent-kind: refused with FORBIDDEN, in every mode.
	agentTok := issueTokenKind(t, e, "worker", string(model.AgentKindAgent))
	st, data := itInfoStatus(t, e, bearerOnly(agentTok))
	if st != http.StatusForbidden {
		t.Fatalf("agent-kind token: %d %s, want 403", st, data)
	}
	var env model.ErrorEnvelope
	if err := json.Unmarshal(data, &env); err == nil && env.Error.Code != model.CodeForbidden {
		t.Errorf("agent-kind refusal code = %q, want FORBIDDEN", env.Error.Code)
	}

	// Account-kind: the mode B principal is refused too.
	st, data = e.do(t, "POST", "/api/v1/accounts", itHeaders("tok-setup"),
		[]byte(`{"name":"acct"}`))
	if st != http.StatusCreated {
		t.Fatalf("account create: %d %s", st, data)
	}
	var ar model.AccountResult
	if err := json.Unmarshal(data, &ar); err != nil || ar.Token == "" {
		t.Fatalf("account create body: %v\n%s", err, data)
	}
	st, data = itInfoStatus(t, e, bearerOnly(ar.Token))
	if st != http.StatusForbidden {
		t.Fatalf("account-kind token: %d %s, want 403", st, data)
	}
}

func TestInfoOperatorToken(t *testing.T) {
	e := newItEnv(t)
	opTok := issueTokenKind(t, e, "boss", string(model.AgentKindOperator))
	info := itInfo(t, e, bearerOnly(opTok))
	if info.Caller != "operator" {
		t.Errorf("caller = %q, want operator (the locked operator token)", info.Caller)
	}
}

func TestInfoStrictMode(t *testing.T) {
	e := newItEnvWithStrict(t, true)

	// Strict mode: the shared token reaches the admin surface — /info
	// is an admin route.
	info := itInfo(t, e, itHeaders("tok-setup"))
	if !info.StrictTokens {
		t.Error("strict_tokens false on a strict env")
	}
	if info.Caller != "shared" {
		t.Errorf("caller = %q, want shared", info.Caller)
	}

	// The agent class is still refused (the handler's own law, not
	// the strict gate's).
	agentTok := issueTokenKind(t, e, "worker", string(model.AgentKindAgent))
	st, data := itInfoStatus(t, e, bearerOnly(agentTok))
	if st != http.StatusForbidden {
		t.Fatalf("strict mode, agent-kind token: %d %s, want 403", st, data)
	}

	// The operator class passes in strict mode too.
	opTok := issueTokenKind(t, e, "boss", string(model.AgentKindOperator))
	info = itInfo(t, e, bearerOnly(opTok))
	if info.Caller != "operator" {
		t.Errorf("strict mode caller = %q, want operator", info.Caller)
	}
}

// newItEnvTokenless is the tokenless local surface (loopback-only by
// the §21 startup rule): the operator's credential by construction.
func newItEnvTokenless(t *testing.T) *itEnv {
	t.Helper()
	srv, err := api.New(api.Config{
		RateLimit: &api.RateLimit{Capacity: 1_000_000, RefillPerMin: 1_000_000, TokenCapacity: 1_000_000, TokenRefillPerMin: 1_000_000},
		Database:  filepath.Join(t.TempDir(), "it.db"),
		Listen:    "127.0.0.1:0",
		Version:   "it",
		Agent:     itAgent,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return &itEnv{srv: srv, ts: ts}
}

func TestInfoTokenlessLocalSurface(t *testing.T) {
	e := newItEnvTokenless(t)
	info := itInfo(t, e, itHeaders("local"))
	if info.Caller != "operator" {
		t.Errorf("caller = %q, want operator (the tokenless local surface)", info.Caller)
	}
	if info.TokenSet {
		t.Error("token_set true on a tokenless server")
	}
}

// newItEnvGitHub is the it-env with the poller's opt-in ON: a stub
// GitHub at the config's BaseURL, operator auto-merge bounds set
// (M11, LIA-576).
func newItEnvGitHub(t *testing.T, ghCfg ghpoll.Config) *itEnv {
	t.Helper()
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "5000")
		io.WriteString(w, `{"number":1,"state":"open","mergeable":true}`)
	}))
	t.Cleanup(gh.Close)
	ghCfg.BaseURL = gh.URL
	srv, err := api.New(api.Config{
		RateLimit: &api.RateLimit{Capacity: 1_000_000, RefillPerMin: 1_000_000, TokenCapacity: 1_000_000, TokenRefillPerMin: 1_000_000},
		Database:  filepath.Join(t.TempDir(), "it-gh.db"),
		Listen:    "127.0.0.1:0",
		Token:     itToken,
		Version:   "it",
		Agent:     itAgent,
		GitHub:    ghCfg,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return &itEnv{srv: srv, ts: ts}
}

// TestInfoAutoMergeBounds — the poller ON, the info read carries the
// RUNNING bounds: the operator-set values, the unset fields resolved
// to the documented defaults (the policy's law) (M11, LIA-576).
func TestInfoAutoMergeBounds(t *testing.T) {
	e := newItEnvGitHub(t, ghpoll.Config{
		Token:           "gh-token",
		Repo:            "o/r",
		MaxDiffLines:    2000,
		MaxChangedFiles: 50,
	})
	info := itInfo(t, e, itHeaders("tok-setup"))
	if !info.GitHubPoller {
		t.Fatal("github_poller false with the opt-in on")
	}
	if info.AutoMerge == nil {
		t.Fatal("auto_merge absent with the poller on")
	}
	if info.AutoMerge.MaxLines != 2000 {
		t.Errorf("max_lines = %d, want 2000 (the operator value)", info.AutoMerge.MaxLines)
	}
	if info.AutoMerge.MaxFiles != 50 {
		t.Errorf("max_files = %d, want 50 (the operator value)", info.AutoMerge.MaxFiles)
	}
	if info.AutoMerge.Frozen {
		t.Error("frozen true, want off")
	}
	if info.AutoMerge.On {
		t.Error("on = true, want false (the posture defaults off — the perimeter law)")
	}
	// The unset field resolves to the documented default (the law).
	if info.AutoMerge.NoAutoLabel != ghpoll.NoAutoLabel {
		t.Errorf("no_auto_label = %q, want the default %q", info.AutoMerge.NoAutoLabel, ghpoll.NoAutoLabel)
	}
}

// TestInfoAutoMergeDefaults — zero-config bounds resolve to the
// documented defaults (M11, LIA-576).
func TestInfoAutoMergeDefaults(t *testing.T) {
	e := newItEnvGitHub(t, ghpoll.Config{Token: "gh-token", Repo: "o/r"})
	info := itInfo(t, e, itHeaders("tok-setup"))
	if info.AutoMerge == nil {
		t.Fatal("auto_merge absent with the poller on")
	}
	if info.AutoMerge.MaxLines != ghpoll.MaxAutoDiffLines {
		t.Errorf("max_lines = %d, want the default %d", info.AutoMerge.MaxLines, ghpoll.MaxAutoDiffLines)
	}
	if info.AutoMerge.MaxFiles != ghpoll.MaxAutoChangedFiles {
		t.Errorf("max_files = %d, want the default %d", info.AutoMerge.MaxFiles, ghpoll.MaxAutoChangedFiles)
	}
	if info.AutoMerge.On {
		t.Error("on = true, want false (the posture defaults off — the perimeter law)")
	}
}

// TestInfoAutoMergeOnPosture — the explicit opt-in renders on the
// info face: on = true (the 2026-11-14 path, now a flag) (M11,
// LIA-576).
func TestInfoAutoMergeOnPosture(t *testing.T) {
	e := newItEnvGitHub(t, ghpoll.Config{Token: "gh-token", Repo: "o/r", AutoMergeOn: true})
	info := itInfo(t, e, itHeaders("tok-setup"))
	if info.AutoMerge == nil {
		t.Fatal("auto_merge absent with the poller on")
	}
	if !info.AutoMerge.On {
		t.Error("on = false, want true (the explicit opt-in)")
	}
}

// TestInfoAutoMergeOff — no opt-in, no bounds: the field is absent
// (the read renders "auto-merge: off") (M11, LIA-576).
func TestInfoAutoMergeOff(t *testing.T) {
	e := newItEnv(t)
	info := itInfo(t, e, itHeaders("tok-setup"))
	if info.AutoMerge != nil {
		t.Errorf("auto_merge = %+v, want absent (poller off)", info.AutoMerge)
	}
	if info.GitHubPoller {
		t.Error("github_poller true on a no-token env")
	}
}

// Note: the admin-route classification itself is behavior-pinned by
// TestInfoStrictMode — the shared token reaching /info in strict mode
// is only possible because the route is on the admin surface (the
// classifier is unexported; the strict gate is its only caller).
