# Variables
BINARY_NAME := kwt
PACKAGE := go.kenn.io/kwt
# Recipes pass the version to a shell. A tag fetched from a fork can hold shell
# syntax, so use the commit when the name has anything unusual in it.
VERSION = $(shell git describe --tags --always --dirty | grep -xE '[0-9A-Za-z._/+-]+' || git rev-parse --short HEAD)
LDFLAGS = -s -w -X $(PACKAGE)/internal/cmd.version=$(VERSION)
GO_FILES := $(shell find . -name '*.go' -type f -not -path './vendor/*')

# Build variables
BUILD_DIR := build
GOOS := $(shell go env GOOS)
GOARCH := $(shell go env GOARCH)
ifeq ($(GOOS),windows)
GO_PATH_FIRST := $(shell go env GOPATH | sed 's/;.*//')
else
GO_PATH_FIRST := $(shell go env GOPATH | sed 's/:.*//')
endif

# Compile without absolute source paths so every checkout and worktree shares
# one Go build cache instead of each compiling its own copy of every package.
# Read `go env` first so flags saved with `go env -w GOFLAGS=...` survive the
# export. GOFLAGS=-trimpath=false opts out. Debuggers need a source mapping:
# docs/development/contributing.md#shared-build-cache-and-debugging.
ifeq ($(origin GOFLAGS),undefined)
GOFLAGS := $(shell go env GOFLAGS)
endif
ifeq ($(filter -trimpath -trimpath=%,$(GOFLAGS)),)
override GOFLAGS += -trimpath
endif
export GOFLAGS

INSTALL_DIR ?= $(GO_PATH_FIRST)/bin
# fastgcl builds custom-gcl: golangci-lint with the plugins in .custom-gcl.yml and a
# faster engine. Each fastgcl release supports exactly one golangci-lint version,
# so update both together.
FASTGCL_VERSION := v0.0.4
CUSTOM_GCL := ./custom-gcl
# Keep the renderer pin explicit so the sibling-pins check can validate it.
KENNLINT := go run go.kenn.io/kit/cmd/kennlint@v0.72.0
TEST_PACKAGES ?= ./...
TEST_CLEAN_ENV := env -i \
	APPDATA="$(APPDATA)" \
	CGO_ENABLED="$(CGO_ENABLED)" \
	COMSPEC="$(COMSPEC)" \
	GOCACHE="$(GOCACHE)" \
	GOFLAGS="$(GOFLAGS)" \
	GOARCH="$(GOARCH)" \
	GOMODCACHE="$(GOMODCACHE)" \
	GOPATH="$(GOPATH)" \
	GOOS="$(GOOS)" \
	GOROOT="$(GOROOT)" \
	HOME="$(HOME)" \
	HOMEDRIVE="$(HOMEDRIVE)" \
	HOMEPATH="$(HOMEPATH)" \
	KWT_TEST_CORE_LIVE="$(KWT_TEST_CORE_LIVE)" \
	KWT_TEST_CORE_REQUIRED="$(KWT_TEST_CORE_REQUIRED)" \
	KWT_TEST_REX_BINARY="$(KWT_TEST_REX_BINARY)" \
	KWT_TEST_REX_REQUIRED="$(KWT_TEST_REX_REQUIRED)" \
	LANG="$(LANG)" \
	LC_ALL="$(LC_ALL)" \
	LC_CTYPE="$(LC_CTYPE)" \
	LOCALAPPDATA="$(LOCALAPPDATA)" \
	NIX_SSL_CERT_FILE="$(NIX_SSL_CERT_FILE)" \
	PATH="$(PATH)" \
	PATHEXT="$(PATHEXT)" \
	PROGRAMDATA="$(PROGRAMDATA)" \
	SSL_CERT_DIR="$(SSL_CERT_DIR)" \
	SSL_CERT_FILE="$(SSL_CERT_FILE)" \
	SYSTEMROOT="$(SYSTEMROOT)" \
	TEMP="$(TEMP)" \
	TMP="$(TMP)" \
	TMPDIR="$(TMPDIR)" \
	USERPROFILE="$(USERPROFILE)" \
	WINDIR="$(WINDIR)" \
	XDG_CACHE_HOME="$(XDG_CACHE_HOME)" \
	GOAUTH=off \
	GOENV=off \
	GOPROXY=https://proxy.golang.org \
	GOSUMDB=sum.golang.org \
	GOTOOLCHAIN=auto \
	GOVCS="*:off" \
	GIT_CONFIG_GLOBAL=/dev/null \
	GIT_CONFIG_NOSYSTEM=1 \
	GIT_TERMINAL_PROMPT=0
