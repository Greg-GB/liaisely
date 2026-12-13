# TLS deployment — built-in (default) + reverse-proxy (alternative)

**Gate:** the operator's path to TLS in front of `liaisely serve`: the
built-in listener (the default story) and the reverse proxy
(the alternative, for proxy-managed certificates). Bar: standing bar
green; the acceptance pins are `internal/api/tls_test.go` and
`internal/cli/tls_test.go`.

The default was *plain HTTP on the LAN with token auth*; the proxy recipe
was written as the "later". The engine now serves TLS itself, so the
built-in listener is the default story and the proxy is the alternative — chosen when the
proxy's certificate management (automatic renewal, SNI, multi-domain)
is the point, not its TLS.

## 0. Recorded decisions

- **Built-in TLS is the default story.** `serve` accepts
  `--tls-cert`/`--tls-key` (or `LIAISELY_TLS_CERT`/`LIAISELY_TLS_KEY`):
  with both set, the listen port serves HTTPS only — no cleartext on
  the same port (a plaintext request is refused at the handshake).
  Without them, plain HTTP, byte-for-byte today. Stdlib `net/http` —
  no new dependency. A partial pair (one of cert/key) is a startup
  refusal: a half-configured listener must not fall back to plain HTTP
  while the operator believes it is TLS-protected.
- **One port, every face.** The TLS listener wraps the same mux: REST,
  MCP streamable-HTTP, and the A2A agent card all ride it (the
  one-port law holds over TLS; pinned in `internal/api/tls_test.go`).
- **TLS is transport protection only. The token still governs auth.**
  Every API call still requires `Authorization: Bearer <token>`; the
  board still rejects bad tokens (401) and still attributes actors by
  token. No basic-auth in front of the board (either path) — two auth
  layers is two failure modes, and the per-agent tokens and audit-log
  actor attribution depend on the board checking the token itself.
- **Private-LAN scope.** No public-internet/ACME-on-public-DNS path:
  the board is a private-network deployment (locked decision). The
  certificate source is the LAN's own CA (Caddy's internal CA is the
  zero-maintenance one); a DNS-01 variant is noted for LANs with an
  API-accessible internal DNS.

## 1. Built-in TLS (the default story)

```
LAN clients (agents, the operator's host)
        │  https://<board-host>:8790
        ▼
  liaisely serve (container)  —  TLS terminated in the engine
```

Bring-up (the `serve` flags; the docker-compose change is to PUBLISH
the port, the reverse of the proxy topology):

```yaml
    ports:
      - "8790:8790"   # the port is now TLS; publishing it to the LAN is the point
```

```sh
liaisely serve \
  --listen :8790 --token "$(cat data/token)" \
  --tls-cert /certs/<board>.lan.tld.crt \
  --tls-key  /certs/<board>.lan.tld.key
# env form: LIAISELY_TLS_CERT / LIAISELY_TLS_KEY (the flag wins when both
# are set; either half alone is a startup refusal)
```

**Client trust.** The clients must trust the cert (the one per-client
step, same as the proxy path): install the LAN CA's root into each
client's trust store (`caddy trust`-style for a Caddy-internal-CA
cert), or point a specific tool at the root with its own flag
(`--cacert`). A self-signed leaf works the same way — clients trust
that leaf itself.

**Switching the agents.** The URL changes, nothing else:
`LIAISELY_URL=http://<board-host>:8790` →
`LIAISELY_URL=https://<board-host>:8790`. The token is the same string,
sent the same way.

**Renewal.** The engine reads the cert + key once at startup — a
renewed certificate takes effect on the next serve restart (a
compose restart suffices; the board's state is the DB, not the
process). That is the standing difference from Caddy (renews in the
background, no restart): if renewal cadence is the pain, that is the
argument for the proxy below.

