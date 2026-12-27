# Linting

Checks that gate merges without running the product's tests: formatting,
generated-output freshness, compile floors, repository source audits, the
frontend Biome scopes, and the repo secret scan. (`lint-prompt-eval` below is
the one exception — it runs the prompt-eval harness's own test suite, which no
test gate reaches.) `make lint` is `LINT_TARGETS`: `lint-naming`,
`lint-gofmt`, `lint-goimports`, `lint-evenerfuzz`, `lint-eval`,
`lint-internal`, `lint-golangci`, `lint-generated`, `lint-fuzz-registry`, `lint-prompt-eval`,
`lint-package-imports`, `lint-go-module-consumer`, `lint-js-toolchain-pins`,
`lint-shellcheck`, `lint-repo-audit`, and `secret-scan`. `make lint` runs all
of them; CI enforces
every one across its split jobs, and each target's trigger says which. The
frontend Biome scopes are the one static check that lives in the test gate
instead: `make test-web` runs them through the frontend's own `lint` script, so
they run once per gate rather than twice.

For untagged local package edits, `make lint-changed` is a fast mid-branch check:
it lints only the Go packages that differ from the merge base with `origin/main`
for the host OS, runs goimports on only the changed files, adds the quick
whole-tree checks (including `lint-shellcheck`), and scans for secrets in
everything new since the merge base
(each unpushed commit included, since this repository is public). It skips
`-tags=evenerfuzz`, `-tags=eval`, cross-OS vet/lint, unchanged reverse
dependencies, `lint-prompt-eval`, `lint-fuzz-registry`,
`lint-go-module-consumer`, and `lint-generated` — so changes touching shared
signatures, build tags, prompts, or generated artifacts should run the
corresponding `make lint` or tagged targets before pushing.

`lint-prompt-eval` is the one lint target that runs a test suite rather than a
static check. The prompt-eval harness is Python whose tests no Go or npm gate
reaches, so without this target they run nowhere. They are pytest-style, which
`unittest discover` does not collect — it imports the file, finds no `TestCase`,
and reports zero tests run — so the target invokes pytest. pytest exits 5 when
it collects nothing, which makes a renamed or deleted test file fail here
instead of passing green.

`lint-shellcheck` runs shellcheck 0.9.0 with `-x -P SCRIPTDIR` over every
tracked `*.sh` file at `--severity=warning`: errors and warnings fail the gate,
while info and style findings remain advisory. `-P SCRIPTDIR` resolves
script-relative `source=` directives, so shellcheck follows the libraries a
script names instead of reporting their variables as unassigned.

`make tools` installs three of the gate's run-time tools, `golangci-lint`,
`gitleaks` and `shellcheck`, from the CI-pinned `.tool-versions`. Those tools
behave differently when absent: a missing `golangci-lint` fails the gate
outright, and a missing `shellcheck` fails with a hint to run
`make tools-shellcheck`; CI's ubuntu-24.04 runners already carry shellcheck
0.9.0, so CI lint jobs do not run `make tools`. A missing local `gitleaks`
warns and returns zero — CI sets `EVENER_GITLEAKS_REQUIRED=1` so absence there
is a failure rather than a silent skip. Read that local warning as a
limitation, never as evidence that a scan ran and found nothing.

`lint-prompt-eval` needs `python3` and `pytest`, which `make tools` does not
install (they are not Go tools). `pytest` is pinned in the same `.tool-versions`
file as the other tools, so the version is the one CI runs. Without it, `make
lint` stops at `No module named pytest`; install the pin with
`python3 -m pip install "pytest==$(awk '$1=="pytest" {print $2}' .tool-versions)"`.

## Why the frontend lint runs from the frontend directory

