# Build stage
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

RUN apk add --no-cache git

WORKDIR /build
ENV GOWORK=off GOFLAGS=-mod=readonly

ARG VERSION=dev
ARG COMMIT=unknown

COPY go.mod go.sum ./
COPY scripts/ scripts/
COPY patches/ patches/
RUN go run ./scripts/prepare-singbox.go
RUN go run ./scripts/prepare-xray
RUN go run ./scripts/prepare-transports

COPY . .

ARG TARGETOS=linux
ARG TARGETARCH
ARG NODE_TAGS="with_quic with_utls with_wireguard with_clash_api"
RUN --mount=type=cache,target=/go/pkg/mod go run ./scripts/verify-prepared -packages "$NODE_TAGS" -os "$TARGETOS" -arch "$TARGETARCH"

RUN --mount=type=cache,target=/go/pkg/mod CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -ldflags "-s -w \
    -X main.version=${VERSION} \
    -X main.commit=${COMMIT} \
    -X main.buildTime=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    -tags "$NODE_TAGS" \
    -o xboard-node ./cmd/xboard-node

# Runtime stage — sing-box & xray-core are embedded as Go libraries
FROM alpine:3.20

RUN apk add --no-cache ca-certificates tzdata

COPY --from=builder /build/xboard-node /usr/local/bin/xboard-node

RUN mkdir -p /etc/xboard-node

WORKDIR /etc/xboard-node

# Config can be provided via file mount OR environment variables.
# Env var mode (no config file needed):
#   docker run -d --network=host \
#     -e apiHost=https://panel.example.com \
#     -e apiKey=YOUR_TOKEN \
#     -e nodeID=1 \
#     xboard-node:local
#
# Supported env vars:
#   apiHost  / API_HOST    → panel URL
#   apiKey   / API_KEY     → server token
#   nodeID   / NODE_ID     → node ID
#   nodeType / NODE_TYPE   → node type (optional)
#   kernel   / KERNEL_TYPE → singbox (default) or xray
#   domain   / DOMAIN      → TLS domain (enables auto_tls)
#   certFile / CERT_FILE   → TLS cert path
#   keyFile  / KEY_FILE    → TLS key path
#   logLevel / LOG_LEVEL   → log level

ENTRYPOINT ["xboard-node"]
CMD ["-c", "/etc/xboard-node/config.yml"]
