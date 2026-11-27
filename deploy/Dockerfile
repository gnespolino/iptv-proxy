# syntax=docker/dockerfile:1
# Build: docker build -f deploy/Dockerfile -t iptv-proxy:latest --build-arg VERSION=$(git describe --always --dirty) .
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY . .
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/iptv-proxy ./cmd/iptv-proxy

FROM alpine:3
RUN apk add --no-cache tzdata ca-certificates wget
COPY --from=build /out/iptv-proxy /usr/local/bin/iptv-proxy
LABEL org.opencontainers.image.source="https://github.com/gnespolino/iptv-proxy" \
      org.opencontainers.image.title="iptv-proxy" \
      org.opencontainers.image.description="Xtream Codes and M3U IPTV proxy with live buffering, connection arbitration, VOD cache, and EPG"
# Run as an unprivileged user; match the owner of ./data on the host (override with `user:` in compose).
USER 1000:1000
ENV IPTVP_DATA_DIR=/data \
    IPTVP_STREAM_ADDR=:8095 \
    IPTVP_ADMIN_ADDR=:8096
EXPOSE 8095 8096
HEALTHCHECK --interval=30s --timeout=5s CMD wget -q -O- http://127.0.0.1:8095/healthz || exit 1
ENTRYPOINT ["iptv-proxy"]
