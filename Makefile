# Tideland Go Actor - Makefile
#
# Copyright (C) 2021-2025 Frank Mueller / Tideland / Germany
#
# All rights reserved. Use of this source code is governed
# by the new BSD license.

# Variables
GO := go
GOLANGCI_LINT := golangci-lint
GOLANGCI_LINT_VERSION := v2.16.0
GOLANGCI_LINT_URL := https://github.com/golangci/golangci-lint/releases/download
TOOLS_DIR = $(shell $(GO) env GOPATH)/bin
FUZZ_TIME := 30s
COVERAGE_FILE := coverage.out
COVERAGE_HTML := coverage.html

# Colors for output
COLOR_RESET := \033[0m
COLOR_BOLD := \033[1m
COLOR_GREEN := \033[32m
COLOR_YELLOW := \033[33m
COLOR_BLUE := \033[34m

# Default target
.DEFAULT_GOAL := all

# Phony targets
.PHONY: all help fmt tidy lint build test bench fuzz coverage clean install-tools check-tools

## all: Run complete build process (fmt, tidy, lint, build, test)
all: fmt tidy lint build test
	@echo "$(COLOR_GREEN)$(COLOR_BOLD)✓ All tasks completed successfully$(COLOR_RESET)"

## help: Display this help message
help:
	@echo "$(COLOR_BOLD)Tideland Go Actor - Available Targets:$(COLOR_RESET)"
	@echo ""
	@sed -n 's/^##//p' $(MAKEFILE_LIST) | column -t -s ':' | sed -e 's/^/ /'
	@echo ""
	@echo "$(COLOR_BLUE)Usage: make [target]$(COLOR_RESET)"
	@echo ""

## fmt: Format Go source files
fmt:
	@echo "$(COLOR_YELLOW)→ Formatting Go source files...$(COLOR_RESET)"
	@gofmt -s -w .
	@echo "$(COLOR_GREEN)✓ Code formatting completed$(COLOR_RESET)"

## tidy: Update go.mod and go.sum files
tidy:
	@echo "$(COLOR_YELLOW)→ Tidying Go modules...$(COLOR_RESET)"
	@$(GO) mod tidy
	@$(GO) mod verify
	@echo "$(COLOR_GREEN)✓ Module dependencies updated$(COLOR_RESET)"

## lint: Run golangci-lint on source code
lint:
	@echo "$(COLOR_YELLOW)→ Running golangci-lint...$(COLOR_RESET)"
	@$(GOLANGCI_LINT) run --timeout=5m
	@echo "$(COLOR_GREEN)✓ Linting completed$(COLOR_RESET)"

## build: Build the package (verify compilation)
build:
	@echo "$(COLOR_YELLOW)→ Building package...$(COLOR_RESET)"
	@$(GO) build -v ./...
	@echo "$(COLOR_GREEN)✓ Build successful$(COLOR_RESET)"

## test: Run all tests
test:
	@echo "$(COLOR_YELLOW)→ Running tests...$(COLOR_RESET)"
	@$(GO) test -v -race ./...
	@echo "$(COLOR_GREEN)✓ Tests passed$(COLOR_RESET)"

## bench: Run benchmarks
bench:
	@echo "$(COLOR_YELLOW)→ Running benchmarks...$(COLOR_RESET)"
	@$(GO) test -bench=. -benchmem -run=^$$ ./...
	@echo "$(COLOR_GREEN)✓ Benchmarks completed$(COLOR_RESET)"

## fuzz: Run fuzz tests (requires Go 1.18+)
fuzz:
	@echo "$(COLOR_YELLOW)→ Running fuzz tests...$(COLOR_RESET)"
	@echo "$(COLOR_BLUE)Note: Fuzz tests run for $(FUZZ_TIME) each$(COLOR_RESET)"
	@set -e; \
	list="$$($(GO) test -list='^Fuzz' .)" || { echo "$$list"; exit 1; }; \
	targets="$$(echo "$$list" | grep '^Fuzz')" || { echo "No fuzz tests found"; exit 1; }; \
	for target in $$targets; do \
		$(GO) test -fuzz="^$$target$$" -fuzztime=$(FUZZ_TIME) -run=^$$ .; \
	done
	@echo "$(COLOR_GREEN)✓ Fuzz tests completed$(COLOR_RESET)"

## coverage: Generate test coverage report
coverage:
	@echo "$(COLOR_YELLOW)→ Generating coverage report...$(COLOR_RESET)"
	@$(GO) test -coverprofile=$(COVERAGE_FILE) -covermode=atomic ./...
	@$(GO) tool cover -html=$(COVERAGE_FILE) -o $(COVERAGE_HTML)
	@$(GO) tool cover -func=$(COVERAGE_FILE) | grep total | awk '{print "Coverage: " $$3}'
	@echo "$(COLOR_GREEN)✓ Coverage report generated: $(COVERAGE_HTML)$(COLOR_RESET)"

## clean: Remove build artifacts and coverage files
clean:
	@echo "$(COLOR_YELLOW)→ Cleaning build artifacts...$(COLOR_RESET)"
	@rm -f $(COVERAGE_FILE) $(COVERAGE_HTML)
	@$(GO) clean -cache -testcache -modcache
	@echo "$(COLOR_GREEN)✓ Clean completed$(COLOR_RESET)"

## install-tools: Install required development tools
install-tools:
	@echo "$(COLOR_YELLOW)→ Installing development tools...$(COLOR_RESET)"
	@set -e; \
	version="$(GOLANGCI_LINT_VERSION:v%=%)"; \
	if $(GOLANGCI_LINT) version 2>/dev/null | grep -qF "has version $$version "; then exit 0; fi; \
	echo "Installing golangci-lint $$version..."; \
	name="golangci-lint-$$version-$$($(GO) env GOHOSTOS)-$$($(GO) env GOHOSTARCH)"; \
	url="$(GOLANGCI_LINT_URL)/v$$version"; \
	tmp="$$(mktemp -d)"; trap 'rm -rf "$$tmp"' EXIT; \
	curl -sSfL -o "$$tmp/$$name.tar.gz" "$$url/$$name.tar.gz"; \
	curl -sSfL -o "$$tmp/checksums.txt" "$$url/golangci-lint-$$version-checksums.txt"; \
	(cd "$$tmp" && awk -v f="$$name.tar.gz" '$$2 == f' checksums.txt > wanted.txt && \
		test -s wanted.txt && shasum -a 256 -c wanted.txt); \
	tar -xzf "$$tmp/$$name.tar.gz" -C "$$tmp"; \
	mkdir -p "$(TOOLS_DIR)"; \
	install -m 755 "$$tmp/$$name/golangci-lint" "$(TOOLS_DIR)/golangci-lint"
	@echo "$(COLOR_GREEN)✓ Tools installed$(COLOR_RESET)"

## check-tools: Check installed tool versions and compatibility
check-tools:
	@echo "$(COLOR_YELLOW)→ Checking tool versions...$(COLOR_RESET)"
	@echo "$(COLOR_BLUE)Go version:$(COLOR_RESET)"
	@$(GO) version
	@echo "$(COLOR_BLUE)golangci-lint version:$(COLOR_RESET)"
	@$(GOLANGCI_LINT) version || echo "$(COLOR_YELLOW)golangci-lint not found - run 'make install-tools'$(COLOR_RESET)"
	@echo "$(COLOR_GREEN)✓ Tool version check completed$(COLOR_RESET)"

## ci: Run CI pipeline (used by GitHub Actions)
ci: fmt tidy lint build test
	@echo "$(COLOR_GREEN)$(COLOR_BOLD)✓ CI pipeline completed$(COLOR_RESET)"
