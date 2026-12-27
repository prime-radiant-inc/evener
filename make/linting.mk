.PHONY: lint lint-naming lint-gofmt lint-goimports lint-evenerfuzz lint-eval lint-internal lint-golangci lint-generated lint-fuzz-registry lint-prompt-eval lint-package-imports lint-go-module-consumer lint-js-toolchain-pins lint-shellcheck lint-repo-audit lint-changed lint-cache-clean lint-cache-sweep secret-scan

# secret-scan runs gitleaks over the whole working tree using the committed
# .gitleaks.toml ruleset. Part of the gate (`make lint`); skips with a warning
# when gitleaks is not installed (required in CI).
## Run gitleaks over the whole working tree using the committed
## .gitleaks.toml ruleset.
## proves: No secret matches the committed gitleaks ruleset anywhere in the
##   working tree.
## trigger: Required CI (via make lint); local pre-merge.
## requires: gitleaks. Local absence warns and returns zero; CI sets
##   EVENER_GITLEAKS_REQUIRED=1.
## fails-when: A finding, or a required-tool absence under
##   EVENER_GITLEAKS_REQUIRED=1, is nonzero.
secret-scan:
	$(call run_quiet_lint,scripts/ops/gitleaks-scan.sh repo,preserve-gitleaks-warning)

# lint-naming enforces TOML=snake_case across every TOML data file in the
# repo. Go struct tags are tagliatelle's job (.golangci.yml): JSON and TOML
# tags are snake_case everywhere but the camelCase wire-protocol packages.
## Enforce snake_case naming across every TOML data file in the repo.
## proves: Every TOML file's keys use snake_case naming.
## trigger: Required CI (via make lint); local pre-merge.
## requires: None beyond the Go toolchain; deterministic, no provider calls.
## fails-when: Any TOML file has a non-snake_case key.
# lint-naming and lint-internal run the prebuilt evener-dev binary instead of
# `go run ./cmd/evener-dev/bin` so the serial LINT_TARGETS chain pays one
# compile (via the build-dev prerequisite, which make runs once per
# `make lint` since build-dev is .PHONY) instead of two. The binary is built
# from the same source, so verdicts are identical. lint-golangci no longer
# needs the binary: its recipe invokes golangci-lint directly.
lint-naming: build-dev
	$(call run_quiet_lint,./evener-dev tomlcheck)

LINT_EVENERFUZZ_PASS ?= all

## The compile floor for the //go:build evenerfuzz sources: host go vet, a
## GOOS=windows go vet that holds the build-tag discipline the untagged
## sources get from static-build's cross-vet, each as one invocation over
## WORKSPACE_LINT_PATTERNS, and a host tagliatelle-only golangci-lint pass
## over the packages holding a tagged file with a json/toml struct tag. Off
## Linux, both the vet and the tagliatelle
## pass repeat with GOOS=linux: a file tagged evenerfuzz && linux is
## otherwise invisible to a macOS checkout. See "Why two tagged lint passes
## exist" in docs/developing-evener/linting.md for the full rationale.
## proves: Every evenerfuzz-tagged source across FUZZ_GO_MODULES still
##   compiles for the host, Linux, and Windows and passes its struct-tag
##   casing floor, catching a production signature change that strands a
##   tagged call site, and a Unix-only tagged source that never declared its
##   constraint.
## trigger: Required CI (via make lint); local pre-merge. ~140s cold, ~10s
##   warm across the workspace on Linux; the GOOS=linux passes run only off
##   Linux, the GOOS=windows vet everywhere.
## requires: golangci-lint. Reads .golangci.yml's casing rules, carve-outs,
##   and exclusions via --enable-only tagliatelle.
##   LINT_EVENERFUZZ_PASS picks the passes: all (default), windows (the
##   GOOS=windows vet) or unix (the rest); CI runs the two on separate runners.
## fails-when: host, GOOS=linux, or GOOS=windows go vet -tags evenerfuzz
##   fails, or host or GOOS=linux tagliatelle reports a casing violation.
lint-evenerfuzz:
	$(if $(filter all unix windows,$(LINT_EVENERFUZZ_PASS)),,$(error LINT_EVENERFUZZ_PASS must be all, unix, or windows (got $(LINT_EVENERFUZZ_PASS))))
	$(call run_quiet_lint,set -e; export GOLANGCI_LINT_CACHE="$(GOLANGCI_LINT_CACHE)"; export GOCACHE="$(LINT_GOCACHE)" GOFLAGS="$(LINT_GOFLAGS)"; host_goos="$$(go env GOOS)"; $(if $(filter all windows,$(LINT_EVENERFUZZ_PASS)),if [ "$$host_goos" != windows ]; then GOOS=windows go vet -tags evenerfuzz $(WORKSPACE_LINT_PATTERNS); fi; )$(if $(filter all unix,$(LINT_EVENERFUZZ_PASS)),go vet -tags evenerfuzz $(WORKSPACE_LINT_PATTERNS); if [ "$$host_goos" != linux ]; then GOOS=linux go vet -tags evenerfuzz $(WORKSPACE_LINT_PATTERNS); fi; scripts/gate/golangci-lint-scoped.sh tagged evenerfuzz $(WORKSPACE_LINT_PATTERNS); if [ "$$host_goos" != linux ]; then GOOS=linux scripts/gate/golangci-lint-scoped.sh tagged evenerfuzz $(WORKSPACE_LINT_PATTERNS); fi))

