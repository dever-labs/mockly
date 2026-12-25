# syntax=docker/dockerfile:1

# ── Stage 1: Build UI ─────────────────────────────────────────────────────────
FROM node:26-alpine AS ui-builder
WORKDIR /app/ui
COPY ui/package*.json ./
RUN npm ci
COPY ui/ .
RUN npm run build

# ── Stage 2: Build Go binary ──────────────────────────────────────────────────
FROM golang:1.27-alpine AS go-builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Embed the pre-built UI
COPY --from=ui-builder /app/assets/dist ./assets/dist
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /mockly ./cmd/mockly

# ── Stage 3: Final image ──────────────────────────────────────────────────────
FROM alpine:3.25
# A fixed numeric uid/gid (65532, the conventional "nonroot" id), so that
# Kubernetes can verify runAsNonRoot from the image's USER and a volume can
# be given a matching fsGroup.
RUN apk add --no-cache ca-certificates \
    && addgroup -S -g 65532 mockly && adduser -S -u 65532 -G mockly -h /config mockly

COPY --from=go-builder --chown=mockly:mockly /mockly /usr/local/bin/mockly

# Config is mounted at runtime; /config is the default working directory
WORKDIR /config
RUN chown mockly:mockly /config
VOLUME ["/config"]

# Default storage path for `mockly registry serve` (see
# configs/registry.example.yaml); mount a volume over it to keep packs.
RUN mkdir -p /var/lib/mockly-registry && chown mockly:mockly /var/lib/mockly-registry

# 8080/9091: `mockly start` (mock HTTP, management API + UI).
# 5000: `mockly registry serve`.
EXPOSE 8080 9091 5000

# Run as a dedicated non-root user — mockly only ever listens on ports
# >1024 (see EXPOSE above), so no root privileges are needed at runtime.
# Numeric, not by name: runAsNonRoot can't verify a user name.
USER 65532:65532

ENTRYPOINT ["mockly"]
# No -c: the working directory is /config, so a mounted /config/mockly.yaml is
# picked up as the default config, and without one Mockly starts with its
# built-in defaults. (A config named with -c must exist.)
CMD ["start"]
