# Working in the Go workspace

evener is a `go.work` workspace of nine modules: the root plus `agent`,
`llm`, `auth`, `envvars`, `invariant`, `identifier`, `execsupport`, and `fuzz`.
Most of
what is surprising about working here follows from that one fact.

## `./...` covers one module, not the repo

`go build ./...`, `go vet ./...`, and `go test ./...` all resolve
per-module. Run from the root, they say nothing about `agent` or `llm`.
A change that breaks a sibling module passes every one of them.

`make test` loops the modules through `scripts/gate/run-module-tests.sh`;
`make lint` uses `make lint-golangci` for its module sweep.
**Those are the gates.** A green `./...` is not evidence that the
workspace builds.

The two lists differ on purpose: `make test` runs `GO_MODULES`, which
leaves out `fuzz` because its targets run through `make fuzz`, while
`make lint` runs `FUZZ_GO_MODULES` — every Go module in the workspace,
`fuzz` included. Sitting out the test gate is not a reason to sit out the
linter.

This has bitten before in CI, where a per-module `./...` silently skipped
the library test suites entirely for a period — the suites existed,
passed locally, and gated nothing.

## Intra-repo module edges need a versioned `replace`

`go.work use` alone is not enough once a module has external
dependencies: sibling imports 404 against the module proxy. The fix is a
versioned `replace` in `go.work` itself:

```
replace primeradiant.com/evener/agent v0.0.0 => ./agent
```

Keeping the replace in `go.work` rather than in each `go.mod` leaves the
committed `go.mod` files clean and publishable.

Every `go.mod` requires each sibling at `v0.0.0`, and `go.work` carries exactly
one replace per sibling for that version. A second version string would need
a second replace and tells a reader the modules are released independently,
which they are not.

Before assuming a module edge does not exist, check: the root `go.mod`
already requires `agent`, and `cmd/evener-hub/internal/hubcore` already
imports `agent/schema` in several files. A wrapper type introduced to
"avoid a dependency" that already exists is pure cost — that is exactly
what the hub's `ReplayTurn` mirror turned out to be, and deleting it
recovered thirteen turn-level fields it had been quietly dropping.

## `go mod tidy` cannot maintain these `go.mod` files

Tidy ignores `go.work`. Run it in a module here and it tries to download
`primeradiant.com/evener/llm v0.0.0` and friends from the proxy instead of
using the sibling directories, so it cannot be the thing that keeps a
`go.mod` honest. Every require in them is hand-written.

That matters because each module is at go 1.17+, where **module graph
pruning makes a module's `go.mod` the complete statement of what its
packages need**: a consumer that requires only `primeradiant.com/evener/agent`
sees agent's requires and nothing deeper. A missing indirect is a build
failure for that consumer even though the workspace is green — the
workspace fills the gap from a sibling's `go.mod`, and a consumer has no
sibling. Pin each indirect at the version the workspace itself selects
(`go list -m <module>` from the root), so a consumer resolves the code
evener tested.

To check a module, run its own packages through a consumer OUTSIDE the
workspace: a scratch module whose `go.mod` requires just that module, plus a
directory `replace` for every evener module, and no other requires. The
checked-in script does this for every module, or for the directories you name:

```
scripts/gate/go-module-consumer-check.sh
scripts/gate/go-module-consumer-check.sh agent
```

Each consumer runs

```
GOWORK=off GOFLAGS= GOPROXY=off go list -mod=readonly -deps <the module's own packages>
```

`-mod=readonly` is the default and is the point: it reports "no required
module provides package X" instead of silently repairing the gap.
`GOFLAGS=` keeps an ambient `-mod=mod` from turning the probe into a
rewrite. Never point a `-mod=mod` probe at the tree — it edits `go.mod`
and `go.sum` in place; check `git status` after any probe.

Two details decide whether the probe answers the right question:

- The package list is the module's own, enumerated with `go list -e ./...`
  from the module directory. Do not use `primeradiant.com/evener/...` for the
  root module: every sibling module's import path has that prefix, so the
  wildcard pulls sibling packages and their requirements into a check of the
  root's `go.mod`. `./...` prunes nested modules, which is the module boundary.
