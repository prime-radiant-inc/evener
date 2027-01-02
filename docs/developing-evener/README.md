# Developing Evener

Dev-facing docs for working on this repo: setup, environment, worktrees,
performance, naming, and the agent-run scenario harness, plus the `make`
gates themselves — building, testing, linting, coverage, and fuzzing.

For product intent and cross-component ownership, start with the
[product guide](../product/README.md) and [subsystem map](../product/subsystems.md).
Keep those references current when changing the behavior they describe.

- **[building.md](building.md)** — build, distribution, and install targets,
  and the frontend install prerequisite they share with the frontend test
  gates.
- **[testing.md](testing.md)** — the test reliability policy, the
  post-merge gate, the test-family targets, the gates that are not make
  targets, the lanes a pull request skips, and the CI cache budget.
- **[linting.md](linting.md)** — the static checks that gate merges without
  running tests: formatting, generated-output freshness, compile floors, and
  the repo secret scan.
- **[coverage.md](coverage.md)** — `make coverage` and its row per area, the
  nightly numbers, and what a number does and doesn't mean.
- **[fuzzing.md](fuzzing.md)** — the front door to evener's fuzzing toolkit:
  the `testing.F`/`rapid.Check` targets, coverage, gating, and regression
  promotion.
- **[design-system.md](design-system.md)** — how to use [Harbor](../web-ui/design-system.md)
  tokens and widgets in the hub, check the result and handle a missing widget.
- **[frontend-gates.md](frontend-gates.md):** running Biome and TypeScript
  gates safely, dependency preflights and symlinked `node_modules`, JavaScript
  toolchain version pins, and `@evener/appwire-client` package imports.
- **[web-testing.md](web-testing.md):** the web unit (Vitest) and Playwright
  E2E testing playbook: what to test, what not to overtest, how to run and
  debug `make test-web-browser`.
- **[pr-shepherding.md](pr-shepherding.md):** pre-PR skills, RoboRev review
  triage and evidence comments, merge-queue handling, and post-squash follow-up
  branching.
- **[system-prompting.md](system-prompting.md):** designing, gating,
  disclosing, and testing Evener's system prompt, tool surface, bundled
  skills, and runtime tool results.
- **[Doctor runbooks](doctor-runbooks.md)** — how the CLI and agent read
  saved records, run checks, and report incomplete evidence.
- **[environment.md](environment.md)** — every environment variable evener
  reads, keyed to the `envvars` package that's their source of truth.
- **[config-knobs.md](config-knobs.md)** — generated: every environment
  variable and `hub.toml` key with its default, doc row and consumer, so a
  knob nothing reads is visible.
- **[worktrees.md](worktrees.md)** — the `manage_worktree` tool and delegate
  worktree isolation: what a worktree is for here and how it's cleaned up.
- **[debugging.md](debugging.md)** — choose evidence for a symptom, test a
  suspected cause, and rebuild the affected clients and services.
- **[agentic-testing.md](agentic-testing.md)** — the practical guide for
  running a `test/scenarios/` card against a live `evener hub` + `evener`:
  hermetic workdirs, the setup checklist, and recipes for common scenario
  shapes.
- **[agent-test-serial-prefix.md](agent-test-serial-prefix.md)** — measured
  cost of the `agent` package's serial-prefix tests and why most of that
  time is stuck rather than parallelizable.
- **[performance-profiling.md](performance-profiling.md)** — measure round times,
  capture profiles, and compare heap growth across turns.
- **[memory-efficiency.md](memory-efficiency.md)** — how to bound retained
  heap, peak memory, and allocation churn: cache and queue budgets, reference
  versus payload retention, Go slice and conversion traps, web client
  lifetimes, and the measurement and review checklists.
- **[dev-checklist.md](dev-checklist.md)** — the manual checklist that runs
  against your own real dev hub and session history, not an isolated
  checkout; skip it when running the automated scenario sweep.
- **[issue-triage.md](issue-triage.md)** — how open GitHub issues are
  categorized, labeled, and ranked: the label vocabulary, the eval-only
  test, and the triage procedure.
