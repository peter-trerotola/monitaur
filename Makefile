# monitaurus build targets. Everything here is also what CI runs, so a green
# `make ci` locally means a green pipeline.

GO ?= go
GOLANGCI_LINT ?= golangci-lint
GORELEASER ?= goreleaser

BINARY := monitaurus
PKG := ./cmd/monitaurus

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

LDFLAGS := -s -w \
	-X main.Version=$(VERSION) \
	-X main.Commit=$(COMMIT) \
	-X main.Date=$(DATE)

export CGO_ENABLED = 0

.PHONY: all
all: build

.PHONY: build
build: ## compile the binary into the repository root
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BINARY) $(PKG)

.PHONY: install
install: ## install the binary into $(GOBIN) (or $(GOPATH)/bin)
	CGO_ENABLED=0 $(GO) install -trimpath -ldflags '$(LDFLAGS)' $(PKG)

.PHONY: test
test: ## run the test suite
	$(GO) test ./...

.PHONY: test-pg-docker
test-pg-docker: ## run the pg integration tests against a real PostgreSQL in docker (needs a daemon)
	CGO_ENABLED=0 $(GO) test -tags pgdocker -count=1 ./internal/source/pgsrc/

.PHONY: race
race: ## run the test suite under the race detector (needs cgo)
	CGO_ENABLED=1 $(GO) test -race ./...

.PHONY: vet
vet: ## run go vet
	$(GO) vet ./...

.PHONY: lint
lint: ## run golangci-lint
	$(GOLANGCI_LINT) run

.PHONY: tidy
tidy: ## check that go.mod/go.sum are tidy
	$(GO) mod tidy
	git diff --exit-code -- go.mod go.sum

.PHONY: ci
ci: build vet race lint tidy ## everything CI checks

.PHONY: release-dry
release-dry: ## build a full snapshot release without publishing or docker
	$(GORELEASER) release --snapshot --clean --skip=publish,docker

.PHONY: release-dry-docker
release-dry-docker: ## same, but also build the container images (needs a docker daemon)
	$(GORELEASER) release --snapshot --clean --skip=publish

.PHONY: check-release
check-release: ## validate .goreleaser.yaml against the v2 schema
	# Non-gating: `brews` is deprecated in favour of `homebrew_casks`, but a
	# cask has no `test` block, so we keep the formula until that is fixed
	# upstream. Everything else must stay clean.
	-$(GORELEASER) check

.PHONY: docker-build
docker-build: ## build the scratch image from a freshly cross-compiled linux binary
	CGO_ENABLED=0 GOOS=linux $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BINARY) $(PKG)
	docker build -t $(BINARY):$(VERSION) .

# ── Containerized builds ──────────────────────────────────────────────
# Every build step can run inside a container, so nothing but a container
# runtime is needed on the host. Module and build caches live in named
# volumes, so repeat runs are fast.

CONTAINER ?= docker
GO_IMAGE ?= golang:alpine
LINT_IMAGE ?= golangci/golangci-lint:latest-alpine
GORELEASER_IMAGE ?= ghcr.io/goreleaser/goreleaser:latest

CACHE_VOLUMES := -v monitaurus-gomod:/go/pkg/mod -v monitaurus-gocache:/root/.cache/go-build
CRUN := $(CONTAINER) run --rm $(CACHE_VOLUMES) -v $(CURDIR):/src -w /src

.PHONY: c-build
c-build: ## compile the binary inside a container
	$(CRUN) -e CGO_ENABLED=0 $(GO_IMAGE) \
		go build -trimpath -ldflags '$(LDFLAGS)' -o $(BINARY) $(PKG)

.PHONY: c-test
c-test: ## run the test suite inside a container
	$(CRUN) $(GO_IMAGE) go test ./...

.PHONY: c-race
c-race: ## run the race-detector suite inside a container (installs the C toolchain alpine lacks)
	$(CRUN) -e CGO_ENABLED=1 $(GO_IMAGE) \
		sh -c 'apk add --no-cache build-base >/dev/null && go test -race ./...'

.PHONY: c-vet
c-vet: ## run go vet inside a container
	$(CRUN) $(GO_IMAGE) go vet ./...

.PHONY: c-lint
c-lint: ## run golangci-lint inside a container
	$(CRUN) $(LINT_IMAGE) golangci-lint run

.PHONY: c-ci
c-ci: c-build c-vet c-race c-lint ## everything CI checks, all in containers

.PHONY: c-release-dry
c-release-dry: ## full snapshot release inside the goreleaser container
	$(CRUN) -e CGO_ENABLED=0 --entrypoint goreleaser $(GORELEASER_IMAGE) \
		release --snapshot --clean --skip=publish,docker

.PHONY: c-shell
c-shell: ## interactive shell in the build container
	$(CRUN) -it $(GO_IMAGE) sh

.PHONY: clean
clean: ## remove build output
	rm -rf dist $(BINARY)

.PHONY: help
help: ## list the targets
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) \
		| awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-22s\033[0m %s\n", $$1, $$2}'