Biome is the one static check whose tool does not live where a repo-root
invocation would find it. No `biome` binary is installed at the repository root:
the frontend's pinned `@biomejs/biome` lives in
`cmd/evener-hub/frontend/node_modules`, so `npx biome`
from the repository root finds no local package and downloads the unrelated
`biome@0.3.3`, which ignores its arguments and exits 0. Every root-scoped
"biome both scopes" invocation
therefore reported green while checking nothing (#1406). The recipe runs
`npm run lint` from the frontend directory: npm puts that install's
`node_modules/.bin` on `PATH`, so `biome` resolves to the frontend's pinned
`@biomejs/biome`, and the frontend `package.json` `lint` script stays the single
definition of the two enforced scopes (`src` and `../../../appwire-client/typescript`,
the same files `tsconfig.json`'s `include` covers) — the command the `web` CI
job's `make test-web` already runs. `web-preflight` makes the install ready
first, the same way it does for the other web targets. Never invoke `npx biome`
from the repository root — run it from the frontend directory
(`npm run lint`), which is what `make test-web` does.

## Where a rule about the repository's own text lives

A rule that reads source, scripts, the Makefile or test files and fails on
what a change writes (one source for a shared constant, one writer for a
shared config, no scratch outside TMPDIR, no new copy-only test) is lint, not a
test. As a test it sits in some package's run and its timing budget, and a
change to an unrelated file reds that package. Such rules live in
`internal/devtool/repoaudit`, one check function each, registered in that
package's `checks` list; `make lint-repo-audit` runs them all through
`evener-dev dev repo-audit` and prints each finding under its check's name.
A check reports with `a.Errorf` and keeps going, or with `a.Fatalf` when it
cannot read what it audits. A ratchet pins what the repository holds today
and fails in both directions: a new site fails until the baseline is raised
with its reason in the commit, and a count that fell below the baseline
leaves slack that would admit that many new sites unreviewed, so the stale
baseline fails too and comes down with the removal. `a.Notef` records a note
that is reported without failing the run. The
checker's own logic (a predicate, a parser)
gets unit tests against fixtures in the same package, which `go test` runs.
A test that executes a script, a recipe or a binary and asserts what it does
stays a test.

## Why two tagged lint passes exist

`lint-evenerfuzz` and `lint-eval` are compile floors for source trees that no
other gate ever touches. Every other gate is tag-free — `make test`,
`make lint`'s own `lint-golangci`, `make vet`, and a bare `go build ./...`
never compile the ~250 files behind `//go:build evenerfuzz` or the handful
behind `//go:build eval` — so a production signature change that strands a
tagged call site would otherwise rot there undetected until someone happened
to run `make fuzz` or a live eval suite by hand.

`lint-evenerfuzz` is the floor for the fuzz-tagged sources: `go vet -tags
evenerfuzz` across every `FUZZ_GO_MODULES` module type-checks each module's
test packages under the tag, which is what catches a stranded call site. On a
non-Linux host it repeats that vet pass with `GOOS=linux`, because files tagged
`linux && evenerfuzz` are otherwise invisible to a macOS or other host-OS
checkout. Linux hosts reuse their native pass rather than paying for the same
analysis twice. Running the fuzz corpora themselves is 144s across the
workspace and stays in `make fuzz` / `make fuzz-seeds`; this compile-only pass
is ~4s warm on Linux and adds only the cross-GOOS pass off Linux, cheap enough
to sit in the required gate. `lint-eval` is the same idea for the
`eval`-tagged live-provider suites (context-compaction quality, forced
notes), including the same Linux cross-check for `linux && eval`. That tag had no floor at all for a while and duly rotted — a
`[]string` that became a `[]summarizationRoute` in June stranded the
comparison eval's judge, and nothing said so for six weeks. Running eval
suites is never gate-shaped at any price: they spend real money against a
real provider, so compilation is the whole gate. Both passes sweep all of
`FUZZ_GO_MODULES` rather than just the modules known to carry tagged sources
today, because a floor is worth nothing in the module where the next tagged
file lands.

Each also carries a second run: a `golangci-lint` pass scoped to
`--enable-only tagliatelle`, the struct-tag-casing linter, over only the
packages holding a file that names the tag and has a `json` or `toml` struct
tag. `scripts/gate/golangci-lint-scoped.sh` finds those files on every run, so
a new one in any module is picked up; with none, no linter starts. `golangci-lint`
only analyses the files it actually compiles, and the tag-free `lint-golangci`
run compiles none of the tagged sources, so their struct-tag casing would
otherwise go unchecked. `--enable-only tagliatelle` keeps each tagged pass to
exactly the gate the tagged sources had before the naming check was tagliatelle-based,
while reading its casing rules, carve-outs, and exclusions from the one
`.golangci.yml`. Widening either tagged pass to the full linter set is a
separate, larger change — measured at 180 findings across the workspace (99
modernize, 20 revive, 13 staticcheck, ...) that these files have never been
held to.

## The AppWire and voice camelCase regimes

`lint-golangci` runs `golangci-lint` across every `FUZZ_GO_MODULES` module —
not `GO_MODULES` — in one invocation over `WORKSPACE_LINT_PATTERNS`, because
the fuzz module's ordinary (untagged) Go needs the same linting as everything
else even though its fuzz targets run through `make fuzz`, not the test gate.

It then runs a second, narrower pass: `golangci-lint` with
`.golangci-appwire.yml` against `./server/...`, `./agent`, `./cmd/evener-hub`
and `./cmd/evener-hub/internal/hubcore`. That config retains only
`server/appwire_*.go` and the explicitly named voice wire files. These JSON
tags follow the camelCase AppWire/device contract, including persisted voice
journal records. TOML tags remain snake_case in both passes.

`tagliatelle`'s casing overrides are per-package, but these packages also
contain snake_case surfaces. The main `.golangci.yml` delegates only the
listed hub voice files and the `InputID` projection fields in
`agent/session_voice_presentation.go`, `session_voice_presentation_test.go`
and `session_voice_presentation_live_test.go` to the camelCase pass. The live
test's `EndTurn`, `TargetID` and `CandidateIDs` tool-result fields remain
checked by the primary snake_case pass. Neither the rest of the hub/agent
packages nor upstream frames in `voice_realtime.go` change naming regimes.

When changing this split, run both configs and mutation-check a wrong casing
in each regime, including both shapes in the live presentation test. Restore
the mutated files exactly before the final clean run. Passing only the main
config does not prove that the delegated camelCase fields were checked.

## CI module concurrency

`make lint-golangci` sweeps the whole workspace in one `golangci-lint` invocation
per build regime (host, `GOOS=darwin`) over `WORKSPACE_LINT_PATTERNS`; `go.work` resolves cross-module package patterns
from the repo root, so no lane starts a process per module any more. CPU is
bounded by `.golangci.yml`'s `run.concurrency` alone: the lane runs one
linter process at a time, and the runner's old `LINT_PARALLEL` knob is gone
with the per-module runner it capped. All workspace modules, tests, rules,
the appwire pass and tagged compile floors remain enabled; the floors
(`make lint-evenerfuzz` and `make lint-eval`) run in their own `lint-tagged`
jobs, on runners beside the `lint-golangci` sweep, with the `evenerfuzz` tag's
Windows vet on one of its own (`LINT_EVENERFUZZ_PASS`). The required `static`
check needs them all.

After a change to the agent module, a sweep compiles export data for most of the
workspace and analyses it again. CI therefore runs each pass
(`LINT_GOLANGCI_PASS`: host, darwin) as three package sets
(`LINT_GOLANGCI_PART`), each on its own runner: `agent`, the agent package
alone, which costs as much as the hundreds of others together; `hub`, the
packages under `cmd/evener-hub`; and `rest`, every other package. A set runs the
same config and linters as the whole sweep, and the host sets run the AppWire
pass over their own share of its packages.
`scripts/gate/golangci-lint-scoped.sh part` lists the workspace, the two named
sets and what is left on every run, and fails unless together they hold each
package once, so a moved package cannot drop out of the lint.

## Why `lint-generated` runs `make generate`

`lint-generated` invokes the `generate` target rather than carrying its own
copy of the generate commands, and that is structural rather than tidiness:
the set of paths it diffs and the set it regenerates have to be the same set.
A diff list wider than what the recipe regenerates is a gate that reports
green forever while checking nothing — the state `lint-fuzz-registry` was in
when its recipe went missing and `make lint` kept reporting PASS across every
module.

The generator's exit status has to reach the gate for the same reason. A
family whose annotations no longer parse leaves its doc untouched, so the diff
over all eight outputs comes back clean; only the nonzero status says anything
is wrong. `lint-generated` runs `make generate` and the diff as one `&&`
chain, so a generator failure fails the gate before the diff is ever
consulted.

The diff names `HEAD` for a third instance of the same principle. A bare
`git diff` compares the working tree to the **index**, so `git add`ing a
regeneration without committing it satisfied the gate while the committed
output stayed stale — green over exactly the content the gate exists to check.
`git diff --exit-code HEAD` compares against what is committed, which is what
the gate claims to be about.

That is strictly stricter, never looser. Change an annotation and `make lint`
stays red until you commit the regenerated doc alongside it; staging is no
longer enough. Committing the two together is the unit this gate wants
anyway — an annotation and the doc generated from it are one change, and a
commit that carries only half of it leaves `HEAD` in the state the gate
exists to refuse.

The same coupling covers a non-obvious input: a **doc comment on a wire type
in `appwire/*.go`** (say, a field comment on `EvenerThread`) changes
`appwire-client/typescript/types.gen.ts`, because the generated TypeScript
carries those comments. Editing only the Go comment leaves the generated file
stale and fails `lint-generated`; run `make generate` after any comment or
field change on a wire type and commit the regenerated file with it.

## The golangci-lint cross-checkout cache hazard (issue #290)

A content-identical checkout of this repo at a second path — a git worktree,
in particular — can poison a shared `golangci-lint` cache (issue #290): the
cache keys on content, not path, so a lint run from one checkout can leave
cache entries a second, path-sensitive checkout then reads as valid and
silently produces wrong results. This affects both dropped `//nolint`
suppression and phantom findings from path exclusions.

Every Make-invoked golangci-lint process now gets a durable cache under
`${XDG_CACHE_HOME:-$HOME/.cache}/evener/golangci-lint/`, keyed by the absolute
worktree root, inside a bucket keyed by the repository's Git common
directory: every worktree of one clone shares the bucket, no other clone
does, and the `make lint-cache-sweep` reclaimer only ever judges inside its
own bucket — so independent clones sharing one cache root never sweep each
other's caches. Pre-bucketing entries directly under the cache root carry no
owning-clone marker, so the sweeper leaves them to the operator. The cache
is outside the repository, so gitleaks never scans it, and it is reused by
later lint runs in the same worktree without being shared with siblings.
`GOLANGCI_LINT_CACHE=/path make lint-golangci` remains an explicit escape
hatch when a caller needs a particular cache. Reclaim only the current
worktree's cache with `make lint-cache-clean`; this does not clean the user's
global golangci-lint cache or sibling worktrees.

## Serializing golangci-lint

Several sessions linting at once starve each other, so every Make-run
golangci-lint goes through `scripts/lib/golangci-lint-serial.sh`, which waits
for any other to finish. The lock is golangci-lint's own
(`--allow-serial-runners`), a file in its `TMPDIR`; the script points that
process alone at `${XDG_CACHE_HOME:-$HOME/.cache}/evener/golangci-lint-lock`,
so sessions with different `TMPDIR`s share it. A killed run releases it. Each
run says on stderr that it may be waiting, or may have to; the wait has no
deadline. In a rare handoff two runs can overlap, which costs only CPU. Each
run holds the lock only while it lints and starts no other, so `make -j` cannot
deadlock. A `golangci-lint` started by hand does not take part.

## The shared Go build cache and concurrent cleaning

The Go-backed lint lanes (`lint-evenerfuzz`, `lint-eval`, and
`lint-golangci`) compile and load packages through Go's build cache. Every
lane on a machine shares the ambient `GOCACHE`, and one lane's
`go clean -cache` removes cache subdirectories out from under a concurrent
lane's loader. That surfaces as a wall of spurious `could not import ... (open
...-d: no such file or directory)` errors in a lint run whose sources are
fine. Go's own cache trim is safe under concurrency (it only removes entries
unused for days), so the wipe is always an explicit clean.

Those three lint lanes run with `GOCACHE` set to a sibling of the configured
`GOCACHE` (printed by `scripts/lib/lint-gocache.sh`), on the same volume so
the big-volume cache setup still applies, but outside the directory
`go clean -cache` empties. The sibling cache is shared across worktrees and
reused like the ambient cache. When the sibling is not writable or creatable
(a sandbox overlay serves only the `GOCACHE` root and leaves its parent
read-only), the helper falls back to `${TMPDIR:-/tmp}/lint-gocache`, which is
the session's temp directory in the sandbox and is removed with it when the
session ends. `LINT_GOCACHE=/path make lint-evenerfuzz` overrides either choice for
a caller that needs a particular cache. The lanes also compile the workspace's
packages without optimisation (`LINT_GOFLAGS`): a linter reads only the types in
export data, and after an agent change compiling it is half of a lint run.

Never run `go clean -cache` while sibling lanes are building or testing: tests
and fuzz runs still use the ambient cache, and the clean evicts entries they
are reading. Any ambient-cache user already in flight when another lane cleans
it fails with cache-miss errors and needs a rerun.

## Targets

<!-- BEGIN GENERATED: make targets. Edit make/linting.mk, then run `make generate`. -->
| Command | Summary | What it proves | Trigger | Requires | Fails when |
| --- | --- | --- | --- | --- | --- |
| `make secret-scan` | Run gitleaks over the whole working tree using the committed .gitleaks.toml ruleset. | No secret matches the committed gitleaks ruleset anywhere in the working tree. | Required CI (via make lint); local pre-merge. | gitleaks. Local absence warns and returns zero; CI sets EVENER_GITLEAKS_REQUIRED=1. | A finding, or a required-tool absence under EVENER_GITLEAKS_REQUIRED=1, is nonzero. |
| `make lint-naming` | Enforce snake_case naming across every TOML data file in the repo. | Every TOML file's keys use snake_case naming. | Required CI (via make lint); local pre-merge. | None beyond the Go toolchain; deterministic, no provider calls. | Any TOML file has a non-snake_case key. |
| `make lint-evenerfuzz` | The compile floor for the //go:build evenerfuzz sources: host go vet, a GOOS=windows go vet that holds the build-tag discipline the untagged sources get from static-build's cross-vet, each as one invocation over WORKSPACE_LINT_PATTERNS, and a host tagliatelle-only golangci-lint pass over the packages holding a tagged file with a json/toml struct tag. Off Linux, both the vet and the tagliatelle pass repeat with GOOS=linux: a file tagged evenerfuzz && linux is otherwise invisible to a macOS checkout. See "Why two tagged lint passes exist" in docs/developing-evener/linting.md for the full rationale. | Every evenerfuzz-tagged source across FUZZ_GO_MODULES still compiles for the host, Linux, and Windows and passes its struct-tag casing floor, catching a production signature change that strands a tagged call site, and a Unix-only tagged source that never declared its constraint. | Required CI (via make lint); local pre-merge. ~140s cold, ~10s warm across the workspace on Linux; the GOOS=linux passes run only off Linux, the GOOS=windows vet everywhere. | golangci-lint. Reads .golangci.yml's casing rules, carve-outs, and exclusions via --enable-only tagliatelle. LINT_EVENERFUZZ_PASS picks the passes: all (default), windows (the GOOS=windows vet) or unix (the rest); CI runs the two on separate runners. | host, GOOS=linux, or GOOS=windows go vet -tags evenerfuzz fails, or host or GOOS=linux tagliatelle reports a casing violation. |
| `make lint-eval` | The compile floor for the //go:build eval sources: host go vet over WORKSPACE_LINT_PATTERNS, and a host tagliatelle-only golangci-lint pass over the packages holding a tagged file with a json/toml struct tag. | The eval-tagged live-provider suites (context-compaction quality, forced notes) still compile for the host and Linux and pass their struct-tag casing floor. | Required CI (via make lint); local pre-merge. ~95s cold (the eval tag compiles nowhere else, so most runs measure it near-cold), seconds warm on Linux; the extra cross-GOOS pass runs only off Linux. | golangci-lint. Covers all of FUZZ_GO_MODULES, since eval sources could land in any module. | host or GOOS=linux go vet -tags eval fails, or host or GOOS=linux tagliatelle reports a casing violation. |
| `make lint-internal` | Fail if any exported symbol in the `execsupport`, `agent` (plus its `diagnostic`/`execenv`/`mcpconfig`/`plugin`/`provider`/`schema`/`skill`/`task`/`transcript` subpackages), `llm`, or `llm/registry` libraries names a evener-internal type. | Those libraries stay externally importable — no exported symbol leaks an internal type name. | Required CI (via make lint); local pre-merge. | None beyond the Go toolchain. | cmd/evener-internalcheck finds an exported symbol naming an internal type. |
| `make lint-golangci` | golangci-lint across every workspace module in one invocation per build regime, plus the second AppWire/voice camelCase pass over explicitly scoped wire files. The sweep repeats with GOOS=darwin off darwin so _darwin.go files are linted in CI. See "The AppWire and voice camelCase regimes" in docs/developing-evener/linting.md. | golangci-lint's full ruleset (struct-tag casing, formatting, exported-doc comments, and the rest) passes across every FUZZ_GO_MODULES workspace module for the host GOOS and, off darwin, for GOOS=darwin, so a darwin-only source is linted on a Linux host (#2928); and AppWire/voice camelCase holds without exempting unrelated snake_case surfaces. | Required CI (via make lint); local pre-merge. | golangci-lint. Sweeps FUZZ_GO_MODULES, not GO_MODULES, so the fuzz module's ordinary Go is covered too. LINT_GOLANGCI_PASS picks the passes: all (default), host (the host sweep and the AppWire/voice pass) or darwin (the GOOS=darwin sweep, which a darwin host has no use for). LINT_GOLANGCI_PART picks the packages: all (default), agent (the agent package), hub (the hub's packages) or rest. CI runs each part of each pass on its own runner. | golangci-lint fails for the host GOOS or, off darwin, under GOOS=darwin. |
| `make lint-cache-clean` | Remove the current worktree's golangci-lint cache without touching sibling worktrees or the user's global golangci-lint cache. | The current worktree's isolated cache can be reclaimed on demand. | Local cleanup after a tool upgrade or cache diagnosis. | golangci-lint. | golangci-lint cannot clean the configured worktree cache. |
| `make lint-cache-sweep` | Reclaim per-worktree golangci-lint caches whose owning worktree is gone. | Only cache dirs whose key matches no registered worktree, and whose mtime is older than GOLANGCI_SWEEP_MIN_AGE_HOURS (default 48), are deleted; live worktrees' caches, unrecognized entries, other clones' buckets, and pre-bucketing entries with no owning-clone marker are untouched. | Local cleanup after disposing worktree lanes; safe to run periodically (cron) on machines with a churning worktree fleet. | git >= 2.36 (run from any registered worktree of this repository). | Not inside a workable git repository — the live worktree set is unknown, and the sweep refuses to run rather than treat unknown as empty. |
| `make lint-gofmt` | Keep every tracked Go source formatter-clean, including the tagged evenerfuzz/eval files golangci-lint's own gofmt pass never compiles. | `gofmt -l` reports nothing for any tracked .go file, tagged or not. | Required CI (via make lint); local pre-merge. | Git, Bash and the Go toolchain. | A tracked .go file needs formatting, Git cannot list files, or gofmt fails. |
| `make lint-goimports` | Keep every tracked Go source's imports the way goimports writes them, including the tagged files golangci-lint never compiles. | goimports, at go.mod's golang.org/x/tools version, would change no tracked .go file. | Required CI (via make lint and the lint-repository lane); local pre-merge. | None beyond the Go toolchain and the module cache. | goimports would change a tracked .go file, or git or goimports fails. |
| `make lint-generated` | Fail if any committed generated output is stale: the two AppWire outputs, the six docs/developing-evener/ target tables and the configuration knob table. | docs/appwire-protocol.md, the generated TypeScript protocol types, the marked target-table regions in docs/developing-evener/'s six family docs, and docs/developing-evener/config-knobs.md all match what `make generate` produces right now. | Required CI (via make lint); local pre-merge. | None beyond the Go toolchain. | `make generate` exits nonzero, an expected output is no longer tracked, or regenerated output differs from what is committed. |
| `make lint-fuzz-registry` | Wrap `make fuzz-registry-check` so a fuzz target that lands without its registry row fails the required gate instead of sitting undetected. | Every native/Rapid fuzz target in the manifest (scripts/fuzz/fuzz-targets.txt) matches AST-discovered workspace declarations. | Required CI (via make lint); local pre-merge. Well under a second. | None beyond the Go toolchain; static AST analysis only. | A discovered fuzz target has no registry row, or a registry row has no discovered target. |
| `make lint-prompt-eval` | Run the prompt-eval harness's own Python tests. | The harness's measurement and reporting tests pass, and collection actually finds them (an empty collection is a failure, not a silent green). | Required CI (via make lint); local pre-merge. Under a second. | python3 and pytest; no provider calls, no network, no Docker. | Any harness test fails, or collection finds no test to run. |
| `make lint-package-imports` | Fail if a web import names the AppWire TypeScript package by path instead of by its package name. | Every import specifier under cmd/evener-hub/frontend/src spells the package @evener/appwire-client (or a subpath its exports map publishes), with no file exempt. | Required CI (via make lint); local pre-merge. Well under a second. | None beyond a POSIX shell and grep. | Any import specifier in that tree names the package directory or the protocol/ directory it moved out of, or the tree is missing. |
| `make lint-go-module-consumer` | Prove each workspace module's go.mod is a complete statement of what its own packages need, from a consumer outside the workspace. | A scratch consumer whose go.mod requires just one workspace module (plus directory replaces for its siblings) resolves every import that module's own packages use with GOPROXY=off, so a missing requirement is reported instead of hidden by the workspace. | Required CI (via make lint and the lint-repository lane); local pre-merge. About 12s warm. | The workspace's module cache; the recipe downloads its build list first. | scripts/gate/go-module-consumer-check.sh exits nonzero: a module is missing a requirement, or the consumer probe cannot judge it. |
| `make lint-js-toolchain-pins` | Fail if Biome, Vitest, TypeScript or React is not an exact version, if the toolchain differs between npm trees (React may), or a biome.jsonc $schema names another Biome. | Every npm tree that declares @biomejs/biome, vitest, @vitest/coverage-v8, typescript, react, react-dom, @types/react or @types/react-dom pins it to an exact version, all trees agree on all but react and react-dom, and each biome.jsonc $schema URL names its tree's Biome version. | Required CI (via make lint); local pre-merge. Well under a second. | node. | A shared toolchain package uses a range, two trees pin different versions, or a biome.jsonc $schema names another Biome version. |
| `make lint-shellcheck` | Run shellcheck over every tracked shell script, failing on errors and warnings. | Every tracked .sh file passes shellcheck 0.9.0 with -x -P SCRIPTDIR at warning severity; errors and warnings gate, info and style do not. | Required CI (via make lint); local pre-merge. Included in make lint-changed's quick checks. | shellcheck 0.9.0. Locally, a missing binary fails with a hint to run make tools-shellcheck; CI installs the pinned version through make tools-shellcheck before the gate. | shellcheck is not installed or reports an error or warning in any tracked .sh file. |
| `make lint-repo-audit` | Run the repository source audits in internal/devtool/repoaudit: one source for shared constants and configs, safe scratch and recursive deletes in scripts and Makefile recipes, and the repository's layout rules. | The quiet threshold, custom content seed, effort vocabulary, canonical temp-dir helper and e2e providers.toml writer each have one source; projection-work test policy stays in the host; the coverage scripts count through covstmt; the e2e and UI runners isolate through the shared helpers; and no script or recipe mints scratch outside TMPDIR or deletes recursively from a variable beyond the reviewed allowlists; no TypeScript test or Vitest config lets a fake clock follow wall time (shouldAdvanceTime); only agent/internal/mcphttp builds an MCP http or sse transport; every registered knob has a consumer; the execsupport packages stay library packages covered by the revive exported rule; scenario cards cite source paths and lines that exist and declare the Go symbols they anchor to; runbooks isolate HOME through e2e_isolate_home; and every Makefile rule is .PHONY with a recipe, in a family file, with LINT_TARGETS defined once and naming every lint rule; and the test files carry no more wall-clock waits outside a synctest bubble, HOME forks inside fuzz target bodies, or hardcoded-string matches over error or captured output than the counts pinned in internal/devtool/repoaudit/testhygiene.go, in either direction. | Required CI (via make lint); local pre-merge. | None beyond the Go toolchain and git. | Any check in internal/devtool/repoaudit reports a finding. |
| `make lint` | Go lint, shell scripts, formatting, tagged floors, generated outputs, imports, repository source audits, and secrets. The frontend's Biome scopes run in `make test-web`, not here. | TOML naming; gofmt and goimports over every tracked .go file; the evenerfuzz and eval compile floors; the internal-type check; golangci-lint across every workspace module; generated-output freshness; the fuzz registry check; that no web import names the AppWire TypeScript package by path; that tracked .sh files pass shellcheck at warning severity; that Biome, Vitest, TypeScript and React are pinned to one exact version across the npm trees; the repository source audits in internal/devtool/repoaudit; the prompt-eval harness's own tests; and the repo secret scan. | Required CI; local pre-merge. | golangci-lint, gitleaks, shellcheck, python3 with pytest, and the frontend node_modules install. `make tools` installs the first three and not pytest. | Any member of LINT_TARGETS exits nonzero. |
| `make lint-changed` | The local lint before a push: golangci-lint's usual rules on only the Go packages that differ from the merge base with origin/main, a secret scan of everything new since then, and the checks that are quick over the whole tree. CI runs the full `make lint` set. | Packages with a changed, uncommitted or untracked .go file pass both golangci-lint configs for the host OS, as do all packages if .golangci*.yml or .tool-versions changed; goimports would change none of those .go files; no secret matches the gitleaks ruleset in any line added since the merge base, whether in a commit (even if a later one removes it), uncommitted or untracked; and lint-gofmt, lint-naming, lint-internal, lint-package-imports, lint-js-toolchain-pins, lint-shellcheck and lint-repo-audit pass. | Local, before pushing. Fetch origin first if origin/main is old. | golangci-lint, node, origin/main and shellcheck; a missing golangci-lint or shellcheck fails, while gitleaks's local absence only warns. Leaves to CI: unchanged packages that a change breaks, files for another OS, lint-evenerfuzz, lint-eval, lint-generated, lint-fuzz-registry, lint-prompt-eval, lint-go-module-consumer and secret-scan's whole-tree scan. | Any of those checks fails, or git or go cannot tell which packages changed. |
<!-- END GENERATED -->
