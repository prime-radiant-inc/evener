.PHONY: test-fuzz  fuzz fuzz-seeds fuzz-nightly fuzz-triage fuzz-continuous fuzz-drive fuzz-bisect fuzz-oracle-audit fuzz-mutation-score fuzz-ledger fuzz-gap-check fuzz-registry-check fuzz-goldens crash-sim-build crash-sim-plans crash-sim-guards crash-sim

# Fuzz replay is a deterministic evidence gate: never inherit a developer's
# persisted Go configuration or GOFLAGS, and always use this checkout's workspace.
override FUZZ_GOWORK := $(abspath $(CURDIR)/go.work)

# test-fuzz runs the seqfuzz/schemafuzz stateful rapid.Check family (delegate,
# watch, lifecycle, tool-args schema, jobstore, context
# compaction x2, appserver router, appserver multi-session) at FULL depth:
# EVENER_FUZZ_TESTS=1 opts each t.Skip()-gated test back in, and the absence of
# -short lets rapid.Check run its full default check count instead of the
# reduced one it uses under -short. These tests never run inside `make test`
# (Jesse ruling: no fuzz-family test, including smoke iterations, belongs in
# the default suite). This is distinct from `make fuzz`, which replays native
# FuzzXxx corpora and this SAME rapid family against a fixed coverage seed
# bank (scripts/fuzz/run-fuzz.sh) for deterministic CI coverage, not a search.
## Run the seqfuzz/schemafuzz stateful rapid.Check family at full depth:
## delegate, watch, lifecycle, tool-args schema,
## jobstore, two context-compaction surfaces, appserver router, appserver
## multi-session. See "The seqfuzz/schemafuzz Family Lives Only in make
## test-fuzz" in docs/developing-evener/fuzzing.md.
## proves: Each surface's rapid state machine runs its full default check
##   count (no -short reduction), catching sequence bugs the focused unit
##   suites cannot.
## trigger: Local pre-merge/post-merge for these surfaces; not run in CI's
##   default make test job. EVENER_FUZZ_TESTS=1 opts each test back in from
##   its default t.Skip.
## requires: No network, no provider calls; fully offline (deny exec env,
##   fake clock, scripted adapters).
## fails-when: Any surface's oracle/invariant failure or panic is nonzero.
test-fuzz:
	@cd agent && EVENER_FUZZ_TESTS=1 go test . ./internal/contextmgr ./internal/jobstore -run 'SeqFuzz|ToolArgsSchemaFuzz' -count=1 -v
	@EVENER_FUZZ_TESTS=1 go test ./internal/appserver -run 'SeqFuzz' -count=1 -v

# FUZZ_PART splits `make fuzz` between CI's runners: agent is the agent module's
# share, others every other module's, and all, the default, the whole gate.
FUZZ_PART ?= all
FUZZ_MODULES_all := $(FUZZ_GO_MODULES)
FUZZ_MODULES_agent := $(filter agent,$(FUZZ_GO_MODULES))
FUZZ_MODULES_others := $(filter-out agent,$(FUZZ_GO_MODULES))

# FUZZ_SEED_REPLAY replays every module's COMMITTED seed corpus (and saved
# crashers) under the evenerfuzz tag. `go test -run '^Fuzz'` with no `-fuzz` does
# not search, so this is deterministic. `make fuzz` runs it as one of its steps;
# fuzz-seeds is the same work on its own.
FUZZ_SEED_REPLAY = for m in $(FUZZ_MODULES_$(FUZZ_PART)); do (GOENV=off GOFLAGS= GOWORK="$(FUZZ_GOWORK)" sh -c "cd $$m && go test -run '^Fuzz' -tags evenerfuzz -count=1 ./...") || exit 1; done

# fuzz-seeds is the RUNTIME half of the tagged-source gate whose compile half is
# `make lint-evenerfuzz`. It stays out of `make test` on measured cost: 144s
# across the workspace (the root module ~39s and agent ~65s of that) against a
# ~70s `make test`, for a class `make fuzz` and CI already replay. lint-evenerfuzz
# catches a tagged call site stranded by a signature change in ~4s; this catches
# the rest — a tagged seed that still compiles but no longer passes.
## Replay every module's committed seed corpus (and saved crashers) under
## the evenerfuzz tag — the runtime half of the tagged-source gate whose
## compile half is make lint-evenerfuzz.
## proves: Every committed evenerfuzz-tagged seed still passes, not merely
##   still compiles.
## trigger: Absorbed as a step of make fuzz; stands alone for fast
##   iteration. Stays out of make test: 144s across the workspace against
##   make test's ~70s.
## requires: go test -run '^Fuzz' with no -fuzz, so deterministic, no
##   search.
## fails-when: Any tagged seed no longer passes.
fuzz-seeds:
	@$(FUZZ_SEED_REPLAY)

