.PHONY: build build-lite build-full test test-full vet lint fmt-check install install-plugin upgrade-peers package-ha-addon

# Default full build with all features enabled (including embedded Tailscale tsnet + iroh P2P)
build: build-full

VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "")
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -ldflags="-s -w -X github.com/kvanzuijlen/fleet/internal/version.Version=$(VERSION) -X github.com/kvanzuijlen/fleet/internal/version.Commit=$(COMMIT) -X github.com/kvanzuijlen/fleet/internal/version.Date=$(DATE)"

build-full:
	go build -tags tsnet $(LDFLAGS) -o bin/fleet ./cmd/fleet
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -tags tsnet $(LDFLAGS) -o bin/fleet-linux-amd64 ./cmd/fleet
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -tags tsnet $(LDFLAGS) -o bin/fleet-linux-arm64 ./cmd/fleet

# Minimal zero-dependency build (~8 MB, no embedded tsnet)
build-lite:
	go build $(LDFLAGS) -o bin/fleet ./cmd/fleet
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build $(LDFLAGS) -o bin/fleet-linux-amd64 ./cmd/fleet
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build $(LDFLAGS) -o bin/fleet-linux-arm64 ./cmd/fleet

test:
	go test -v -race ./...

test-full:
	go test -tags tsnet -v -race ./...

vet:
	go vet -tags tsnet ./...
	go vet ./...

lint:
	golangci-lint run --build-tags=tsnet ./...

fmt-check:
	@test -z "$$(gofmt -l .)" || { echo "Unformatted Go files:"; gofmt -l .; exit 1; }

install: build-full
	mkdir -p ~/.local/bin
	ln -sf "$(PWD)/bin/fleet" ~/.local/bin/fleet

install-plugin:
	mkdir -p ~/.gemini/config/plugins/fleet
	cp -R plugins/antigravity/. ~/.gemini/config/plugins/fleet/

upgrade-peers: build-full
	./bin/fleet upgrade

# Stage multi-arch static binaries into in-repo Home Assistant App folder (for local dev testing)
package-ha-addon: build-full
	mkdir -p ha-addon/bin
	cp bin/fleet-linux-amd64 ha-addon/bin/fleet-linux-amd64
	cp bin/fleet-linux-arm64 ha-addon/bin/fleet-linux-arm64
	chmod 0755 ha-addon/run.sh

