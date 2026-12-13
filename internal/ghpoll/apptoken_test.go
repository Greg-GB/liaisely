// SPDX-License-Identifier: AGPL-3.0-only

// apptoken_test.go — the GitHub App credential mode (M12, LIA-168,
// docs/operations.md §3): the app JWT contract (RS256; iss = the app
// ID; iat with the 60s drift cushion; exp under the 10-minute cap),
// the installation-token mint discipline (one mint per token
// lifetime, a replacement when the cached token is near expiry), the
// MintError classification (unreachable = transient, the next poll
// retries; refused = a broken credential, a fix not a retry), the
// no-secrets law (error text carries a status, never the JWT or the
// token), and the TokenFunc wiring into the Client and the Merger —
// one installation token serves both roles, and a mint failure maps
// to the poller's / merger's failure classes.
package ghpoll

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/golang-jwt/jwt/v5"
)

const (
	testAppID  = 12345
	testInstID = 777
)

// testKey generates a fresh 2048-bit RSA key (what GitHub's app key
// generator produces) and returns it plus both PEM encodings: PKCS1
// (the generator's output) and PKCS8 (the common export form) —
// ParseAppKey must accept both.
func testKey(t *testing.T) (key *rsa.PrivateKey, pkcs1, pkcs8 []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pkcs1 = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	b8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	pkcs8 = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b8})
	return key, pkcs1, pkcs8
}

// mintHarness is a stub of the app's mint endpoint
// (POST /app/installations/{id}/access_tokens): it counts calls,
// records the app JWT it was given (the contract check), and answers
// with the configured status and token.
type mintHarness struct {
	mu      sync.Mutex
	n       int
	lastJWT string
	status  int
	token   string
	expires time.Time // reported expires_at (zero = omit the field)
	srv     *httptest.Server
}

func newMintHarness(t *testing.T, status int, token string, expires time.Time) *mintHarness {
	t.Helper()
	h := &mintHarness{status: status, token: token, expires: expires}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/"+strconv.Itoa(testInstID)+"/access_tokens" {
			t.Errorf("unexpected mint request: %s %s", r.Method, r.URL.Path)
		}
		h.mu.Lock()
		h.n++
		h.lastJWT = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		h.mu.Unlock()
		if h.status == http.StatusCreated || h.status == http.StatusOK {
			w.WriteHeader(http.StatusCreated)
			resp := map[string]any{"token": h.token}
			if !h.expires.IsZero() {
				resp["expires_at"] = h.expires.Format(time.RFC3339)
			}
			json.NewEncoder(w).Encode(resp)
			return
		}
		w.WriteHeader(h.status)
		io.WriteString(w, "stub refusal")
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *mintHarness) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n
}

func (h *mintHarness) jwt() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastJWT
}

// The opt-in gate gains its second credential kind: the app
// credential alone enables the poller (no static token needed).
func TestConfigEnabledApp(t *testing.T) {
	if !(Config{App: &AppToken{}}).Enabled() {
		t.Fatal("the app credential must enable the poller")
	}
}

// TestParseAppKey pins both PEM encodings and the startup refusals:
// not-PEM, and PEM that is not an RSA key. A broken key is a startup
// failure, not a first-mint failure (the CLI parses the key file at
// boot on this path).
func TestParseAppKey(t *testing.T) {
	key, pkcs1, pkcs8 := testKey(t)
	for name, pemBytes := range map[string][]byte{"pkcs1": pkcs1, "pkcs8": pkcs8} {
		got, err := ParseAppKey(pemBytes)
		if err != nil {
			t.Fatalf("ParseAppKey(%s): %v", name, err)
		}
		if got.N.Cmp(key.N) != 0 {
			t.Fatalf("ParseAppKey(%s): parsed a different key", name)
		}
	}
	if _, err := ParseAppKey([]byte("not pem at all")); err == nil {
		t.Fatal("non-PEM must be refused")
	}
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ec key: %v", err)
	}
	b, err := x509.MarshalPKCS8PrivateKey(ec)
	if err != nil {
		t.Fatalf("marshal ec pkcs8: %v", err)
	}
	ecPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b})
	if _, err := ParseAppKey(ecPEM); err == nil {
		t.Fatal("a non-RSA key must be refused")
	}
}

