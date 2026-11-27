set shell := ["bash", "-euo", "pipefail", "-c"]
set dotenv-load

# Docker fallback (no local Go): runs as the calling user with a host cache in ~/.cache/iptvp-go
go_cache := env_var("HOME") / ".cache/iptvp-go"

# Show available recipes
default:
    @just --list

# Build the iptv-proxy binary
build:
    #!/usr/bin/env bash
    set -euo pipefail
    if command -v go >/dev/null 2>&1; then
        CGO_ENABLED=0 go build -o iptv-proxy ./cmd/iptv-proxy
    else
        mkdir -p "{{go_cache}}"
        docker run --rm -v "$PWD":/src -w /src --user "$(id -u):$(id -g)" -v "$HOME/.cache/iptvp-go":/gocache -e GOCACHE=/gocache/build -e GOMODCACHE=/gocache/mod -e GOPATH=/gocache/gopath -e HOME=/tmp -e CGO_ENABLED=0 golang:1.27-alpine go build -o iptv-proxy ./cmd/iptv-proxy
    fi

# Run all tests with race detector
test:
    #!/usr/bin/env bash
    set -euo pipefail
    if command -v go >/dev/null 2>&1; then
        go test -race ./...
    else
        mkdir -p "{{go_cache}}"
        docker run --rm -v "$PWD":/src -w /src --user "$(id -u):$(id -g)" -v "$HOME/.cache/iptvp-go":/gocache -e GOCACHE=/gocache/build -e GOMODCACHE=/gocache/mod -e GOPATH=/gocache/gopath -e HOME=/tmp -e CGO_ENABLED=1 golang:1.27 go test -race ./...
    fi

# Check formatting (gofmt) and run go vet
lint:
    #!/usr/bin/env bash
    set -euo pipefail
    if command -v go >/dev/null 2>&1; then
        unformatted="$(gofmt -l .)"
        if [ -n "$unformatted" ]; then
            echo "Unformatted files:"
            echo "$unformatted"
            exit 1
        fi
        go vet ./...
    else
        mkdir -p "{{go_cache}}"
        docker run --rm -v "$PWD":/src -w /src --user "$(id -u):$(id -g)" -v "$HOME/.cache/iptvp-go":/gocache -e GOCACHE=/gocache/build -e GOMODCACHE=/gocache/mod -e GOPATH=/gocache/gopath -e HOME=/tmp golang:1.27-alpine sh -eu -c '
            unformatted="$(gofmt -l .)"
            if [ -n "$unformatted" ]; then
                echo "Unformatted files:"
                echo "$unformatted"
                exit 1
            fi
            go vet ./...
        '
    fi

# Build and run iptv-proxy locally
run: build
    ./iptv-proxy

# Tidy go.mod and go.sum
tidy:
    #!/usr/bin/env bash
    set -euo pipefail
    if command -v go >/dev/null 2>&1; then
        go mod tidy
    else
        mkdir -p "{{go_cache}}"
        docker run --rm -v "$PWD":/src -w /src --user "$(id -u):$(id -g)" -v "$HOME/.cache/iptvp-go":/gocache -e GOCACHE=/gocache/build -e GOMODCACHE=/gocache/mod -e GOPATH=/gocache/gopath -e HOME=/tmp golang:1.27-alpine go mod tidy
    fi

# Build the Docker image (version from git)
docker-build:
    docker build -q -f deploy/Dockerfile -t iptv-proxy:latest --build-arg VERSION="$(git describe --always --dirty)" .

# Server that runs the container (an ssh host or alias) and its directory, see docs/deploy.md
deploy_host := env_var_or_default("IPTVP_DEPLOY_HOST", "homeserver")
deploy_dir := env_var_or_default("IPTVP_DEPLOY_DIR", "iptv-proxy")

# Build and ship the image to the server, then restart the container (data and .env stay on the server)
deploy: docker-build
    #!/usr/bin/env bash
    set -euo pipefail
    ssh {{deploy_host}} 'test -f ~/{{deploy_dir}}/.env' || { echo "Manca ~/{{deploy_dir}}/.env su {{deploy_host}}: vedi docs/deploy.md" >&2; exit 1; }
    docker save iptv-proxy:latest | gzip -1 | ssh {{deploy_host}} 'gunzip | docker load'
    scp -q deploy/docker-compose.yml {{deploy_host}}:{{deploy_dir}}/
    ssh {{deploy_host}} 'cd ~/{{deploy_dir}} && mkdir -p data && docker compose up -d && docker image prune -f >/dev/null'
    echo "Deploy completato su {{deploy_host}}"

# Follow the server logs
logs:
    ssh {{deploy_host}} docker logs -f --tail 200 iptv-proxy

# Run the fake Xtream provider locally on :9999 (for manual tests)
fake:
    go run ./cmd/fakeupstream
