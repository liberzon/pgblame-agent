# syntax=docker/dockerfile:1.7

# ─── Build stage ────────────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev

WORKDIR /src

# Cache modules separately so a code-only change is a fast rebuild.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go mod download

COPY . .

# Static, stripped binary. CGO disabled so we can land in scratch.
# modernc.org/sqlite is pure Go, so no cgo needed for the buffer.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
      go build \
      -trimpath \
      -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/pgblame \
      ./cmd/pgblame

# Empty dir we COPY into the runtime image to pre-create the data dir with
# nonroot ownership — distroless has no shell to mkdir/chown at build time.
RUN mkdir -p /datadir

# ─── Runtime stage ──────────────────────────────────────────────────
# distroless/static:nonroot ships a CA bundle, /etc/passwd with a
# `nonroot` user (UID 65532), and a writable /home/nonroot. Image is
# ~2 MB on top of the binary, so we land at ~12-15 MB total.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build --chown=65532:65532 /out/pgblame /pgblame

# Pre-create the data dir owned by nonroot (65532). Without this, Docker
# auto-creates the VOLUME mountpoint as root, so a fresh named volume mounted
# here is root-owned and the agent (nonroot) can't write its SQLite buffer:
# "open buffer: apply schema: unable to open database file (14)".
COPY --from=build --chown=65532:65532 /datadir /home/nonroot/.pgblame

# Default data dir under nonroot's home so the buffer is writable.
ENV PGBLAME_DATA_DIR=/home/nonroot/.pgblame
VOLUME ["/home/nonroot/.pgblame"]

USER nonroot:nonroot

ENTRYPOINT ["/pgblame"]
CMD ["run"]
