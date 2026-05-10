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

# ─── Runtime stage ──────────────────────────────────────────────────
# distroless/static:nonroot ships a CA bundle, /etc/passwd with a
# `nonroot` user (UID 65532), and a writable /home/nonroot. Image is
# ~2 MB on top of the binary, so we land at ~12-15 MB total.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build --chown=65532:65532 /out/pgblame /pgblame

# Default data dir under nonroot's home so the buffer is writable.
ENV PGBLAME_DATA_DIR=/home/nonroot/.pgblame
VOLUME ["/home/nonroot/.pgblame"]

USER nonroot:nonroot

ENTRYPOINT ["/pgblame"]
CMD ["run"]