# lint-eval is the same compile floor for the //go:build eval sources: the
# live-provider eval suites (context-compaction quality, forced notes). This tag
# never had a floor at all and duly rotted — a []string that became a
# []summarizationRoute in June stranded the comparison eval's judge, and nothing
# said so for six weeks. RUNNING these is not gate-shaped at any price: they
# spend real money against a real provider, so compilation is the whole gate.
# The floor covers the full workspace list: eval sources sit only under agent/
# today, and a floor is worth nothing in the module where the next one lands.
# It carries the same tagliatelle pass under its own tag, for the reason
# lint-evenerfuzz's comment gives.
## The compile floor for the //go:build eval sources: host go vet over
## WORKSPACE_LINT_PATTERNS, and a host tagliatelle-only golangci-lint pass
## over the packages holding a tagged file with a json/toml struct tag.
## proves: The eval-tagged live-provider suites (context-compaction quality,
##   forced notes) still compile for the host and Linux and pass their
##   struct-tag casing floor.
## trigger: Required CI (via make lint); local pre-merge. ~95s cold (the
##   eval tag compiles nowhere else, so most runs measure it near-cold),
##   seconds warm on Linux; the extra cross-GOOS pass runs only off Linux.
## requires: golangci-lint. Covers all of FUZZ_GO_MODULES, since eval
##   sources could land in any module.
## fails-when: host or GOOS=linux go vet -tags eval fails, or host or
##   GOOS=linux tagliatelle reports a casing violation.
lint-eval:
	$(call run_quiet_lint,set -e; export GOLANGCI_LINT_CACHE="$(GOLANGCI_LINT_CACHE)"; export GOCACHE="$(LINT_GOCACHE)" GOFLAGS="$(LINT_GOFLAGS)"; host_goos="$$(go env GOOS)"; go vet -tags eval $(WORKSPACE_LINT_PATTERNS); if [ "$$host_goos" != linux ]; then GOOS=linux go vet -tags eval $(WORKSPACE_LINT_PATTERNS); fi; scripts/gate/golangci-lint-scoped.sh tagged eval $(WORKSPACE_LINT_PATTERNS); if [ "$$host_goos" != linux ]; then GOOS=linux scripts/gate/golangci-lint-scoped.sh tagged eval $(WORKSPACE_LINT_PATTERNS); fi)

# lint-internal fails if any exported symbol in execsupport, the agent (and its
# diagnostic/execenv/mcpconfig/plugin/provider/schema/skill/task/transcript
# subpackages), llm, or llm/registry libraries names a evener-internal type —
# keeping them externally importable.
## Fail if any exported symbol in the `execsupport`, `agent` (plus its
## `diagnostic`/`execenv`/`mcpconfig`/`plugin`/`provider`/`schema`/`skill`/`task`/`transcript`
## subpackages), `llm`, or `llm/registry` libraries names a evener-internal
## type.
## proves: Those libraries stay externally importable — no exported symbol
##   leaks an internal type name.
## trigger: Required CI (via make lint); local pre-merge.
## requires: None beyond the Go toolchain.
## fails-when: cmd/evener-internalcheck finds an exported symbol naming an
##   internal type.
lint-internal: build-dev
	$(call run_quiet_lint,./evener-dev internalcheck)