- **[tutorial-tours.md](tutorial-tours.md)** — how the CLI and web tutorial
  screenshots are executed, retained, and reviewed as a proposed asset patch.
  The 24-row matrix excludes native, which remains deferred.
- [Writing and checking Evener documentation](documentation.md) explains
  where each topic belongs and how to verify it.
- [Website and publisher](../../docs-site/README.md) covers the publication
  manifest, links, Markdown exports, and the GitHub Pages workflow.
- **[conventions/](conventions/)** — naming conventions for serialized
  identifiers, working in the `go.work` multi-module workspace, running
  a fleet of agents against this repo without them stepping on each other, and
  where a fresh `context.Background()` is allowed.

## Documentation

The site tracks `main`. [The manifest](../../docs-site/publication.json) selects
product pages, guide chapters in `docs/`, `UPGRADING.md`, and references from
the built-in operating skill. Edit the source named there. The build replaces
`docs-site/.generated/`.

From the repository root, install the site dependencies and Chromium before
running the documentation gate. Never run `npm ci` through a symlinked
`docs-site/node_modules` shared by other worktrees.

```sh
npm --prefix docs-site ci
(cd docs-site && npx playwright install chromium)
make docs-check
```

The gate reuses a fresh, real install (or installs it if missing), runs
Chromium-dependent publisher tests, checks the publication manifest, links,
fragments, assets, and committed tutorial evidence, then builds the site. It is
part of `make merge-approval-gate`. CI runs the same build plus the tutorial
tours and browser checks in
`.github/workflows/docs.yml`.

To preview the site, see [docs-site/README.md](../../docs-site/README.md). Use one H1,
ordinary Markdown, and GFM tables for guide chapters. Resolve local links from
the source file. Links to unlisted source files take readers to the
public repository on GitHub.

## First contribution

Install the Go release named by the `toolchain` line in `go.work`, Node 26 or a
current Node 22 or 24 (the web unit tests need at least 22.22.2 or 24.15), npm,
Git, and Python 3 (`python3` on PATH). Start in an isolated checkout
so builds and installs do not disturb another contributor's worktree. For
example, from an existing clone:

```sh
git worktree add -b docs/my-first-change ../evener-docs main
cd ../evener-docs
make build-runtime
./evener --version
```

`make build-runtime` builds the web UI first, then the runtime and development
binaries; it may install frontend dependencies. See [Building](building.md) for
the build contract. Edit a canonical Markdown page under `docs/`, such as this
README, rather than a generated page under `docs-site/.generated/`. Then install
the documentation tools and check the edit:

```sh
npm --prefix docs-site ci
(cd docs-site && npx playwright install chromium)
make docs-check
```

If you change an AppWire catalog or a `##` make-target annotation, run
`make generate` and review the generated diff before committing it. Review your
own diff and run focused checks for the files you changed; [Testing](testing.md)
explains which checks apply. CI owns the full lint, test, browser, and build
gates. Open a review with the commands you ran and any checks you could not run.

Avoid AppWire protocol-version bumps for additive features. Optional fields and
new methods can stay on the current version when mixed peer generations remain
safe: older peers ignore new fields, and an unsupported new method fails without
changing existing behavior. Reserve a bump for breaking wire changes or required
behavior that mixed peers cannot provide safely; do not treat a catalog addition
alone as a reason to raise the version.

Import rule for the TypeScript trees: the web app imports the AppWire package by
name (`@evener/appwire-client`), never by path. `make lint-package-imports`
enforces it.

A Go string enum that clients must share joins the generated TypeScript and
Swift by adding a row to `StringEnums` in `internal/appwiregen/enums.go`: the
TypeScript generator emits its values as a runtime catalog and types every
field of that Go type by the derived union, and the Swift generator
(`internal/appwireswift`) emits an open enum. A Go string type that is a field
type and has typed constants becomes a Swift open enum without a row, and the
JSON description (`internal/appwireschema`) lists those constants as its known
values. Client limits that mirror a Go constant are pinned by a test
that reads the Go source (`appwire-client/typescript/wireLimits.test.ts`)
instead of being generated.