- A consumer with no `go.sum` dies on "missing go.sum entry" before it can
  report a missing requirement. That is consumer setup, not a module defect.
  The script copies the union of the workspace modules' `go.sum` files (and
  `go.work.sum`) into the scratch consumer so a missing sum does not
  masquerade as a requirement gap; it adds no require and runs no `-mod=mod`
  on the tree.

The probe follows the packages a consumer builds, not a dependency's test-only
imports: a module's own `_test.go` files can need a require a consumer never
compiles. The module's own test gate covers that.

The script separates the two answers. Exit 1 and "missing module requirement"
means the module's own `go.mod` is incomplete; the message names the package
and module to add at the version the workspace selects. Exit 2 and "consumer
setup" means the probe could not judge the module — a missing sum, a selected
version outside the module cache, or a bad replace. Clear that first: a setup
failure also makes the packages that needed the missing module look absent, so
the script reports setup ahead of any requirement gap.

## The compiler is the completeness net. Grep is not.

When removing or renaming a symbol, delete it and rebuild. Do not trust
a reference search, and do not trust an editor's "unused" analyzer.

Go type inference hides qualified references from a text search, and
build-tagged files are invisible to both grep and a default build. A
recent audit listed five unreferenced declarations; two were live,
referenced from a `-tags evenerfuzz` test file. Deleting them on the
strength of that list would have removed working code, and every tool
short of the compiler agreed the list was right.

Delete one declaration at a time so a failure names the culprit:

```
go build ./... && go vet ./...
```

Remember that a build tag hides a whole compilation unit. `make lint`
now type-checks the two tagged trees for you — `lint-evenerfuzz` and
`lint-eval` each run `go vet -tags <tag> ./...` across every module — so
a rename that strands a tagged call site fails the gate. Each also runs a
tagliatelle pass under its tag, and `lint-gofmt` and `lint-goimports` cover
every tracked `.go` file, because golangci-lint only analyses what it compiles
and the tag-free run compiles none of these.

**`make lint-evenerfuzz` is part of the standard per-commit gate set**
(Jesse, 2026-08-07), alongside the per-module build and test runs. Two
workstreams in one night shipped changes whose evenerfuzz tree no longer
compiled — user-visible string changes and signature changes drift the
tagged tests, and build+test alone never notices. A controller or
implementer gating a commit that touches `agent` runs it; it is cheap
(type-checking only, no fuzz execution). Before those
floors existed it did not: renaming a test that a tagged fuzz file
replays by function value left
that build broken while `make lint` returned 0, and a `[]string` that
became a `[]summarizationRoute` stranded a `//go:build eval` caller for
six weeks.

**`golangci-lint` still does not look inside a tagged file.**
`make lint-golangci` runs `golangci-lint` from the repo root, one
invocation per build regime over `WORKSPACE_LINT_PATTERNS` (every `go.work`
module — a bare `./...` resolves per-module under `go.work`).
`.golangci.yml` sets no `build-tags`, so the lint rules
proper — unused, staticcheck, the rest — never see a `//go:build
evenerfuzz` or `//go:build eval` source. The floors are type-checking, not
linting. When a tagged file needs the full treatment, run it by hand:

```
golangci-lint run --build-tags evenerfuzz ./...
```

## Platform-specific code gets a seam, never a blanket build tag

gopls type-checks every unconstrained file for other ports (notably
`GOOS=windows`), so raw `unix.*`/`syscall.Kill`/`Flock` usage in a
portable file shows up as a wall of `undefined: … [windows,amd64]`
diagnostics in any editor. The tempting fix — slapping `//go:build
darwin || linux` on the flagged files — makes it worse: the symbols
those files define vanish from the windows port, and every *importer*
lights up instead. A 90-diagnostic problem confined to one package
became 176 diagnostics across 48 files before it was reverted.