# golangci-lint across every workspace module as one invocation per build
# regime (./... is per-module under go.work, so the invocation names every
# module through WORKSPACE_LINT_PATTERNS).
#
# FUZZ_GO_MODULES, not GO_MODULES: the sweep has to cover the fuzz module too.
# It is excluded from the test gate (its targets run through `make fuzz`), but
# its 29 struct-tag sites and everything else in it are ordinary Go that the
# linter must see — evener-namingcheck reached them by walking the filesystem
# from the repo root, and a module-list-driven linter only reaches what the
# list names.
#
# The second run checks the AppWire and device voice camelCase regimes.
# tagliatelle's overrides are per-package, but these files share packages
# with snake_case surfaces; .golangci-appwire.yml retains only the exact
# wire files/fields and holds the other half of the split.
#
# The sweep runs a second time with GOOS=darwin whenever the host is not
# darwin. golangci-lint compiles only the files its GOOS selects, so a Linux
# CI host's pass compiles no _darwin.go file and a darwin-only finding reaches
# main unlinted, first failing the gate for whoever next runs it on a Mac
# (agent/execenv/process_boundary_darwin.go arrived with five findings this
# way, #2847). The separately scoped AppWire/voice pass runs on the host.
#
# A part (LINT_GOLANGCI_PART) is one runner's share of a sweep's packages:
# loading and analysing the agent package takes as long as the other 200
# together. golangci-lint-scoped.sh owns the parts and checks that they hold
# every package once.
LINT_GOLANGCI_PASS ?= all
LINT_GOLANGCI_PART ?= all

## golangci-lint across every workspace module in one invocation per build
## regime, plus the second AppWire/voice camelCase pass over explicitly
## scoped wire files. The sweep repeats with GOOS=darwin off darwin so
## _darwin.go files are linted in CI.
## See "The AppWire and voice camelCase regimes" in
## docs/developing-evener/linting.md.
## proves: golangci-lint's full ruleset (struct-tag casing, formatting,
##   exported-doc comments, and the rest) passes across every FUZZ_GO_MODULES
##   workspace module for the host GOOS and, off darwin, for GOOS=darwin, so a
##   darwin-only source is linted on a Linux host (#2928); and AppWire/voice
##   camelCase holds without exempting unrelated snake_case surfaces.
## trigger: Required CI (via make lint); local pre-merge.
## requires: golangci-lint. Sweeps FUZZ_GO_MODULES, not GO_MODULES, so the
##   fuzz module's ordinary Go is covered too.
##   LINT_GOLANGCI_PASS picks the passes: all (default), host (the host sweep
##   and the AppWire/voice pass) or darwin (the GOOS=darwin sweep, which a
##   darwin host has no use for). LINT_GOLANGCI_PART picks the packages: all
##   (default), agent (the agent package), hub (the hub's packages) or rest.
##   CI runs each part of each pass on its own runner.
## fails-when: golangci-lint fails for the host GOOS or, off darwin, under
##   GOOS=darwin.
lint-golangci:
	$(if $(filter all host darwin,$(LINT_GOLANGCI_PASS)),,$(error LINT_GOLANGCI_PASS must be all, host, or darwin (got $(LINT_GOLANGCI_PASS))))
	$(if $(filter all agent hub rest,$(LINT_GOLANGCI_PART)),,$(error LINT_GOLANGCI_PART must be all, agent, hub, or rest (got $(LINT_GOLANGCI_PART))))
	$(call run_quiet_lint,set -e; export GOLANGCI_LINT_CACHE="$(GOLANGCI_LINT_CACHE)"; export GOCACHE="$(LINT_GOCACHE)" GOFLAGS="$(LINT_GOFLAGS)"; host_goos="$$(go env GOOS)"; $(if $(filter all,$(LINT_GOLANGCI_PART)),$(if $(filter all host,$(LINT_GOLANGCI_PASS)),scripts/lib/golangci-lint-serial.sh $(WORKSPACE_LINT_PATTERNS); scripts/lib/golangci-lint-serial.sh --config .golangci-appwire.yml $(APPWIRE_LINT_PATTERNS); )$(if $(filter all darwin,$(LINT_GOLANGCI_PASS)),if [ "$$host_goos" != darwin ]; then GOOS=darwin scripts/lib/golangci-lint-serial.sh $(WORKSPACE_LINT_PATTERNS); fi),$(if $(filter all host,$(LINT_GOLANGCI_PASS)),scripts/gate/golangci-lint-scoped.sh part $(LINT_GOLANGCI_PART) "$(WORKSPACE_LINT_PATTERNS)" "$(APPWIRE_LINT_PATTERNS)"; )$(if $(filter all darwin,$(LINT_GOLANGCI_PASS)),if [ "$$host_goos" != darwin ]; then GOOS=darwin scripts/gate/golangci-lint-scoped.sh part $(LINT_GOLANGCI_PART) "$(WORKSPACE_LINT_PATTERNS)" ""; fi)))

