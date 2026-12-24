.PHONY: build build-runtime build-go build-hub web-preflight build-web build-dev build-dev-gate build-all build-linux build-llmcall dist install install-home install-system 

# GitDirty is content-true: status compares content, not index stats,
# because the build path byte-identically rewrites tracked files —
# build-web wipes and rewrites the tracked dist/PLACEHOLDER, and `make
# generate` rewrites its tracked outputs — and a stat-based check such
# as diff-files reads those stale-stat rewrites as modified forever
# (issue #3665): diff-files never refreshes the index, and the build
# runs no index-writing command. --no-optional-locks keeps status from
# writing the index; -uno keeps untracked files out of the flag as
# before; staged edits count, matching the content-true dirtiness check
# scripts/ops/deploy-hub.sh runs before the hub build it deploys. A git
# failure (no repository, unreadable HEAD) falls through to "true" and
# fails dirty as diff-files did: an unreadable tree is not a clean one.
LDFLAGS := -X primeradiant.com/evener/buildinfo.GitSHA=$$(git rev-parse --short HEAD) \
           -X primeradiant.com/evener/buildinfo.GitDirty=$$(out=$$(git --no-optional-locks status --porcelain -uno) && test -z "$$out" && echo "" || echo "true") \
           -X primeradiant.com/evener/buildinfo.BuildTime=$$(date -u +%Y-%m-%dT%H:%M:%SZ) \
           -X primeradiant.com/evener/buildinfo.Channel=$(BUILD_CHANNEL)

PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin
EVENER_SHARE_BINDIR ?= $(PREFIX)/share/evener/bin
INSTALL_BUILD_DIR ?= .build/install
EVENER_INSTALL_BINS := evener
BUILD_CHANNEL ?=

## Build the evener binary with a fresh embedded SPA. The default goal.
## proves: build-web completes before evener is built, so the binary contains
##   the fresh SPA embedded by the hub subcommand.
## trigger: Local pre-merge; required CI together with make build-go.
## requires: Go, Node/npm, the frontend install, and enough disk. Build
##   metadata includes the current SHA, dirty state, time, and channel.
## fails-when: Frontend preflight, build, or pair-script failure is nonzero;
##   stale or failed embedding is not a pass.
build: build-runtime

# build-runtime depends on build-web (not the reverse): make guarantees a
# target's prerequisites COMPLETE before its recipe runs — even under
# parallel make (-j) — so hanging build-web off build-runtime structurally
# guarantees every evener build embeds the dist build-web just produced. No
# target may ship an evener binary with a stale or empty embedded web UI.
## The actual recipe `build` runs: builds evener via
## scripts/ops/build-runtime-pair.sh.
build-runtime: build-web
	LDFLAGS="$(LDFLAGS)" scripts/ops/build-runtime-pair.sh

# Cross-compile for Linux (eval deployments). Rebuilds the linux target
# closure from source (`go build -a`) so embedded files (templates,
# sections, agent .md, frontend dist) are re-read from disk and stay fresh.
## Cross-compile evener-linux-amd64 for Linux eval deployments, forcing a
## rebuild of the linux target closure (`go build -a`) so embedded files
## stay fresh without wiping the shared Go build cache.
build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -a -ldflags "$(LDFLAGS)" -o evener-linux-amd64 ./cmd/evener/

## Alias for build-runtime.
build-hub: build-runtime

# web-preflight owns the frontend node_modules install for every web target,
# so build-web and test-web share one definition of "the install is ready".
# The install rules and the two guards they exist for live in the script.
## Ensure the frontend dependency install is present, healthy, and
## lockfile-compatible before any web target runs.
## proves: The worktree has a lockfile-compatible install and a real local
##   TypeScript compiler.
## trigger: Setup prerequisite for the web/build/browser/lint gates.
## requires: May run npm when the install is absent or stale; refuses an
##   unsafe npm ci through a mismatched shared symlink.
## fails-when: A missing, mismatched, or unhealthy install is nonzero;
##   npm/network unavailability is a setup failure.
web-preflight:
	@NODE_DISABLE_COMPILE_CACHE=1 scripts/web/web-preflight.sh

# build-web builds the frontend TypeScript/React app (cmd/evener-hub/frontend)
# into frontend/dist, which evener embeds via go:embed (the hub subcommand).
# The vite build itself stays unconditional — dist freshness is the entire
# point, the install step is the only cacheable part. vite's emptyOutDir wipes
# the tracked dist/PLACEHOLDER on every build; vite.config.ts writes it back
# at closeBundle, so no recipe here restores it and `git status` stays clean
# after a build however vite was invoked (kata 88nn). npm run build also
# cleans dist down to that PLACEHOLDER BEFORE the fallible typecheck runs
# (frontend scripts/clean-dist.mjs): emptyOutDir only fires inside
# `vite build`, so a failed typecheck used to leave the previous build's dist
# behind for go:embed to silently pick up — a failed build now leaves only
# the PLACEHOLDER, which embeds and serves the documented 503 instead of a
# stale SPA.
## Build the frontend (TypeScript typecheck + Vite production build) into
## frontend/dist for Go embedding.
## proves: TypeScript typecheck and the Vite production build complete and
##   refresh frontend/dist.
## trigger: Frontend CI; prerequisite of the runtime and release builds.
## requires: Node/npm; may run npm ci when the install is absent or stale.
##   No provider credentials. Node's automatic compile cache is disabled.
## fails-when: An npm, typecheck, or Vite failure is nonzero.
build-web: web-preflight
	cd cmd/evener-hub/frontend && NODE_DISABLE_COMPILE_CACHE=1 npm run build

