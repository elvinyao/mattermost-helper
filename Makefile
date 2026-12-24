APP_NAME         := mattermost-helper
BIN_NAME         := mm-helper
VERSION          ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
BUILD_TIME       ?= $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
LDFLAGS_BASE     := -w -s -X main.buildVersion=$(VERSION) -X main.buildTime=$(BUILD_TIME)
DIST_DIR         := dist
USE_DOCKER       ?= 1
BUILD_USE_DOCKER ?= 0

PLATFORMS := \
	windows/amd64 \
	windows/arm64 \
	darwin/arm64 \
	darwin/amd64 \
	linux/amd64 \
	linux/arm64

BUNDLE_FILES    := .env.example HELP.md README.md
BUILD_TARGETS   := $(patsubst %,build-%,$(subst /,-,$(PLATFORMS)))
PACKAGE_TARGETS := $(patsubst %,package-%,$(subst /,-,$(PLATFORMS)))
ARCHIVES         = $(patsubst %,$(APP_NAME)-$(VERSION)-%.tar.gz,$(subst /,-,$(PLATFORMS)))

IN_DOCKER := $(if $(wildcard /.dockerenv),1,0)
ifeq ($(IN_DOCKER),0)
ifeq ($(USE_DOCKER),1)
RUN_SH := bash .agent/run.sh sh -lc
else
RUN_SH := sh -lc
endif
ifeq ($(BUILD_USE_DOCKER),1)
BUILD_SH := bash .agent/run.sh sh -lc
else
BUILD_SH := sh -lc
endif
else
RUN_SH   := sh -lc
BUILD_SH := sh -lc
endif

.DEFAULT_GOAL := help

.PHONY: help build build-all $(BUILD_TARGETS) package-all release $(PACKAGE_TARGETS) test vet e2e clean cleanup

help:
	@printf "mattermost-helper Makefile (VERSION=%s, USE_DOCKER=%s, BUILD_USE_DOCKER=%s, IN_DOCKER=%s)\n\n" "$(VERSION)" "$(USE_DOCKER)" "$(BUILD_USE_DOCKER)" "$(IN_DOCKER)"
	@printf "Build (CGO_ENABLED=0; runs on host by default, set BUILD_USE_DOCKER=1 for Docker):\n"
	@printf "  make build                   Build for current OS/arch (override with GOOS=... GOARCH=...)\n"
	@printf "  make build-all               Build all 6 release targets\n"
	@printf "  make build-windows-amd64     Windows x64 Wails desktop + tray + icon (.exe + dist/mm-helper-windows-amd64.exe)\n"
	@printf "  make build-windows-arm64     Windows arm64 Wails desktop + tray + icon (.exe)\n"
	@printf "  make build-darwin-arm64      macOS Apple Silicon standalone web binary\n"
	@printf "  make build-darwin-amd64      macOS Intel standalone web binary\n"
	@printf "  make build-linux-amd64       Linux x64 standalone web binary\n"
	@printf "  make build-linux-arm64       Linux arm64 standalone web binary\n\n"
	@printf "Package / Release (.tar.gz with binary + .env.example + HELP.md + README.md):\n"
	@printf "  make package-<os>-<arch>     Build and create dist/%s-<ver>-<os>-<arch>.tar.gz\n" "$(APP_NAME)"
	@printf "  make package-all             Build & package all 6 platforms + dist/SHA256SUMS.txt\n"
	@printf "  make release                 Alias for package-all\n\n"
	@printf "Quality & Cleanup (runs in Docker by default, set USE_DOCKER=0 for host):\n"
	@printf "  make test                    Run unit tests with race detector\n"
	@printf "  make vet                     Run go vet (default, e2e, and windows amd64/arm64 desktop tags)\n"
	@printf "  make e2e                     Run live Mattermost E2E tests (host only; auto-teardown)\n"
	@printf "  make clean                   Remove %s/\n" "$(DIST_DIR)"
	@printf "  make cleanup                 Remove temporary Docker containers/networks (host only)\n\n"
	@printf "Examples:\n"
	@printf "  make build-windows-amd64\n"
	@printf "  make package-all VERSION=v0.3.0 BUILD_USE_DOCKER=1\n"
	@printf "  bash .agent/run.sh make package-all VERSION=v0.3.0\n"