## Remove the current worktree's golangci-lint cache without touching sibling
## worktrees or the user's global golangci-lint cache.
## proves: The current worktree's isolated cache can be reclaimed on demand.
## trigger: Local cleanup after a tool upgrade or cache diagnosis.
## requires: golangci-lint.
## fails-when: golangci-lint cannot clean the configured worktree cache.
# lint-cache-clean is an intentional local cleanup action; keep it out of LINT_TARGETS so required lint runs can reuse the cache they are checking.
lint-cache-clean:
	@GOLANGCI_LINT_CACHE="$(GOLANGCI_LINT_CACHE)" golangci-lint cache clean

# lint-cache-sweep reclaims the golangci-lint analysis caches of worktrees
# that no longer exist. The per-worktree cache scheme (issue #290) keys each
# checkout's cache by its root path, so a disposed worktree leaves its cache
# behind forever — on a machine with a churning worktree fleet the dead dirs
# accumulate hundreds of megabytes each. The sweeper hashes the live
# `git worktree list` roots exactly as scripts/lib/golangci-lint-cache.sh
# does — and only inside this repository's own cache bucket, keyed by the
# Git common directory, so independent clones sharing a cache root never
# sweep each other — deleting only the orphans older than
# GOLANGCI_SWEEP_MIN_AGE_HOURS (default 48h, so a lane disposed mid-lint or
# re-created at the same path is never swept; pre-bucketing entries with no
# owning-clone marker are left to the operator). Like lint-cache-clean it is
# a local cleanup action, not a
# gate: a required lint run must never depend on the very cache it warms.
## Reclaim per-worktree golangci-lint caches whose owning worktree is gone.
## proves: Only cache dirs whose key matches no registered worktree, and
##   whose mtime is older than GOLANGCI_SWEEP_MIN_AGE_HOURS (default 48), are
##   deleted; live worktrees' caches, unrecognized entries, other clones'
##   buckets, and pre-bucketing entries with no owning-clone marker are
##   untouched.
## trigger: Local cleanup after disposing worktree lanes; safe to run
##   periodically (cron) on machines with a churning worktree fleet.
## requires: git >= 2.36 (run from any registered worktree of this repository).
## fails-when: Not inside a workable git repository — the live worktree set
##   is unknown, and the sweep refuses to run rather than treat unknown as
##   empty.
# lint-cache-sweep is the second intentional local cleanup action (reclaiming disposed worktrees' caches); keep it out of LINT_TARGETS like lint-cache-clean above.
lint-cache-sweep:
	@scripts/ops/golangci-cache-sweep.sh

lint-gofmt: SHELL := /bin/bash
# lint-gofmt keeps EVERY tracked Go source formatter-clean, including the ~250
# files behind //go:build evenerfuzz / eval. It is not redundant with the gofmt
# formatter in .golangci.yml: golangci-lint formats only the files it compiles,
# and the tag-free lint run compiles none of the tagged ones.
## Keep every tracked Go source formatter-clean, including the tagged
## evenerfuzz/eval files golangci-lint's own gofmt pass never compiles.
## proves: `gofmt -l` reports nothing for any tracked .go file, tagged or
##   not.
## trigger: Required CI (via make lint); local pre-merge.
## requires: Git, Bash and the Go toolchain.
## fails-when: A tracked .go file needs formatting, Git cannot list files,
##   or gofmt fails.
# Runs the active toolchain's own gofmt rather than whatever gofmt is on PATH:
# go.mod's `go` directive (with GOTOOLCHAIN=auto) makes `go` switch to a newer
# toolchain, but a distro gofmt binary never switches, so PATH's gofmt can lag
# the compiler and disagree with it about formatting.
lint-gofmt:
	$(call run_quiet_lint,set -o pipefail; \
		goroot="$$(go env GOROOT)" || exit 1; \
		files="$$(git ls-files -z -- '*.go' | xargs -0 "$$goroot/bin/gofmt" -l)"; status=$$?; \
		if [ -n "$$files" ]; then printf '%s\n' "$$files"; exit 1; fi; \
		exit "$$status")

## Keep every tracked Go source's imports the way goimports writes them,
## including the tagged files golangci-lint never compiles.
## proves: goimports, at go.mod's golang.org/x/tools version, would change no
##   tracked .go file.
## trigger: Required CI (via make lint and the lint-repository lane); local
##   pre-merge.
## requires: None beyond the Go toolchain and the module cache.
## fails-when: goimports would change a tracked .go file, or git or goimports
##   fails.
lint-goimports:
	$(call run_quiet_lint,scripts/gate/goimports-check.sh all)

