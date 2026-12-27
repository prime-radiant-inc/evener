.PHONY: tools tools-golangci tools-gitleaks tools-shellcheck hooks generate clean docs-check refresh-model-catalog help

# tools installs the CI-pinned lint/scanner versions from .tool-versions, so
# a local `make lint` runs exactly what CI runs.
## Install the CI-pinned golangci-lint, gitleaks and shellcheck versions from
## .tool-versions, so a local make lint runs exactly what CI runs.
tools:
	@$(MAKE) --no-print-directory tools-golangci
	@$(MAKE) --no-print-directory tools-gitleaks
	@$(MAKE) --no-print-directory tools-shellcheck

## Install the CI-pinned golangci-lint version from .tool-versions.
# Install through the Go module proxy and build with the go.work toolchain: the
# release CDN 504'd, and the module's own Go version cannot lint the repo's.
tools-golangci:
	@set -eu; \
	golangci=$$(awk '$$1=="golangci-lint" {print $$2}' .tool-versions); \
	toolchain=$$(awk '$$1=="toolchain" {print $$2}' go.work); \
	if [ -z "$$toolchain" ]; then echo "tools-golangci: go.work has no toolchain line" >&2; exit 1; fi; \
	gopath=$$(go env GOPATH); \
	attempt=0; for delay in 3 10 30 0; do attempt=$$((attempt+1)); \
		if GOBIN="$$gopath/bin" GOTOOLCHAIN="$$toolchain" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$$golangci; then exit 0; fi; \
		echo "tools-golangci: attempt $$attempt of 4 failed" >&2; \
		if [ "$$delay" -gt 0 ]; then echo "tools-golangci: retrying in $${delay}s" >&2; sleep "$$delay"; fi; \
	done; \
	echo "tools-golangci: golangci-lint install failed after 4 attempts" >&2; exit 1

## Install the CI-pinned gitleaks version from .tool-versions.
tools-gitleaks:
	@set -eu; \
	gitleaks=$$(awk '$$1=="gitleaks" {print $$2}' .tool-versions); \
	attempt=0; for delay in 3 10 30 0; do attempt=$$((attempt+1)); \
		if go install github.com/zricethezav/gitleaks/v8@v$$gitleaks; then exit 0; fi; \
		echo "tools-gitleaks: attempt $$attempt of 4 failed" >&2; \
		if [ "$$delay" -gt 0 ]; then echo "tools-gitleaks: retrying in $${delay}s" >&2; sleep "$$delay"; fi; \
	done; \
	echo "tools-gitleaks: gitleaks install failed after 4 attempts" >&2; exit 1

## Install the CI-pinned shellcheck version from .tool-versions.
# Shellcheck's release tarballs are named by OS and architecture
# (x86_64/aarch64). The tool runs on the host, so the asset follows Go's
# host OS and architecture rather than a cross-build GOOS/GOARCH. Download to a TMPDIR scratch file, extract the binary
# into GOPATH/bin, confirm it runs, and retry transient download failures
# like tools-golangci.
tools-shellcheck:
	@set -eu; \
	shellcheck=$$(awk '$$1=="shellcheck" {print $$2}' .tool-versions); \
	if [ -z "$$shellcheck" ]; then echo "tools-shellcheck: .tool-versions has no shellcheck line" >&2; exit 1; fi; \
	goos=$$(go env GOHOSTOS); \
	case "$$goos" in linux|darwin) ;; *) echo "tools-shellcheck: unsupported OS $$goos" >&2; exit 1 ;; esac; \
	hostarch=$$(go env GOHOSTARCH); \
	case "$$hostarch" in amd64) arch=x86_64 ;; arm64) arch=aarch64 ;; *) echo "tools-shellcheck: unsupported architecture $$hostarch" >&2; exit 1 ;; esac; \
	gopath=$$(go env GOPATH); gopath=$${gopath%%:*}; \
	mkdir -p "$$gopath/bin"; \
	attempt=0; for delay in 3 10 30 0; do attempt=$$((attempt+1)); \
		archive=$$(mktemp "$${TMPDIR:-/tmp}/evener-shellcheck.XXXXXX") || exit 1; \
		if curl -fsSL -o "$$archive" "https://github.com/koalaman/shellcheck/releases/download/v$$shellcheck/shellcheck-v$$shellcheck.$$goos.$$arch.tar.xz" && tar -xf "$$archive" --strip-components=1 -C "$$gopath/bin" "shellcheck-v$$shellcheck/shellcheck" && "$$gopath/bin/shellcheck" --version >/dev/null; then rm -f "$$archive"; exit 0; fi; \
		rm -f "$$archive"; \
		echo "tools-shellcheck: attempt $$attempt of 4 failed" >&2; \
		if [ "$$delay" -gt 0 ]; then echo "tools-shellcheck: retrying in $${delay}s" >&2; sleep "$$delay"; fi; \
	done; \
	echo "tools-shellcheck: shellcheck install failed after 4 attempts" >&2; exit 1

