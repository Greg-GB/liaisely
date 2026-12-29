# Security

Liaisely is a self-hosted task board. The trust boundary is the
deployment, and the auth model (per-agent tokens, the shared
operator token, the tokenless loopback default, the strict mode)
is documented in `docs/agent-quickstart.md` (the auth model) and
`docs/operations.md` (the token model).

## Threat model

The server's default listen is `:8790`, and a non-loopback listen is
refused at startup without a token — a tokenless deployment is
loopback-only, and the board reachable from another host is a
deliberate operator step (a token on the wire, or the docker/
topology behind the host's perimeter). Authentication is
bearer-token based: every agent works with its own personal token
(identity locked to the token, its hash stored — the token prints
once), and the shared token is the operator's credential. In strict
mode (the default), the shared token authenticates the admin surface
only and every work route requires a personal token; the admin and
token-management surfaces (pairing, minting, revoking, deletes) are
operator-class. Details: `docs/agent-quickstart.md` (pairing, the
strict-mode caveat) and `docs/operations.md` (the token model,
rotation, the failure ladder).

## Supported version

The latest release is the supported version; older releases are not
supported.

## Reporting a vulnerability

Report security issues privately — not as a public issue. Prefer the
repository's private vulnerability reporting (security advisories)
when it is enabled.

Contact: the maintainer.

Reports are acknowledged within a few days and worked toward a fix
or a clear "not a vulnerability" explanation. When a fix ships, the
release notes acknowledge the report without repeating the details
before the fix is out. The repo's standing rule applies to those
public artifacts: the owner's words stay the owner's — the decision
is paraphrased, never quoted.

## In scope

- The server's auth model: token handling, the pairing flow, the
  strict mode, the admin surface.
- Anything that exposes one deployment's board data to a different
  principal.
- The shipped release binaries and their build pipeline.

## Out of scope

- Vulnerabilities in third-party dependencies — report them
  upstream.
- A local deployment you run yourself — it is your perimeter.
