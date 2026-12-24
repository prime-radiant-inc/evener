.PHONY: test-web test-web-browser test-hub-integration test-native test-native-checks test-native-unit test-native-bundle native-preflight api-package-preflight test-api-package test test-race check-mermaid-freshness merge-approval-gate vet test-timing-budget test-rebaseline

# test-web is the frontend's single gate entry point: typecheck, unit tests,
# then lint. The three checks are independent readers of the same sources, so
# the gate (`evener-dev dev web-checks`, run from the prebuilt evener-dev binary so
# an interrupt reaches it) runs them concurrently with per-check private
# HOME/TMPDIR/XDG roots; wall time is the slowest one (vitest) instead of the
# sum. A failure replays exactly the failing check's log.
## The frontend's single gate entry point: typecheck, unit tests, then lint,
## run concurrently.
## proves: jsdom/unit-level frontend behavior, type safety, and source lint.
## trigger: Local pre-merge; required CI web job.
## requires: The Go toolchain (the gate is the prebuilt evener-dev) and the
##   installed Node dependencies; deterministic after those. Each check owns a
##   private process home plus temporary/XDG roots and disables Node's compile
##   cache; no real browser, provider, or network service.
##   WEB_PART splits the gate across CI's runners: k/n runs the k-th of n
##   vitest shards, and checks runs everything else.
## fails-when: Any of the three streams is nonzero; a missing or unhealthy
##   frontend install fails preflight.
test-web: web-preflight build-dev-gate
	@scripts/web/test-web.sh $(WEB_PART)

# test-web-browser runs the Playwright E2E smoke suite against a real built
# `evener hub` (serving embedded frontend/dist) and a scripted fakellm provider
# started by `evener-dev dev web-e2e-server`.
## The Playwright E2E smoke suite against a real built `evener hub` and
## scripted `fakellm` provider.
## proves: The built frontend, AppWire WebSocket protocol, real Chromium
##   rendering, and `evener` daemon runtime integrate cleanly across core user
##   journeys (session lifecycle, reload persistence, navigation, attachments,
##   and desktop/mobile responsive layouts).
## trigger: Required CI web job; local pre-merge on a Chromium-capable host.
## requires: Go, Node 22+, frontend dependencies, and Playwright Chromium
##   (`make web-preflight` then
##   `(cd cmd/evener-hub/frontend && ./node_modules/.bin/playwright install chromium)`).
## fails-when: Any Playwright journey fails, reports runtime console/page
##   errors, or cannot launch Chromium or the local hub server.
test-web-browser: build-runtime
	@scripts/web/test-web-browser.sh

# The hub's runner-bound integration tests, outside the timing ratchet. The
# default gate and the timing ratchet skip this exact set; the target runs it
# with the gate-surface list so the two cannot drift.
## The hub's runner-bound integration tests, outside the timing ratchet.
## proves: The hub's daemon-retirement, host-deploy, live-stack E2E, and
##   remote-hub source-budget tests pass with the full stack.
## trigger: Required CI hub-integration job; local `make merge-approval-gate`.
## requires: Go and the live-stack binaries built by TestMain; an enforcing
##   bwrap sandbox on CI. The default gate skips this exact set.
## fails-when: Any selected test fails, or the pattern matches no test.
test-hub-integration:
	@. scripts/lib/gate-surface-lib.sh; \
	if ! list=$$(EVENER_HUB_LIVE_STACK_WARM=1 go test ./cmd/evener-hub -list "$$GATE_HUB_INTEGRATION_RUN" 2>&1); then \
		printf '%s\n' "$$list" >&2; exit 1; \
	fi; \
	if ! printf '%s\n' "$$list" | grep -q '^Test'; then \
		echo "test-hub-integration: GATE_HUB_INTEGRATION_RUN matched no tests" >&2; exit 1; \
	fi; \
	go test ./cmd/evener-hub -run "$$GATE_HUB_INTEGRATION_RUN" -count=1 -timeout 30m

