# agy-x build entry points. Everything is CGO-free.
GO        ?= go
PNPM      ?= pnpm
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.1.0-dev)
COMMIT    ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE      ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
PKG       := github.com/amemiya02/agy-x/internal/buildinfo
LDFLAGS   := -s -w -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT) -X $(PKG).Date=$(DATE)
EXE       := $(shell $(GO) env GOEXE)
# Release builds link only the tree-sitter grammars agy-x uses (about 3 MiB
# smaller); untagged builds link every grammar and behave the same.
TAGS      := grammar_subset grammar_subset_go grammar_subset_typescript grammar_subset_tsx grammar_subset_javascript grammar_subset_python grammar_subset_rust
PLUGIN    := dist/agy-x
export CGO_ENABLED=0

.PHONY: all build ui ui-check test race security contract chaos stress perf e2e bench vet lint plugin validate cross release-check clean ci

all: build

build:
	$(GO) build -trimpath -tags '$(TAGS)' -ldflags '$(LDFLAGS)' -o bin/agy-x$(EXE) ./cmd/agy-x

ui:
	cd ui && $(PNPM) install --frozen-lockfile && $(PNPM) run typecheck && $(PNPM) run build

# Fails when the committed embedded views differ from a fresh build.
ui-check: ui
	git diff --exit-code -- internal/uiassets/dist

vet:
	$(GO) vet ./...

test:
	$(GO) test -count=1 ./...
	$(GO) test -count=1 -tags '$(TAGS)' ./internal/codeintel/

race:
	CGO_ENABLED=1 $(GO) test -race -count=1 ./...

contract:
	$(GO) test -count=1 ./test/contract/...

security:
	$(GO) test -count=1 ./test/security/... ./internal/policy/... ./internal/patcher/... ./internal/sandbox/...

chaos:
	AGYX_CHAOS_TIMING=1 $(GO) test -count=1 -timeout 10m ./test/chaos/...

stress:
	CGO_ENABLED=1 $(GO) test -race -count=1 -timeout 15m -run Stress ./test/chaos/... ./internal/worktree/...

# Hook latency and daemon memory through the release binary (budgets:
# PreToolUse P99 < 15 ms, RSS < 80 MiB). Needs a quiet machine.
perf:
	AGYX_PERF=1 $(GO) test -count=1 -v -timeout 15m ./test/perf/

e2e: ui
	cd ui && $(PNPM) exec playwright test

bench:
	$(GO) test -run '^$$' -bench . -benchmem ./internal/ipc/ ./internal/policy/ ./test/contract/

# Stage a clean, loadable plugin directory (plugin root = dist/agy-x).
plugin: build
	rm -rf $(PLUGIN) && mkdir -p $(PLUGIN)/bin
	cp -R .antigravity-plugin hooks.json mcp_config.json rules agents skills assets README.md LICENSE $(PLUGIN)/
	cp bin/agy-x$(EXE) $(PLUGIN)/bin/

validate: plugin
	agy plugin validate --strict $(PLUGIN)

cross:
	GOOS=linux   GOARCH=amd64 $(GO) build -tags '$(TAGS)' -o /dev/null ./...
	GOOS=linux   GOARCH=arm64 $(GO) build -tags '$(TAGS)' -o /dev/null ./...
	GOOS=darwin  GOARCH=arm64 $(GO) build -tags '$(TAGS)' -o /dev/null ./...
	GOOS=darwin  GOARCH=amd64 $(GO) build -tags '$(TAGS)' -o /dev/null ./...
	GOOS=windows GOARCH=amd64 $(GO) build -tags '$(TAGS)' -o /dev/null ./...
	GOOS=windows GOARCH=arm64 $(GO) build -tags '$(TAGS)' -o /dev/null ./...
	GOOS=windows GOARCH=amd64 $(GO) vet ./...
	GOOS=linux   GOARCH=amd64 $(GO) vet ./...

release-check:
	goreleaser check && goreleaser release --snapshot --clean --skip=sign,publish

ci: vet test race contract security chaos perf cross ui-check e2e

clean:
	rm -rf bin dist ui/dist coverage