# fuzz runs every native FuzzXxx target's seed corpus plus saved crashers as
# ordinary deterministic tests — `go test -run '^Fuzz'` with no `-fuzz` does not
# random-search. It also replays every registered Rapid property surface with
# the fixed coverage seed bank. It is still fuzz coverage, so it stays out of
# the regular test gate and runs through this explicit entry point.
#
# Everything here builds with -tags evenerfuzz so the internal/invariant assertions
# (primeradiant.com/evener/invariant) are live: a tripped invariant panics and the
# never-panic oracle catches it. The first step verifies the mechanism itself
# fires under the tag; production builds and `make test` stay tag-free.
# Step 1 builds the agent module with -run '^$' — compile-only, deliberately.
# The agent module's non-Fuzz suite is ~14k tests and measured well past the
# whole `make test` budget under the tag, so the gate does not run it tagged.
# That is safe rather than a gap: every agent-side invariant.Hold site is
# reached under the tag by a registered fuzz or rapid target this same gate
# replays — jobstore's fold/notify monotonicity by TestJobstoreSeqFuzz
# (rapid-replay.sh) and history_repair.go's post-repair rescan by
# FuzzFc1RepairOrphanedToolResults (FUZZ_SEED_REPLAY). A new agent invariant
# must clear the same bar: prove a registered tagged target reaches it (add a
# seed or target if not), per "Internal invariants under evenerfuzz" in
# docs/developing-evener/fuzzing.md.
# Steps 2-5 run every NON-Fuzz test, skipping the FuzzXxx corpus: the
# FUZZ_SEED_REPLAY step below replays exactly that set (proven by
# `go test -tags evenerfuzz --list '^Fuzz'` per module — the replay list is
# identical to the skipped set), so running it twice would double the ~144s
# native replay at no added coverage. The skip keeps each survivor:
# invariant's TestFuzzBuildEnforces, the fuzz toolkit's 55 TestXxx, appwire's
# TestXxx under the tag (its decoders carry invariant.Hold assertions that
# the plain-build `make test` never fires, ~1.5s), and the fuzzcov/harvest
# CLIs' 40 TestXxx.
## Replay every native FuzzXxx target's seed corpus plus saved crashers, and
## every registered Rapid property surface, as ordinary deterministic tests
## — the CI fuzz gate.
## proves: Fuzz invariants compile and execute, committed fuzz inputs remain
##   safe, Rapid properties replay under a fixed coverage seed bank, and
##   decode goldens remain stable.
## trigger: Required CI deterministic corpus gate; local pre-merge when
##   warranted.
## requires: Builds with -tags evenerfuzz so internal/invariant assertions
##   are live; no fuzz search or provider calls; sets EVENER_FUZZ_TESTS=1 so
##   the seqfuzz/schemafuzz family's default skip does not swallow the
##   replay. FUZZ_PART=agent runs the agent module's share and
##   FUZZ_PART=others everything else; CI gives each its own runner.
## fails-when: Any compile, replay, invariant, Rapid, or golden failure is
##   nonzero.
fuzz:
	$(if $(FUZZ_MODULES_$(FUZZ_PART)),,$(error FUZZ_PART must be all, agent, or others (got $(FUZZ_PART))))
	$(if $(filter all agent,$(FUZZ_PART)),$(FUZZ_AGENT_COMPILE))
	$(if $(filter all others,$(FUZZ_PART)),$(FUZZ_TAGGED_TESTS))
	@$(FUZZ_SEED_REPLAY)
	@scripts/fuzz/rapid-replay.sh $(FUZZ_MODULES_$(FUZZ_PART))
	$(if $(filter all others,$(FUZZ_PART)),$(FUZZ_GOLDENS))

define FUZZ_AGENT_COMPILE
@GOENV=off GOFLAGS= GOWORK="$(FUZZ_GOWORK)" sh -c 'cd agent && go test -run "^$$" -tags evenerfuzz -count=1 ./...'
endef