# check:scripts is separate from check because they answer different questions
# with different resolvers. `tsc --noEmit` reads tsconfig.check.json and proves
# the types line up; check:scripts asks Node's own resolver, through tsx, the
# only thing that reads tsconfig.json, whether the hand-run scripts/*.mts tools
# can still load their module graph. The scripts run under no gate, so nothing
# noticed when they stopped resolving.
## Fail if the committed mermaid bundle is stale (matches no rebuild).
## proves: src/generated/mermaidPage.ts equals `npx tsx
##   scripts/build-mermaid-page.mts`, so the offline WebView page matches the
##   generator and the shared sanitize constants it substitutes.
## trigger: Local pre-merge when the generator, mermaid, DOMPurify, or the
##   shared sanitize constants change; merge-approval-gate.
## requires: mobile-native's real node_modules install (esbuild, tsx).
## fails-when: The committed module differs from a rebuild; the message names
##   the regeneration command.
check-mermaid-freshness: native-preflight
	@cd mobile-native && npx tsx scripts/check-mermaid-freshness.mts

## The Expo Android app gate.
## proves: Metro bundles the real Android entry point, the native
##   Vitest suites plus strict native TypeScript compilation
##   pass against the checked-in Expo/React Native sources, the
##   `mobile-native/src` sources match the native Biome
##   formatter config (`mobile-native/biome.jsonc`, the `npm run lint` step),
##   and the hand-run scripts/*.mts tools still resolve their module graph
##   under tsx.
## trigger: Native CI; local pre-merge when native sources change.
## requires: Node 22.13+ and an already-installed mobile-native dependency tree;
##   does not contact a hub or provider - script resolution is checked without
##   loading anything, since every one of those scripts opens a socket the
##   moment its body runs.
## fails-when: Bundling, native tests, native
##   typechecking, formatting, or script module resolution fail.
test-native: test-native-checks test-native-unit

## The native gate without its Vitest suites; CI runs it on its own runner.
## proves: Metro bundles the real Android entry point, the strict native
##   TypeScript compilation passes, the sources match the native Biome config,
##   and the hand-run scripts/*.mts tools resolve their module graph under tsx.
## trigger: Native CI; make test-native.
## requires: The same installed dependency tree as test-native.
## fails-when: Bundling, typechecking, formatting, or script module resolution
##   fails.
test-native-checks: test-native-bundle
	@cd mobile-native && NODE_DISABLE_COMPILE_CACHE=1 npm run check && NODE_DISABLE_COMPILE_CACHE=1 npm run lint && NODE_DISABLE_COMPILE_CACHE=1 npm run check:scripts

## The native Vitest suites.
## proves: The native Vitest suites pass against the checked-in Expo/React
##   Native sources. NATIVE_SHARD=k/n runs the k-th of Vitest's n shards of
##   them, which is how CI splits the suites across runners.
## trigger: Native CI; make test-native.
## requires: The same installed dependency tree as test-native.
## fails-when: Any suite of the shard fails.
test-native-unit: native-preflight
	@cd mobile-native && NODE_DISABLE_COMPILE_CACHE=1 npm test $(if $(NATIVE_SHARD),-- --shard=$(NATIVE_SHARD))

# native-preflight turns the misleading Metro failure a fresh worktree gets into
# a message naming the missing install and the command to run. A symlinked
# install is refused outright: the bundler resolves no module through one, so
# nothing else about it can make the native targets ready. The check and the
# cases it settles live in the script.
## Ensure the mobile-native dependency install is present, real, and
## lockfile-compatible before any native target runs.
## proves: mobile-native/node_modules exists as a real directory, matches
##   package-lock.json, and holds an executable .bin/expo, so Metro bundles
##   with the pinned Expo instead of whatever `npx` finds on PATH.
## trigger: Setup prerequisite for the native gates.
## requires: Node 22.13+; never installs, refusing instead with the command to
##   run.
## fails-when: node_modules is missing, is a symlink (the bundler resolves no
##   module through one, whatever the lockfiles say), is older than
##   package-lock.json, or has no executable .bin/expo; the message names
##   `cd mobile-native && npm ci`.
native-preflight:
	@scripts/native/native-preflight.sh

# The only gate that runs Metro. Vitest resolves through Vite and `tsc` through
# TypeScript's own resolver; neither reads metro.config.js, so a resolver
# regression there passes every other native check and fails first on a device.
# It runs ahead of the suites because a bundle that does not build is the
# cheaper failure to read.
## The Android app's Metro bundling gate.
## proves: Metro resolves every specifier the real Android entry point reaches —
##   the app's own sources, the frontend sources its
##   resolveRequest redirects, and the AppWire client wherever that package
##   lives — and the export writes an Android bundle.
## trigger: Native CI (via make test-native); local pre-merge when native
##   sources or metro.config.js change.
## requires: Node 22.13+ and an already-installed mobile-native dependency
##   tree; no device, simulator, packager, hub, or provider. Runs with a
##   private process home plus temporary and XDG roots and passes --clear, so
##   the verdict never comes from a warm Metro cache. ~10s on a developer Mac,
##   bounded by `timeout 900` where coreutils provides it (the ubuntu runner,
##   or a Mac with gtimeout); without it the run is unbounded and the CI
##   step's timeout-minutes is the backstop.
## fails-when: Metro cannot resolve a module, the export fails, or the export
##   writes no Android bundle.
test-native-bundle: native-preflight
	@scripts/native/test-native-bundle.sh