## Git hooks

`make hooks` sets `core.hooksPath=scripts/hooks` in the clone's shared git
config, so every worktree runs its own checkout's hooks. The one hook today is
`scripts/hooks/pre-commit`: it formats staged JavaScript, TypeScript, JSON, and
JSONC files in the two trees below and stages the results.

- `cmd/evener-hub/frontend/src` and `appwire-client/typescript` go through the
  frontend's Biome (`check --write` with the linter off, which also organizes
  imports). It runs from the frontend directory with that tree's config and
  pinned version, never from the repo root.
- Only staged files are touched, and a commit with nothing staged there costs
  nothing.
  A file with unstaged edits on top of its staged version is refused, because
  re-staging would sweep the edits into the commit.
- If a staged file needs formatting and the frontend lacks Biome, the hook
  stops the commit and prints the install command.
- It skips formatting during a merge commit, where the index holds changes
  from both sides. It only runs on branches that contain
  `scripts/hooks/`; on an older branch git finds no hooks directory and skips
  every hook without a message, so merge `origin/main` first.
- Even during a merge, the hook chains to a separate executable
  `.git/hooks/pre-commit` if present. `make hooks`
  refuses to run when another `core.hooksPath` is set or another hook is
  installed in `.git/hooks` besides `pre-commit` (excluding sample hooks).

The tests for both scripts are in [`hooks_test.go`](../../test/repo/hooks_test.go) (part of `make test`); `EVENER_HOOKS_REAL_BIOME=1 go test -run PreCommitHook ./test/repo` also runs the hook against the real frontend Biome.

## Targets

<!-- BEGIN GENERATED: make targets. Edit make/repo.mk, then run `make generate`. -->
| Command | Summary | What it proves | Trigger | Requires | Fails when |
| --- | --- | --- | --- | --- | --- |
| `make docs-check` | Build and validate the public documentation site. | Each guide chapter has one H1. The publisher checks local links in maintained Markdown, validates tutorial evidence, builds the site and demo, and checks rendered links, assets, and page and export membership. | Local pre-merge via make merge-approval-gate; CI's Documentation workflow runs the same check plus tutorial tours and browser checks. | Node 22, npm, Python 3, the docs-site and frontend installs (the site embeds a build of the browser workspace), and Playwright Chromium (install with `npm --prefix docs-site ci`, then `(cd docs-site && npx playwright install chromium)`). docs-site/node_modules must not be a symlink to another worktree's install. A real install newer than the lockfile is reused instead of reinstalled. | The publisher's tests fail, a manifest entry or link is invalid, a published asset or tutorial file is missing, or the build fails. Evidence whose relevant source bytes have changed warns rather than fails. |

### Other targets

| Command | Summary |
| --- | --- |
| `make tools` | Install the CI-pinned golangci-lint, gitleaks and shellcheck versions from .tool-versions, so a local make lint runs exactly what CI runs. |
| `make tools-golangci` | Install the CI-pinned golangci-lint version from .tool-versions. |
| `make tools-gitleaks` | Install the CI-pinned gitleaks version from .tool-versions. |
| `make tools-shellcheck` | Install the CI-pinned shellcheck version from .tool-versions. |
| `make hooks` | Install the checked-in git hooks (core.hooksPath=scripts/hooks): pre-commit formats staged TypeScript with each tree's own pinned Biome. |
| `make refresh-model-catalog` | Replace the embedded models.dev snapshot in llm/registry/data/ with the current upstream and run the converter tests and overlay report. |
| `make generate` | Regenerate the AppWire reference, TypeScript and Swift bindings, TypeScript reasoning effort data, Make target tables, configuration reference, and gate selection script. |
| `make clean` | Remove the built binaries from the repo root. |
| `make help` | Print every make target, grouped by family, with its one-line summary. |
<!-- END GENERATED -->