# lint-generated fails if any committed generated output is stale: the appwire
# catalog or a make/*.mk annotation changed without the outputs being
# regenerated.
#
# It invokes the `generate` target rather than carrying its own copy of the
# generate commands. That is the whole point: a diff list wider than what the
# recipe actually regenerates is a gate that reports green forever while
# checking nothing — the lint-fuzz-registry failure mode this repo was already
# bitten by once. The && chain also means a generator that FAILS fails this
# gate; it must never fall through to a clean diff over outputs nothing
# rewrote.
#
# The diff is against HEAD, not the index. A bare `git diff` compares the
# working tree to the INDEX, so `git add`ing a regeneration without committing
# it made the gate pass while the COMMITTED output was still stale — the gate
# reporting green over exactly the content it claims to check (ruling R26).
#
# Naming HEAD is strictly stricter, never looser: an uncommitted regeneration
# still fails, and staging no longer silences it. That is the intended cost.
# The unit this gate wants is one commit carrying both the changed annotation
# and its regenerated doc, which is why the message says "and commit".
# `git diff` does not report an untracked path, so the recipe first requires
# every expected output to remain tracked. Otherwise deleting an output from
# HEAD and letting the generator recreate it would make the gate pass. The
# output list is bound once so the trackedness and content checks cannot drift.
## Fail if any committed generated output is stale: the two AppWire outputs,
## the six docs/developing-evener/ target tables and the configuration knob
## table.
## proves: docs/appwire-protocol.md, the generated TypeScript protocol
##   types, the marked target-table regions in docs/developing-evener/'s
##   six family docs, and docs/developing-evener/config-knobs.md all match
##   what `make generate` produces right now.
## trigger: Required CI (via make lint); local pre-merge.
## requires: None beyond the Go toolchain.
## fails-when: `make generate` exits nonzero, an expected output is no longer
##   tracked, or regenerated output differs from what is committed.
lint-generated:
	$(call run_quiet_lint,$(MAKE) generate && { outputs='docs/appwire-protocol.md appwire-client/typescript/types.gen.ts ios/Packages/EvenerKit/Sources/AppWireTypes/Generated ios/Packages/EvenerKit/Tests/AppWireTypesTests/Generated ios/Packages/EvenerKit/Tests/AppWireTypesTests/Fixtures/conformance.json appwire-client/typescript/reasoningEffort.gen.ts docs/developing-evener/README.md docs/developing-evener/building.md docs/developing-evener/testing.md docs/developing-evener/linting.md docs/developing-evener/fuzzing.md docs/developing-evener/coverage.md docs/developing-evener/config-knobs.md'; git ls-files --error-unmatch -- $$outputs >/dev/null && git diff --exit-code HEAD -- $$outputs || { echo "the paths above are untracked or differ from HEAD. make generate has already run; the fix is to commit that diff - it is either a regenerated table or a hand-written edit inside one of these files."; exit 1; }; })

# lint-fuzz-registry wraps the SAME check as `make fuzz-registry-check`
# (scripts/fuzz/fuzz-registry-check.sh) so a native/Rapid fuzz target that
# lands without its scripts/fuzz/fuzz-targets.txt row fails the required gate
# instead of sitting undetected: PR #273 added TestForceCompactDoubleLayerSeqFuzz
# without a registry row and nothing in CI or merge-approval-gate caught it,
# because fuzz-registry-check was wired to neither. This target is fast
# (well under a second) and safe to run as a separate `go vet`-style gate.
## Wrap `make fuzz-registry-check` so a fuzz target that lands without its
## registry row fails the required gate instead of sitting undetected.
## proves: Every native/Rapid fuzz target in the manifest
##   (scripts/fuzz/fuzz-targets.txt) matches AST-discovered workspace
##   declarations.
## trigger: Required CI (via make lint); local pre-merge. Well under a
##   second.
## requires: None beyond the Go toolchain; static AST analysis only.
## fails-when: A discovered fuzz target has no registry row, or a registry
##   row has no discovered target.
lint-fuzz-registry:
	$(call run_quiet_lint,scripts/fuzz/fuzz-registry-check.sh)