define FUZZ_TAGGED_TESTS
@GOENV=off GOFLAGS= GOWORK="$(FUZZ_GOWORK)" sh -c 'cd invariant && go test -skip "^Fuzz" -tags evenerfuzz -count=1 ./...'
@GOENV=off GOFLAGS= GOWORK="$(FUZZ_GOWORK)" sh -c 'cd fuzz && go test -skip "^Fuzz" -tags evenerfuzz -count=1 ./...'
@GOENV=off GOFLAGS= GOWORK="$(FUZZ_GOWORK)" sh -c 'go test -skip "^Fuzz" -tags evenerfuzz -count=1 ./appwire/...'
@GOENV=off GOFLAGS= GOWORK="$(FUZZ_GOWORK)" sh -c 'go test -skip "^Fuzz" ./cmd/evener-fuzzcov ./cmd/evener-fuzz-harvest'
endef

define FUZZ_GOLDENS
@GOENV=off GOFLAGS= GOWORK="$(FUZZ_GOWORK)" sh -c "go test -run '^Test.*Golden\$$' ./appwire"
endef

# fuzz-goldens regenerates the decode SNAPSHOT goldens — evener's differential
# oracle. Each decode target's committed seed corpus is replayed and its decoded
# output canonically re-encoded into appwire/testdata/golden/. A code change that
# silently alters a decoder's output (no panic, round-trip still holds) fails the
# `make fuzz` golden check; run this ONLY after an INTENDED decoder change, then
# commit the diff. See docs/developing-evener/fuzzing.md ("Choosing an oracle").
# The third line is the same idea one layer up: the hub's recorded credential-
# wire answers, which the React pane decodes instead of hand-building
# InstanceEntry/AuthStatusResponse values of their own. The fourth records the
# daemon's delegate and job notification frames as steering items, which the
# AppWire package and the phone parse instead of hand-building frames; the
# fifth records a coordinator's delegate and other tool calls as history
# carries them, which the phone's subagent rows read.
## Regenerate the decode SNAPSHOT goldens from the current decoders, the
## hub credential-wire, notification-frame and tool-call fixtures its clients
## decode. Run ONLY after an intended change, then commit the diff.
fuzz-goldens:
	@sh -c "go test -run '^Test.*Golden\$$' ./appwire -update-goldens"
	@sh -c "cd llm && go test -run '^Test.*Golden\$$' ./providers/difftest -update-goldens"
	@sh -c "go test -run '^TestAuthWireFixtures' ./cmd/evener-hub -update-authwire"
	@sh -c "cd agent && go test -run 'WireFixtures\$$' . -update-wire"

# fuzz-nightly runs the unbounded coverage-guided search per target, bounded by a
# per-target time budget. Manual / nightly only — never in the gate.
## Run the unbounded coverage-guided search per target, bounded by a
## per-target time budget. Manual/nightly only — never in the gate.
fuzz-nightly:
	@scripts/fuzz/run-fuzz.sh $(FUZZ_ARGS)

# fuzz-triage is the local, on-demand campaign + auto-triage tool (8.7): it
# searches each surface, flake-guards and dedups any crasher, and opens ONE
# reviewable PR per distinct deterministic bug via the developer's local `gh`.
# Pass flags through FUZZ_ARGS, e.g. `make fuzz-triage FUZZ_ARGS="--time 5m"`,
# `make fuzz-triage FUZZ_ARGS=--no-pr`, or `make fuzz-triage FUZZ_ARGS=--dry-run`.
## The local, on-demand campaign + auto-triage tool: search each surface,
## flake-guard and dedup any crasher, and open one reviewable PR per
## distinct deterministic bug via the developer's local gh.
fuzz-triage:
	@scripts/fuzz/fuzz-triage.sh $(FUZZ_ARGS)

# fuzz-continuous is the LOCAL, on-demand continuous loop: it rotates over every
# native target, giving each a bounded search turn round after round (the corpus
# deepens across turns via $GOCACHE/fuzz), and routes any new crasher through
# fuzz-triage's flake-guard / dedup / PR pipeline. Runs until Ctrl-C or --total.
# Pass flags through FUZZ_ARGS, e.g. `make fuzz-continuous FUZZ_ARGS="--total 2h"`.
## The local, on-demand continuous loop: rotate over every native target
## with a bounded search turn per round, routing any new crasher through
## fuzz-triage. Runs until Ctrl-C or --total.
fuzz-continuous:
	@scripts/fuzz/fuzz-continuous.sh $(FUZZ_ARGS)

