# Every non-fuzz Go module in the workspace. Under go.work, `./...` resolves
# per-module, so gates and lint must name every module explicitly — through
# the ws-patterns function below, which turns this list into cross-module
# package patterns for one invocation per gate. Fuzz targets and
# the fuzz toolkit module run through the explicit fuzz targets below, not
# the regular test gate.
GO_MODULES := . agent llm auth envvars invariant identifier execsupport
FUZZ_GO_MODULES := $(GO_MODULES) fuzz

# ws-patterns maps a workspace module list to package patterns from the repo
# root: the root module as ./... and each sibling module directory as
# ./<dir>/... . go.work resolves cross-module patterns in one invocation, so
# every gate that sweeps the workspace uses this instead of a per-module loop.
ws-patterns = ./... $(foreach m,$(filter-out .,$(1)),./$(m)/...)
WORKSPACE_LINT_PATTERNS := $(call ws-patterns,$(FUZZ_GO_MODULES))
WORKSPACE_TEST_PATTERNS := $(call ws-patterns,$(GO_MODULES))
# The packages holding the files .golangci-appwire.yml retains.
APPWIRE_LINT_PATTERNS := ./server/... ./agent ./agent/internal/model/replay ./cmd/evener-hub ./cmd/evener-hub/internal/hubcore

# golangci-lint caches raw findings before path-based suppressions and
# exclusions run. Keep that cache durable within this worktree, but never let
# sibling checkouts share it. `?=` deliberately preserves an operator's
# explicit GOLANGCI_LINT_CACHE override.
GOLANGCI_LINT_CACHE ?= $(shell scripts/lib/golangci-lint-cache.sh)

# The Go-backed lint lanes compile and load packages through Go's build cache.
# Every lane on a machine shares the ambient GOCACHE, and a sibling lane's
# `go clean -cache` deletes entries under it while a lint loader is reading
# export data, producing spurious `could not import ... (open ...-d: no such
# file or directory)` failures. Keep the lint cache beside the configured
# GOCACHE, on the same volume but outside the directory `go clean -cache`
# empties, or fall back to a writable cache under ${TMPDIR:-/tmp} when that
# sibling is not writable or creatable. `?=` deliberately preserves an
# operator's explicit LINT_GOCACHE override.
LINT_GOCACHE ?= $(shell scripts/lib/lint-gocache.sh)

# A linter and vet read export data for types alone, and most of a lint run after
# an agent change is compiling it, so the lint cache holds the workspace's
# packages compiled without optimisation. Every lane that uses the cache passes
# the same flags, or it would hold two copies.
LINT_GOFLAGS = $(GOFLAGS) '-gcflags=primeradiant.com/evener/...=-N -l'

# Descriptor 9 is the caller's stderr, for the one thing worth saying while a
# check is still running: that it is waiting (golangci-lint-serial.sh).
define run_quiet_lint
	@set -u; start="$$(date +%s)"; log="$$(mktemp "$${TMPDIR:-/tmp}/evener-lint-check.XXXXXX")" || exit 1; \
	trap 'rm -f "$$log"' EXIT HUP INT TERM; \
	( $(1) ) 9>&2 >"$$log" 2>&1; status=$$?; \
	if [ "$$status" -eq 0 ]; then \
		if [ "$(2)" = preserve-gitleaks-warning ]; then \
			grep -F 'warning: gitleaks not installed; skipping' "$$log" >&2 || :; \
		fi; \
		if [ "$(2)" = preserve-notes ]; then \
			grep '^NOTE ' "$$log" >&2 || :; \
		fi; \
		elapsed="$$(($$(date +%s) - $$start))"; printf 'PASS %s (%ss)\n' "$@" "$$elapsed"; \
	else \
		cat "$$log"; elapsed="$$(($$(date +%s) - $$start))"; printf 'FAIL %s (%ss)\n' "$@" "$$elapsed" >&2; exit $$status; \
	fi
endef

.DEFAULT_GOAL := build

include $(dir $(lastword $(MAKEFILE_LIST)))make/*.mk
