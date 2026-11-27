# Build: docker build -f deploy/Dockerfile -t iptv-proxy:latest --build-arg VERSION=$(git describe --always --dirty) .
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/iptv-proxy ./cmd/iptv-proxy

FROM alpine:3
RUN apk add --no-cache tzdata ca-certificates wget
COPY --from=build /out/iptv-proxy /usr/local/bin/iptv-proxy
# Run as an unprivileged user; match the owner of ./data on the host (override with `user:` in compose).
USER 1000:1001
ENV IPTVP_DATA_DIR=/data \
    IPTVP_STREAM_ADDR=:8095 \
    IPTVP_ADMIN_ADDR=:8096
EXPOSE 8095 8096
HEALTHCHECK --interval=30s --timeout=5s CMD wget -q -O- http://127.0.0.1:8095/healthz || exit 1
ENTRYPOINT ["iptv-proxy"]