# fuzz-drive generates REAL provider traffic (varied coding tasks through the
# evener one-shot CLI, recorders on) and harvests it into the seed corpus. Makes
# live, paid provider calls — run on demand, not in CI. Flags via FUZZ_ARGS, e.g.
# `make fuzz-drive FUZZ_ARGS="--providers openai/gpt-5.4-mini --runs 5"`.
## Generate real provider traffic (varied coding tasks through the evener
## one-shot CLI, recorders on) and harvest it into the seed corpus. Makes
## live, paid provider calls — run on demand, not in CI.
fuzz-drive:
	@scripts/fuzz/fuzz-drive.sh $(FUZZ_ARGS)

# fuzz-bisect pinpoints the commit that introduced a crasher via git bisect,
# replaying one saved corpus entry per step. Supply args through FUZZ_ARGS, e.g.
# `make fuzz-bisect FUZZ_ARGS="--target llm:FuzzParseSSE --crasher <file> --good <ref>"`.
## Find the commit that introduced a saved crasher via git bisect, replaying
## one corpus entry per step.
fuzz-bisect:
	@scripts/fuzz/fuzz-bisect.sh $(FUZZ_ARGS)

# fuzz-oracle-audit proves every fuzz oracle reddens on its bug class (Phase 9 W1):
# each mutation in fuzz/mutations/ reintroduces a known fault in a throwaway
# worktree and the audit asserts the target FAILS. `FUZZ_ARGS=--gap-only` lists
# native targets that have no mutation yet; pass ids to audit only those.
## Prove every fuzz oracle reddens on its bug class by reintroducing a known
## fault from fuzz/mutations/ in a throwaway worktree.
## proves: Each mutation's target FAILS once the mutation is applied — an
##   oracle that stays green on a known bug is caught. FUZZ_ARGS=--gap-only
##   lists native targets with no mutation yet.
## trigger: Manual, on-demand.
## requires: A throwaway worktree per mutation; real go test runs.
## fails-when: A mutated target's oracle does not fail (a blind spot), or a
##   target fails to build under audit.
fuzz-oracle-audit:
	@scripts/fuzz/fuzz-oracle-audit.sh $(FUZZ_ARGS)

# fuzz-mutation-score (Phase 10 W5) measures detection sufficiency with gremlins:
# the per-package kill rate, and the surviving (LIVED) mutants are the weak-oracle
# worklist. Nightly/manual (slow); needs gremlins installed. Pass FUZZ_ARGS to
# score specific packages, e.g. `make fuzz-mutation-score FUZZ_ARGS="llm:./providercfg"`.
## Measure detection sufficiency with gremlins: the per-package kill rate,
## where the surviving (LIVED) mutants are the weak-oracle worklist.
## Nightly/manual; needs gremlins installed.
fuzz-mutation-score:
	@scripts/fuzz/fuzz-mutation-score.sh $(FUZZ_ARGS)

# fuzz-ledger pretty-prints the triage ledger (found/fixed/quarantined counts and
# the open-bug list) from fuzz/state/ledger.json.
## Pretty-print the triage ledger — found/fixed/quarantined counts and the
## open-bug list — from fuzz/state/ledger.json.
fuzz-ledger:
	@jq -r 'to_entries | "found:     \([.[]|select(.value.status=="found")]|length)\nfixed:     \([.[]|select(.value.status=="fixed")]|length)\nquarantined: \([.[]|select(.value.status=="quarantined")]|length)"' fuzz/state/ledger.json
	@echo "--- open bugs (found) ---"
	@jq -r 'to_entries[] | select(.value.status=="found") | "  \(.key)\t\(.value.pr // "(no PR)")"' fuzz/state/ledger.json

# fuzz-gap-check is the FAST, STATIC gap gate (the blocking CI floor): it asserts
# every decode/parse package has a registered fuzz target (or a reasoned ignore),
# derived from scripts/fuzz/run-fuzz.sh --list without replaying any corpus. Seconds,
# deterministic.
## The fast, static gap gate: assert every decode/parse package has a
## registered fuzz target, or a reasoned ignore.
## proves: Every discovered decode/parse package has a registered fuzz
##   target or an explicit ignore, derived from scripts/fuzz/run-fuzz.sh
##   --list without replaying any corpus.
## trigger: Required CI; local quick check.
## requires: Seconds, deterministic; no network or corpus replay.
## fails-when: An uncovered package, or a registry/tool failure, is nonzero.
fuzz-gap-check:
	@scripts/fuzz/fuzz-gap-check.sh

