# Coverage

`make coverage` measures how much of the product its deterministic tests
exercise and prints one row per area. `AREA="agent llm"` narrows it. The numbers
are a report: nothing blocks a pull request on them.

## Areas

| Area | What it holds |
| --- | --- |
| `agent`, `llm` | Those Go modules |
| `hub` | `cmd/evener-hub` |
| `cli-server` | The rest of the root Go module: the CLI, the daemon, AppWire and their packages |
| `small-modules` | `auth`, `envvars`, `execsupport`, `identifier` and `invariant` |
| `web` | The frontend, then one row per directory under its `src` |
| `client` | The shared TypeScript package in `appwire-client/typescript`, as the frontend's test run reaches it |
| `ios-kit` | The Swift sources of `ios/Packages/EvenerKit`, without the generated wire types |

The native app and the Swift screens in `EvenerUI` have no coverage number.
`ios-kit` needs a Mac with Xcode; elsewhere `make coverage` leaves its row out.

`scripts/coverage/coverage-areas.txt` assigns Go packages to areas. It leaves dev
tools, code generators and test helpers out, and `coverage.exclude` in the
frontend's `vite.config.ts` does the same there. A test in one Go module earns
credit for the code it reaches in another.

Statements are counted for Go, lines for `web`, `client` and `ios-kit`.

## A Coverage Number Is Two Tracks, Not One

The `tests` column is the ordinary test track: the `Test` and `Example`
functions `make test` runs. The `+fuzz` column adds the committed fuzz seeds,
replayed under `-tags evenerfuzz`. The rapid family is env-gated and part of
neither.

Read both before concluding a package is under-tested. Several packages keep
whole families of behavioural checks in `check*` functions that only a native
*program* fuzz target calls, such as `FuzzLaunchConfigBehaviorProgram`. The
gate's `-run '^(Test|Example)'` filter (`GATE_TEST_RUN` in
`scripts/lib/gate-surface-lib.sh`, generated from `internal/devtool/gatesurface`)
excludes every `FuzzXxx` name, so the `tests` column cannot see that work. The
test you were about to write may already exist there.

A fuzz target that replays a fixed matrix of production calls and discards the
results (`_ = f(x)`) earns lines only as EXECUTED: its oracle is a panic or a
`-race` failure, so it cannot fail on a wrong answer. Such targets do not belong
in the tree: a call site earns its coverage from a test that asserts a result
against an independently written literal, which is what turns EXECUTED into
TESTED. The floors in `scripts/coverage/coverage-floors.txt` are part of the
report, so deleting a replay target without a replacement assertion is a
legitimate way to lower one; lower the affected row by hand.

## When a Row Has No Number

A row prints a percentage only when every test it depends on finished and
passed. When a package fails, times out, does not build or writes no coverage,
the areas its module reaches print `not measured`, the log's path is on stderr,
and the command exits nonzero. The root module reaches every Go area, so a
failure there leaves no Go row standing.

## The Nightly Numbers

`.github/workflows/coverage.yml` measures `main` every night on Linux, which is
the reference: macOS reads a little differently. It prints the table in the
run's summary and posts the `tests` column as a commit status named `coverage`.
The status is always green, and an area whose tests failed reads `n/a`.

`make coverage-history` lists the recent nights. To measure a branch, for example
before and after a large test removal, start the workflow on it:

```sh
gh workflow run coverage.yml --ref <branch>
```

## Finding the Gaps

`make coverage-gaps` ranks one profile's uncovered statements by count. The
usage text in `scripts/coverage/coverage-gaps.sh` shows how to produce a profile
with the gate's own test selection.

## Targets

<!-- BEGIN GENERATED: make targets. Edit make/coverage.mk, then run `make generate`. -->
| Command | Summary | What it proves | Trigger | Requires | Fails when |
| --- | --- | --- | --- | --- | --- |
| `make coverage` | The repo's one coverage report, one row per area: agent, hub, CLI and server, llm, the small modules, web, the shared client and the iOS kit. | Statement coverage per area reached by the ordinary test track, with the deterministic fuzz-seed replay added in a second column, and line coverage for web, the shared client and the iOS kit. | Local/on-demand; a report, never a merge gate (heavier than make test). AREA="agent llm" to narrow; CHECK=1 to compare with the floors in scripts/coverage/coverage-floors.txt; BLESS=1 to raise them. | Deterministic; no provider calls. The iOS kit row needs a Mac with Xcode. The fuzz half replays committed seed corpora only (go test without -fuzz), never a search. | A row's tests failed, timed out or wrote no coverage: that row prints no percentage. Under CHECK=1, also when a row falls below its floor beyond the tolerance band. |

### Other targets

| Command | Summary |
| --- | --- |
| `make e2e-cover` | Measure end-to-end coverage of the real evener binary via `go build -cover` + GOCOVERDIR, unioned with the unit profile. EVENER_E2E_LIVE=1 additionally runs the live provider scripts. Local and on-demand, not a gate. |
| `make coverage-gaps` | Rank a coverage profile's uncovered statements by count, not percentage, so coverage work targets the largest real gaps. Takes a profile: `make coverage-gaps PROFILE=path/to.cov GAP_ARGS="--by file"`. |
| `make coverage-history` | List the numbers the nightly coverage workflow posted on main, newest first. Needs a signed-in gh; `make coverage-history RUNS=60` goes further back. |
<!-- END GENERATED -->