# lint-prompt-eval runs the prompt-eval harness's own Python tests. The harness
# is plain Python whose tests no other gate reaches: it computes every number in
# the experiment table, so a wrong summary there is reported as a result rather
# than caught as a failure. Its tests are pytest-style (module-level functions
# over a `rae` fixture), which `unittest discover` does not collect at all -- it
# imports the file, finds no TestCase, and reports zero tests run. pytest exits 5
# when it collects nothing, so a renamed or deleted test file fails here instead
# of passing green with nothing run.
## Run the prompt-eval harness's own Python tests.
## proves: The harness's measurement and reporting tests pass, and collection
##   actually finds them (an empty collection is a failure, not a silent green).
## trigger: Required CI (via make lint); local pre-merge. Under a second.
## requires: python3 and pytest; no provider calls, no network, no Docker.
## fails-when: Any harness test fails, or collection finds no test to run.
lint-prompt-eval:
	$(call run_quiet_lint,cd tools/prompt-eval && python3 -m pytest -q -p no:cacheprovider)

# lint-package-imports keeps the AppWire TypeScript package addressed by its
# package name. A relative path into appwire-client/typescript/ typechecks and
# bundles exactly as well as @evener/appwire-client, so nothing else in the
# tree notices one reappearing - and each one is a line that has to be
# rewritten again the next time the package moves, which is the coupling the
# SDK migration exists to remove.
## Fail if a web import names the AppWire TypeScript package by path instead
## of by its package name.
## proves: Every import specifier under cmd/evener-hub/frontend/src spells the
##   package @evener/appwire-client (or a subpath its exports map publishes),
##   with no file exempt.
## trigger: Required CI (via make lint); local pre-merge. Well under a second.
## requires: None beyond a POSIX shell and grep.
## fails-when: Any import specifier in that tree names the package directory
##   or the protocol/ directory it moved out of, or the tree is missing.
lint-package-imports:
	$(call run_quiet_lint,scripts/sdk/package-import-paths-check.sh)

# lint-go-module-consumer gives scripts/gate/go-module-consumer-check.sh the
# caller it never had (#6081). A new third-party import that reaches a module
# through a sibling module failed nothing until someone ran the script by
# hand; #6075 was that case. The recipe downloads the workspace's build list
# first because the consumer probe runs with GOPROXY=off and can only judge
# versions in the module cache.
## Prove each workspace module's go.mod is a complete statement of what its
## own packages need, from a consumer outside the workspace.
## proves: A scratch consumer whose go.mod requires just one workspace module
##   (plus directory replaces for its siblings) resolves every import that
##   module's own packages use with GOPROXY=off, so a missing requirement is
##   reported instead of hidden by the workspace.
## trigger: Required CI (via make lint and the lint-repository lane); local
##   pre-merge. About 12s warm.
## requires: The workspace's module cache; the recipe downloads its build list
##   first.
## fails-when: scripts/gate/go-module-consumer-check.sh exits nonzero: a module
##   is missing a requirement, or the consumer probe cannot judge it.
lint-go-module-consumer:
	$(call run_quiet_lint,go mod download all && scripts/gate/go-module-consumer-check.sh)

# lint-js-toolchain-pins keeps the shared JavaScript toolchain on one pin. The
# frontend and the AppWire package compile, format and test the
# same client sources, so a range or a different minor of Biome, Vitest
# or TypeScript in one tree means two toolchains disagree about one file,
# and nothing else notices until a formatter or test run differs between them.
## Fail if Biome, Vitest, TypeScript or React is not an exact version, if the
## toolchain differs between npm trees (React may), or a biome.jsonc $schema names another Biome.
## proves: Every npm tree that declares @biomejs/biome, vitest,
##   @vitest/coverage-v8, typescript, react, react-dom, @types/react or
##   @types/react-dom pins it to an exact version, all trees agree on all but
##   react and react-dom, and each biome.jsonc $schema URL names its tree's Biome version.
## trigger: Required CI (via make lint); local pre-merge. Well under a second.
## requires: node.
## fails-when: A shared toolchain package uses a range, two trees pin
##   different versions, or a biome.jsonc $schema names another Biome version.
lint-js-toolchain-pins:
	$(call run_quiet_lint,node scripts/sdk/js-toolchain-pins-check.mjs)