## Build the llmcall standalone CLI binary.
build-llmcall:
	go build -o llmcall ./cmd/llmcall/

## Build the evener-dev dev/test infrastructure binary (agent-shards,
## fuzz-harvest, fuzzcov, fuzzregistry, internalcheck,
## tomlcheck, transcript-v2-upgrade). Not installed for
## end users; used by make targets and go run ./cmd/evener-dev/bin.
# The build's wall time is printed after it: in CI it is part of the web gates'
# step time, alongside the checks' own timed verdicts.
build-dev:
	@echo 'go build -o evener-dev ./cmd/evener-dev/bin/'; start="$$(date +%s)"; \
	status=0; go build -o evener-dev ./cmd/evener-dev/bin/ || status=$$?; \
	printf 'build evener-dev: exit %s (%ss)\n' "$$status" "$$(($$(date +%s) - $$start))"; exit $$status

## Build evener-dev's `dev` subcommands alone, for the gates.
# It links no agent code, so an agent change neither rebuilds it nor brings the
# lanes that need only it (cmd/evener-cilanes) into a CI run.
build-dev-gate:
	@echo 'go build -o evener-dev-gate ./cmd/evener-dev/gatebin/'; start="$$(date +%s)"; \
	status=0; go build -o evener-dev-gate ./cmd/evener-dev/gatebin/ || status=$$?; \
	printf 'build evener-dev-gate: exit %s (%ss)\n' "$$status" "$$(($$(date +%s) - $$start))"; exit $$status

# build-all builds both the runtime binary and the dev binary.
## Build every binary: the evener runtime binary and the evener-dev
## dev/test infrastructure binary.
build-all: build-runtime build-dev

# dist builds the release artifacts with goreleaser in snapshot mode (no tag,
# no publish): dist/ holds evener_<os>_<arch>.tar.gz plus checksums.txt — the
# same layout the release workflow ships and install.sh consumes. The web
# build runs as goreleaser's before hook, so the binary embeds a fresh SPA
# rather than the tracked PLACEHOLDER.
## Build release/distribution binaries with goreleaser in snapshot mode.
## proves: goreleaser builds evener for linux/amd64 and darwin/arm64 into
##   directory-wrapped archives plus checksums.txt, with a fresh SPA embedded
##   via the before hook.
## trigger: Release/snapshot CI; manual distribution verification.
## requires: Cross-compilation and frontend dependencies; release CI has
##   networked setup for tool/dependency installation.
## fails-when: Any build, archive, inspection, or checksum failure is
##   nonzero; unavailable release tooling blocks release.
dist:
	goreleaser release --snapshot --clean

# An installed evener must embed a fresh SPA, not the tracked PLACEHOLDER
# (install-home/install-system inherit via install).
## Install the evener binary into PREFIX (default ~/.local), building a fresh
## SPA first so the installed evener never embeds the tracked placeholder.
##   evener-dev, the dev tooling binary, is not installed: build it with
##   `make build-dev`.
install: build-web
	install -d "$(INSTALL_BUILD_DIR)"
	go build -ldflags "$(LDFLAGS)" -o "$(INSTALL_BUILD_DIR)/evener" ./cmd/evener/
	install -d "$(EVENER_SHARE_BINDIR)" "$(BINDIR)"
	@set -e; trap 'rm -f "$${stage_bin:-}" "$${stage_link:-}"' EXIT HUP INT TERM; \
	for bin in $(EVENER_INSTALL_BINS); do \
		stage_bin="$(EVENER_SHARE_BINDIR)/.$$bin.install.$$$$"; \
		stage_link="$(BINDIR)/.$$bin.install.$$$$"; \
		rm -f "$$stage_bin" "$$stage_link"; \
		install -m 0755 "$(INSTALL_BUILD_DIR)/$$bin" "$$stage_bin"; \
		mv -f "$$stage_bin" "$(EVENER_SHARE_BINDIR)/$$bin"; \
		ln -s "$(EVENER_SHARE_BINDIR)/$$bin" "$$stage_link"; \
		mv -f "$$stage_link" "$(BINDIR)/$$bin"; \
	done

install-home: PREFIX := $(HOME)/.local
## Install into the user prefix (~/.local).
install-home: install

install-system: PREFIX := /usr/local
## Install into the system prefix (/usr/local).
install-system: install

# build-go compiles every non-fuzz Go workspace module. Keep it separate from
# build: the runtime binary owns the embedded frontend, while this target
# makes the workspace-wide compile contract explicit for CI and local
# diagnostics.
## Compile every non-fuzz Go workspace module.
## proves: All packages in the eight GO_MODULES compile, including packages
##   root-level `go build ./...` does not visit under go.work.
## trigger: Required CI build job; local compile diagnostic.
## requires: Deterministic Go compilation; no provider calls or
##   frontend/browser requirements.
## fails-when: Any package compilation failure is nonzero; go build reports
##   every failing package in one pass.
build-go:
	@go build $(WORKSPACE_TEST_PATTERNS)