# fuzz-registry-check compares native and explicitly marked rapid targets in the
# authoritative manifest with AST-discovered workspace declarations. It does not
# run ordinary tests, a fuzz search, or any network activity.
## Compare native and explicitly marked rapid targets in the authoritative
## manifest against AST-discovered workspace declarations.
## proves: scripts/fuzz/fuzz-targets.txt matches AST-discovered native/Rapid
##   declarations exactly.
## trigger: Wrapped by the required lint-fuzz-registry; also runs standalone.
##   Well under a second.
## requires: Static AST analysis only; no ordinary tests, fuzz search, or
##   network activity.
## fails-when: A discovered target has no registry row, or a registry row
##   has no discovered target.
fuzz-registry-check:
	@scripts/fuzz/fuzz-registry-check.sh

# The crash simulator is one program: the hub, the daemons and the client hosts
# on a simulated machine. dst/README.md describes it.
CRASH_SIM := .build/dst/crash-sim
CRASH_SIM_CLIENTS ?= ios,web
CRASH_SIM_SEED ?= 1
CRASH_SIM_RUNS ?= 100
CRASH_SIM_JOBS ?= 2
CRASH_SIM_LIMIT ?= 0s
CRASH_SIM_RESULTS ?= .build/dst/results.jsonl
# With a text here, crash-sim-plans passes a plan that only missed its moment,
# and names it in a line that begins with this text.
CRASH_SIM_MISSED ?=

## Build the crash simulator, which runs the real hub, daemons and clients on
## one simulated machine. See dst/README.md.
crash-sim-build:
	@go run ./dst/cmd/dstbuild -o $(CRASH_SIM) ./cmd/evener

## Replay every plan in dst/plans: runs in which work was once lost, repeated,
## out of order or stuck.
## proves: The defects those plans found stay fixed, with the real hub, daemons
##   and clients under the same crashes and lost connections.
## trigger: CI crash-simulator workflow; local work on recovery paths.
## requires: Linux, root or CAP_SYS_ADMIN, Node 22+, the npm packages of
##   cmd/evener-hub/frontend, and the iPhone client that
##   dst/clients/ios/build.sh builds; no network or provider.
## fails-when: What a plan guards against comes back, or a plan cannot be
##   carried out. A plan that only missed its moment passes with
##   CRASH_SIM_MISSED, which pull requests set.
crash-sim-plans: crash-sim-build
	@DST_REBUILD=1 $(CRASH_SIM) -clients $(CRASH_SIM_CLIENTS) -plan dst/plans -j $(CRASH_SIM_JOBS) -missed '$(CRASH_SIM_MISSED)'

## Take each repair out again that a plan in dst/plans names under undo, and
## see whether the plan reports it.
## proves: Those plans still get to the defect that they are kept for, and
##   still notice it.
## trigger: Nightly crash-simulator workflow; local work on a plan with undo.
## requires: The same as crash-sim-plans.
## fails-when: A plan stays silent although its repair is undone, or a patch no
##   longer applies.
crash-sim-guards: crash-sim-build
	@DST_REBUILD=1 go run ./dst/cmd/dstrecall -plans dst/plans -clean $(CRASH_SIM) -clients $(CRASH_SIM_CLIENTS) -out .build/dst/guards -j $(CRASH_SIM_JOBS)

## Run new crash plans: CRASH_SIM_RUNS of them from CRASH_SIM_SEED on, for at
## most CRASH_SIM_LIMIT. Every failure replays from its seed.
## proves: For these seeds nothing was lost, repeated, out of order, stuck or
##   shown differently by two clients.
## trigger: Crash-simulator workflow started by hand; local search.
## requires: The same as crash-sim-plans.
## fails-when: Any run ends with a problem.
crash-sim: crash-sim-build
	@DST_REBUILD=1 $(CRASH_SIM) -clients $(CRASH_SIM_CLIENTS) -seed $(CRASH_SIM_SEED) -n $(CRASH_SIM_RUNS) -j $(CRASH_SIM_JOBS) -limit $(CRASH_SIM_LIMIT) -results $(CRASH_SIM_RESULTS) -q