# hooks points this clone's git at scripts/hooks, whose pre-commit formats the
# staged TypeScript with each tree's own Biome. scripts/hooks/install.sh refuses
# to bypass a hook that is already installed.
## Install the checked-in git hooks (core.hooksPath=scripts/hooks): pre-commit
## formats staged TypeScript with each tree's own pinned Biome.
hooks:
	@scripts/hooks/install.sh

# refresh-model-catalog replaces the embedded models.dev snapshot in
# llm/registry/data/ (models.dev.json.gz plus the meta recording when and
# with which ETag it was fetched) with the current upstream, then runs the
# converter tests and the overlay report. The snapshot is never hand-edited:
# evener's corrections live beside it in providers_overlay.toml, which the
# registry layers on at load. Run the script directly with `--check` for a
# dry-run delta report.
## Replace the embedded models.dev snapshot in llm/registry/data/ with the
## current upstream and run the converter tests and overlay report.
refresh-model-catalog:
	@scripts/ops/refresh-model-catalog.sh

# generate runs the packages that carry `go generate` directives. appwire
# produces the AppWire protocol reference and the frontend TypeScript
# declarations from the catalog in appwire/protocol.go; internal/maketargetsdoc
# produces the per-family target tables inside docs/developing-evener/'s marked
# regions from the `##` annotations in these make/*.mk files;
# internal/knobtable produces docs/developing-evener/config-knobs.md from the
# envvars registry and the hub.toml decoder; internal/devtool/gatesurface
# produces scripts/lib/gate-surface-lib.sh from the Go definition of the gate's
# test-selection surface. lint-generated runs this target and diffs all of those
# outputs, so both are gated for staleness by the required lint gate.
## Run the appwire, maketargetsdoc and knobtable `go generate` directives:
## the AppWire protocol reference and frontend TypeScript declarations from
## appwire/protocol.go, the per-family make-target tables in
## docs/developing-evener/, and the configuration knob table.
generate:
	go generate ./appwire/...
	go generate ./internal/effortts/...
	go generate ./internal/maketargetsdoc/...
	go generate ./internal/knobtable/...
	go generate ./internal/devtool/gatesurface/...

## Remove the built binaries from the repo root.
clean:
	rm -f evener evener-dev llmcall evener-linux-amd64

# docs-check builds and validates the public documentation site: the
# publication manifest, local links and fragments, published assets, committed
# tutorial evidence, and the VitePress build itself. `npm test` covers the
# publisher's fixtures; `check` validates the real corpus before staging. The
# install is refused through a symlinked node_modules for the same reason the
# frontend preflights are: npm ci deletes the existing tree before installing.
## Build and validate the public documentation site.
## proves: Every page in docs-site/publication.json parses with one H1, its
##   local links and fragments resolve, published assets exist, committed
##   tutorial evidence matches its manifest, and VitePress renders the site.
##   Local links across the repository's non-archived Markdown resolve too.
## trigger: Local pre-merge via make merge-approval-gate; CI's Documentation
##   workflow runs the same check plus tutorial tours and browser checks.
## requires: Node 22, npm, Python 3, the docs-site and frontend installs (the
##   site embeds a build of the browser workspace), and Playwright Chromium
##   (install with `npm --prefix docs-site ci`, then `(cd docs-site && npx
##   playwright install chromium)`). docs-site/node_modules must not be a
##   symlink to another worktree's install. A real install newer than the
##   lockfile is reused instead of reinstalled.
## fails-when: The publisher's tests fail, a manifest entry or link is invalid,
##   a published asset or tutorial file is missing, or the build fails. Evidence
##   whose relevant source bytes have changed warns rather than fails.
docs-check:
	@set -eu; \
	if [ -L docs-site/node_modules ]; then \
		echo "docs-check: docs-site/node_modules is a symlink; refusing to npm ci through it." >&2; \
		exit 1; \
	fi; \
	if [ docs-site/node_modules -nt docs-site/package-lock.json ]; then \
		:; \
	else \
		npm --prefix docs-site ci --silent; \
	fi; \
	$(MAKE) --no-print-directory web-preflight; \
	npm --prefix docs-site run build

## Print every make target, grouped by family, with its one-line summary.
help:
	@printf 'usage: make [target]\n\nTargets are grouped by family (make/<family>.mk); run `make <target>`\nfor any name below.\n\n'
	@awk -f scripts/make-help.awk make/*.mk
