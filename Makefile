# bootstrap-template: the whole developer workflow.
# Go tools are pinned in go.mod (templ) and tools/tools.mod (lint, vuln, sqlc, gonew) and run via
# `go tool`. tools.mod isn't named go.mod so it isn't a nested module: gonew and the module proxy
# would leave a nested module out of the copy.
# Node is used only by `make check` (TypeScript 7 type-checking and Biome), never to build or run.

.DEFAULT_GOAL := help
SHELL := /bin/bash
.SHELLFLAGS := -euo pipefail -c
MAKEFLAGS += --no-print-directory

GO     ?= go
TOOLS  := $(GO) tool -modfile=tools/tools.mod
BIN    := bin/app
NODE_BIN := node_modules/.bin

export CGO_ENABLED ?= 0
# GOOS and GOARCH pick the target of `make build` only. Everything else (the
# generators, webbuild, tests) runs here, so it's built for this machine.
TARGET_OS   := $(GOOS)
TARGET_ARCH := $(GOARCH)
unexport GOOS GOARCH

## —— Start ————————————————————————————————————————————————
.PHONY: init
init: ## After gonew: finish the rename, generate, start a git repository
	@$(GO) run ./cmd/rename
	@$(MAKE) gen
	@gofmt -w -s $$(find . -name '*.go' -not -name '*_templ.go' -not -path './node_modules/*' -not -path './tmp/*')
	@git rev-parse --is-inside-work-tree >/dev/null 2>&1 || { git init -q && git add -A && echo "init: started a git repository (nothing committed yet)"; }
	@echo "init: ready. make dev runs it; make ci checks everything"

## —— Develop ———————————————————————————————————————————————
.PHONY: dev
dev: ## Run with live reload (Go restarts, CSS hot-swaps, page reloads)
	@$(GO) run ./cmd/dev

.PHONY: gen
gen: ## Generate code: messages, templ views, sqlc queries, catalog → TS types + JSON Schema
	@$(GO) run ./cmd/msggen .
	@$(GO) tool templ generate -log-level error
	@$(TOOLS) sqlc generate
	@$(GO) run ./cmd/app gen .

.PHONY: web
web: ## Build production web assets into web/dist
	@$(GO) run ./cmd/webbuild

.PHONY: fmt
fmt: node_modules ## Format Go, templ and TS
	@gofmt -w -s $$(git ls-files '*.go' | grep -v '_templ.go$$')
	@$(GO) tool templ fmt -log-level error internal
	@$(NODE_BIN)/biome format --write web >/dev/null

## —— Verify ————————————————————————————————————————————————
.PHONY: check
check: gen node_modules ## Formatting, lint, types, vulnerabilities
	@echo "→ format"
	@test -z "$$(gofmt -l -s $$(git ls-files '*.go' | grep -v '_templ.go$$'))" || { gofmt -l -s .; echo "run: make fmt"; exit 1; }
	@for f in $$(git ls-files '*.templ'); do \
		cmp -s <($(GO) tool templ fmt -stdout "$$f" 2>/dev/null) "$$f" || { echo "$$f: run make fmt"; exit 1; }; done
	@echo "→ go vet + golangci-lint"
	@$(GO) vet -tags e2e ./...
	@$(TOOLS) golangci-lint run ./...
	@echo "→ tsc (TypeScript 7) + biome"
	@$(NODE_BIN)/tsc -p tsconfig.json
	@$(NODE_BIN)/tsc -p web/sw/tsconfig.json
	@$(NODE_BIN)/biome ci web
	@echo "→ govulncheck"
	@$(TOOLS) govulncheck ./...

.PHONY: test
test: gen ## Run tests with the race detector
	@CGO_ENABLED=1 $(GO) test -race -count=1 ./...

.PHONY: new
new: ## Scaffold a live, tested module: make new name=projects [item=project]
	@test -n "$(name)" || { echo "usage: make new name=projects [item=project]"; exit 2; }
	@$(GO) run ./cmd/new -name "$(name)" -item "$(item)"
	@$(MAKE) --no-print-directory gen
	@CGO_ENABLED=1 $(GO) test -race -count=1 ./internal/app/$(name)/
	@echo "new: internal/app/$(name) is ready; make dev, then open /$(name)"