// TestAppTokenJWTContract pins GitHub's documented app JWT: RS256
// (a different algorithm would not verify — and is refused by the
// explicit method allow-list), iss = the app ID, iat set 60s in the
// past (the documented clock-drift cushion), exp under the 10-minute
// cap.
func TestAppTokenJWTContract(t *testing.T) {
	key, _, _ := testKey(t)
	h := newMintHarness(t, http.StatusCreated, "secret-install-token", time.Now().Add(time.Hour))
	app := NewAppToken(testAppID, testInstID, key)
	app.BaseURL = h.srv.URL
	tok, err := app.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok != "secret-install-token" {
		t.Fatalf("token = %q", tok)
	}
	if h.count() != 1 {
		t.Fatalf("mints = %d, want 1", h.count())
	}
	parsed, err := jwt.Parse(h.jwt(), func(*jwt.Token) (any, error) {
		return &key.PublicKey, nil
	}, jwt.WithValidMethods([]string{"RS256"}))
	if err != nil || !parsed.Valid {
		t.Fatalf("the app JWT must verify with the app's public key: %v", err)
	}
	claims := parsed.Claims.(jwt.MapClaims)
	iss, _ := claims["iss"].(float64)
	if int(iss) != testAppID {
		t.Fatalf("iss = %v, want %d", claims["iss"], testAppID)
	}
	iat, _ := claims["iat"].(float64)
	exp, _ := claims["exp"].(float64)
	now := time.Now().Unix()
	if iat < float64(now-int64(jwtSkew.Seconds())-5) || iat > float64(now-int64(jwtSkew.Seconds())+5) {
		t.Fatalf("iat = %v, want now-%ds (±5s)", iat, int(jwtSkew.Seconds()))
	}
	if exp-float64(iat) != float64((appJWTLifetime + jwtSkew).Seconds()) {
		t.Fatalf("exp-iat = %v, want %ds", exp-float64(iat), int((appJWTLifetime + jwtSkew).Seconds()))
	}
	if exp > float64(now+int64(10*time.Minute.Seconds())) {
		t.Fatalf("exp exceeds GitHub's 10-minute cap: %v", exp)
	}
}

// TestAppTokenCachesAndRefreshes pins the mint discipline: one mint
// per token lifetime (Token() hits the cache while the token has
// more than refreshSkew left), a replacement when the cached token
// is near expiry (forced directly here — same package).
func TestAppTokenCachesAndRefreshes(t *testing.T) {
	key, _, _ := testKey(t)
	h := newMintHarness(t, http.StatusCreated, "secret-install-token", time.Now().Add(time.Hour))
	app := NewAppToken(testAppID, testInstID, key)
	app.BaseURL = h.srv.URL
	one, err := app.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	two, err := app.Token(context.Background())
	if err != nil {
		t.Fatalf("Token (cached): %v", err)
	}
	if one != two {
		t.Fatal("the cached token must be served, not re-minted")
	}
	if h.count() != 1 {
		t.Fatalf("mints = %d, want 1 (cached)", h.count())
	}
	// Force the cached token past the refresh skew: the next call
	// must mint a replacement.
	app.mu.Lock()
	app.expiresAt = time.Now().Add(-time.Minute)
	app.mu.Unlock()
	if _, err := app.Token(context.Background()); err != nil {
		t.Fatalf("Token (refresh): %v", err)
	}
	if h.count() != 2 {
		t.Fatalf("mints = %d, want 2 after expiry", h.count())
	}
}

// A token the server reports as expiring INSIDE the refresh skew
// must be replaced on the next call, not served — the 5-minute
// margin on the 1-hour lifetime is what keeps a request from ever
// carrying an expired token.
func TestAppTokenShortExpiryRefreshes(t *testing.T) {
	key, _, _ := testKey(t)
	h := newMintHarness(t, http.StatusCreated, "secret-install-token", time.Now().Add(2*time.Minute))
	app := NewAppToken(testAppID, testInstID, key)
	app.BaseURL = h.srv.URL
	if _, err := app.Token(context.Background()); err != nil {
		t.Fatalf("Token: %v", err)
	}
	if _, err := app.Token(context.Background()); err != nil {
		t.Fatalf("Token (short expiry): %v", err)
	}
	if h.count() != 2 {
		t.Fatalf("mints = %d, want 2 (a token expiring within the skew must be re-minted)", h.count())
	}
}

