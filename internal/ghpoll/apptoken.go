// SPDX-License-Identifier: AGPL-3.0-only

// apptoken.go — the GitHub App credential mode (M12, LIA-168,
// docs/operations.md §3): a self-refreshing installation-token
// provider.
//
// Why it exists: installation access tokens live ONE HOUR, so the
// credential cannot be a static env value — the process must sign its
// own app JWT (RS256), exchange it for an installation token, and
// refresh before expiry. One installation token serves BOTH the
// poller's read credential and the policy's merge credential: the
// app's repo permissions (checks: read, pull requests: read+write)
// are what the credential grants — the same one-credential, both
// roles shape PAT mode has (single-credential mode, LIA-208), with a
// self-refreshing one-hour lifetime in place of the static env value.
//
// The hard parts are NOT hand-rolled: the key is parsed by stdlib
// crypto/x509 + encoding/pem, the RSA signing by stdlib crypto/rsa —
// the only imported piece is github.com/golang-jwt/jwt/v5 (the
// industry-standard JWT package, Go-team maintained, zero transitive
// deps): the owner-declared exception to the no-new-deps rule for
// security-critical, well-maintained packages (AGENTS.md, recorded
// case 2026-11-11 — already pinned in the module graph via the MCP
// SDK).
package ghpoll

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// appJWTLifetime is how long the app JWT lives: GitHub caps `exp` at
// 10 minutes; shorter is safer (the JWT exists only to mint the
// one-hour installation token).
const appJWTLifetime = 5 * time.Minute

// jwtSkew is how far in the past `iat` is set: GitHub's documented
// clock-drift cushion (their docs recommend 60 seconds).
const jwtSkew = 60 * time.Second

// refreshSkew is how early the provider mints the replacement: a
// 5-minute margin on the one-hour token — at most ~1.08 mints per
// hour, against the mint endpoint's 50/hour per-installation limit
// (never a concern, stated so a future change notices).
const refreshSkew = 5 * time.Minute

// MintError classifies a failed token mint: Unreachable is a
// transport or 5xx failure (transient — the next poll retries),
// anything else is a credential failure (a bad key, ID, or missing
// installation — a fix, not a retry). Err() is safe to log: a status
// code, never the JWT, key shape, or response body (a class, never
// the message — the §5 law).
type MintError struct {
	Unreachable bool
	Status      int // the mint's HTTP status (0: the request never answered)
}

// Error implements error.
func (e *MintError) Error() string {
	if e.Unreachable {
		return fmt.Sprintf("github app: token mint unreachable (status %d)", e.Status)
	}
	return fmt.Sprintf("github app: token mint refused (status %d)", e.Status)
}

// AppToken is the self-refreshing installation-token provider: it yields a valid
// installation token on demand, minting when the cached one is within
// refreshSkew of expiry. The mutex serializes mints (one in flight).
type AppToken struct {
	AppID          int             // the app's client/application ID (the JWT's `iss`)
	InstallationID int             // the installation the token authenticates as
	Key            *rsa.PrivateKey // the app's PEM private key, parsed at construction
	BaseURL        string          // https://api.github.com (test hook)
	HTTP           *http.Client

	mu        sync.Mutex
	token     string
	expiresAt time.Time
}

// ParseAppKey parses the app's PEM private key: PKCS1
// ("BEGIN RSA PRIVATE KEY" — what GitHub's key generator produces) or
// PKCS8 ("BEGIN PRIVATE KEY"). Anything else is refused HERE (startup),
// not at first mint: a broken key is a startup failure.
func ParseAppKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("github app: key is not PEM")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	if g, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if k, ok := g.(*rsa.PrivateKey); ok {
			return k, nil
		}
		return nil, errors.New("github app: key is not RSA")
	}
	return nil, errors.New("github app: key must be a PEM RSA private key (PKCS1 or PKCS8)")
}

// NewAppToken builds the provider with sane defaults (10s timeout —
// a mint is one small POST).
func NewAppToken(appID, installationID int, key *rsa.PrivateKey) *AppToken {
	return &AppToken{
		AppID:          appID,
		InstallationID: installationID,
		Key:            key,
		BaseURL:        DefaultBaseURL,
		HTTP:           &http.Client{Timeout: 10 * time.Second},
	}
}

// Token returns a valid installation token, minting (or refreshing)
// when the cached one is empty or within refreshSkew of expiry.
func (a *AppToken) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && time.Until(a.expiresAt) > refreshSkew {
		return a.token, nil
	}
	tok, exp, err := a.mint(ctx)
	if err != nil {
		return "", err
	}
	a.token = tok
	a.expiresAt = exp
	return tok, nil
}

// signJWT builds the app-auth JWT per GitHub's documented contract:
// RS256; `iss` = the app's ID; `iat` = now minus the 60s drift
// cushion; `exp` = now + appJWTLifetime (well under the 10-minute
// cap). The JWT is never logged or returned — it exists only inside
// one mint request.
func (a *AppToken) signJWT() (string, error) {
	now := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": a.AppID,
		"iat": now.Add(-jwtSkew).Unix(),
		"exp": now.Add(appJWTLifetime).Unix(),
	})
	return tok.SignedString(a.Key)
}

// mint signs a JWT and exchanges it for a one-hour installation token
// (POST /app/installations/{id}/access_tokens — the documented
// endpoint; the response carries the token + its expiry).
func (a *AppToken) mint(ctx context.Context) (string, time.Time, error) {
	jwtTok, err := a.signJWT()
	if err != nil {
		// A signing failure (a structurally broken key) is a
		// credential failure, not a transient.
		return "", time.Time{}, &MintError{}
	}
	url := strings.TrimSuffix(a.BaseURL, "/") + "/app/installations/" +
		strconv.Itoa(a.InstallationID) + "/access_tokens"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte("{}")))
	if err != nil {
		return "", time.Time{}, &MintError{Unreachable: true}
	}
	req.Header.Set("Authorization", "Bearer "+jwtTok)
	req.Header.Set("User-Agent", "liaisely-board-poller")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.HTTP.Do(req)
	if err != nil {
		return "", time.Time{}, &MintError{Unreachable: true}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, &MintError{Unreachable: true, Status: resp.StatusCode}
	}
	switch {
	case resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK:
		var tb struct {
			Token     string     `json:"token"`
			ExpiresAt *time.Time `json:"expires_at"`
		}
		if err := json.Unmarshal(body, &tb); err != nil || tb.Token == "" {
			// A 2xx with a wrong shape is a credential/surface
			// mismatch, not a fact worth retrying.
			return "", time.Time{}, &MintError{Status: resp.StatusCode}
		}
		exp := time.Now().Add(time.Hour) // the documented lifetime
		if tb.ExpiresAt != nil {
			exp = *tb.ExpiresAt
		}
		return tb.Token, exp, nil
	case resp.StatusCode >= 500:
		return "", time.Time{}, &MintError{Unreachable: true, Status: resp.StatusCode}
	default:
		// 4xx: a bad JWT, a bad ID, or the installation is gone —
		// the credential is broken (a fix, not a retry).
		return "", time.Time{}, &MintError{Status: resp.StatusCode}
	}
}