GO_TEST_BOOTSTRAP := $(TEST_CLEAN_ENV) go -C tools/testbootstrap test ./...
GO_TEST_RUNNER := $(TEST_CLEAN_ENV) KWT_HOME="$(KWT_HOME)" go -C tools/testbootstrap run . --

.PHONY: all build clean test test-verbose test-coverage test-rex-live lint lint-config lint-config-check custom-gcl fmt vet install help docs-install docs-assets docs-assets-test docs-build docs-serve docs-preview docs-screenshot docs-check

# Default target
all: clean build

## build: Build the binary
build:
	@echo "Building $(BINARY_NAME)..."
	@go build -ldflags "$(LDFLAGS)" -o $(BINARY_NAME) ./cmd/kwt

## build-all: Build for multiple platforms
build-all: clean
	@echo "Building for multiple platforms..."
	@mkdir -p $(BUILD_DIR)
	# macOS AMD64
	@GOOS=darwin GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME)-darwin-amd64 ./cmd/kwt
	# macOS ARM64 (Apple Silicon)
	@GOOS=darwin GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME)-darwin-arm64 ./cmd/kwt
	# Linux AMD64
	@GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME)-linux-amd64 ./cmd/kwt
	# Linux ARM64
	@GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME)-linux-arm64 ./cmd/kwt
	# Windows AMD64
	@GOOS=windows GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME)-windows-amd64.exe ./cmd/kwt
	# Windows ARM64
	@GOOS=windows GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME)-windows-arm64.exe ./cmd/kwt
	@echo "Build complete. Binaries are in $(BUILD_DIR)/"

## clean: Clean build files
clean:
	@echo "Cleaning..."
	@rm -f $(BINARY_NAME)
	@rm -rf $(BUILD_DIR)
	@rm -f coverage.out coverage.html

.PHONY: clean-worktree
## clean-worktree: Clean build files and worktree-local dependencies
clean-worktree: clean
	@rm -f custom-gcl
	@rm -rf docs/.venv docs/site

## test: Run tests
test:
	@echo "Running tests..."
	@$(GO_TEST_BOOTSTRAP)
	@$(GO_TEST_RUNNER) $(TEST_PACKAGES)

## test-verbose: Run tests with verbose output
test-verbose:
	@echo "Running tests (verbose)..."
	@$(GO_TEST_RUNNER) -v $(TEST_PACKAGES)

## test-rex-live: Run live GA Rex integration tests (fails if binary missing or skipped)
test-rex-live:
	@test -x "$(KWT_TEST_REX_BINARY)" || { echo "Set KWT_TEST_REX_BINARY to a Rex server executable" >&2; exit 1; }
	@KWT_TEST_REX_REQUIRED=1 $(GO_TEST_RUNNER) -v -run 'TestGARexContractLive|TestRexRecorderLiveDetachedHookPreservesRootRecord|TestRexCLISubprocessLiveGA' ./rex ./internal/agentstate ./internal/cmd

## test-coverage: Run tests with coverage
test-coverage:
	@echo "Running tests with coverage..."
	@$(GO_TEST_RUNNER) -cover $(TEST_PACKAGES)

## test-coverage-report: Generate and open coverage report
test-coverage-report:
	@echo "Generating coverage report..."
	@$(GO_TEST_RUNNER) -coverprofile=coverage.out $(TEST_PACKAGES)
	@go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report generated: coverage.html"

## bench: Run benchmarks
bench:
	@echo "Running benchmarks..."
	@$(GO_TEST_RUNNER) -bench=. -benchmem $(TEST_PACKAGES)

.PHONY: docs-frontmatter
DOCS_BASE ?= origin/main
export DOCS_BASE
## docs-frontmatter: Check changed Markdown against DOCS_BASE
docs-frontmatter:
	@bash docs/scripts/frontmatter.sh "$$DOCS_BASE"

## docs-install: Install docs toolchain
docs-install:
	@cd docs && uv sync --frozen --no-dev

## docs-assets: Materialize website binaries from the orphan asset branch
docs-assets:
	@bash docs/scripts/sync-assets.sh

## docs-assets-test: Verify orphan asset hydration behavior
docs-assets-test:
	@bash docs/scripts/test-sync-assets.sh