build:
	@$(BUILD_SH) 'set -e; os="$(GOOS)"; [ -n "$$os" ] || os="$$(go env GOOS)"; arch="$(GOARCH)"; [ -n "$$arch" ] || arch="$$(go env GOARCH)"; if [ "$$os" = "windows" ]; then out="$(DIST_DIR)/bin/$$os-$$arch/$(BIN_NAME).exe"; mkdir -p "$$(dirname "$$out")"; CGO_ENABLED=0 GOOS="$$os" GOARCH="$$arch" go build -tags desktop,production -ldflags="$(LDFLAGS_BASE) -H windowsgui" -o "$$out" .; else out="$(DIST_DIR)/bin/$$os-$$arch/$(BIN_NAME)"; mkdir -p "$$(dirname "$$out")"; CGO_ENABLED=0 GOOS="$$os" GOARCH="$$arch" go build -ldflags="$(LDFLAGS_BASE)" -o "$$out" .; fi; echo "Built $$out"'

build-all: $(BUILD_TARGETS)

$(BUILD_TARGETS): build-%:
	@echo "==> Building $*"
	@$(BUILD_SH) 'set -e; target="$*"; os="$${target%%-*}"; arch="$${target#*-}"; if [ "$$os" = "windows" ]; then out="$(DIST_DIR)/bin/$$os-$$arch/$(BIN_NAME).exe"; mkdir -p "$$(dirname "$$out")"; CGO_ENABLED=0 GOOS="$$os" GOARCH="$$arch" go build -tags desktop,production -ldflags="$(LDFLAGS_BASE) -H windowsgui" -o "$$out" .; if [ "$$arch" = "amd64" ]; then cp "$$out" "$(DIST_DIR)/$(BIN_NAME)-windows-amd64.exe"; fi; else out="$(DIST_DIR)/bin/$$os-$$arch/$(BIN_NAME)"; mkdir -p "$$(dirname "$$out")"; CGO_ENABLED=0 GOOS="$$os" GOARCH="$$arch" go build -ldflags="$(LDFLAGS_BASE)" -o "$$out" .; fi'

$(PACKAGE_TARGETS): package-%: build-% $(BUNDLE_FILES)
	@echo "==> Packaging $(DIST_DIR)/$(APP_NAME)-$(VERSION)-$*.tar.gz"
	@$(RUN_SH) 'set -e; target="$*"; os="$${target%%-*}"; arch="$${target#*-}"; ext=""; if [ "$$os" = "windows" ]; then ext=".exe"; fi; bin="$(DIST_DIR)/bin/$$os-$$arch/$(BIN_NAME)$$ext"; stage="$(DIST_DIR)/.stage-$$target"; pkg="$(APP_NAME)-$(VERSION)-$$target"; rm -rf "$$stage"; trap "rm -rf \"$$stage\"" EXIT; mkdir -p "$$stage/$$pkg"; cp "$$bin" "$$stage/$$pkg/$(BIN_NAME)$$ext"; chmod 0755 "$$stage/$$pkg/$(BIN_NAME)$$ext"; cp $(BUNDLE_FILES) "$$stage/$$pkg/"; chmod 0644 "$$stage/$$pkg/.env.example" "$$stage/$$pkg/HELP.md" "$$stage/$$pkg/README.md"; COPYFILE_DISABLE=1 tar -czf "$(DIST_DIR)/$$pkg.tar.gz" -C "$$stage" "$$pkg"'

package-all: $(PACKAGE_TARGETS)
	@echo "==> Generating $(DIST_DIR)/SHA256SUMS.txt"
	@$(RUN_SH) 'set -e; cd "$(DIST_DIR)"; if command -v sha256sum >/dev/null 2>&1; then sha256sum $(ARCHIVES) > SHA256SUMS.txt; else shasum -a 256 $(ARCHIVES) > SHA256SUMS.txt; fi'

release: package-all

test:
	@$(RUN_SH) 'go test -count=1 -race ./...'

vet:
	@$(RUN_SH) 'set -e; go vet ./...; go vet -tags e2e ./tests/e2e/...; CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go vet -tags desktop,production ./...; CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go vet -tags desktop,production ./...'

e2e:
ifeq ($(IN_DOCKER),1)
	@echo "Error: 'make e2e' manages sibling Mattermost/PostgreSQL containers via .agent/run.sh." >&2
	@echo "Run 'make e2e' from the host machine instead of inside Docker." >&2
	@exit 1
else
	@bash -c 'set -euo pipefail; trap "bash .agent/run.sh mm-e2e-down" EXIT; bash .agent/run.sh mm-e2e-up; AGENT_NETWORK=mattermost-helper-e2e-net bash .agent/run.sh env MM_E2E_URL=http://mattermost:8065 go test -race -tags e2e -count=1 -v ./tests/e2e/...'
endif

clean:
	rm -rf "$(DIST_DIR)"

cleanup:
ifeq ($(IN_DOCKER),1)
	@echo "Error: 'make cleanup' manages Docker containers on the host via .agent/run.sh." >&2
	@echo "Run 'make cleanup' (or 'bash .agent/run.sh cleanup') from the host machine." >&2
	@exit 1
else
	bash .agent/run.sh cleanup
endif
