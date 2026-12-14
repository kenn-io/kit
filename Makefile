# .custom-gcl.yml owns the golangci-lint version so Renovate updates one place.
GOLANGCI_LINT_VERSION ?= $(shell sed -n 's/^version: //p' .custom-gcl.yml)
CUSTOM_GCL_DIR ?= .
CUSTOM_GCL := $(CUSTOM_GCL_DIR)/custom-gcl

# Compile without absolute source paths so every checkout and worktree shares
# one Go build cache instead of each compiling its own copy of every package.
# Read `go env` first so flags saved with `go env -w GOFLAGS=...` survive the
# export. GOFLAGS=-trimpath=false opts out. Debuggers need a source mapping:
# docs/development.md#debugging-trimmed-builds.
ifeq ($(origin GOFLAGS),undefined)
GOFLAGS := $(shell go env GOFLAGS)
endif
ifeq ($(filter -trimpath -trimpath=%,$(GOFLAGS)),)
override GOFLAGS += -trimpath
endif
export GOFLAGS

.PHONY: lint lint-golangci lint-config lint-config-check custom-gcl nilaway lint-workflows lint-frontmatter lint-frontmatter-changed fix-frontmatter

# A parent workspace may include Kit without kennembed. Check each module
# against its own dependencies and let test-embedserver create its workspace.
lint lint-golangci nilaway openapi openapi-check test-embedserver: export GOWORK := off

# lint is the repository lint gate: shared config drift, golangci-lint with the
# kit analyzers, nilaway, workflow checks, and Markdown metadata.
lint: openapi-check lint-config-check lint-golangci nilaway lint-workflows lint-frontmatter

# custom-gcl builds golangci-lint with the plugins in .custom-gcl.yml
# (the kit analyzers from ./lint/gclplugin and nilaway). golangci-lint keeps
# the build cached and skips it when nothing changed.
custom-gcl:
	.github/actions/kit-retry/kit-retry 3 5 go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) custom \
		--destination $(CUSTOM_GCL_DIR) --name custom-gcl --version $(GOLANGCI_LINT_VERSION)

lint-golangci: custom-gcl
	$(CUSTOM_GCL) run ./...
	cd kennembed && "$(abspath $(CUSTOM_GCL))" run ./...

nilaway: custom-gcl
	$(CUSTOM_GCL) run --config .golangci.nilaway.yml ./...
	cd kennembed && "$(abspath $(CUSTOM_GCL))" run --config ../.golangci.nilaway.yml ./...

# lint-config regenerates .golangci.yml from the canonical config in
# lint/config plus the repository overlay in .golangci.overlay.yml.
lint-config:
	go run ./cmd/kennlint config

lint-config-check:
	go run ./cmd/kennlint config -check

.PHONY: test-packstore-verification
test-packstore-verification:
	go test ./packstore -run '^TestPackVerification'

.PHONY: test-embedclient-vertex
test-embedclient-vertex:
	go test ./embedclient -run '^(TestVertex.*|TestGoogleHTTPClientOverridesAPIKey|TestEmbedClassifiesFailedResponses)$$'
	go test ./embedconfig -run '^(TestVertex.*|TestEmbedderDecodesTheStandardKeys)$$'
	go test ./embedmodel -run '^(TestVertexIdentity|TestVectorIdentityPinsTheEndpointOnlyOnRequest)$$'

# The committed contract is generated from the kennembed handlers' wire types.
.PHONY: openapi openapi-check openapi-breaking
openapi:
	go -C kennembed test ./embedserver -run '^TestKennembedOpenAPI$$' -update-openapi

openapi-check:
	go -C kennembed test ./embedserver -run '^TestKennembedOpenAPI$$' -count=1

BASE_REF ?= origin/main
openapi-breaking:
	@set -eu; spec=kennembed/openapi.json; \
	base=$$(git rev-parse --verify "$(BASE_REF)^{commit}"); \
	if ! git cat-file -e "$$base:$$spec" 2>/dev/null; then \
		echo "First kennembed contract, no baseline at $$base"; exit 0; \
	fi; \
	tmp=$$(mktemp -d); trap 'rm -f "$$tmp/base.json"; rmdir "$$tmp"' EXIT; \
	git show "$$base:$$spec" > "$$tmp/base.json"; \
	go run github.com/oasdiff/oasdiff@v1.31.0 breaking --fail-on ERR "$$tmp/base.json" "$$spec"

