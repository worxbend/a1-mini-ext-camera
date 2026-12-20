set shell := ["bash", "-euo", "pipefail", "-c"]

version := `git describe --tags --always --dirty 2>/dev/null || echo "0.0.0-dev"`

default:
    @just --list

# Run all verification gates across Go, WebUI, OCI Compose, and Pi scripts
check: vet-go test-go build-arm64 check-web compose-check check-pi
    @if command -v golangci-lint >/dev/null 2>&1; then \
        if golangci-lint version 2>/dev/null | grep -Eq 'version v?2\.'; then \
            just lint-go; \
        else \
            echo "note: golangci-lint v1 detected; upgrade to v2 (e.g. v2.11.4) to run lint-go (https://golangci-lint.run/docs/welcome/install/local/)"; \
        fi; \
    else \
        echo "note: golangci-lint not found; install v2 to run lint-go (https://golangci-lint.run/docs/welcome/install/local/)"; \
    fi

# Run Go vet across all workspace modules
vet-go:
    go vet ./pkg/protocol/... ./apps/backend/... ./apps/edge/...

# Run golangci-lint v2 across all workspace modules
lint-go:
    for mod in pkg/protocol apps/backend apps/edge; do \
        echo "==> golangci-lint ${mod}"; \
        (cd "${mod}" && golangci-lint run --config ../../.golangci.yml ./...); \
    done

# Run golangci-lint v2.11.4 via Docker across all workspace modules (matches CI)
lint-go-docker:
    docker run --rm \
        -v "{{justfile_directory()}}:/src:ro" \
        -w /src \
        golangci/golangci-lint:v2.11.4 \
        sh -eu -c 'for mod in pkg/protocol apps/backend apps/edge; do echo "==> golangci-lint ${mod}"; (cd "${mod}" && golangci-lint run --config ../../.golangci.yml ./...); done'

# Run Go unit tests with race detector across all workspace modules
test-go:
    go test -race ./pkg/protocol/... ./apps/backend/... ./apps/edge/...

# Cross-compile static linux/arm64 binaries for Pi Zero 2 W and OCI ARM64
build-arm64:
    mkdir -p dist
    cd apps/backend && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w -X main.version={{version}}" -o ../../dist/a1cam-backend-linux-arm64 ./cmd/a1cam-backend
    cd apps/edge && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w -X main.version={{version}}" -o ../../dist/a1cam-edge-linux-arm64 ./cmd/a1cam-edge

# Typecheck, test, and production-build the SolidJS v2 WebUI
check-web:
    cd apps/web && pnpm typecheck && pnpm test && pnpm build

# Validate OCI Docker Compose configuration using .env.example
compose-check:
    docker compose -f deploy/oci/docker-compose.yml --env-file deploy/oci/.env.example config --quiet

# Syntax-check Pi provisioning scripts and validate sample edge config
check-pi:
    bash -n deploy/pi/install.sh
    @if command -v shellcheck >/dev/null 2>&1; then shellcheck deploy/pi/install.sh; fi
    go run ./apps/edge/cmd/a1cam-edge -config deploy/pi/edge.yaml.example -check-config

# Run backend locally for development
dev-backend:
    go run ./apps/backend/cmd/a1cam-backend

# Run edge agent locally with a given config file
dev-edge config="deploy/pi/edge.yaml.example":
    go run ./apps/edge/cmd/a1cam-edge -config {{config}}

# Run SolidJS v2 Vite dev server (proxies /api, /ws, /whep, /hls)
dev-web:
    cd apps/web && pnpm dev