lint-shellcheck: SHELL := /bin/bash
# lint-shellcheck runs shellcheck over every tracked shell script at warning
# severity, so errors and warnings gate while info and style findings stay
# advisory. The -P SCRIPTDIR source path resolves script-relative source
# directives, which lets shellcheck follow the libraries they name.
## Run shellcheck over every tracked shell script, failing on errors and warnings.
## proves: Every tracked shell script, a .sh file or an extensionless file
##   with a sh, bash or dash shebang (directly or through env), passes shellcheck 0.12.0 with -x -P
##   SCRIPTDIR at warning severity; errors and warnings gate, info and style
##   do not.
## trigger: Required CI (via make lint); local pre-merge. Included in make
##   lint-changed's quick checks.
## requires: shellcheck 0.12.0, on PATH or installed by make tools-shellcheck
##   in GOPATH/bin. Locally, a missing binary fails with a hint to run that
##   target; CI installs the pinned version before the gate.
## fails-when: no shellcheck of the pinned version is installed,
##   tracked files cannot be enumerated, or shellcheck reports an error or
##   warning in any tracked shell script.
#
# Both lists come from git NUL-delimited, so a path with a space stays one
# file; git grep takes the extensionless file set as an exclude pathspec
# instead of through xargs for the same reason. Its exit 1 is "no such
# file"; any other status is an enumeration failure and fails the gate.
# The gate runs the first shellcheck of the pinned version among those on
# PATH, in PATH order, or, when none is, the one make tools-shellcheck
# installed in GOPATH/bin. An older version ahead of the pinned one on PATH
# is passed over.
#
# Both lists come from git NUL-delimited, so a path with a space stays one
# file. A tracked script deleted from the working tree is left out, as
# shellcheck cannot read it. An extensionless file is a shell script only
# when its first line carries a shell shebang, directly or through env and
# its options (env -S bash -e), with spaces or tabs between its tokens; a
# data file that holds one further down is not.
#
# shellcheck runs with --norc, so a developer's .shellcheckrc cannot disable
# a check the gate holds; the repository's inline directives still apply.
# xargs gets a sh -c wrapper rather than GNU's -r, which BSD xargs lacks:
# with no files the wrapper exits without running shellcheck.
#
# The gate runs whichever shellcheck is first on PATH, after checking that
# it is the version .tool-versions pins: another version reports another
# set of warnings than CI's.
lint-shellcheck:
	$(call run_quiet_lint,set -o pipefail; pin=$$(awk '$$1=="shellcheck" {print $$2}' .tool-versions); sc=; for cand in $$(type -ap shellcheck 2>/dev/null) "$$(go env GOPATH | cut -d: -f1)/bin/shellcheck"; do if [ -x "$$cand" ] && [ "$$("$$cand" --version 2>/dev/null | awk '$$1=="version:" {print $$2; exit}')" = "$$pin" ]; then sc=$$cand; break; fi; done; if [ -z "$$sc" ]; then echo "lint-shellcheck: shellcheck $$pin is neither on PATH nor in GOPATH/bin; run 'make tools-shellcheck'" >&2; exit 1; fi; export sc; shebang='^#![[:blank:]]*/(([^[:blank:]]*/)?(ba|da|k)?sh|usr/bin/env([[:blank:]]+[^[:blank:]]+)*[[:blank:]]+([^[:blank:]]*/)?(ba|da|k)?sh)([[:blank:]]|$$)'; { git ls-files -z -- '*.sh' || exit 1; git ls-files -z -- ':(exclude,glob)**/*.*' || exit 1; } | while IFS= read -r -d '' f; do [ -f "$$f" ] || continue; if [[ "$$f" != *.sh ]]; then IFS= read -r first <"$$f" || [ -n "$$first" ] || continue; grep -q -E "$$shebang" <<<"$$first" || continue; fi; printf '%s\0' "$$f"; done | xargs -0 sh -c '[ "$$#" -gt 0 ] || exit 0; exec "$$sc" --norc -x -P SCRIPTDIR --severity=warning "$$@"' sh)

# lint-repo-audit holds the repository's own source, scripts and Makefile to
# the rules that fail on what a change writes rather than on what the code
# does, so they gate in lint instead of red-ing an unrelated package's tests.
## Run the repository source audits in internal/devtool/repoaudit: one source
## for shared constants and configs, safe scratch and recursive deletes in
## scripts and Makefile recipes, and the repository's layout rules.
## proves: The quiet threshold, custom content seed, effort
##   vocabulary, canonical temp-dir helper and e2e providers.toml writer each
##   have one source; projection-work test policy stays in the host; the
##   coverage scripts count through covstmt; the e2e and UI runners isolate
##   through the shared helpers; and no script or recipe mints scratch outside
##   TMPDIR or deletes recursively from a variable beyond the reviewed
##   allowlists; no TypeScript test or
##   Vitest config lets a fake clock follow wall time (shouldAdvanceTime); only
##   agent/internal/mcphttp builds an MCP http or sse transport; every
##   registered knob has a consumer; the execsupport packages stay library
##   packages covered by the revive exported rule; scenario cards cite source
##   paths and lines that exist and declare the Go symbols they anchor to;
##   runbooks isolate HOME through e2e_isolate_home; and every Makefile rule is
##   .PHONY with a recipe, in a family file, with LINT_TARGETS defined once and
##   naming every lint rule.
## trigger: Required CI (via make lint); local pre-merge.
## requires: None beyond the Go toolchain and git.
## fails-when: Any check in internal/devtool/repoaudit reports a finding.
lint-repo-audit: build-dev
	$(call run_quiet_lint,./evener-dev dev repo-audit,preserve-notes)