.PHONY: e2e
e2e: web ## Browser tests (Chrome/Chromium via go-rod; E2E_HEADFUL=1 to watch)
	@CGO_ENABLED=1 $(GO) test -race -count=1 -tags e2e -timeout 5m ./e2e/

.PHONY: eval
eval: gen ## Score the configured model on the agent evals (APP_LLM_URL=ollama APP_LLM_MODEL=qwen3:8b make eval)
	@$(GO) test -count=1 -tags eval -timeout 30m -run Eval -v ./... | grep -E '^(=== RUN|\s+---|---|ok|FAIL|PASS)|eval|steps'

.PHONY: budget
budget: build ## Enforce payload, size, cold-start and latency budgets
	@$(GO) run ./cmd/budget -bin $(BIN)

.PHONY: cluster
cluster: build ## Run 3 nodes (clustered NATS, JetStream R3) behind a load balancer on :8080
	@$(GO) run ./cmd/cluster $(CLUSTER_FLAGS)

.PHONY: bench
bench: build ## Load test (SSE fan-out, actions/s): one node, then a 3-node cluster
	@$(GO) run ./cmd/loadgen -nodes 1 -conns 10000 $(BENCH_FLAGS)
	@echo
	@$(GO) run ./cmd/loadgen -nodes 3 -conns 9000 $(BENCH_FLAGS)

.PHONY: fresh
fresh: ## Generate a new app from this tree with gonew, then run make init and make ci in it
	@$(GO) run ./cmd/fresh $(FRESH_FLAGS)

.PHONY: ci
ci: check test budget e2e ## Everything CI runs
	@git diff --exit-code --stat -- web/gen '*/store/*.go' '*messages_gen.go' || { echo "generated code is stale: run make gen and commit"; exit 1; }

## —— Ship ——————————————————————————————————————————————————
.PHONY: build
build: gen web ## Static, trimmed, CGO-free production binary → bin/app
	@GOOS=$(TARGET_OS) GOARCH=$(TARGET_ARCH) $(GO) build -trimpath -ldflags="-s -w" -o $(BIN) ./cmd/app
	@echo "built $(BIN) for $$(GOOS=$(TARGET_OS) GOARCH=$(TARGET_ARCH) $(GO) env GOOS)/$$(GOOS=$(TARGET_OS) GOARCH=$(TARGET_ARCH) $(GO) env GOARCH) ($$(du -h $(BIN) | cut -f1))"

.PHONY: run
run: build ## Build and run the production binary
	@./$(BIN)

## —— Maintain ——————————————————————————————————————————————
HTMX_VERSION ?= $(shell cat web/third_party/htmx/VERSION)
.PHONY: vendor
vendor: ## Refresh vendored htmx (HTMX_VERSION=x.y.z) and re-pin checksums
	@cd web/third_party/htmx && for f in htmx.min.js ext/hx-sse.min.js htmx.d.ts; do \
		curl -sSfL --max-time 30 -o "$$(basename $$f)" "https://cdn.jsdelivr.net/npm/htmx.org@$(HTMX_VERSION)/dist/$$f"; done \
		&& shasum -a 256 htmx.min.js hx-sse.min.js htmx.d.ts > SHA256SUMS && echo $(HTMX_VERSION) > VERSION
	@echo "htmx $(HTMX_VERSION) vendored; review the diff and commit"

.PHONY: tidy
tidy: ## Tidy Go modules
	@$(GO) mod tidy
	@cd tools && cp tools.mod go.mod && cp tools.sum go.sum && \
		{ if $(GO) mod tidy; then s=0; else s=$$?; fi; mv go.mod tools.mod; mv go.sum tools.sum; exit $$s; }

.PHONY: clean
clean: ## Remove build output
	@rm -rf bin tmp
	@find web/dist -mindepth 1 -not -name '.keep' -delete

node_modules: package.json package-lock.json
	@npm ci --no-audit --no-fund --loglevel=error
	@touch node_modules

.PHONY: help
help:
	@awk 'BEGIN {FS = ":.*##"} /^## ——/ {printf "\n\033[2m%s\033[0m\n", substr($$0, 4)} \
		/^[a-z-]+:.*##/ {printf "  \033[36m%-8s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)
	@echo