## docs-build: Build Zensical docs
docs-build: docs-assets
	@cd docs && uv run --frozen bash ./zensical-docs.sh build

## docs-serve: Serve Zensical docs locally
docs-serve: docs-assets
	@cd docs && uv run bash ./zensical-docs.sh serve

## docs-preview: Serve the assembled site (website tier plus docs) locally
docs-preview:
	@python3 -m http.server 8000 --directory docs/site

## docs-screenshot: Regenerate the product-page dashboard capture from synthetic repos
docs-screenshot:
	@bash docs/screenshots/generate-tui.sh

## docs-check: Verify docs build, Markdown twins, redirects, and site links
docs-check: docs-assets-test docs-build
	@cd docs && uv run --frozen python scripts/check_vercel_redirects.py
	@cd docs && uv run --frozen python scripts/check_public_markdown_sources.py
	@cd docs && uv run --frozen python scripts/check_built_site.py

## lint: Run golangci-lint with kit's shared policy
lint: lint-config-check custom-gcl
	@echo "Running golangci-lint..."
	@$(CUSTOM_GCL) run ./...

## lint-config: Render .golangci.yml from kit's canonical config and the overlay
lint-config:
	@$(KENNLINT) config

## lint-config-check: Fail when .golangci.yml does not match the overlay
lint-config-check:
	@$(KENNLINT) config -check

## custom-gcl: Build golangci-lint with the kit analyzers in .custom-gcl.yml
custom-gcl:
	@$(DOWNLOAD_RETRY) go run go.kenn.io/fastgcl@$(FASTGCL_VERSION) -destination . -name custom-gcl

## fmt: Format code
fmt:
	@echo "Formatting code..."
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint fmt ./...; \
	else \
		echo "golangci-lint not installed. Install with: brew install golangci-lint"; \
	fi

## vet: Run go vet
vet:
	@echo "Running go vet..."
	@go vet ./...

## mod: Tidy and verify go modules
mod:
	@echo "Tidying modules..."
	@go mod tidy
	@echo "Verifying modules..."
	@go mod verify

## install: Install the binary
install:
	@echo "Installing $(BINARY_NAME) to $(INSTALL_DIR)..."
	@mkdir -p "$(INSTALL_DIR)"
	@GOBIN="$(INSTALL_DIR)" go install -ldflags "$(LDFLAGS)" ./cmd/kwt

## check: Run all checks (fmt, vet, lint, test)
check: fmt vet lint test

## deps: Download dependencies
deps:
	@echo "Downloading dependencies..."
	@go mod download

## help: Show this help message
help:
	@echo "Usage: make [target]"
	@echo ""
	@echo "Targets:"
	@awk 'BEGIN {FS = ":.*?## "} /^[a-zA-Z_-]+:.*?## / {printf "  %-20s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

# Workflow actions run at the commits in .github/workflows/actions.lock,
# including actions that other actions call. The organization requires
# SHA-pinned actions, and the lockfile is what satisfies that for nested refs.
# The version comes from constraints.ghActionsLock in renovate.json.
# Renovate uses the same version when it regenerates the lockfile after
# bumping an action.
GH_ACTIONS_LOCK_VERSION ?= $(shell sed -nE "s/^[[:space:]]*\"?ghActionsLock\"?:[[:space:]]*[\"']([^\"']*)[\"'].*/\1/p" renovate.json)

.PHONY: gh-actions-lock-install actions-lock actions-lock-check-local actions-lock-check

gh-actions-lock-install:
	@test -n "$(GH_ACTIONS_LOCK_VERSION)" || { echo "constraints.ghActionsLock is missing from renovate.json" >&2; exit 1; }
	@if [ "$$(gh actions-lock --version 2>/dev/null)" != "actions-lock version $(GH_ACTIONS_LOCK_VERSION)" ]; then \
		gh extension remove actions-lock >/dev/null 2>&1 || true; \
		gh extension install github/gh-actions-lock --pin $(GH_ACTIONS_LOCK_VERSION); \
	fi

# Lock every workflow action after adding or bumping a `uses:` line
actions-lock: gh-actions-lock-install
	gh actions-lock --no-interactive

# Offline check that every workflow action has a lockfile entry
actions-lock-check-local: gh-actions-lock-install
	gh actions-lock --verify-local

# Network check that the lockfile is complete and every locked commit is still valid
actions-lock-check: gh-actions-lock-install
	gh actions-lock --verify