# The frontend's Biome check runs from `make test-web` (cmd/evener-dev's
# web-checks calls the frontend's own `npm run lint`), not from `make lint`:
# one command, one owner. Running Biome from the repository root is wrong for a
# second reason — no `biome` binary is installed there, so a root `npx biome` downloads the unrelated `biome@0.3.3`, which
# ignores its arguments and exits 0 (issue #1406: every root-scoped "biome both
# scopes" invocation reported green while checking nothing).

LINT_TARGETS := lint-naming lint-gofmt lint-goimports lint-evenerfuzz lint-eval lint-internal lint-golangci lint-generated lint-fuzz-registry lint-prompt-eval lint-package-imports lint-go-module-consumer lint-js-toolchain-pins lint-shellcheck lint-repo-audit secret-scan

## Go lint, shell scripts, formatting, tagged floors, generated outputs,
## imports, repository source audits, and secrets. The frontend's Biome scopes
## run in `make test-web`, not here.
## proves: TOML naming; gofmt and goimports over every tracked .go file; the
##   evenerfuzz and eval compile floors; the internal-type check; golangci-lint across every
##   workspace module; generated-output freshness; the fuzz registry check;
##   that no web import names the AppWire TypeScript package by
##   path; that tracked .sh files pass shellcheck at warning severity; that
##   Biome, Vitest, TypeScript and React are pinned to one exact version across
##   the npm trees; the repository source audits in internal/devtool/repoaudit;
##   the prompt-eval harness's own tests; and the repo secret scan.
## trigger: Required CI; local pre-merge.
## requires: golangci-lint, gitleaks, shellcheck, python3 with pytest, and the
##   frontend node_modules install. `make tools` installs the first three and
##   not pytest.
## fails-when: Any member of LINT_TARGETS exits nonzero.
lint: $(LINT_TARGETS)

## The local lint before a push: golangci-lint's usual rules on only the Go
## packages that differ from the merge base with origin/main, a secret scan of
## everything new since then, and the checks that are quick over the whole
## tree. CI runs the full `make lint` set.
## proves: Packages with a changed, uncommitted or untracked .go file pass both
##   golangci-lint configs for the host OS, as do all packages if
##   .golangci*.yml or .tool-versions changed; goimports would change none of
##   those .go files; no secret matches the gitleaks
##   ruleset in any line added since the merge base, whether in a commit
##   (even if a later one removes it), uncommitted or untracked; and
##   lint-gofmt, lint-naming, lint-internal, lint-package-imports,
##   lint-js-toolchain-pins, lint-shellcheck and lint-repo-audit pass.
## trigger: Local, before pushing. Fetch origin first if origin/main is old.
## requires: golangci-lint, node, origin/main and shellcheck; a missing
##   golangci-lint or shellcheck fails, while gitleaks's local absence only
##   warns. Leaves to CI: unchanged packages that a change
##   breaks, files for another OS, lint-evenerfuzz, lint-eval,
##   lint-generated, lint-fuzz-registry, lint-prompt-eval,
##   lint-go-module-consumer and secret-scan's whole-tree scan.
## fails-when: Any of those checks fails, or git or go cannot tell which
##   packages changed.
# lint-changed runs part of what LINT_TARGETS runs, for local use; keep it out of LINT_TARGETS, which already covers every package.
lint-changed: lint-gofmt lint-naming lint-internal lint-package-imports lint-js-toolchain-pins lint-shellcheck lint-repo-audit
	$(call run_quiet_lint,set -e; scripts/ops/gitleaks-scan.sh changed; scripts/gate/goimports-check.sh changed; export GOLANGCI_LINT_CACHE="$(GOLANGCI_LINT_CACHE)"; export GOCACHE="$(LINT_GOCACHE)" GOFLAGS="$(LINT_GOFLAGS)"; scripts/gate/golangci-lint-scoped.sh changed "$(WORKSPACE_LINT_PATTERNS)" "$(APPWIRE_LINT_PATTERNS)",preserve-gitleaks-warning)