**Cleartext on the port is gone.** With the pair set, a plaintext
request to 8790 never gets an HTTP 2xx — the TLS handshake fails (or
the server's 400 refusal). There is no cleartext fallback on the port,
by construction: one listener, one scheme.

## 2. Reverse proxy (the alternative)

Choose the proxy when the proxy's CERTIFICATE MANAGEMENT is the point:
automatic background renewal (Caddy's internal CA), SNI / multi-domain
on one listener, or a host fleet where the proxy is already the
standard. The topology (board behind a loopback-only listener):

```
LAN clients (agents, the operator's host)
        │  https://<board>.<lan.tld>  (443)
        ▼
  Caddy (or nginx) on the board host      ← only thing exposed to the LAN
        │  http (plain)
        ▼
  127.0.0.1:8790  —  liaisely serve (container)
```

The board container keeps listening on loopback
(`127.0.0.1:8790`); only the proxy is LAN-reachable (443). **docker-compose change** (the whole container-side edit):

```yaml
    ports:
      - "127.0.0.1:8790:8790"   # was "8790:8790" — stop publishing to all interfaces
```

After the switch, `ss -ltn` on the host shows 8790 bound to 127.0.0.1
only, and the container is unreachable from the LAN except through the
proxy. The proxy and the board share the host (or the LAN gateway); if
they are on different hosts, point `reverse_proxy` at
`<board-host>:8790` and publish 8790 to the proxy host only — the rest
of the recipe is unchanged.

### 2.1 Caddy (primary)

Caddy exists to make certificates non-incidental: it issues from its
own internal CA, renews in the background (internal certs are
short-lived, ~2 weeks — renewal is automatic, there is nothing to
schedule), and handles the long-lived streams the board speaks (watch
streams, MCP streamable-HTTP) with no extra config — its
`reverse_proxy` passes WebSocket upgrades and chunked/streaming
responses through as-is.

`/etc/caddy/Caddyfile` on the board host:

```
<board>.<lan.tld> {
	tls internal
	reverse_proxy 127.0.0.1:8790
}
```

That is the whole file. `tls internal` tells Caddy to issue
`<board>.<lan.tld>` from its local root CA instead of ACME.

**Clients trust the root once, per machine** (the only per-client
step, and it survives renews — the root does not rotate):

- easiest: run `caddy trust` on the client (installs Caddy's internal
  root into the system trust store);
- or export the root from the proxy host's Caddy storage
  (`<storage-path>/pki/authorities/local/` — the `root.cer` file) and
  add it to the client's trust store by whatever means the client uses
  (system pool, `--cacert` for a specific tool).

**Variant — internal DNS with API access:** if the LAN runs DNS with
an automation API, replace `tls internal` with a DNS-01 challenge
(`tls { dns <provider> }` in the site block) and issue against the
internal zone; clients then trust the internal DNS's CA instead.
Everything else is identical.

### 2.2 nginx (fallback variant)

For hosts where nginx is the standard. The difference from Caddy is
manual: certificate renewal is a job, not a behavior. Use certbot if
the internal DNS supports it, or a cert from the LAN's own CA.

```nginx
server {
    listen 443 ssl;
    http2 on;
    server_name <board>.<lan.tld>;
    ssl_certificate     /etc/ssl/lan/<board>.lan.tld.crt;
    ssl_certificate_key /etc/ssl/lan/<board>.lan.tld.key;

    location / {
        proxy_pass http://127.0.0.1:8790;
        # long-lived streams (watch, MCP streamable-HTTP) + upgrades:
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_set_header Host $host;
        # Authorization passes through by default — do not add a
        # proxy_auth layer or strip the header here.
    }
}
```

Renewal: `certbot renew --deploy-hook 'systemctl reload nginx'` on a
timer, or a long-lived internal-CA cert renewed when it expires. The
`Upgrade`/`Connection` headers are nginx's manual equivalent of what
Caddy does by default — without them the watch stream and any
WebSocket-facing path will hang.

## 3. Token auth: what changes, what doesn't (both paths)

- **Changes:** the URL. Agent environments switch
  `LIAISELY_URL=http://<board-host>:8790` → the TLS URL (the direct
  port for built-in, the proxy's 443 name for the proxy). The token is
  the same string, sent the same way.
- **Doesn't change:** the auth model. The proxy (when present) is not
  an auth authority; it cannot mint, check, or revoke. A missing or
  wrong token is still a 401 from the board, with the board's usual
  error envelope, and the audit log still attributes the call to the
  token's agent. If auth appears to "break" after the switch, the
  board is fine and the client either lacks the root cert (TLS
  handshake fails — a different error) or is still pointing at the old
  URL.
- **Do not** put basic-auth or header-rewriting in a proxy "just in
  case": the board's per-agent tokens and the dispatcher's identity
  model both assume the board is the authority on tokens.

## 4. Verification (the live gate)

Run from a LAN client that trusts the cert/root:

```sh
# 1. health over TLS — the build identity must read through
LIAISELY_URL=https://<board-host>:8790 LIAISELY_TOKEN="$(cat <token-file>)" \
  liaisely health
#    expect: {"ok":true,"version":"<12-char sha>","seq":N,"uptime_s":M}

# 2. a long-lived stream over TLS (proves non-JSON pass-through):
#    liaisely watch should tick on board activity
LIAISELY_URL=https://<board-host>:8790 ... liaisely watch --limit 1

# 3. the auth model is intact: a wrong token still 401s at the board
#    (not a proxy error page)

# 4. no cleartext on the TLS port (built-in path): a plaintext request
#    to the port is refused (handshake failure, or the server's 400)
curl -s http://<board-host>:8790/healthz   # expect: refused, not a 2xx
```

Failure ladder: TLS handshake failure → client lacks the root (install
it, §1/§2.1); 401 → token problem, board-side (the proxy, if any, is
not involved); 502 (proxy path) → proxy up, board down (check the
serve log, per `docs/operations.md` §2).

## 5. What this does NOT do

- No mTLS / per-client certificate auth: the token model is
  unchanged; clients are identified by tokens, not certs.
- No public-internet exposure path: if the board ever leaves the LAN,
  (and the cert management that implies), that is a new milestone
  decision (auth model, rate limiting, the token's blast radius), not a
  recipe tweak.
- No automatic cert renewal in the engine: a renewed built-in cert
  takes effect on the next restart (§1). Background renewal is the
  proxy path's argument for existing (§2).