.PHONY: test-embedserver
# Set KIT_EMBED_TEST_DIR and KIT_EMBED_TEST_LIBRARY to include native parity.
# CI sets GOTESTSUM_SUITE so each job writes its own gotestsum/<suite>.json.
GOTESTSUM_SUITE ?= embedserver
test-embedserver:
	@set -eu; tmp=$$(mktemp -d); \
	trap 'rm -f "$$tmp/go.work" "$$tmp/go.work.sum"; rmdir "$$tmp"' EXIT; \
	go -C "$$tmp" work init "$$PWD" "$$PWD/kennembed"; \
	GOWORK="$$tmp/go.work" go tool gotestsum --format pkgname-and-test-fails --format-icons text --jsonfile gotestsum/$(GOTESTSUM_SUITE).json --rerun-fails=2 --rerun-fails-report gotestsum/$(GOTESTSUM_SUITE)-reruns.txt --packages "./kennembed/... ./internal/embedassets ./embedlocal ./embedclient" -- -race

.PHONY: test-vector-postgres
# KIT_POSTGRES_TEST_DSN must point to a disposable PostgreSQL cluster.
test-vector-postgres:
	@test -n "$$KIT_POSTGRES_TEST_DSN" || { echo "set KIT_POSTGRES_TEST_DSN" >&2; exit 1; }
	go tool gotestsum --format pkgname-and-test-fails --format-icons text --packages "./vector/pgvector ./search/postgres" -- -count=1 -p 1

.PHONY: test-vector-sqlite
test-vector-sqlite:
	go tool gotestsum --format pkgname-and-test-fails --format-icons text --packages "./vector/sqlitevec" -- -count=1

lint-workflows:
	go run ./cmd/kennlint workflows

FRONTMATTER_FIX_FLAGS = -type-rule 'docs/architecture/**=Explanation' -type-rule 'docs/research/**=Explanation'

lint-frontmatter:
	@go run ./cmd/kennlint frontmatter || { echo "fix locally: make fix-frontmatter (set stale generated.at by hand; BY=<actor> records generated.by)"; exit 1; }

FRONTMATTER_BASE ?= origin/main
lint-frontmatter-changed:
	@go run ./cmd/kennlint frontmatter -changed $(FRONTMATTER_BASE) || { echo "fix locally: make fix-frontmatter (set stale generated.at by hand; BY=<actor> records generated.by)"; exit 1; }

# test-stress repeats the tests added or edited since STRESS_BASE.
.PHONY: test-stress
STRESS_BASE ?= origin/main
test-stress:
	go run ./cmd/kennlint stress -base $(STRESS_BASE)

fix-frontmatter:
	go run ./cmd/kennlint frontmatter -fix $(FRONTMATTER_FIX_FLAGS) $${BY:+-by "$$BY"}

# Workflow actions run at the commits in .github/workflows/actions.lock,
# including actions that other actions call. The organization requires
# SHA-pinned actions, and the lockfile is what satisfies that for nested refs.
# The version comes from constraints.ghActionsLock in renovate.json5.
# Renovate uses the same version when it regenerates the lockfile after
# bumping an action.
GH_ACTIONS_LOCK_VERSION ?= $(shell sed -nE "s/^[[:space:]]*\"?ghActionsLock\"?:[[:space:]]*[\"']([^\"']*)[\"'].*/\1/p" renovate.json5)

.PHONY: gh-actions-lock-install actions-lock actions-lock-check-local actions-lock-check

gh-actions-lock-install:
	@test -n "$(GH_ACTIONS_LOCK_VERSION)" || { echo "constraints.ghActionsLock is missing from renovate.json5" >&2; exit 1; }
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

.PHONY: test-embedlocal
test-embedlocal:
	go test -race ./embedlocal

.PHONY: test-runtime-store-permissions
test-runtime-store-permissions:
	go test ./daemon -run 'RuntimeStore|CleanupDead' -count=1
	go test ./safefileio -run 'PrivateDir' -count=1