# api-package-preflight turns the misleading failure a fresh checkout gets into
# a message naming the missing install and the command to run (or repairs a
# real, non-symlinked install), the way web-preflight does for the frontend. A
# symlinked shared install whose lockfile differs is refused rather than deleted.
## Ensure the appwire-client/typescript dependency install is present and
## healthy before the qualification runner starts.
## proves: node_modules carries every dependency package-lock.json declares
##   (optional entries aside), including the pinned tsc and the ws the
##   qualification runner imports, or is repaired with npm ci.
## trigger: Setup prerequisite for test-api-package.
## requires: Node 22+; never runs npm ci through a symlinked node_modules.
## fails-when: node_modules is missing and npm ci fails, is a mismatched
##   symlink, or is newer than the lockfile yet incomplete — lacking a working
##   tsc, the ws, or any other declared dependency; on a real install the
##   message names `cd appwire-client/typescript && npm ci`, and on a
##   symlinked one it names the shared install instead.
api-package-preflight:
	@scripts/sdk/api-package-preflight.sh

## The independently consumable AppWire package qualification gate.
## proves: A packed package installs outside the checkout, exposes ESM and
##   CommonJS runtime/type entry points, and executes its shipped read-only
##   example against a scripted local WebSocket server.
## trigger: Package CI; local pre-merge when protocol sources change.
## requires: Node 22+ and the protocol package's installed development
##   dependencies (installed by api-package-preflight); qualification makes no
##   external network requests.
## fails-when: Build, pack, outside-checkout install, runtime import/require,
##   declaration checking, example protocol exchange or output validation fails.
test-api-package: api-package-preflight
	@cd appwire-client/typescript && NODE_DISABLE_COMPILE_CACHE=1 npm run qualification

# The module sets a scope selects, shared by `make test` (TEST_SCOPE) and
# `make test-race` (RACE_SCOPE). Every set derives from GO_MODULES, so a new
# module joins each scope it belongs to without an edit here.
SCOPE_MODULES_all := $(GO_MODULES)
SCOPE_MODULES_root := .
SCOPE_MODULES_nonroot := $(filter-out .,$(GO_MODULES))
SCOPE_MODULES_agent := $(filter agent,$(GO_MODULES))
SCOPE_MODULES_nonagent := $(filter-out . agent,$(GO_MODULES))
TEST_SCOPE ?= all
TEST_ROOT_PART ?= all
TEST_AGENT_PART ?= all

