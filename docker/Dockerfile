# syntax=docker/dockerfile:1

# Liaisely board: one static binary, N front doors.
#
#   Stage 1 — golang:1.26 builds a CGO-free static binary
#             (modernc.org/sqlite is pure Go; the scratch story depends on it)
#   Stage 2 — scratch: no shell, no attack surface; the single addition
#             is the CA bundle (TLS trust anchors — verified HTTPS needs
#             them; a scratch image without one can never verify a cert).
#
# The board speaks plain HTTP on the LAN behind a bearer token;
# TLS, if ever needed, belongs to a reverse proxy in front of the container.
#
# Build identity: the binary reports where it came from on every
# face — /healthz, the A2A card, `liaisely version` — as the source
# commit (short SHA, -dirty suffixed when the checkout is dirty). The
# host stamps the commit being built via --build-arg COMMIT (the image
# has no .git, so the build cannot know for itself); unset → "dev".
# Documented build command (also in docs/quickstart.md):
#
#   COMMIT=$(git rev-parse --short=12 HEAD)
#   [ -n "$(git status --porcelain)" ] && COMMIT="$COMMIT-dirty"
#   docker build --build-arg COMMIT="$COMMIT" \
#     -t liaisely:local -f docker/Dockerfile .

FROM golang:1.26 AS build
WORKDIR /src
# Module cache separate from the source copy: dependency-only rebuilds
# stay cheap on iterative builds.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG COMMIT=dev
RUN CGO_ENABLED=0 go build -trimpath \
	-tags dispatch \
	-ldflags="-s -w -X main.commit=${COMMIT}" \
	-o /out/liaisely ./cmd/liaisely

FROM scratch
COPY --from=build /out/liaisely /usr/bin/liaisely
# The CA bundle (TLS trust anchors). Go on Linux verifies against the
# system cert pool; scratch ships none, so an empty pool would fail every
# verified TLS call — the poller's https://api.github.com was the live
# instance (every observation class unreachable). This path is the
# first entry of Go's Linux cert list; the bundle is trust anchors only — no shell, no binaries, no attack surface.
COPY --from=build /etc/ssl/certs/ca-certificates.crt \
     /etc/ssl/certs/ca-certificates.crt
# The board's home: the SQLite file and its WAL sidecar live here (the
# named volume in compose.yml). serve's default DB path is ./liaisely.db.
WORKDIR /data
# One port, three faces: REST (/api/v1), MCP streamable-HTTP (/mcp),
# A2A JSON-RPC (/a2a) + the agent card.
EXPOSE 8790
# `serve` reads LIAISELY_TOKEN (required for a non-loopback listen)
# and serves until the signal arrives; compose sets the env and restart.
ENTRYPOINT ["/usr/bin/liaisely", "serve"]