// TestAppTokenMintErrors pins the classification: 4xx is a
// credential failure (a bad key/ID/permission — a fix, not a
// retry); 5xx is unreachable (transient — the next poll retries).
// And the no-secrets law: the error text carries the status code —
// never the JWT or the token value.
func TestAppTokenMintErrors(t *testing.T) {
	key, _, _ := testKey(t)
	cases := []struct {
		name        string
		status      int
		wantUnreach bool
	}{
		{"401", http.StatusUnauthorized, false},
		{"404", http.StatusNotFound, false},
		{"500", http.StatusInternalServerError, true},
		{"503", http.StatusServiceUnavailable, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newMintHarness(t, c.status, "secret-install-token", time.Time{})
			app := NewAppToken(testAppID, testInstID, key)
			app.BaseURL = h.srv.URL
			_, err := app.Token(context.Background())
			var me *MintError
			if !errors.As(err, &me) {
				t.Fatalf("err = %T %v, want *MintError", err, err)
			}
			if me.Unreachable != c.wantUnreach || me.Status != c.status {
				t.Fatalf("MintError = %+v, want Unreachable=%v Status=%d", me, c.wantUnreach, c.status)
			}
			if strings.Contains(err.Error(), "secret-install-token") {
				t.Fatalf("error text leaks the token: %s", err)
			}
			if strings.Contains(err.Error(), h.jwt()) {
				t.Fatalf("error text leaks the JWT: %s", err)
			}
		})
	}
	// Transport: the mint endpoint is gone.
	h := newMintHarness(t, http.StatusCreated, "secret-install-token", time.Time{})
	app := NewAppToken(testAppID, testInstID, key)
	app.BaseURL = h.srv.URL
	h.srv.Close()
	_, err := app.Token(context.Background())
	var me *MintError
	if !errors.As(err, &me) || !me.Unreachable {
		t.Fatalf("a transport failure must classify Unreachable: %v", err)
	}
}

// A failed mint caches NOTHING: the next call mints again (it never
// serves a broken credential, and a transient 5xx does not poison
// the provider).
func TestAppTokenFailedMintNotCached(t *testing.T) {
	key, _, _ := testKey(t)
	h := newMintHarness(t, http.StatusInternalServerError, "secret-install-token", time.Time{})
	app := NewAppToken(testAppID, testInstID, key)
	app.BaseURL = h.srv.URL
	if _, err := app.Token(context.Background()); err == nil {
		t.Fatal("a 5xx mint must fail")
	}
	if _, err := app.Token(context.Background()); err == nil {
		t.Fatal("the second mint must fail too (still 5xx)")
	}
	if h.count() != 2 {
		t.Fatalf("mints = %d, want 2 (a failed mint must not be cached)", h.count())
	}
}

// A 2xx with a wrong shape (no token field) is a credential/surface
// mismatch: refused (not unreachable), and never served.
func TestAppTokenMalformedMintBody(t *testing.T) {
	key, _, _ := testKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"nope":true}`)
	}))
	t.Cleanup(srv.Close)
	app := NewAppToken(testAppID, testInstID, key)
	app.BaseURL = srv.URL
	_, err := app.Token(context.Background())
	var me *MintError
	if !errors.As(err, &me) || me.Unreachable || me.Status != http.StatusOK {
		t.Fatalf("err = %v, want a refused 200", err)
	}
}

// TestClientAppTokenFunc pins the app-mode wiring on the READ client:
// the request carries the minted installation token (the static
// Token field is ignored), and a mint failure maps to the poller's
// failure classes — unreachable mint → PRErrorUnreachable, refused
// mint → PRErrorUnauthorized. A class, never the message.
func TestClientAppTokenFunc(t *testing.T) {
	key, _, _ := testKey(t)
	h := newMintHarness(t, http.StatusCreated, "secret-install-token", time.Now().Add(time.Hour))
	app := NewAppToken(testAppID, testInstID, key)
	app.BaseURL = h.srv.URL

	var gotAuth string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("X-RateLimit-Remaining", "100")
		io.WriteString(w, `{"number":42,"state":"open"}`)
	}))
	t.Cleanup(api.Close)

	cl := NewClient("static-token") // must be ignored in app mode
	cl.BaseURL = api.URL
	cl.TokenFunc = app.Token
	if _, _, err := cl.GetPull(context.Background(), "o/r", 42); err != nil {
		t.Fatalf("GetPull: %v", err)
	}
	if gotAuth != "Bearer secret-install-token" {
		t.Fatalf("Authorization = %q, want the minted installation token", gotAuth)
	}
}

func TestClientMintFailureClasses(t *testing.T) {
	cases := []struct {
		name string
		fn   func(context.Context) (string, error)
		want string
	}{
		{"unreachable", func(ctx context.Context) (string, error) {
			return "", &MintError{Unreachable: true, Status: 500}
		}, model.PRErrorUnreachable},
		{"refused", func(ctx context.Context) (string, error) {
			return "", &MintError{Status: 401}
		}, model.PRErrorUnauthorized},
		{
			// A non-MintError from the provider is a credential
			// failure by default: refused, not unreachable.
			"non-mint-error", func(ctx context.Context) (string, error) {
				return "", errors.New("provider broken")
			}, model.PRErrorUnauthorized,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// The API server is never reached: the mint fails first.
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("the request must not leave when the mint fails")
			}))
			t.Cleanup(api.Close)
			cl := NewClient("")
			cl.BaseURL = api.URL
			cl.TokenFunc = c.fn
			_, _, err := cl.GetPull(context.Background(), "o/r", 42)
			var pe *PollError
			if !errors.As(err, &pe) {
				t.Fatalf("err = %T %v, want *PollError", err, err)
			}
			if pe.Class != c.want {
				t.Fatalf("class = %s, want %s", pe.Class, c.want)
			}
		})
	}
}

// TestMergerAppTokenFunc pins the app-mode wiring on the MERGE act:
// the merge request carries the minted installation token — the
// SAME provider as the read client (one token, both roles) — and a
// mint failure maps to the merger's classes.
func TestMergerAppTokenFunc(t *testing.T) {
	key, _, _ := testKey(t)
	h := newMintHarness(t, http.StatusCreated, "secret-install-token", time.Now().Add(time.Hour))
	app := NewAppToken(testAppID, testInstID, key)
	app.BaseURL = h.srv.URL

	var gotAuth string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"sha":"c0ffee","merged":true}`)
	}))
	t.Cleanup(api.Close)

	m := NewMerger("static-token") // must be ignored in app mode
	m.BaseURL = api.URL
	m.TokenFunc = app.Token
	sha, err := m.MergePull(context.Background(), "o/r", 42)
	if err != nil {
		t.Fatalf("MergePull: %v", err)
	}
	if sha != "c0ffee" {
		t.Fatalf("sha = %q", sha)
	}
	if gotAuth != "Bearer secret-install-token" {
		t.Fatalf("Authorization = %q, want the minted installation token", gotAuth)
	}
}