The repo's convention (see `agent/execenv/securepath_other.go`, which
states it explicitly) is a platform seam: move the primitive that
touches the syscall into a `//go:build linux || darwin` file, and give
the `!linux && !darwin` counterpart a fail-closed or best-effort
stand-in with a doc comment saying which and why. Everything above the
seam stays portable, and every package type-checks on every **supported
target**. The supported Go targets are the shipped `linux` and `darwin`
(`.goreleaser.yml` builds only those), plus `windows`, which is kept
whole because it is the cross-vet port below; that is the entire set.
Other GOOS values are not targets and are not required to compile.
`solaris` and `aix` are `unix` by build constraint but have no stdlib
`syscall.Flock` (only `FcntlFlock`), so a `//go:build unix` seam file
that calls it will not build there — acceptable, and not a defect to fix
by switching to `golang.org/x/sys/unix` or narrowing the tag. The
sandboxing floor (`docs/sandboxing.md`) keeps its "refuse, don't crash"
story on unsupported platforms. Test files are the one exception: a test
that exercises Unix-only behavior takes a Unix build tag directly
(`unix`, or the narrower `linux || darwin` when it only needs the
shipped targets).

Verify a seam with the compiler, not the editor:

```
GOOS=windows go vet ./...   # per module; silent means the port is whole
```

The cross-vet covers `windows`: a package's `windows` seam source is what
is in scope (for example `agent/schema/session_livelock_windows.go`), or its
`!unix` fallback when the seam has no `windows` file. A `//go:build
unix` source is outside that port, so a syscall that exists on only some
Unix GOOS is not caught by CI — by design, given the supported set above.

## Some diagnostics are deliberate. Check before "fixing" them.

The tree is kept clean of gopls warnings and golangci findings, with a
small set of survivors that are load-bearing decisions, not oversights.
gopls ignores `//nolint` comments, so these show in an editor forever;
each carries a comment at the site saying why it stays. The standing
set:

- **Nil-context warnings in `auth/openai/cov_tt_auth_test.go`.** Those
  tests are the only coverage of production `if ctx == nil` guard
  branches; passing a real context would make the guards dead code the
  suite never reaches.
- **The deprecated `transport.Dial` read in `llm/adapter_timeout.go`.**
  The 2026-07-13 streaming-response-header-timeout decision record rules
  that a caller-supplied legacy `Dial`/`DialTLS` hook stays
  authoritative — the adapter must not override it with a `DialContext`
  wrapper. Reading the deprecated field is the contract. A migration
  that "modernizes" this silently kills caller dial authority; it has
  been attempted and reverted once already.
- **`parser.ParseDir` deprecations (×3).** The go/packages migration is
  tracked separately; each site's nolint comment says so.

The general rule: a diagnostic that survived a repo-wide cleanup pass
did so on purpose. Before fixing one, read the comment at the site and
any decision record it cites. If there is no comment, fix it — and if
your fix is rejected, add the comment.

## `gofmt -r` is a blunt instrument

Rewrite rules are useful for mechanical renames across a package, with
three known failure modes:

- It **over-matches a field named after its type**. `go vet` catches the
  resulting breakage; nothing catches it earlier.
- It **skips `pkg.X` selectors**, so cross-package call sites need a
  separate pass.
- It **does not touch comments or strings**, which then disagree with
  the code — the most durable kind of wrong, because it reads as
  authoritative and never fails a test.

Gate every cluster with build + vet + `-race` before moving on.

## Fuzz seeds are a registration list

A `check*` or `fuzzScenario*` function that is never added to its seed
table never runs. It compiles, it looks like coverage, and it tests
nothing. `go vet` does not notice; `golangci-lint`'s `unused` does.

When adding a scenario function, add it to the table in the same commit.

## Generated files are gated

`make generate` regenerates the AppWire protocol reference
(`docs/appwire-protocol.md`) and frontend TypeScript declarations
(`appwire-client/typescript/types.gen.ts`) from the catalog in
`appwire/protocol.go`, and `make lint-generated` fails if either committed
output is stale.
Change the catalog, run `make generate`, commit both.