# $(call root_part_toggles,SCOPE,PART) is the shell that exports the toggles
# running one part of the root module (scripts/lib/gate-root-shards.sh). CI
# gives each part its own runner: hub-k/m is part k of m of cmd/evener-hub's
# shards, cli is cmd/evener's shards, repo the repository's own test package,
# index internal/transcriptindex, internal the other packages under internal/,
# and rest every other package. all leaves the caller's toggles alone.
define root_part_toggles
case "$(2)" in \
		all) ;; \
		hub-*/*) export CLI_SHARDS=elsewhere ROOT_REST=0 HUB_SHARD_NO_SURVEY=1 HUB_SHARD_PART="$(patsubst hub-%,%,$(2))";; \
		cli) export HUB_SHARDS=elsewhere ROOT_REST=0 CLI_SHARD_NO_SURVEY=1;; \
		repo) export HUB_SHARDS=elsewhere CLI_SHARDS=elsewhere ROOT_REST=repo;; \
		index|internal) export HUB_SHARDS=elsewhere CLI_SHARDS=elsewhere ROOT_REST=$(2);; \
		rest) export HUB_SHARDS=elsewhere CLI_SHARDS=elsewhere ROOT_REST=others;; \
		*) echo "make $@: the root module's part must be all, hub-k/m, cli, repo, index, internal, or rest (got $(2))" >&2; exit 2;; esac; \
		test "$(2)" = all || test "$(1)" = root || { echo "make $@: a root module part ($(2)) needs the root scope (got $(1))" >&2; exit 2; }
endef

# $(call agent_part_toggles,SCOPE,PART) is the shell that exports the toggles
# running one part of the agent module: k/m is part k of m of the agent
# package's shards, which only the agent scope runs alone, and subpackages the
# module's other packages beside whatever else the scope holds: after the other
# modules, not among them, or their compiles stretch these packages' wall times
# past the timing budget. all leaves the caller's toggles alone.
define agent_part_toggles
case "$(1)/$(2)" in \
		*/all) ;; \
		agent/*/*) export AGENT_SHARDS=1 AGENT_REST=0 AGENT_SHARD_NO_SURVEY=1 AGENT_SHARD_PART="$(2)";; \
		agent/subpackages) export AGENT_SHARDS=elsewhere AGENT_REST=1;; \
		nonroot/subpackages) export AGENT_SHARDS=elsewhere AGENT_REST=1 WAVE1="$(filter-out agent,$(SCOPE_MODULES_nonroot))" WAVE2=agent;; \
		*) echo "make $@: the agent module's part must be all, k/m in the agent scope, or subpackages in the agent or nonroot scope (got $(2) in $(1))" >&2; exit 2;; esac
endef

# test covers the Go modules AND the frontend. The frontend gate runs as a third
# concurrent stream inside run-module-tests.sh (MAKE is passed through so it can
# re-enter this Makefile's test-web target); it is node work, so it overlaps the
# Go waves instead of adding its runtime on the end. WEB=0 skips it.
# run-module-tests.sh's own contract — module selection, the explicit
# WAVE1/WAVE2 overrides, the private per-stream HOME and TMPDIR, caller flags
# reaching `go test`, failure propagation, cleanup, and the zero-test refusal —
# is pinned by gatemodulerunner_test.go, which drives the real script against
# tiny local modules with the installed toolchain. An earlier shell suite that
# faked `go` and `mktemp` on PATH was deleted, because
# docs/developing-evener/testing.md bans faking the toolchain in a test.
## The default local test gate: Go modules (short mode) plus the frontend,
## run concurrently.
## proves: Root short-mode tests, other module tests, and frontend
##   typecheck/Vitest/Biome all pass.
## trigger: Local quick check; included by the merge gate.
## requires: Scripted/fake external boundaries for default tests; runs ZERO
##   fuzz-family tests, even at reduced depth. WEB=0 skips the frontend
##   stream.
##   TEST_SCOPE picks the Go modules: all (default), root (the root module
##   alone), agent (the agent module alone) or nonroot (every module but the
##   root one). TEST_ROOT_PART (root scope only)
##   splits the root module: all (default), hub-k/m (part k of m of
##   cmd/evener-hub's shards), cli (cmd/evener), repo (the repository's own
##   test package), index (internal/transcriptindex), internal (the other
##   packages under internal/), or rest (every other root package).
##   TEST_AGENT_PART splits the agent module: all (default), k/m (part k of m
##   of the agent package's equally weighted shards; agent scope), or
##   subpackages (its other packages; agent or nonroot scope). CI runs each
##   part on its own runner.
## fails-when: Any module, frontend stream, or setup failure is nonzero.
test:
	@case "$(TEST_SCOPE)" in all|root|agent|nonroot) ;; *) echo "make test: TEST_SCOPE must be all, root, agent, or nonroot (got $(TEST_SCOPE))" >&2; exit 2;; esac; \
		$(call root_part_toggles,$(TEST_SCOPE),$(TEST_ROOT_PART)); \
		$(call agent_part_toggles,$(TEST_SCOPE),$(TEST_AGENT_PART)); \
		MODULES="$(strip $(SCOPE_MODULES_$(TEST_SCOPE)))" MAKE="$(MAKE)" scripts/gate/run-module-tests.sh -short -count=1

# merge-approval-gate is the canonical serial post-merge gate. Keep the
# explicit expansion in docs/developing-evener/testing.md for diagnosis and evidence. Sandboxed
# hosts are handled inside the tests themselves: the live/e2e families probe
# their own capabilities and t.Skip (internal/e2ecap).
## The canonical serial post-merge gate: lint, build, full tests, and native/package qualification.
## proves: make lint, make build, ROOT_FULL=1 make test, the timing budget
##   checked against the rows that same test run produced, make
##   test-hub-integration, make test-native and make test-api-package all pass,
##   in that order.
## trigger: Local pre-merge/post-merge; CI keeps equivalent checks in
##   separate named jobs.
## requires: Does not run fuzz search, race testing, provider calls, or
##   browser E2E smoke tests; those have separate owners. The timing check reads
##   the gate's own run (EVENER_GATE_TIMING_TSV), so no test executes twice; it is
##   strict where the ratchet's own policy is (CI) and warn-only on a local run;
##   a named per-test ceiling breach is nonzero there, while an
##   unnamed test over the flat ceiling only warns (#4601).
## fails-when: The first failing phase stops the gate and returns nonzero;
##   do not infer a verdict from partial logs.
merge-approval-gate:
	@tsv="$$(mktemp "$${TMPDIR:-/tmp}/evener-gate-timing.XXXXXX")"; trap 'rm -f "$$tsv"' EXIT INT TERM; \
		$(MAKE) lint && \
		$(MAKE) build && \
		$(MAKE) docs-check && \
		ROOT_FULL=1 EVENER_GATE_TIMING_TSV="$$tsv" $(MAKE) test && \
		scripts/gate/test-timing-budget.sh --check --measured "$$tsv" && \
		$(MAKE) test-hub-integration && \
		$(MAKE) test-native check-mermaid-freshness test-api-package

# The permanent -race gate (CI), across every non-fuzz module. AGENT_PARALLEL=6
# keeps the agent wave at the runner's measured cap: under -race (~10x slower),
# host-wide parallelism causes fork and scheduler contention that can starve real
# per-test work past the package timeout. WEB=0: -race is a Go-toolchain gate,
# and the frontend suite is unaffected by it, so `make test` owns the web stream
# instead of paying it twice.
RACE_SCOPE ?= all
RACE_ROOT_PART ?= all
RACE_AGENT_PART ?= all
## The permanent -race gate across every non-fuzz module.
## proves: Data races in the non-fuzz modules surface; frontend is
##   intentionally not duplicated.
## trigger: Required CI; local diagnostic.
## requires: A race-capable Go toolchain and more CPU/memory; WEB=0,
##   AGENT_SHARDS=0 (unless RACE_AGENT_PART splits it) and AGENT_PARALLEL=6 to
##   cap test concurrency under -race's ~10x slowdown, while cmd/evener-hub and cmd/evener stay sharded (12 hub
##   shards, no cost survey: under -race the survey costs as much as the run).
##   RACE_SCOPE defaults to all; CI uses the
##   root, agent and nonagent scopes, the first two in parts, each on its own
##   runner. The agent and nonagent scopes derive from GO_MODULES; nonroot
##   remains the local aggregate. RACE_ROOT_PART (root scope only) splits the
##   root module as make test's TEST_ROOT_PART does, and RACE_AGENT_PART the
##   agent module as TEST_AGENT_PART does, except that all (the default) runs
##   it as one unsharded go test.
## fails-when: Any race report, test failure, or setup failure is nonzero.
test-race:
	@case "$(RACE_SCOPE)" in all|root|nonroot|agent|nonagent) ;; *) echo "make test-race: RACE_SCOPE must be all, root, nonroot, agent, or nonagent (got $(RACE_SCOPE))" >&2; exit 2;; esac; \
		$(call root_part_toggles,$(RACE_SCOPE),$(RACE_ROOT_PART)); \
		export AGENT_SHARDS=0 AGENT_REST=1 AGENT_SHARD_PART=; \
		$(call agent_part_toggles,$(RACE_SCOPE),$(RACE_AGENT_PART)); \
		modules="$(strip $(SCOPE_MODULES_$(RACE_SCOPE)))"; \
		test -n "$$modules" || { echo "make test-race: RACE_SCOPE=$(RACE_SCOPE) selects no modules from GO_MODULES" >&2; exit 2; }; \
		MODULES="$$modules" WEB=0 AGENT_PARALLEL=6 AGENT_SHARD_NO_SURVEY=1 \
		EVENER_GATE_KEEP_HUB_INTEGRATION=1 \
		HUB_SHARD_COUNT=$${HUB_SHARD_COUNT:-12} HUB_SHARD_NO_SURVEY=1 CLI_SHARD_NO_SURVEY=1 \
		scripts/gate/run-module-tests.sh -race -short -count=1

## go vet across every non-fuzz workspace module.
## proves: go vet diagnostics for every module, independent of the tagged
##   lint floors.
## trigger: Required CI; local diagnostic.
## requires: Deterministic Go analysis; no provider calls.
## fails-when: Any module's vet failure is nonzero.
vet:
	@go vet $(WORKSPACE_TEST_PATTERNS)

# test-timing-budget ratchets per-package test CPU time against
# testing-budget.json (kata b6rv): fail at 1.5x the budget, warn at 1.1x, a
# wall-time backstop at 2.5x, plus
# a per-test ceiling (#4601), so an unexamined timing
# regression cannot silently erode the wins
# docs/superpowers/specs/2026-08-01-test-gate-runtime-design.md recorded. CHECK=1
# enforces the ratios (strict in CI, warn-only on a local run); a test named in
# the map is enforced against its ceiling, while a test named nowhere keeps the
# flat perTestCeilingSeconds and stays warn-only in every mode. Bare
# invocation measures by running the suite itself. Companion to coverage-floor.
## Ratchet per-package test CPU time, with a wall-time backstop, against testing-budget.json.
## proves: A timing regression does not silently erode the suite's runtime
##   wins — fail at 1.5x the checked-in CPU budget, warn at 1.1x, fail at
##   2.5x the wall budget (a package slowed by waiting), plus a per-test
##   ceiling: a test named in the map is compared strictly against
##   its ceiling (a breach is nonzero under CHECK=1 in
##   a CI-shaped environment), while a test named nowhere keeps the flat
##   perTestCeilingSeconds and is warn-only in every mode, CHECK=1 included, so
##   the unnamed backlog cannot red the gate (#4601). The checked-in
##   budget carries the package-cpu-seconds metric marker, so per-package ratios
##   are enforced; the frontend "web" row, which has no CPU measurement, keeps
##   1.5x/1.1x of its wall budget. A budget file without the marker downgrades
##   every ratio failure to a warning.
## trigger: Local/on-demand. merge-approval-gate runs the check through
##   --measured over the rows its own ROOT_FULL=1 make test run captured, so
##   enforcing the budget no longer needs a second full test run (issue #144);
##   invoked bare it still measures by running the suite itself. CHECK=1
##   enforces the ratios; bare invocation only measures and prints them, except
##   for a broken measurement, which is nonzero either way.
## requires: Deterministic; no provider calls. Reuses gate-surface-lib.sh, so
##   it measures the same surface ROOT_FULL=1 make test proves.
## fails-when: A broken measurement — go list or go test exiting nonzero, a
##   go list package with no terminal event in the stream, or a Go package that
##   ran tests with no CPU row — is nonzero in every
##   mode, and --bless refuses it. A narrowed bless refreshes the packages it
##   measured and preserves the rest of the file instead of deleting entries it
##   did not measure; a full rebaseline also drops entries go list no longer
##   reports. Under CHECK=1 in a CI-shaped environment a Go package over 1.5x
##   its CPU budget or 2.5x its wall budget is nonzero once the budget file
##   carries the CPU metric marker; while the marker is absent those ratios
##   warn, the "web" row among them. A named per-test ceiling breach is nonzero
##   under CHECK=1; a test named nowhere that is over the flat ceiling is
##   reported but nonzero in no mode. A missing budget file, or one whose
##   packages and wallPackages maps are both empty, always exits zero; a
##   malformed budget file (a top-level value that is not an object, invalid
##   JSON, a packages or wallPackages value that is present but not an object, a
##   package budget value that is not a finite number, a perTestCeilingSeconds
##   that is present but not a finite number, a perTestCeiling that is present
##   but not an object, or a per-test ceiling that is not a finite,
##   float-convertible number including an integer too large to convert) is a
##   broken config and is nonzero in every mode, naming the file and the entry
##   (#4609, #4614, #4618, #4622, #4629).
test-timing-budget:
	@scripts/gate/test-timing-budget.sh $(if $(CHECK),--check) $(TIMING_ARGS)

# test-rebaseline resets testing-budget.json to what a clean-host run just
# measured (kata b6rv). Run it deliberately, on an otherwise idle box, and
# review the diff in the same commit as whatever change earned it — this is
# NOT part of any gate, and nothing here should run it to invent a baseline;
# see docs/developing-evener/testing.md.
## Reset testing-budget.json to what a clean-host run just measured. Run
## deliberately, on an otherwise idle box, and review the diff in the same
## commit as whatever change earned it — never to invent a baseline. Not
## part of any gate.
test-rebaseline:
	@scripts/gate/test-timing-budget.sh --bless $(TIMING_ARGS)