func TestMergerMintFailureClasses(t *testing.T) {
	cases := []struct {
		name string
		fn   func(context.Context) (string, error)
		want string
	}{
		{"unreachable", func(ctx context.Context) (string, error) {
			return "", &MintError{Unreachable: true, Status: 500}
		}, MergeUnreachable},
		{"refused", func(ctx context.Context) (string, error) {
			return "", &MintError{Status: 401}
		}, MergeForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("the merge request must not leave when the mint fails")
			}))
			t.Cleanup(api.Close)
			m := NewMerger("")
			m.BaseURL = api.URL
			m.TokenFunc = c.fn
			_, err := m.MergePull(context.Background(), "o/r", 42)
			var me *MergeError
			if !errors.As(err, &me) {
				t.Fatalf("err = %T %v, want *MergeError", err, err)
			}
			if me.Class != c.want {
				t.Fatalf("class = %s, want %s", me.Class, c.want)
			}
		})
	}
}

// TestNewPolicyAppMode pins the "one token, both roles" wiring at
// the policy: the app credential sets TokenFunc on BOTH the read
// client and the merger, and a Config with only the app credential
// (no static token) constructs — the app credential is an opt-in in
// its own right. Provider identity is pinned
// behaviorally: both roles resolve through the ONE cached provider
// (the second resolution is a cache hit, not a second mint).
func TestNewPolicyAppMode(t *testing.T) {
	key, _, _ := testKey(t)
	h := newMintHarness(t, http.StatusCreated, "secret-install-token", time.Now().Add(time.Hour))
	app := NewAppToken(testAppID, testInstID, key)
	app.BaseURL = h.srv.URL
	p := NewPolicy(Config{App: app}, nil, nil, discardLog())
	if p.read.TokenFunc == nil || p.merge.TokenFunc == nil {
		t.Fatal("the app credential must wire TokenFunc on the read client AND the merger")
	}
	one, err := p.read.TokenFunc(context.Background())
	if err != nil {
		t.Fatalf("read TokenFunc: %v", err)
	}
	two, err := p.merge.TokenFunc(context.Background())
	if err != nil {
		t.Fatalf("merge TokenFunc: %v", err)
	}
	if one != two {
		t.Fatal("both roles must resolve to the same installation token")
	}
	if h.count() != 1 {
		t.Fatalf("mints = %d, want 1 — both roles share ONE provider (the second resolution is cached)", h.count())
	}
}
