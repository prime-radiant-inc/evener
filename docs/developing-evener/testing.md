# Testing

## Test Reliability Policy

The default test suite must be deterministic. Running `make test` or
`go test ./...` must not depend on provider credentials, model availability,
network access, quota, current model behavior, wall-clock timing outside the
process, or ambient developer machine state. For frontend unit and Playwright
E2E testing rules, see [web-testing.md](web-testing.md).

Use this boundary when adding or fixing tests:

- If the test verifies Evener plumbing, use a scripted provider at the LLM
  boundary and exercise the real Evener code below it. Examples: CLI flag/config
  wiring, appwire RPC, daemon input queues, session loops, tool execution,
  transcript writes, event emission, goal continuation routing, hook dispatch,
  and prompt composition.
- If the test verifies model behavior, keep it live. Examples: whether a
  specific model chooses a tool from a natural-language instruction, follows an
  output contract, supports a provider feature, honors a live API wire shape, or
  behaves well across multi-turn goal prompts.
- Live tests must be explicitly opt-in with a `EVENER_*_E2E=1` or
  `EVENER_LIVE_TESTS=1` style environment variable in addition to the provider
  credential. A provider key by itself must never make the default suite issue
  live requests.
- Default tests reach only this machine, whatever provider settings the
  environment holds. `internal/loopbackguard` holds these packages to it:
  `./agent`, `./cmd/evener`, `./cmd/evener/internal/launchcheck`, and
  `./cmd/evener-hub` with its `internal/hubcore` and `internal/fspaths`. Their
  run exits non-zero, although every test passed, when a request made through
  `http.DefaultTransport` or a clone of it goes anywhere but loopback. The guard
  does not see what a started process asks for; the end-to-end hub stack sends
  that to a proxy that refuses it, and fails the test. In any other package
  nothing checks, so give a test there a local server or a scripted provider.
- The guarded packages but `./agent` also clear Evener's configuration and the
  provider variables (`loopbackguard.HostConfigEnvVars`), and so does
  `TestInstallTarget` for the binary it installs. A test in `./agent` that
  depends on such a variable sets it. The hub packages and `TestInstallTarget`
  run what they start with `EVENER_OFFLINE=1`.
- The live opt-ins above keep the provider settings, and lift the guard and the
  end-to-end proxy.
- Do not use sleeps, polling races, or large string snapshots to prove behavior
  when a structured event, state field, file result, or fake transport script can
  prove the same contract.
- Do not mock Evener internals to make a test pass. Keep the fake boundary at an
  external dependency: LLM provider, network server, filesystem root, clock, or
  process launcher.
- When setup is shared, add cases to an existing test or table before adding a
  test function. A new function is for a code path no existing test reaches.

When a test needs a model, name that as the behavior under test and keep it out
of the default suite. When the model is only a way to drive Evener, replace it with
a scripted `llm.ProviderAdapter` response and assert the Evener side effects.

### Proportional Testing (Do Not Overtest)

Match test size to behavioral risk: cover a small bugfix or narrow branch with
a focused regression case.

- **Prefer one focused table-driven behavior test over copy-pasted functions.**
  When cases share setup and verify the same contract across inputs, extend an
  existing test or add rows to a table rather than duplicating the harness for
  each permutation.
- **Reuse existing fixtures and helpers.** Extend a package's shared builder or
  fixture helper (`<area>_helpers_test.go`) instead of cloning large JSON,
  transcript, or wire fixtures for a small bugfix.
- **Test production behavior.** Never test test-only helpers, mock internals,
  or guards-of-guards, and never widen production wire or config schemas solely
  to simplify test assertions.
- **Watch file growth early.** Keep test files well under the 2,500-line
  ceiling in [Test File Layout](#test-file-layout). The ~1,000-line pause
  check budgets a feature's total test lines across all of its test files, so
  scattering single scenarios across dozens of `*_test.go` files does not
  reset it. If a new feature's tests outgrow ~1,000 lines, pause and check for
  repeated harness setup, redundant permutations, or implementation-detail
  assertions before adding more cases (see
  [Deleting and Consolidating Tests](#deleting-and-consolidating-tests) when
  trimming overlap).
- **Apply the web playbook to frontend code.** For web unit (Vitest) and
  Playwright E2E proportionality and anti-overtesting rules, see
  [web-testing.md](web-testing.md).

### Prompt Prose Is Not a Test Oracle

Do not test system prompts, prompt sections, tool descriptions, or
model-facing prose by wording. Never pin prompt prose with whole-output golden
snapshots (`agenttest.CheckGolden` or `-update-prompt`), and never assert on
wording by presence, absence, substring, regex, token count, or clause order.
Both break on legitimate edits without proving behavior. Review prompt wording
in the diff instead.

Test prompt plumbing structurally:

- typed template inputs and gating predicates;
- section presence and omission by heading;
- advertised tool lists, schema properties, and enums;
- capability metadata and route or branch selection;
- structured event or data fields, wire request shape, and downstream side
  effects.

An opaque sentinel may prove that caller or task data crosses a plumbing
boundary, as long as it does not encode natural-language copy. Exact text
assertions belong only on machine or API contract tokens (a JSON field name,
enum value, error code, or CLI flag), checked through their structured form
whenever possible.

### Copy Is Not a Test Oracle

The same rule holds for every human-readable string, not only prompts: UI copy,
labels, empty-state and usage text, toast and error messages, log lines, and Go
error strings. A test that passes because a string came out the same as it went
in proves nothing and breaks on every wording change. Never write:

- an assertion that rendered or returned text equals, contains, or matches a
  hardcoded phrase (`findByText("Use: name command [args...]")`,
  `strings.Contains(err.Error(), "not found")`);
- an assertion that output equals a constant imported from the code under test
  (`findByText(USAGE_MESSAGE)`): the test only re-reads the source, so it
  cannot fail for a behavioral reason;
- a test whose whole claim is that some copy exists.

Assert what the copy is for instead:

- **Frontend:** that the state changed. A refusal raises `role="alert"`, the
  list did not grow, the request was never sent, focus moved, a control became
  disabled, a callback fired with the right structured value. Locate elements
  by role, and by accessible name only to pick the right control, never as the
  thing being verified. Use `data-testid` when no role and name is stable.
- **Go:** that the error is the right error. Match a sentinel with
  `errors.Is`, a type with `errors.As`, or a structured field or code, and
  assert the side effects that did or did not happen.

When the text really is the contract (an enum token, a wire field, a CLI flag,
a file format), assert it through its structured form, as above. When it is
copy a person reads, review it in the diff and test the behavior around it.

### Permission-Injection Tests Probe POSIX Enforcement

A test that injects a permission failure with `os.Chmod` or `os.Mkdir` mode
bits assumes the runtime honors them. Root, a Linux sandbox with
`CAP_DAC_OVERRIDE`, and some permissive FUSE or overlay mounts read and write
through a mode-`0000` path, so the test would take a branch the host never took
and fail as a false regression. Call
`testperm.RequireUnwritableDirEnforced(t)` for a write-denial injection and
`testperm.RequireUnreadablePathEnforced(t)` for a read or traverse-denial
injection (`cmd/evener-hub/internal/testperm`) before setting the mode. Each
helper performs the same access against a scratch file or directory and skips
the test with the euid when the host allowed it, so the test runs in full on an
ordinary unprivileged Linux or macOS host and skips cleanly where mode bits are
not enforced. A test that only inspects a mode value with `os.Stat().Mode()`
needs no probe.

## Flakes and Timeouts

Two rules.

**A flake that repeats gets a root-cause fix.** A fix is warranted when the test
fails again on rerun, fails on an idle host, or recurs across independent runs,
even in code you don't own. "Pre-existing" and "another
session's area" are not exemptions; a deferred flake gets re-triaged at full cost
by every session that hits it, and it poisons every run's signal in between. The
fix must address the mechanism, not the symptom: it removes the test's
dependence on wall-clock time or ordering. A test also never asserts elapsed
wall-clock time as its oracle: elapsed time measures the host and its load,
not the code, so the assertion cannot fail for the reason the test exists.
Replace a measured wait with a deterministic signal — a fake clock, an
injected command or binary, a scripted provider, an operation count. Honest
irreproducibility after serious looped effort is reportable, but only with
mechanism analysis, not a shrug.

A failure seen once on a loaded host or runner is recorded on the existing issue
for that test, when a search finds one. By itself it is no reason for a fix PR.
A failure that exposes a race in the product is a product bug and gets fixed,
whatever the host load.

A batch of vitest or `make test-web` failures that changes identity between
runs — each suspect passing alone, the scanned input unchanged — is load,
not regression. Rerun the failing files in isolation and against a clean
base checkout before chasing them as defects. Concurrent edits are a second
class of the same symptom: a vitest run reads and transforms each source
file once, so a file captured between two writes fails differently from the
settled state. Check `git status --porcelain` against the failing set's
surface and rerun after the edits settle. A failure that passes in
isolation is a race symptom first and a regression second.

**Never widen or hardcode a timeout to absorb awaitable work.** A widened
deadline hides a guess that re-flakes as the suite grows, and it converts real
failures into timeout mysteries. The preference hierarchy:

1. Await the actual async completion: the import promise, event, callback,
   channel, or process exit.
2. Condition-watching (`findBy`/`waitFor`/poll-until) only where no awaitable
   completion exists; any ceiling there is a tripwire bound, never the
   mechanism.
3. Never fixed sleeps, fixed flush counts, or widened deadlines to paper over
   load-dependent work. Where pacing itself is under test, use the codebase's
   clock abstraction.

A test binary's own `-timeout` (ten minutes by default, under the shard runners
too) is a tripwire of the same kind: when it fires it names the tests still
running. Raising it so a slow test fits is the widening this rule forbids.

An existing assertion, timeout or budget is a contract, not an obstacle. A
change that conflicts with one stops and surfaces the conflict — the
assertion's source lines and the evidence — rather than weakening, widening
or redefining it; every check stays at least as strict as it was. An
assertion is replaced only by an explicit, precisely scoped supersession
that says exactly what replaces it, never as a side effect of a repair.

For a helper process, the await is a pipe on `exec.Cmd.ExtraFiles`: the child
writes a milestone line after its file barrier exists, and the parent blocks on
the read. EOF means the child died before signaling, which is the failure to
report. The file stays as an ordering witness for other assertions; the parent
never polls it against a deadline.

Every flake family root-caused here (a vite-cache digest, an auth stopwatch, a
composer projection refresh) was an awaitable completion nobody was awaiting.

### Waiting in Go tests

Pick the first of these that fits:

1. **Await the completion.** Block on the channel, callback, process exit or
   milestone pipe that says the work is done.
2. **Run the test under `testing/synctest`** when everything it waits on lives
   in the test process: goroutines, timers, tickers, in-memory pipes. Inside
   the bubble the clock is fake, so a `time.Sleep` or a timeout costs nothing
   and fires exactly, and `synctest.Wait` returns once every goroutine in the
   bubble is blocked.
3. **Poll with `internal/testwait`** when the test drives something a bubble
   cannot hold: a real subprocess, a socket, a file another process writes.
   `testwait.Until(t, "what you are waiting for", cond)` polls `cond` until it
   holds. `testwait.UntilSeen` takes a check that also returns what it saw, so
   a hang fails as "still waiting for X (last seen: Y)". Neither takes a
   timeout argument: one shared 30s ceiling bounds every wait, about ten
   times the 3s per-test ceiling the timing ratchet holds tests to, so only a
   stall far beyond observed load reaches it and a broken wait fails within
   30s. When the test binary's own deadline (`go test -timeout`) is nearer,
   the helper gives up a few seconds before it, so the failure names the
   condition instead of arriving as a goroutine dump. Do not write a package-local poll
   loop or a helper with its own timeout; use this one. It lives in the root
   module, so the root and `agent` modules can import it; `llm`, `auth` and
   the other leaf modules cannot without a new module edge.

Never use a fixed `time.Sleep` to wait for work to happen. Wait on the
condition the work changes with `testwait.Until`, or run the test under
`testing/synctest` so a sleep advances a fake clock.

## Agent Tests Run in Parallel by Default

A top-level Go test without `t.Parallel()` runs alone, one at a time, and a
mostly serial agent package dominates the `-race` lane. Start every agent test
with `t.Parallel()` unless it reaches process-wide state: the environment or
working directory, the default logger, a global test setter (`Set…ForTesting`),
or a package-level variable it changes (a seam, an override stack, a hook),
directly or through a helper. Such a test stays serial, and says why in a comment
when the reason is not visible in its own body (`Not parallel:
shortenCloseCascadeBudget pushes the package-wide budget`).

No lint enforces this: without type and pointer analysis a checker cannot prove a
test leaves shared state alone, and one that guesses would ask for `t.Parallel()`
on tests that race. The `-race` lane catches a parallel test that races on
memory; a parallel test that changes shared behavior (an override stack, a global
hook) shows up as a flake instead, so a change that makes tests parallel is
checked for exactly that before it merges.

## Destructive Operations and the Tooling Test Estate

Four standing rules for the shell tooling's tests.

**No recursive delete takes an argument a caller could clobber.** Scratch is
minted by `scratch_dir <var> <prefix>` and reclaimed by the no-argument
`scratch_rm` (scripts/lib/scratch-lib.sh); a delete that cannot be handed a path
cannot be handed the wrong one. A second sanctioned pattern serves the runners
that keep scratch on failure or reclaim it across runs: the directory is named
`<prefix>.$$`, the trap is armed before `mkdir` so a signal in the window
abandons nothing, and the next run reclaims leftovers whose pid suffix no longer
answers `kill -0` (scripts/lib/covscratch-lib.sh). Every remaining variable-fed
recursive delete in the repository's shell (scripts/ and the repo-root
install.sh) lives on the count-pinned list of `make lint-repo-audit`'s
`script-recursive-delete` check (`recursiveDeleteAllowedLines` in
internal/devtool/repoaudit) with the reason it is allowed to exist. The list grows only with an
explicitly reviewed reason and shrinks as scripts convert or retire.

Two parts of the rule the audit cannot hold. Its scan is textual, so `find -exec
rm -rf {} +` and `xargs -I{} rm -rf {}` both read as deletes of the literal `{}`
placeholder rather than a variable, and slip through. A recursive delete piped a
path with no placeholder at all (the ordinary `| xargs rm -rf` shape, or a delete
split across a backslash-newline continuation) is refused outright: the predicate
cannot tell what it deletes. And the count pin stops a file gaining an *extra*
variable-fed delete and fails a listed file whose lines went away, but it cannot
see one blessed delete being swapped for a different one inside an already-listed
file. Read the deletes in any diff that touches a listed file.

**Hazards are banned by construction and enforced statically, never proven by
firing live weapons.** A test never contains a live destructive command, even one
asserted to be unreachable. To prove a guard stops before a delete, put a marker
line where the delete would be and assert the marker is never reached. Fixtures
aim at seeded decoy directories, never at `/`, `$HOME`, or anything a person
would miss. Where deletion itself is the behaviour under test, the delete targets
fixture-owned paths and sits on the audit's count-pinned list with that reason.

**Test depth caps at one meta-level.** A tool gets a direct test; the shared
libraries under it get one direct test file each; nothing tests the tests. A
library property is proven once, directly. That every consumer goes through the
library is a static audit's job, not a reason to re-run consumers under
sabotage.

**A test of dev tooling earns its keep by pinning outcomes of a tool the gate or
CI depends on.** Outcomes are exit codes, summaries, refusals, and file effects;
the argv a script hands a faked binary is an implementation restated, and
asserting on it is testing the mock. Faking the toolchain to test a script is
banned outright: a tool that can only be tested by faking `go`, `gh`, or its
sibling tools on PATH has outgrown shell, and the move is the port (the
dev-tooling spec's port-on-touch trigger), never a fixture harness built around
the fake. Feeding a data seam fixture input (the registry listing fuzz-bisect's
and fuzz-oracle-audit's real behavior stub while the git history, replays, and
verdicts stay real) is not a faked toolchain. Hand-run conveniences fail loudly
in front of whoever ran them and need no automated suite. Tooling that
accumulates real logic belongs in Go under `go test`; shell stays for glue.

## Gates that need more than a table row

Every gate that is a make target is documented in the generated target table of
the doc that owns its family: [Targets](#targets) below for the test family, and
[building.md](building.md), [linting.md](linting.md), [coverage.md](coverage.md)
and [fuzzing.md](fuzzing.md) for the rest. Those tables are generated from the
`##` annotations above each rule in `make/*.mk`, and `make lint` fails if a
committed table has drifted from them.

The gates below are written out here because a table row cannot carry them:
environment opt-ins, work this repository does not own, and `ROOT_FULL=1 make
test`, which is the `test` target under an environment override.
`scripts/web/web-preflight.sh` is listed so a reader hunting for it among the
gates is told where its row lives. Test assertions stay deterministic when the
live opt-ins are unset, and dependency installation, disk capacity, browser
availability, and CI tool setup are explicit prerequisites rather than
assumptions.

### `scripts/web/web-preflight.sh`

A setup prerequisite for the web, build, browser, and lint gates rather than a
gate in its own right: `make web-preflight` runs it directly, and `make
build-web`, `make test-web`, and `make test-web-browser` all reach it. The
frontend lint script runs from `make test-web`, so that is the gate that
reaches it, not `make lint`.

What it proves, what it may run, and how it fails live in the `make
web-preflight` row of [building.md's target table](building.md#targets). That row
is generated from the annotation above the rule and gated for staleness by `make
lint`; a copy of those cells here would drift the first time the annotation
changed. Managing a shared install across worktrees belongs to the worktree and
frontend tooling, outside Evener.

### `ROOT_FULL=1 make test`

The default non-fuzz surface: the whole root suite except the hub's
runner-bound integration tests, every non-root module, and the frontend.
`ROOT_FULL=1` removes root's ordinary `-short` mode while retaining the
non-fuzz `Test`/`Example` name filter and the explicit fuzz-owned exclusions.
The hub integration tests are the one deliberate exception: the gate skips the
members of `GATE_HUB_INTEGRATION_RUN`, and `make test-hub-integration` runs
them outside the timing ratchet.

Run it locally pre-merge and post-merge; `make merge-approval-gate` runs it as
its third phase and `make test-hub-integration` after the timing check. The
required CI equivalents are `ROOT_FULL=1 WEB=0 make test` plus the
`hub-integration` job, because the web job owns `make test-web` and the
deterministic Go jobs must not duplicate it.

Requirements are the same as `make test`. `ROOT_FULL=1` enables no provider and
no fuzz search. Any root or module failure is nonzero, and live tests stay
explicitly skipped unless their own opt-in is set.

### Opt-in MCP and provider smoke tests

The maintained live selectors are MCP's `TestRealMCP_` in
`agent/internal/mcp` and `TestIntegration_` in the `llm` module root. Check that
each selector lists tests before opting in; an empty list proves nothing:

~~~sh
go list ./agent/internal/mcp
go test ./agent/internal/mcp -list 'TestRealMCP_'
go list ./llm
go test ./llm -list 'TestIntegration_'

# Run only with the corresponding tool or provider credentials and network:
EVENER_MCP_E2E=1 go test ./agent/internal/mcp -run 'TestRealMCP_' -count=1 -v
EVENER_LIVE_TESTS=1 go test ./llm -run 'TestIntegration_' -count=1 -v
~~~

MCP requires `npx` and may fetch `@modelcontextprotocol/server-everything`;
it accepts `EVENER_MCP_E2E=1` or `EVENER_LIVE_TESTS=1`. The `llm` smoke tests
require `EVENER_LIVE_TESTS=1`, network and at least one applicable credential:
`OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`/`GOOGLE_API_KEY`, or
`MINIMAX_API_KEY` for text; image cases also accept `OPENROUTER_API_KEY`.
The tests run every configured provider, not just one selected by the command.
A key alone never enables live requests. Without the opt-in they skip; without
credentials an opted-in smoke run also skips rather than proving an API works.
See [MCP Server E2E](#mcp-server-e2e) and the declarations in
`llm/integration_smoke_test.go` for the individual cases.

### `EVENER_TMPDIR_PRIVDROP_E2E=1` — a host privilege-drop check

Not a provider suite. It proves that a child which becomes another uid can create
temp files in the session temp container `TMPDIR` names: a private `0700` scratch
exported as `TMPDIR` is unwritable for such a child. It needs a real
world-usable host temp, the external `mktemp`, and a `sudo` that may drop to
`nobody`, so it is an explicit opt-in and never runs in default CI. Without the
opt-in the property is still covered deterministically by the container and leaf
mode assertions in `agent/sandbox` and `agent/execenv`.

~~~sh
EVENER_TMPDIR_PRIVDROP_E2E=1 go test ./agent/sandbox -run TestSessionTmpPrivilegeDropE2E -count=1 -v
~~~

### Live multi-host checks (`EVENER_SSH_E2E*`)

These opt-in checks drive a throwaway loopback hub's own AppWire client against a
real remote host, or against a disposable Docker container for the container
checks. Each test's doc comment states its mechanism and what its assertions
prove; this section states what a person running one needs. They share one
contract:

- Every one needs `EVENER_SSH_E2E=1` and skips under `-short`. The host-backed
  ones also need `EVENER_SSH_E2E_HOST`, the host's ssh destination (an
  `ssh_config` alias or `user@host`). `EVENER_SSH_E2E_USER` optionally sets the
  entry's ssh user, and `EVENER_SSH_E2E_EVENER_PATH` overrides the host's evener
  path (default `~/.local/bin/evener`).
- The host must be disposable, reachable over non-interactive ssh (`ssh -T -o
  BatchMode=yes`), and a supported target (`linux/amd64` or `darwin/arm64`). Use
  an unmanaged host: the bootstrap selects evener hub launchd/systemd units by
  name, without matching the private config or port, so a loaded unit on a
  managed host can start or restart the regular hub.
- Every check except attach is its own opt-in because it writes to the host.
  Isolation differs by check:
  - Deploy, container, push and UI run a private hub from a run-unique directory
    they create on the host and remove when they finish. Deploy, and the
    container pipeline check against an external host, remove it only after
    proving shutdown: an unproved shutdown fails the check and leaves the
    directory. Push and UI stop the listener and remove the directory in separate
    cleanups, so an unproved shutdown does not retain it.
  - Deploy hashes the host's real install (`~/.local/bin/evener`) before and
    after and fails if it changed. Push and UI hash that install and the real
    `~/.config/evener/credentials.toml` and fail if either appeared or changed. A
    failed hash probe cannot establish absence.
  - The session check runs no private hub. It starts a session on the host's own
    hub, so it uses the host's real provider configuration, credentials and state
    root, and the session record survives the run. Only its working directory is
    run-unique.
- Where a check expects a host build already installed, install one matching
  the controller's build: a plain `go build` of `./cmd/evener/` (reporting `dev`),
  or both stamped with the same `-ldflags`. The deploy checks cross-compile the
  tree under test; they need a **clean** checkout (the build identity is stamped
  from `HEAD`; a dirty tree skips) and the embedded web UI built (`make
  build-web`). Each test's doc comment states its exact prerequisites.

| Opt-in (besides `EVENER_SSH_E2E=1`) | Test | What it proves |
| --- | --- | --- |
| none (also needs `EVENER_SSH_E2E_REMOTE_DIR`) | `TestHostAddAttachForwardedDiscoveryE2E` | Add, attach, and a spawn-form discovery call go through `evener/host/request` and are answered only by the attached remote hub. |
| `EVENER_SSH_E2E_DEPLOY=1` | `TestHostDeployNoEvenerE2E` | A host with no `evener` is given one by the controller (`-build-source` and `-deploy-binary`), attaches, and reports the controller's `buildinfo.Version()`; forwarded slash catalogs follow project switches without leaking entries. |
| `EVENER_SSH_E2E_DEPLOY=1` and `EVENER_SSH_E2E_CONTAINER=1` | `TestHostDeployPipelineContainerE2E` | The add, attach, plan, deploy, restart, operations wire path against a Docker container host: operation lifecycle, single-use confirmation token, host-side process replacement, and `launch-check` reporting the controller's build. |
| the same two | `TestHostCompatibleConnectContainerE2E` | Connecting a remote hub with a different build stamp and the same AppWire protocol deploys nothing and leaves the remote binary and process untouched. Never uses `EVENER_SSH_E2E_HOST`. |
| `EVENER_SSH_E2E_PUSH=1` | `TestHostPushCredentialsDisposableHostE2E` | The controller's credentials store reaches the host's own store through `evener/auth/apiKey/conditionalSet`. |
| `EVENER_SSH_E2E_SESSION=1` | `TestHostSpawnSessionE2E` | A session the controller asks for is spawned and served by the host's hub from the host's own configuration, shows in the controller's fleet, and stops in band through the controller. |

~~~sh
EVENER_SSH_E2E=1 EVENER_SSH_E2E_HOST=paradise-park \
  EVENER_SSH_E2E_REMOTE_DIR=/srv/remote-only \
  go test ./cmd/evener-hub/ -run TestHostAddAttachForwardedDiscoveryE2E -count=1 -v

EVENER_SSH_E2E=1 EVENER_SSH_E2E_HOST=paradise-park EVENER_SSH_E2E_DEPLOY=1 \
  go test ./cmd/evener-hub/ -run 'TestHostDeployNoEvenerE2E' -count=1 -v

EVENER_SSH_E2E=1 EVENER_SSH_E2E_DEPLOY=1 EVENER_SSH_E2E_CONTAINER=1 \
  go test ./cmd/evener-hub/ -run 'TestHostDeployPipelineContainerE2E' -count=1 -v

EVENER_SSH_E2E=1 EVENER_SSH_E2E_DEPLOY=1 EVENER_SSH_E2E_CONTAINER=1 \
  go test ./cmd/evener-hub -run '^TestHostCompatibleConnectContainerE2E$' -count=1 -v

EVENER_SSH_E2E=1 EVENER_SSH_E2E_HOST=paradise-park EVENER_SSH_E2E_PUSH=1 \
  go test ./cmd/evener-hub/ -run 'TestHostPushCredentialsDisposableHostE2E' -count=1 -v

EVENER_SSH_E2E=1 EVENER_SSH_E2E_HOST=paradise-park EVENER_SSH_E2E_SESSION=1 \
  go test ./cmd/evener-hub/ -run 'TestHostSpawnSessionE2E' -count=1 -v
~~~

What each check needs beyond the shared contract:

- **Attach.** `EVENER_SSH_E2E_REMOTE_DIR` names a directory that exists on the host
  and not on the controller, holding at least one visible child entry. The check
  forwards `evener/paths/complete` for it and requires the host's entries back,
  then asks the controller the same prefix directly and requires none. A path both
  machines share (like `/opt/homebrew` when the controller is also a Mac) fails
  the direct half, and the controller's `$HOME` is exactly wrong. Verify it first:
  `ssh HOST '[ -d /srv/remote-only ] && ls -A /srv/remote-only'` and `test ! -e
  /srv/remote-only` locally. The host needs a matching build installed. On a fresh
  host create `~/.local/bin`, `scp` the build, and on macOS re-sign it ad hoc
  (`codesign --force --sign - ~/.local/bin/evener`) or the loader kills the
  unsigned arm64 copy.
- **Deploy.** The host's filesystem must be separate from the controller's;
  localhost cannot satisfy the host-only path checks or the direct-controller
  negative control. The check writes under the host's `/tmp` and binds loopback
  ports `19180`/`19181`.
- **Container.** Docker with a reachable local daemon (a `DOCKER_HOST` or docker
  context naming a non-local daemon skips, because sshd is published on the
  controller's `127.0.0.1`) and the `linux/amd64` target. The check caches the
  image `evener-e2e-ssh:local` (`docker rmi evener-e2e-ssh:local` removes it) and
  removes its container when the run finishes. A per-run `ssh` shim first on
  `PATH` hands the per-run `ssh_config` to exactly the container alias's
  invocations, because OpenSSH resolves its user config from the passwd-database
  home and not `$HOME`. `EVENER_SSH_E2E_HOST` redirects the pipeline check to an
  existing host. The compatible-connect check verifies its container's isolation
  (private process namespace, unprivileged, no host network/IPC, no mounts or
  host sockets) before Connect; a skip leaves the journey unverified, so also run
  the pipeline check from a clean checkout with no host override.
- **Push.** The host's private config lives in `evener-push-e2e-<run>` under its
  `HOME`, with `XDG_CONFIG_HOME` pointed into it: the hub config schema has no
  credential-path field, so a private `hub.toml` alone would redirect state but
  not the credential file. It launches a cross-compiled build of this checkout,
  since a host hub built from older main answers the conditional set with "method
  not found". `EVENER_SSH_E2E_PUSH_GUARD_DISPOSABLE=1` points the non-mutation
  guard at the disposable store so the push's own write trips it, showing the
  guard can fail.
- **Session.** The host must carry a matching evener build at
  `EVENER_SSH_E2E_EVENER_PATH` and its own launch configuration must resolve a
  model (a `model` in its `launch.toml`, or its provider environment); a host that
  cannot resolve one refuses the spawn, which is the failure this check surfaces.
  No turn runs, but resolving the spawn makes the host enumerate its models
  through each configured provider's endpoint, so the host's credentials, network
  and quota must be healthy. The session runs in
  `$HOME/evener-session-e2e-<pid>-<timestamp>`. A session that could not be
  stopped, or a start that returned no usable ref, leaves that directory in place
  and the failure names where to look; the session record the host keeps in its
  state root always survives, since `thread/shutdown` stops the daemon without
  deleting the session.

### Live service coverage and host sandbox parity

~~~sh
EVENER_E2E_LIVE=1 scripts/coverage/e2e-cover.sh --merge-unit
EVENER_SEATBELT_LIVE=1 go test ./agent/sandbox/ -run TestSeatbeltLive -count=1 -v
~~~

These exercise real binaries and services, or the host Seatbelt backend, beyond
what deterministic unit coverage reaches. Both are manual and platform-specific,
and neither is required CI. The first needs provider and network services for the
live scenario scripts; the second needs macOS Seatbelt.

`EVENER_E2E_LIVE` is not a correctness gate, because the coverage script
intentionally continues past a failing scenario. A missing platform or service is
a limitation; a live scenario failure has to be read out of the script's output
rather than treated as coverage success.

### Launcher health checks, managed-service restart, and SDD/Kata semantics

Operational and external workflow, owned by the launcher, the worktree manager,
or the SDD/Kata tooling. None of it is a gate proof this repository owns (none
appears in its Makefile or workflows) and none belongs in Evener CI: do not add
these checks here, and do not write anything that silently implies Evener runs
them.

## Post-Merge Gate

Run the canonical local gate from the repository root:

~~~sh
make merge-approval-gate
~~~

For diagnosis and evidence, that target expands serially to:

~~~sh
make lint
make build
ROOT_FULL=1 make test
~~~

Live/e2e tests police their own requirements: the cmd/evener-hub `TestE2E_*`
family calls `internal/e2ecap`'s `RequireLoopbackBind`/`RequireProcessInspect`,
which probe the capability at test time and `t.Skip` with the probe's reason when
the host lacks it. On an unrestricted host nothing skips; on a sandboxed host the
infeasible tests skip individually instead of failing into a denied bind.

`ROOT_FULL=1` removes root's ordinary `-short` mode while retaining the non-fuzz
`Test`/`Example` name filter. The runner excludes the explicitly fuzz-owned
sanity functions; their deterministic replay, and all other fuzz coverage, is
owned and run by `make fuzz`. Ordinary `make test` keeps the root wave in short
mode unless `ROOT_FULL=1` is set.

The gate scripts pass `-count=1` deliberately (`scripts/gate/run-module-tests.sh`
behind `make test`, plus the timing, fuzz and coverage scripts): a gate's evidence
is fresh execution, and Go's per-package test cache would otherwise replay a
previous result. A new *local* convenience target must not copy that flag:
`-count=1` throws the cache away and turns every warm re-run into a full run.
The test cache is Go's only changed-only mechanism (there is no `--changed`
flag), and it invalidates a package on any input change, `testdata` fixtures
included. Caching and scope solve different halves of local latency, too: a
fully cached run still loads its packages and validates their cache entries
(a cached package's result is replayed without running its test binary), so a
warm run of a broad scope stays slow; a cache miss adds the compile, link and
execution costs on top. Measure both halves before concluding which one a
slowness comes from.

`-count=N` repeats every test in the package inside one test binary, so a
package's wall time multiplies by N while one `-test.timeout` covers the whole
process. `cmd/evener-hub` takes 205-234s per iteration under `-race` (the
#1326 report), so `-count=2` is a 7-8 minute run before any host load; when
the addition or the load pushes it past the default ten minutes it dies with
a goroutine dump and no assertion failure, which reads as a hang (#1326)
while the package was still executing tests. Pass `-timeout` whenever you ask
for repeats.

CI splits its long lanes over runners, so the gate takes as long as its slowest
part rather than its slowest lane. Each split lane is one matrix job, and a
required aggregate job passes only when every part does:

| required job | lanes | parts |
| --- | --- | --- |
| `web` | `web-unit` (`make test-web WEB_PART=`) | `checks` (typecheck, lint and the script tests) and `k/5`, vitest's own shards |
| | `web-browser` (`make test-web-browser`) | |
| `tests` | `tests-parts` (`ROOT_FULL=1 WEB=0 make test TEST_SCOPE=root TEST_ROOT_PART=`) | `hub-1/2`, `hub-2/2`, `cli`, `repo`, `index`, `internal`, `rest` |
| | `tests-parts` (`TEST_SCOPE=agent TEST_AGENT_PART=`) | `agent-1`, `agent-2` |
| | `tests-parts` (`TEST_SCOPE=nonroot TEST_AGENT_PART=subpackages`) | `nonroot-rest` (the agent module's subpackages and every other module) |
| | `hub-integration` (`make test-hub-integration`) | |
| `race-root` | `race-root-parts` (`make test-race RACE_SCOPE=root RACE_ROOT_PART=`) | `hub-1/4` to `hub-4/4`, `cli`, `repo`, `index`, `internal`, `rest` |
| `race-modules` | `race-module-shards` (`make test-race RACE_SCOPE=agent RACE_AGENT_PART=`) | `1/3` to `3/3`, `subpackages` |
| | `race-module-shards` (`RACE_SCOPE=nonagent`) | |

The native gate runs as `make test-native-checks` and two shards of `make
test-native-unit`. `static-build` runs as the build, the vet and the
`GOOS=windows` vet, `lint-golangci` as three package sets for each of its host
and darwin passes ([CI module concurrency](linting.md#ci-module-concurrency)),
`lint-tagged` as one job per build tag and one for the `evenerfuzz` tag's
Windows vet, and `fuzz` as the agent module and every other one (`make fuzz
FUZZ_PART=`). `web` and `tests` also need `timing-budget`, which adds up the
timing rows of every part and checks them (see [The Test Timing
Ratchet](#the-test-timing-ratchet)). `WEB=0` keeps frontend tests from being
duplicated.

The parts of a lane run each of its tests once. `ci_lane_parts_test.go` runs
every cell's own CI step against a stand-in for the test runner and checks that
the selections add up to the whole; the runners' tests, and the frontend's
`scripts/vitest-shards.test.mjs` for vitest's own shards, check that a selection
runs what it names. A lane with one more part needs the matrix cell, the part
count its step passes, and the cell's entry in `cmd/evener-cilanes/reach/lanes.go`.

Every CI job carries a `timeout-minutes` of about three times its slowest green
run, never under twenty minutes, so a hang ends in tens of minutes rather than
at the hosted runner's six-hour limit. Each bound leaves room for a lane's own
test timeout to fire first and name the hung test. The failed-log artifact steps
run when a job fails or is cancelled, which is how a job stopped at its time
limit can end, so a hang still leaves its logs.

`make test` runs three packages as cost-balanced shards: the agent module,
`cmd/evener-hub`, and `cmd/evener`. Its test runner invokes the development
tooling's `agent-shards`, `hub-shards`, and `cli-shards` commands
(`cmd/evener-dev/agentshards.go`; the gate's `ROOT_SHARDED` table). Each is one
binary of hundreds to thousands of mostly serial tests, so splitting it across
processes bounds its wall time. A shard's `-test.run` arrives through
`EVENER_SHARD_RUN_FILE`, which the package's TestMain applies with
`shardrun.ConfigureRunFile` and then unsets, so a test that re-execs its own
binary as a helper keeps its explicit `-test.run`. `AGENT_SHARDS=0`,
`HUB_SHARDS=0` and `CLI_SHARDS=0` fall back to one `go test`.

A lane's parts are toggles on the same runner. `HUB_SHARDS`, `CLI_SHARDS` and
`AGENT_SHARDS` set to `elsewhere` leave that package out of the run because
another job runs it. `ROOT_REST` says which packages the root `go test` runs
besides them: `1` all of them, `repo` only the repository's own test package,
`index` only `internal/transcriptindex`, `internal` the other packages under
`internal/`, `others` the remainder, `0` none
(scripts/lib/gate-root-shards.sh); `AGENT_REST=0` skips the agent module's
unsharded subpackages the same way.
`TEST_ROOT_PART`, `RACE_ROOT_PART` and `RACE_AGENT_PART` set them; left at
`all`, `make test` and `make test-race` run everything.

`<PREFIX>_SHARD_PART=k/m` splits a sharded package itself: every runner packs the
same shards and runs every m-th one, starting at shard k-1, so the parts together
run each test once. A part needs `<PREFIX>_SHARD_NO_SURVEY=1`, because a survey is
per-runner cache state and two runners packing from different surveys would run
some tests twice and others never. All parts must agree on
`<PREFIX>_SHARD_COUNT` too: a different count is a different packing.

A shard runner applies a skip pattern with no `/` level itself, by leaving
the matching tests out of the shards, and hands the shard binaries no
`-test.skip`. Go's test binary caches one compiled pattern, so a binary given
both a shard's thousand-name `-test.run` and a `-test.skip` recompiles the run
pattern for every test and subtest, under a lock its parallel tests share.
Under `-race` that made the agent shards two to three times slower. A skip that
names a subtest level still reaches the binary and pays that cost.

Every `scripts/gate/run-module-tests.sh` run (`make test`, `make test-race`)
that reaches its module waves ends with a phase summary, green or red, because
a green run deletes its module logs and CI keeps only this output. Each line is
`TIME  <label>:<phase> <seconds>s`:

- `gate:check-flags`, `gate:wave1`, `gate:wave2`: the flag validation and each
  module wave's wall time.
- `<label>:build`, `list`, `plan`, `shards`: a shard runner's (`agent`, `hub`,
  `cli`) test-binary compile, test listing, survey and packing, and shard
  phase. The `shards` line also lists each shard's own wall time as
  `<shard>:<seconds>s`. The hub runner adds `hub:live-stack` and the agent
  runner `agent:static-bin`, their prebuilds of `./cmd/evener`: one build for
  every shard process whose tests run that binary.
- `agent:runner-build`, `agent:runner`: building the agent shard runner and its
  whole run, so runner overhead outside the phases above shows as the
  difference.
- `agent:list-flags`, `agent:enumeration`, `agent:subpkgs`: the agent module's
  package enumeration and its unsharded subpackages, compile included.
  `root:list-flags` and `root:enumeration` time the root module's enumeration.

Under bash 5 the gate's own phases are timed to the hundredth of a second; under
macOS's bash 3.2 they are whole seconds, printed as `N.00s`.

A sharded package runs under the same test timeout an unsharded one does. `go
test` gives each package's test binary a ten-minute `-timeout` by default, but
the shard runner builds the binary once with `go test -c` and runs it itself,
and a compiled binary's `-test.timeout` defaults to none. So the runner passes
one to the survey and to every shard: the caller's `-timeout` when the caller
gave one, ten minutes otherwise. The timeout is a tripwire, not a budget: a test
that never returns makes its binary panic with the names of the tests still
running, the shard fails, and the failure replay (or the survey's excerpt, which
keeps the whole running-tests list) names the hung test. Without one, a hung
test holds its lane until the CI job's limit and leaves no name behind. Do not
lower it to police speed; the timing ratchet does that.

A TestMain that dropped the run-file call would still pass, with every shard
running the whole package; one that made the call before `flag.Parse` would let
any `-test.run` on the command line override the file. So each sharded package
pins the wiring with a one-line test,
`shardrun.RequireTestMainAppliesRunFile(t)`, which re-execs the binary with
`-test.run=^$` on the command line and a run file naming only that test, and
fails unless exactly that test ran. A newly sharded package adds the same test.

The `make test` runner gives every Go module and frontend stream a distinct
private `HOME` plus temporary and XDG roots beneath its per-run log directory.
For Go streams, the runner copies ambient GOENV settings into that owned root and
preserves configured or platform-default GOPATH/GOCACHE locations so reusable
module and build caches stay warm. Frontend commands disable Node's automatic
compile cache. After every child process exits successfully, a green run removes
the complete per-run directory and its process-lifetime scratch. This cleanup is
not a session-end policy: it does not delete scratch that a resumable live
application still owns. A failed or interrupted run retains the directory and
prints its path so the evidence remains. Standard reusable caches outside the
owned roots are audited separately rather than claimed as temporary cleanup.

That per-run directory lives in RAM when the host offers it: the runner mints it
under `/dev/shm` when that is a writable directory with at least
`GATE_SCRATCH_MIN_KB` (default 2GiB) free, and under the ambient `TMPDIR`
otherwise (scripts/lib/gate-scratch-root.sh). On a disk every `t.TempDir`, SQLite
fixture and atomic write pays real fsync latency. macOS has no `/dev/shm` and
stays on disk. Two consequences for test authors: a failed run's retained logs
occupy RAM until you delete them or reboot, and a test must not assume `TMPDIR`
is under `/tmp`: a fixture that needs a `/tmp` path creates one explicitly
(`tmpMainCheckout` in agent/sandbox). The agent sandbox's minimal `--dev`
replaces `/dev`, so it re-binds read roots under `/dev/shm` afterwards and masks
secrets there, the same way it treats `/tmp`; sandbox tests behave the same with
`TMPDIR` on disk or on `/dev/shm`. `XDG_RUNTIME_DIR` is not a usable alternative:
the sandbox masks `/run/user`.

Tests clean up after themselves without the runner, too: a direct `go test` must
leave nothing in the developer's temp dir or in `/tmp`. Sessions make that harder
than it looks. A closing session keeps its named scratch
(`evener-scratch-<root>/<session>`) until its root is archived, a session a test
kills leaves its disposable scratch for the crashed-scratch sweep's 24h reclaim
(`sandbox.SweepCrashedSessionScratch`), and a detached command's world-usable temp
container lives in `/tmp` or `/var/tmp`, which no `TMPDIR` moves. So a package
whose tests run sessions routes its TestMain through `agent/sandbox/sandboxtest`:
`Run`, or `RedirectHostTemp` and `Discard` in a TestMain that does more, point
`TMPDIR` and the container bases into one root and remove it when the run ends.
Self-exec helper children inherit that `TMPDIR`, so what they leave when they are
killed on purpose goes with it.

The container bases travel as `EVENER_HOST_TEMP_BASES`, so every `evener` and
`evener serve` a test starts inherits them too. That matters beyond leftovers:
each of those processes runs the crashed-scratch sweep at startup, so without the
variable a test reclaims other sessions' abandoned scratch from the developer's
real `/tmp` and `/var/tmp`. A TestMain that clears every product `EVENER_*`
variable after `RedirectHostTemp` keeps that one value
(`sandboxtest.Redirected`), and a test that builds a child environment from
scratch must pass it on. A test that sets the bases itself proves they are in
force before it mints or sweeps anything, so a regression fails the test instead
of reaching `/tmp`. A test that drives the crashed-scratch sweep itself confines
it to scratch it owns (its own `TMPDIR` and user cache dir, no container bases),
because the sweep deletes any aged, unleased scratch it can see, including
another process's.

A fixture built once and cached for the whole package run (a `sync.Once` repo, a
built binary) belongs in the package's own fixture root, never in
`os.MkdirTemp("", ...)`: tests point `TMPDIR` at their own `t.TempDir()`, so a
cache made under whichever `TMPDIR` the first caller had is deleted by that
test's cleanup, and every later user fails. In agent that root is
`sharedAgentTempRoot` (`packageFixtureTempDir` for a helper with a `t`).

The Playwright E2E smoke suite (`make test-web-browser`) is deliberately not
part of `make lint` or `make test`: those default gates remain usable without
Chromium, while CI still requires `web-browser` in its `web` job.

### Frontend setup boundary

`make test-web` and `make test-web-browser` are deterministic after the frontend
dependencies are installed. Establishing that install may require npm/network
access or an existing compatible worktree install, so an unavailable setup is a
reported prerequisite failure rather than a deterministic test pass.

The production editorial-preview config refuses a symlinked `node_modules`: its
server boundary must not serve dependencies that concurrent lanes can write. Its
Node isolation tests do not skip in a worktree that uses the lockfile-matched
shared install. They copy the real frontend, AppWire sources, and dependency tree
into a private repository-shaped fixture, then run the config, HTTP routes, and
wrapper there. Never run `npm ci` through the shared symlink to make those tests
pass.

A fresh agent worktree has no frontend install. The cheap setup that stays inside
every preflight's rules is to symlink a lockfile-matched real install from
another tree: `cmp` this tree's `package-lock.json` against the install's first,
then `ln -s`. The frontend tree's `.gitignore` ignores the link, but
`mobile-native/.gitignore` uses `node_modules/`, which does not match a symlink:
that link shows as untracked in `git status`, so keep it out of commits by path,
not by ignore.

The web gate (`evener-dev dev web-checks`: typecheck, test, lint) writes nothing
under `cmd/evener-hub/frontend`, so it runs in a checkout whose frontend
directory denies writes. (`make test-web` as a whole is not read-only: its own
prerequisites write `./evener-dev-gate` and may `npm ci`.) `vitest_run_args` selects
`--configLoader runner` (Vite's default loader writes a bundled config under
`node_modules/.vite-temp`), the plugin that restores `dist/PLACEHOLDER` applies to
builds only, and `webCheckSpec` points `EVENER_FRONTEND_VITE_CACHE_DIR` at each
check's private scratch root so Vitest's dependency cache never lands in the
checkout's `.vite-cache`. The other `npm test` phases match: `check-package-tests`
passes `--configLoader runner` to its own Vitest spawns, and the `node --test
scripts/*.test.mjs` phase loads its configs with the runner loader
(`viteDepCache.test.mjs`, `distPlaceholderPlugin.test.mjs`, and
`editorial-preview.test.mjs`, which keeps its loads inside its
own temporary copy).

A focused run in a read-only lane needs those same two things by hand, with the
real config:
`EVENER_FRONTEND_VITE_CACHE_DIR=<absolute scratch path outside the checkout>
npx vitest run <file> --configLoader runner --maxWorkers=2`. The value has to be
absolute: a relative one resolves against the config root and lands back in the
checkout. Keep a test-file filter, keep at least two workers (the vmThreads
isolation floor explained below), and discard the scratch cache directory
afterward.

The frontend unit gate sizes Vitest from the machine's spare capacity through
`scripts/lib/load-aware-workers.sh`: worker count is the CPUs the process may
actually use (affinity- and cgroup-quota-aware, not the host's advertised count)
minus the 1-minute load average rounded up, clamped to at least one and at most
four. A checkout where the helper cannot be read falls back to a flat four. On
top of that, `vitest_run_args` (scripts/lib/gate-budgets.sh) and vite.config.ts's
default never hand Vitest fewer than two workers. That floor is a correctness
bound, not a tuning one, and it lives there rather than in the shared helper: see
the vmThreads note below. The four is a ceiling, not a fixed pool: Vitest's own
default pool is `os.availableParallelism()`, which oversubscribes a 10-core host
under the combined load of `make test`'s sibling Go streams and starves otherwise
causal IndexedDB mutation completions past their test deadlines. Both levers are
start-time readings of a lagging metric, not admission control: runs that begin
together can still stack. Neither widens a timeout or replaces an awaitable
completion with polling. The heavy local gates compete for CPU, so run `make
test-web`, `make vet` and `make lint` one at a time. Before a push, run
`make lint-changed` instead of the full `make lint` set, which CI runs.

`LOAD_AWARE_LOAD1` replaces the measured load average for every budget the helper
sizes. The CI `tests` lanes set it to 0, because a fresh runner's own checkout
and cache restore are still in the one-minute average when the gate starts, which
would otherwise shrink every Go budget on a 4-core runner. Vitest file isolation
prevents worker-count or file assignment from sharing module stores, panes, or
mocks; per-file teardown is still required for timers, clients, and listeners.

The suite runs on Vitest's `vmThreads` pool (vite.config.ts): each file gets its
own VM context, module registry and jsdom window, but workers are reused, so
jsdom (~450ms to load) loads once per worker rather than once per file. Three
consequences for test authors, because the global object is the jsdom window
itself:

- `localStorage` is a getter-only window property, so install a storage stub
  with `installLocalStorage` (src/storageTestUtils.ts) rather than assigning
  `globalThis.localStorage`.
- `window.location` is non-configurable and cannot be stubbed; UI code reloads
  through `reloadPage()` (src/shell/pageReload.ts), which a test spies on.
- `instanceof` fails for objects built in the runner's realm, such as
  `vi.mock`'s wrapper errors; check the brand
  (`Object.prototype.toString.call(e) === "[object Error]"`) instead.

With a single worker, Vitest batches every file of a VM pool into one shared
context and isolation is gone, so the gate never sizes Vitest below two workers,
and src/testSetup.ts fails the second file that lands in a used context. Running
one file with `--maxWorkers=1` is fine. Workers are recycled at `vmMemoryLimit`
(512MB); VM contexts otherwise grow a worker's memory file after file.

The same window makes a global installed in `src/testSetup.ts` a change to
every test file, not a local one. The v5 transcript cache port defaults
`indexedDB` and `keyRange` from the ambient globals (`options.keyRange ??
globalThis.IDBKeyRange` in `stores/indexedDBTranscriptCache.ts`), and the
production port in `stores/outlineTranscriptSync.ts` is created lazily with no
options, so installing `IDBKeyRange` in testSetup makes the production cache
functional in every jsdom file that never opted in: the ambient-default code
paths are the ones every test file exercises until a test passes the option
explicitly. Before installing any global in testSetup, grep production code
for ambient reads of it (`globalThis.X`), and thread the test-only global as an
explicit option on the consuming store or connection, the
`IndexedDBTranscriptCachePort` options pattern.

A test that has to get past a real debounce or timer uses Vitest's fake timers
rather than waiting it out, with two pieces of wiring so Testing Library keeps
working: `vi.stubGlobal("jest", { advanceTimersByTime: vi.advanceTimersByTime })`,
because user-event's drain after each action, `waitFor` and `findBy*` wait on a
`setTimeout` and only advance a faked one when they find a `jest` global, and
`userEvent.setup({ advanceTimers: vi.advanceTimersByTime })`, so typing delays
advance it too. `useTestDrivenFakeTimers` (src/testing/fakeTimers.ts) installs
the fake timers and that stub, and removes the stub when the test finishes.
Fake only the timer functions (`toFake: ["setTimeout", "clearTimeout",
"setInterval", "clearInterval"]`) unless the test pins `Date` with
`vi.setSystemTime`, which needs the default set; src/panes/spawn/Spawn.test.tsx
is the worked example. The fake clock moves only when the test moves it:
advance it with `vi.advanceTimersByTimeAsync`, or `vi.runOnlyPendingTimersAsync`,
and assert the state right after. Never pass `shouldAdvanceTime`, which lets the
fake clock follow wall time and so makes a debounce or countdown fire earlier
on a loaded host; `make lint-repo-audit`'s `fake-timers-no-wall-clock-drift`
check fails on it anywhere tracked in the frontend, `appwire-client/typescript`
and `mobile-native`, Vitest configs included. To read a Tooltip from a
test that otherwise runs on real timers, use `hoverForTooltip`
(src/widgets/tooltip/tooltipTestUtils.ts): it crosses the show delay on a fake
clock scoped to the hover, so it needs none of that wiring, and it must be called
on real timers.

The frontend has no jest-dom (it is not in `package.json`), so matchers such as
`toHaveValue`, `toBeDisabled` or `toBeInTheDocument` fail `npm run typecheck`
even when vitest, which never typechecks, runs them green. Assert on the DOM
directly (`input.value`, `el.textContent`, `button.disabled`,
`document.activeElement`).

`await user.click(...)` returns once the event is dispatched, not once the
handler's async work finishes. An effect that sits behind an `await` has to be
awaited, never asserted right after the click. Work that goes through durable
mutation storage (a send, steer, queue, drain, Stop, queue edit, note save or
clear, and `threadsStore.forceStop`, which writes its cancellation durably before
the RPC) is awaited with `flushPendingTurnsProjectionForTests()`
(src/panes/session/composer/queue/testing/flushPendingTurnsProjection.ts), and
the test asserts directly afterwards. Every storage transaction registers with
the projection work tracker, so the flush returns once the whole chain has
settled, and the dispatched request has gone out by then. The flush waits only for
work registered with that tracker: if production code adds an awaited step outside
storage (say, a component awaits a store call before clearing its state), wrap
the whole operation in `trackProjectionWork` (src/stores/projectionWork.ts), or
the flush returns early. A `waitFor` on the request still races that chain: its
deadline follows the test's own runner budget (src/testWaitBudget.ts), not a
fixed second, but it stops as soon as the request appears, with the receipt's
settle and the refresh after it still to come. A test that holds tracked work
open on purpose (a held read or commit) cannot flush until it releases it; it
awaits the request at the fake's handler instead. Other async effects are waited
for with `waitFor` or a `findBy*` on the result. Leaving any of this unawaited is
worse than a flake in one test: the store calls `requireClient()` when the RPC
finally goes out, which by then can be the next test's fake client, so the next
test sees an extra call. For the same reason a suite resets every global store it
renders against, such as `resetToastStoreForTests()`, in `beforeEach`; otherwise a
toast from the previous test can satisfy this test's assertion.

The connection store follows the same rule: reset it with
`resetConnectionStoreForTests()` (`stores/connection.ts`) rather than a
hand-written `setState`, and wire a ready fake with `connectReadyFakeClient()`
(or `connectFakeClient(state)` for a non-ready one) from
`src/testing/connectionTestUtils.ts` rather than a per-file helper.

### Frontend store-fixture contracts

Five contracts that repeatedly bite store-test authors, none of them visible
from the assertion that fails:

- A store fixture's `thread/read` handler must echo the request generation
  (`requestGeneration: params.requestGeneration ?? …`), or the response is
  thrown away: `readDisposition` (appwire-client/typescript/transcriptHistory.ts)
  discards a latest-window response whose `requestGeneration` is older than
  the held history's `issuedGeneration`, so a handler returning a static
  fixture with a stale default generation turns the read into a silent no-op
  — issued on the wire, never applied to the model. Assert on wire request
  counts when only issuance matters.
- `holdNextWriteTransaction(stores)`
  (src/stores/testing/stalledIndexedDB.ts) matches the next readwrite
  transaction opened over exactly that store set, not the cache method that
  opened it, so an earlier matching transaction can consume a broadly armed
  hold. Arm it immediately before the intended real `put` call
  in a call-through spy, and observe the method entry and the hold's
  `reached` boundary separately. The helper lets fake-indexeddb commit and
  withholds the completion event; it does not prove an active transaction
  lock blocks other writes, so diagnose a stalled successor from its actual
  pending operation.
- To test a boundary before commit, while the write can still abort, hook
  the request itself: wrap the object-store method in a call-through spy
  that either holds the request's `success` event with `holdIndexedDBEvent`
  or calls `this.transaction.abort()`. Match the call by `this.name` and the
  exact key the caller builds, not by call order, since production may add
  an earlier read. Worked example: src/stores/humanNoteDrafts.test.ts.
- fake-indexeddb throws a synchronous `DataError` from the store method
  itself for a put/add whose key cannot be derived (`buildRecordAddPut`
  throws before any request is created). Such a test proves method-fault
  handling only; request-error and rollback proofs need an actual failing
  request, its observed error and transaction abort, and a reopen check that
  earlier writes did not persist.
- Both the real client and `FakeClient` isolate notification-handler errors
  — a throwing subscriber must not abort dispatch — so an assertion inside
  a notification callback is swallowed instead of failing the test, and the
  failure surfaces later as an unrelated stall or timeout. Capture callback
  assertion errors outside the catching pipeline and assert them in the test
  body.

The console guard (src/testConsoleGuard.ts) fails a test on any unspied
`console.error`/`warn`/`log`/`info`/`debug` call, with a message that
names the call and the `vi.spyOn(console, …)` recipe. A diagnostic probe
that prints its
observations therefore reports a phantom failure: record probe observations
to a scratch file or spy on the console.

### Navigation fixtures

- A session summary in a v3 navigation graph may not nest other sessions:
  the TS codec (appwire-client/typescript/state/navigation/codec.ts) and Go
  schema both enforce flat session rows ("Session summaries are flat; the
  empty owned slot preserves graph structure", navigation_schema.go). A
  fixture that nests fails the TS codec as `invalid resource graph`, not as
  the behavior under test. Prove a recursive roster walk at the
  selector/helper level, and
  discovery through real stores with flat rows.
- The store's progress validator rejects an empty page only when it still
  reports data ("… returned no rows with remaining data",
  state/navigation/store.ts), and the codec accepts `sessions: [],
  remaining: 0, truncated: true`, so `remaining === 0` alone is not proof
  that a roster sweep completed. Absence proofs must check truncation; keep
  the ordinary non-truncated empty terminal page as a removal control.

### Whole-system residue contract

A `make build && make test` cycle leaves nothing outside its declared output and
reusable-cache roots (the built binaries, `cmd/evener-hub/frontend/dist` and
`node_modules`, and the Go build, npm and module caches) and no persistent
process, listener, Unix socket, or browser, Vite, Crashpad or Chrome profile
residue.

Scratch created by the build and default test streams is owned by the enclosing
test process: each stream receives private home, temporary, and XDG roots, and
the runner removes those roots only after its children exit. Browser profiles
belong to the browser-guard application lifecycle and are removed only after the
exact Chrome/Vite owners exit; failed cleanup retains that evidence. Continuation
state created by tests lives inside their process-owned state root, and no
resumable Evener session owns anything a green run removes. A disposable
container (Apple container or Docker) is a way to audit this contract by
snapshotting the filesystem and process table around a cold and a warm cycle, not
a local or CI gate dependency.

## The Native Gate Bundles the App

The native npm test command uses
`scripts/native/run-tests.sh` to size Vitest with the shared load-aware budget.
The pool is capped at four workers and shrinks to one when spare capacity is
exhausted. An unavailable machine probe falls back to four. Native uses isolated
forks, so it can run with one worker without the frontend VM pool's two-worker
floor. The budget is sampled when each command starts; it does not coordinate
concurrent gates or change per-test deadlines or file isolation.

`make test-native` starts by bundling the real Android entry point (`make
test-native-bundle`, `scripts/native/test-native-bundle.sh`). Nothing else in the
repository runs Metro, and that is the whole reason the target exists.

The native app has three resolvers and only one of them ships. Vitest resolves
through Vite, `tsc` resolves through TypeScript's own resolver reading `tsconfig`,
and the app on a device resolves through `mobile-native/metro.config.js`: its
`watchFolders`, its `nodeModulesPaths`, and the `resolveRequest` hook that
redirects specifiers coming from the shared `mobile/` and frontend sources. A
regression in that third resolver (a stale alias, a dropped `watchFolders` entry,
a package that moved) is invisible to the first two and would otherwise fail
first on an Android device.

So the gate bundles: `npx expo export --platform android`, which drives Metro over
`index.ts` without a device, a simulator, or a running packager, and exits
non-zero naming the unresolved specifier and its import stack. It runs with
`--clear` and a private `HOME`, `TMPDIR` and XDG roots so the verdict is never
inherited from a warm Metro cache, and it runs ahead of the Vitest suites because
a bundle that does not build fails sooner. The export must write an Android bundle.

A hung bundler is bounded by `timeout 900` where coreutils provides it (the ubuntu
runner, or a Mac with `gtimeout`) and by the CI step's own `timeout-minutes`
everywhere else.

## Pull Requests Skip Lanes a Change Cannot Reach

On a pull request, CI's `changes` job runs `cmd/evener-cilanes` against the
merge commit, and the lanes it names are skipped. A merge group and a push to
main run every lane, so a wrong skip can bounce a pull request in the merge
queue but cannot reach main. The classifier skips a lane only when it can show
the change does not reach it; anything it cannot place runs every lane. The
rules are in `cmd/evener-cilanes/reach`, and the [shadow gate](#the-shadow-gate)
places paths by the same ones.

Each changed path is one of these kinds:

- **Paths that steer every lane** run everything: `.tool-versions`, the
  `Makefile` and `make/`, `.github/`, `scripts/`, the programs that place the
  paths (`cmd/evener-cilanes` and `cmd/evener-gate`), and in any directory
  `go.mod`, `go.sum`, `go.work`, `go.work.sum`, `.gitattributes` (which changes
  what Git checks out of files that are the same) and the marks of other version
  control systems (`.hg`, `.svn`, `.fslckout`, `_FOSSIL_`), on which `go build`
  fails. So do a symbolic link and what it leads to, a submodule, and C or
  assembly source beside Go source.
- **A workspace package's Go source** runs the lanes that compile or analyze
  every package (`static-build`, `lint-golangci`, `lint-tagged`,
  `fuzz-checks`) and every lane that runs a package the change reaches. A
  change reaches a package through imports, as `go list -deps -test` would
  follow them with every build tag on, and through paths its source names: a
  string literal, the literal arguments of a `Join` call joined into one
  path, or a `//go:embed` pattern. A test that builds `./cmd/evener` depends
  on that command as surely as an import would. A change to a package's
  build reaches everything that depends on that build; a change to its
  `_test.go` files reaches only its own tests. `web-unit` and `web-browser`
  build commands and run none of their tests, so a change to those tests does
  not run them. A Go file that TypeScript-tree code names in a string (a `?raw`
  import, or a path a test reads) runs the TypeScript lanes too: those tests pin
  Go constants by reading the Go source. Such a path is often joined from parts,
  so how it ends is what counts, and `"x.go"` alone names every file of that
  name.
- **A path inside a TypeScript tree** (`cmd/evener-hub/frontend`,
  `appwire-client/typescript`, `mobile-native`) runs `web-unit`,
  `web-browser`, `native`, `api-package` and `static-build`, and every lane
  that runs a package whose source names that path or a directory inside the
  tree holding it.
- **A path in a tree no lane compiles** (`docs`, `docs-site`, `ios`, `specs`,
  `test/scenarios`, and documents at the repository root) runs only the lanes
  whose Go or TypeScript source names it or a directory holding it. A path that a
  template completes, such as `docs/on-${name}.md`, names its directory.
- **Anything else** runs everything: `testdata`, root configuration, Go files
  that are not a package's own source.

Two ways to find a file without naming it count as well. A glob reads every file
in the directory it searches, new ones included. A file that a `//go:embed`
pattern takes in, whatever kind of file it is and a `_test.go` file included, is
part of the embedding package's build; the lanes that load every package read it
too, because a package whose pattern matches nothing does not load.
`lint-repository`, `go-dependency-review` and `timing-budget` read everything and
run for every change.

A package whose tests read the whole repository is reached by every change,
because no name says which files they read. The classifier recognizes such a
test file by two things together: it names the repository root, and it lists
or walks a directory. A file names the root when it is in the root package (whose
tests run at the root), when it names a `..` chain that climbs from its
package to the root, or when it asks git for `--show-toplevel`; it lists or
walks when it names `ls-files` or calls a `Walk` or `WalkDir`. A climb alone
only says where the paths a test names start, so a test that builds
`./cmd/evener` from the root depends on that command and nothing else, and a
`..` handed to code as input names nothing. The rule is per file and does
not follow what a walk starts from: a file that names the root and walks a
temporary directory counts as a whole-tree read, which runs more lanes, and a
root named in one file and walked by a helper in another is not seen, which
the merge group's full run catches. A rule about the repository's own text
belongs in `make lint-repo-audit` rather than in a test that walks the tree
([linting.md](linting.md)).

The root package's tests count as whole-tree reads (`TestInstallTarget`
copies every tracked file), and so do the hub's tutorial tests, which name
the root to build binaries and walk session state. The `repo` and hub parts of
`race-root` and `tests` therefore run for every change; a change in the
TypeScript trees reaches the hub anyway, which embeds the frontend. Every other
part runs only for a change that reaches a package it tests, so a
TypeScript-only change skips `race-module-shards`, the `cli` and `index` parts
of `race-root`, and in `tests` the `root-cli` and `root-index` parts and every
part outside the root module.
`native` and `api-package` skip on a Go-only change that no TypeScript names,
`web-unit` too when that change also misses `cmd/evener-dev/gatebin`, the
binary the web gate runs on, and the Go lint lanes (`lint-golangci`,
`lint-tagged`, `fuzz-checks`) skip on a TypeScript-only change.

Preview what a branch will skip, with the path that runs each lane:

~~~sh
go run ./cmd/evener-cilanes/bin --base origin/main
~~~

**Required checks still report.** A job skipped by its `if:` reports as
passing, so every required check is an aggregate that always runs: `web`,
`static`, `race-root`, `race-modules`, `tests` and `fuzz` accept a skipped lane
only when the `changes` job named it, and a
cancelled run or a skip in a merge group still fails them. Matrix cells are
dropped through `matrix.exclude`, and a job is named in `skip` only when all
its cells are.

**Failure runs everything.** The `changes` outputs are empty in a merge
group, on main, and when the classifier fails, and every lane runs on empty
outputs. The classifier writes no outputs unless it finishes.

**Keeping the catalog true.** `cmd/evener-cilanes/reach/lanes.go` lists each
job and matrix cell that tests something, with what it runs. A job missing from
the catalog always runs. A matrix cell missing from the catalog would be
skipped with the rest of its job, so `TestCatalogMatchesTheWorkflow` fails
on it, and on a catalog job, cell or output name ci.yml lacks. The drift no
test catches is a lane that starts running packages its entry does not
claim: when a lane's make target changes what it tests, change its entry in
the same pull request. For `web-unit` and `web-browser` a test does catch it:
`TestCIWebLanesHaveGoBuildTheCatalogsCommandsAndNothingElse` runs their steps with
a stand-in for `go`, and fails when a step has it test a package or build a
command the catalog does not name.

What the classifier cannot see: a file read through a computed path no
literal names; a walk of a directory above the one a name points at; a Go
program written inside a string literal and built by a test, whose imports
are text. Today the whole-tree tests cover the last case. A miss bounces a
pull request in the merge queue, which still runs every lane.

## The Shadow Gate

A merge group builds nearly the same trees its pull requests and the group
ahead of it already built, so most of its checks have already run on exactly
the files they read. `cmd/evener-gate` works out which. **It decides nothing.**
Every lane still runs, and two jobs of `ci.yml` beside the lanes write down what
the gate would have done:

- `gate-shadow-judge` starts with the lanes and says, for each check, whether
  the gate would have reused an earlier result, waited for a run still going, or
  run the check.
- `gate-shadow-record` starts after the lanes and sets each decision beside the
  lane's real result. A check the gate would have let through and that then
  failed is **missed**: it is a warning on the run and `missed` in the record.

No job needs either of them, a failure in them fails nothing, and a cancelled
run does not wait for them. Runs of forks have neither job. A run does end about
half a minute later than its last lane, and `go-dependency-label.yml`, which
leaves a pull request alone while its CI is running, waits that much longer. The
commands themselves are stopped after five minutes.

**The rule.** A *check* is one lane of the catalog in
`cmd/evener-cilanes/reach/lanes.go`: a job, or one cell of its matrix. A check would be
reused only when a run that counts passed it in the last 72 hours on a commit
where every path the check reads is the same as here, and no run that counts
ever failed it on such a commit. Everything comes from GitHub's API and from
git, and nothing from what a run says about itself:

- **How a check ended** is the conclusion GitHub gave its job, in every attempt
  of the run, cancelled runs included. A check whose job is split over a matrix
  passed only if every part did. A job cancelled before its time limit says
  nothing, unless one of its steps had failed by then: the job has failed, even
  if GitHub calls it cancelled. One cancelled at the limit hung, and failed.
- **Which paths differ** is git's comparison of the two commits. A path counts
  whether it was added, changed or deleted, and in whichever tree it is. The
  rules of the judged tree say which checks read it, whether or not the tree has
  it: a check that runs on this tree looks at the paths it reads and at nothing
  else, so where the other tree is the same at all of them, the check does there
  what it does here. A path no rule places is read by every check.
- **Which runs count** are runs of `ci.yml` on this repository's own branches
  that a push, a merge group or a dispatch started. A pull request's run tests a
  merge commit that GitHub does not name, so it proves nothing.
- **What a pass is worth** in another run depends on what decided it. The result
  of `go-dependency-review` depends on the pull request's base and label, and that
  of `timing-budget` on how much of the run was measured and on the event, since a
  merge group only warns. No pass of either is reused (`neverReused` in
  `cmd/evener-gate/lanes.go`).
- **A job that `ci.yml` leaves out of merge groups** is in no merge group's
  verdict, since nothing would run it there. Its `skipped` result says nothing
  about the lane, and takes nothing from the run's other results.

A check that both passed and failed on the same files is *disputed* and would
run, so a retry cannot hide a flake. A check that a run still going has running
on the same files would wait for that job, and run after any end of it but a
pass. If that job has not ended when a check that waited for it fails, the record
says `unresolved` and not `missed`.

**Paths** are placed by the rules of the previous section, with one difference.
The lanes whose tests `cmd/evener-dev/gatebin` runs read what that binary is
built from, and whatever those packages name: it holds the web gate and the
repository audits, which name the TypeScript trees, so a change there runs every
test lane, although none of the tests reads it. The pull request plan leaves the
binary out, because a merge group runs every lane, one that the plan skipped
wrongly among them. Nothing would run a lane whose result the gate reused
wrongly.

**What is not known** could be a failure. What is not known of one run matters
only where that run would:

- A run whose jobs GitHub does not list in full could have failed any check, and
  a job that ended in the future its own. A check that reads the same files
  there as here runs, for the reason `unread`.
- When GitHub no longer has a run's commit, nobody can tell what the run tested.
  Its passes do not count, and its failures count everywhere.
- A run that had no job, because it was stopped before one began, says nothing.
- An index that cannot be read is passed over for the one before it.

The verdict and the record say how many of each there were. Only when the whole
is not known does every check run, and the verdict says why in one word:

| Word | What happened |
| --- | --- |
| `no-index`, `index-damaged`, `github-failed` | none of main's last twenty runs left an index, or none of theirs could be read or fetched; or GitHub did not say which runs there are, or did not send the commits they tested |
| `list-short` | the list of runs, or of this run's own earlier jobs, has fewer than GitHub counts |
| `rate-limited`, `quota-low` | GitHub answers no more this hour, or less than a fifth of the token's requests is left |
| `commits-missing` | GitHub says it no longer has the commit that main last tested |
| `machinery-differs` | `.github`, `make`, `scripts`, the `Makefile`, `cmd/evener-cilanes` or `cmd/evener-gate` is not as in the last run on main that left an index |
| `clock-differs` | the run itself began in the future |
| `gate-failed` | anything else, such as a tree the rules cannot read |

**The index** is the artifact `gate-index`, which `gate-shadow-record` leaves on
main: GitHub's answers about the runs that have ended, so that a judge asks only
about the few that are newer. It keeps a failure for 30 days, and GitHub keeps
the last index as long, so a quiet spell forgets none. It is taken only
from a run that GitHub says was started by a push to this repository's `main`
and whose commit `main` holds, because the push of a tag called `main` looks the
same but for that. A run elsewhere can leave whatever it likes. When GitHub does
not say whether `main` holds the commit, every check runs. When there is no
index, the next run on main begins one with the runs of the last 72 hours. Main's
run leaves an index even when it cannot make its own record.

**The records.** The last line of a `gate-shadow-record` log, and of its summary,
is `gate-shadow ` and the record as JSON. This adds up those of a period, by the
event that started the run:

~~~sh
GITHUB_REPOSITORY=OWNER/NAME go run ./cmd/evener-gate/bin tally --since 24h
~~~

It counts the runs, those `unrecorded` and how many of them were `cancelled`,
those `refused` by reason, and then checks: `checks` judged, and how many were
`reused`, `waited`, `disputed`, `missed` and `unresolved`. `contradicted` counts
the reused checks that a pull request's run had failed on the same files, and
`unknown` those that one had failed on files nobody can tell any more, because
the request's merge ref has moved, or may have failed, because GitHub did not
list its jobs. `no_jobs` and `unread` count the runs that had no job and those
whose jobs or record could not be read; neither is among the `runs`.

To see one verdict, check out the commit a run tested and run
`GITHUB_REPOSITORY=OWNER/NAME GITHUB_RUN_ID=ID go run ./cmd/evener-gate/bin judge --verdict FILE`.

**Before any result may be reused**, all of this has to hold:

- Records of at least a week of merges show no `missed`, and every `unresolved`,
  `contradicted`, `unknown` and `unread` has been looked at.
- Past merges have been replayed, with known failures among them, and no failure
  got through. The replay covers every way below.
- The gate that judges a tree is built from main's commit. Today each run
  builds it from the tree it judges, so a change that loosens the gate, or
  shortens its list of machinery, is judged by its own looser rules in its own
  merge group.
- A job whose result is reused does not start, so that GitHub calls it
  `skipped`, which the gate reads as no result. If it started and ended early it
  would leave a new `success`, and a pass could stand in for the next one for
  ever, 72 hours at a time.
- Main still runs every check on every push, so a wrong reuse is found there.
- A change to the paths of `machinery-differs` needs a review, because such a
  change can make any check pass once it is on main.
- One setting, which only a repository administrator can change, turns reuse off.

**Ways a reuse could be wrong.** Each of these was found in a real run or tree,
or by trying to forge one. Those with a test stay closed; the others are why a
pass expires and why the shadow comes first.

| Way | Closed by |
| --- | --- |
| The event, the base, a label, an input or another job decides the result, as where a merge group only warns | `TestALaneThatLooksOutsideTheTreeIsNeverReused`, `TestAResultDecidedOutsideTheTreeIsNeverReused` |
| The run that failed, or the job after its step had failed, was cancelled | `TestAFailureInACancelledRunIsNotForgotten`, `TestACancelledJobFailedOnlyAtItsLimitOrInAStep` |
| All jobs were run again, and the first failure is behind the second attempt | `TestRunningEveryJobAgainDoesNotHideTheFailure`, `TestARunTheIndexHoldsIsNotJudgedByItself` |
| A failed run is being run again when the index is written | `TestTheIndexKeepsWhatCanStillMatter` |
| A deleted test, a new file in a listed directory, a deleted embed, an import of a deleted package | `TestAPathOnlyOneTreeHasCountsAgainstAResult`, `TestEitherTreesRulesSayWhetherAResultHolds` |
| An embedded file that is not source to its own directory, or a quoted pattern | `TestEmbeddedFileRunsTheEmbeddingPackagesLanes`, `TestEmbeddedGoSourceRunsTheEmbeddingPackagesLanes`, `TestQuotedEmbedPatternRunsTheEmbeddingPackagesLanes` |
| TypeScript reads a Go file or a document by a path it joins from parts, or by a glob | `TestGoFileATypeScriptTestReadsRunsTheTypeScriptLanes`, `TestGoFileATypeScriptGlobCoversRunsTheTypeScriptLanes`, `TestFileInAReadTreeRunsOnlyTheLanesThatNameIt` |
| A file that is not Go source steers Git or the go command | `TestFilesThatSteerGitOrTheGoCommandRunEveryLaneFromAnyDirectory`, `TestSourceInOtherLanguagesRunsEveryLaneOnlyBesideGoSource` |
| The program that runs a lane's tests changes | `TestTheGateBinaryIsReadByTheLanesItRuns`, `TestDevBinaryDependencyRunsWebBrowser` |
| A lane runs tests of another lane's package | `TestTheSandboxPackageRunsTheRootTestLane` |
| A symbolic link, a submodule or a file's mode | `TestEveryLaneReadsWhatALinkLeadsTo`, `TestEveryLaneReadsASubmodulesCommit`, `TestAChangedModeCountsAgainstAResult` |
| A run of a fork, of another workflow or of a pull request claims a pass | `TestOnlyTheRepositorysOwnRunsProve`, `TestOnlyMainsOwnRunLeavesAnIndex` |
| A tag called `main` is pushed, and GitHub names its run as it does main's | `TestOnlyMainsOwnRunLeavesAnIndex` |
| A tree changes the workflow, the scripts or the gate's rules | `TestATreeWithItsOwnMachineryReusesNothing` |
| A tree changes the gate so that it no longer looks at that | open; the gate must be built from main's commit |
| Part of a matrix has not passed, or two jobs share a name | `TestALaneSplitIntoPartsNeedsEveryPart`, `TestAWorkflowWhereTwoJobsShareALanesNameIsNotJudged` |
| An answer of GitHub's is cut short, or a clock is wrong | `TestWithoutEveryAnswerEveryCheckRuns`, `TestWhatIsUnknownOfARunStaysWithItsFiles`, `TestAPassFromTheFutureIsNoPass` |
| There are more runs than GitHub lists at once | `TestABusyWeekIsListedWhole` |
| A damaged index brings back what main's workflow and scripts used to be | `TestAnIndexThatCannotBeReadIsPassedOverForAnEarlierOne` |
| A test reads a path that no literal in its source names: one it computes, or one a helper in another file walks | open |
| The runner image, the network, a package registry or a restored cache changes | open; a pass expires after 72 hours |
| A check passes by luck, and nothing failed on those files yet | open |
| A run more than 72 hours old is started again and fails | open |
| Someone deletes a run | open; the index still holds its failures |
| Main is quiet, and its last index is deleted | `TestTheIndexIsKeptAsLongAsItKeepsAFailure` |

## CI Caches

GitHub gives the repository 10GB of Actions cache. Past that it evicts the
least recently accessed entries, whatever they are, so an over-budget cache
evicts entries lanes are still restoring, and those lanes run cold and slow.
Each saving job deletes the entry its save supersedes before it saves, so a
main push never holds two generations of a kind and its peak is the steady
state plus that push's own growth. Keep the steady state under 6GB: that
headroom is what keeps a push's growth clear of the line.

What is cached, and where it is saved:

- **Go build cache, one entry per kind.** `.github/actions/go-cache-restore`
  restores the newest `go-<kind>-<os>-<arch>-<go version>-<commit>` entry by
  prefix; `.github/actions/go-cache-save` deletes the entries that save
  supersedes and then saves this commit's entry, on pushes to main only. Jobs
  whose compiled output differs (race and non-race, lint, vet,
  tags) use different kinds; jobs that compile nearly the same thing share one,
  saved by one of them. The parts of a split lane share a kind (`race-agent`,
  `race-root-rest`, `tests-root`, `race-root-hub`, `web-unit`, `lint-golangci`,
  `lint-tagged`). A save keeps only what its own job used, so where the parts
  compile different things the part that saves also builds the others' on a main
  push (`go test -exec true` builds every test binary and runs none); what no job
  saves would be compiled on every run. `TestSplitLanesShareOneCacheKindWithOneSaver` pins
  both.
- **Go module cache, one entry for every kind**, `gomod-…`, saved by
  `static-build` alone (go-cache-save's `modules: "true"`). A job that needs a
  module the entry lacks downloads it on each run.
- **golangci-lint analysis caches**, `golangci-lint-…` and
  `golangci-lint-tagged-…`, tens of megabytes each with the linter's own binary
  beside the analysis results, saved by the two lint lanes on main. With both it
  and the Go build cache warm, the whole golangci sweep takes seconds; with only
  the build cache, about four minutes.
- **Nothing else.** setup-go's and setup-node's built-in caches stay off: they
  save from whichever ref first misses their key, pull requests and merge-queue
  branches included, an entry saved on a pull request's ref serves only that
  pull request, and a warm `~/.npm` does not make `npm ci` measurably faster
  here. `TestBuiltInToolchainCachesStayOff` pins this for every workflow that
  runs on pull requests.

The rules that keep the budget:

- **One generation on main.** Every job that saves through `go-cache-save`
  deletes the entries its save supersedes
  before saving, so a main push keeps one entry per kind through the whole save
  window instead of two generations (issue #7025). Deleting before the save
  rather than after it matters: `race-agent` alone is about 1.7GiB, enough to
  cross the line while both copies of that one kind exist. A restore only ever
  takes the newest entry of a prefix, so the predecessor is dead weight the
  moment the new entry saves; a save that fails after the delete costs that
  kind one cold run, while leaving the predecessor costs whichever entry the
  eviction picks. The delete names entries by kind, runner image and arch but
  leaves out the Go version, although the restore and save keys carry it: a
  toolchain bump makes the previous version's entries dead weight no restore
  can pick, and the first save of the new version has to retire them or two
  whole fleets sit in the budget until the prune. A delete also stands down
  when the restore exported no prefix or key, which is what a job that failed
  before `go-cache-restore` leaves behind: `gh cache list --key ""` lists
  every entry in the repository, Go and iOS alike, and deleting on it would
  empty the budget. The delete needs `actions: write`, held by each saving job
  (skipped wherever the save is) and by `cache-prune` below;
  `TestCacheSavesReplaceTheirPredecessor` pins the grant, the main-push guard
  on each delete, the prefix and key it names, and that the delete precedes
  the save. `TestCacheDeleteScriptAgainstStubGH` runs the shipped scripts
  against a stub `gh` and shows each predecessor deleted, the key this run
  saves kept, and exact-hit, unset-prefix and failed-listing runs deleting
  nothing. `TestActionsWriteStaysOnSavingJobs` keeps the scope off every job
  that does not save a cache, and requires each of those jobs' checkout to set
  `persist-credentials: false`: a pull request or merge group runs the branch
  author's steps after the checkout, and a persisted credential would leave
  the write-capable token in `.git/config` for any of them to read. The
  checkout still authenticates its own fetch and then removes the token.

  CI's `cache-prune` job remains the backstop: after every lane of a ci.yml
  main push it deletes each `go-*`, `gomod-*`, `golangci-lint-*` and
  `ios-deriveddata-*` entry on main that a newer entry of the same kind
  supersedes. It collects what a lane's own delete skipped: an exact-hit
  re-run, a failed save, the golangci-lint caches (tens of megabytes, left
  to the prune rather than given their own delete steps), and the iOS entry when
  its own workflow's delete did not run. A key's Go version and linter-config
  components belong to the generation too: a toolchain or config bump makes
  every older entry dead weight, so the job strips those components as well
  and the bump leaves one generation instead of two fleets for 7 days. The iOS
  lock hashes name a different build rather than a newer generation of one
  key, so they stay part of its prefix. It never deletes a kind's newest
  entry, so a lane that saved nothing keeps its last one. An entry left by a
  renamed kind or a changed pod or package lock is its kind's newest, so the
  job keeps it until it expires after 7 days; the former `race-agent-1` and
  `race-agent-2` kinds are the exception, folded into `race-agent` so their
  entries are pruned with
  it.
- **A saved entry is one job's build.** go-cache-restore dates every restored
  build cache entry two hours back on main, Go refreshes the mtime of an entry
  over an hour old whenever it uses it, and go-cache-save deletes every entry
  still older than an hour before the restore. Without the backdating, an entry
  a main run wrote less than an hour earlier reads as used and rides along.
- **A failed step does not skip a save.** Every save runs under
  `if: ${{ !cancelled() }}` and go-cache-save gets `job-status: ${{ job.status }}`.
  A failed job saves everything it restored plus what it built, untrimmed, so a
  run that stopped early never shrinks the entry; a lane that failed only by
  running cold saves a warm cache for the next run. The timing budget is checked
  in a job that saves nothing, so a budget breach still saves trimmed entries.
  `TestCacheSavesRunAfterAFailedStep` and `TestEveryRestoredGoCacheKindIsSaved`
  (every restored kind is saved by a job that restores it, and the module cache
  by exactly one) pin these.

Adding a cache kind costs its trimmed entry's size, once. Before adding one,
check that an existing kind does not already hold most of what the job
compiles; if one does, restore that kind instead and save from only the job
that compiles the most. If the job needs its own kind, read the size of a
comparable kind's newest entry, add it to the current total, and keep the total
under 6GB. Restore with go-cache-restore (or setup-toolchain's
`go-cache-kind`), and save with go-cache-save after the job's last Go step.

To read the budget, list the entries and the total:

~~~sh
gh cache list --repo prime-radiant-inc/evener --limit 200 \
  --json key,ref,sizeInBytes,lastAccessedAt
gh api repos/prime-radiant-inc/evener/actions/cache/usage
~~~

Every entry should be on `refs/heads/main`, one per prefix, apart from a
`setup-ruby-bundler-cache-…` entry from the Swift iPhone workflow and the
release workflow's tag-scoped entries. `cache-prune`'s log prints the total
after each main push.

### Saved iPhone Builds

The `archive` and `simulator` lanes of `.github/workflows/ios-swift.yml` start
from Xcode's compile cache as main last left it. A push to main that starts the
workflow restores nothing, builds from scratch, and uploads its two caches (the
Release archive's, and that of the Debug app with its tests) as workflow
artifacts, which have no share in the 10GB and expire after 7 days. Pull
requests and merge groups restore the newest one of their kind before they
build. `ios/scripts/saved-build.sh` does both.

Xcode looks each compile up by the content of everything it reads and by its
flags, so a changed file, and whatever imports it, is compiled. Only compiled
output is reused: each run of a lane still links its products and runs all of
its tests or bundle checks.

- **Only main's own builds are restored.** Any pull request can upload an
  artifact under any name, so the script takes artifacts only from the
  workflow's pushes to main. GitHub lists a push of a tag named `main` among
  those, so the script also asks whether main holds the run's commit.
- **A saved build cannot fail a lane.** Restoring, packing and uploading all
  continue on error. A restore unpacks beside the cache's place and moves it
  there only when it is whole, so a missing, expired or damaged artifact means
  a build from scratch.
- **A dispatched run starts from nothing.** To check a saved build under
  suspicion, dispatch the workflow on the branch and compare.
- **The name carries the runner image and the Xcode build** that filled the
  cache. After GitHub updates either, lanes build from scratch until the next
  push to main that starts the workflow.

`TestIOSSavedBuildsCannotFailALane` pins who may save and restore.
`TestIOSSavedBuildReachesTheNextBuild` runs each lane's shipped steps for a push
and then for a pull request, against stubs of GitHub and Xcode.

The other iPhone lanes compile from scratch. `distribution` installs its Ruby
gems from setup-ruby's own entry in the Actions cache.

## The Test Timing Ratchet

`make test-timing-budget` budgets each Go package's test CPU time, plus one
wall-time aggregate for the frontend, against the checked-in
`testing-budget.json`, so a timing regression cannot silently erode the suite's
runtime. It reuses `gate-surface-lib.sh` (generated from
`internal/devtool/gatesurface`), so it measures the same surface `ROOT_FULL=1
make test` proves.

When the ratchet fails, the fix is the test, not the number. Re-measuring,
re-blessing or widening a budget to clear a failing run records the load
dependence instead of removing it: restructure the test so it no longer
depends on elapsed time. A uniformly slow host is not a regression — the
failure limits scale by how slow the runner was (see [Scaling by the Runner's
Speed](#scaling-by-the-runners-speed)) — but a package or test genuinely over
its budget gets faster, never re-blessed.

In CI the check is a job of its own, `timing-budget`, over the rows the parts
left. Re-running a run's failed jobs therefore judges the same rows again; to
measure a package again, re-run the job of the part that tests it, which runs
the check again after it.

### What Is Budgeted

The gate oversubscribes its runner on purpose: `make test` runs the
root module's packages four at a time beside the hub and CLI shard runners, and
on four vCPUs that keeps 17 to 20 threads runnable on average. A package's wall
time is mostly how long its threads waited for a core, so it follows what ran
beside it. A serial package shows it most: `server` (549 tests, CPU about a
quarter of its wall time) read 11.7s to 21.6s of wall time on the same commit
while its CPU stayed at 3.7s to 6.0s, and its window ran with up to 29 threads
runnable. Per-package wall budgets failed such runs at 1.83x with no change to
the package.

So each Go package is budgeted on **CPU time**: the user and system time of its
test binary, every child process it waited for included. It fails at 1.5x its
`packages` budget and warns at 1.1x. A package that does more work spends more
CPU wherever it runs; waiting for a core costs none.

CPU time cannot see a package that gets slower by waiting: a longer sleep, a
poll that runs out its deadline, a blocked lock. The **wall backstop** is for
that: a package with a CPU row also fails at 2.5x its `wallPackages` budget. It
catches a gross wait and is deliberately too loose to fire on contention: across
40 runs on main the worst package sat at 1.83x its wall budget after scaling.
A wait regression smaller than that shows only in the per-test ceilings below,
which fail only for a test named in a class.

A row with no CPU measurement keeps the wall rule, 1.5x to fail and 1.1x to
warn against its `wallPackages` budget: that is the frontend's `"web"` row
(vitest reports no CPU time) and a package with no test files.

### How Rows Are Produced

Every Go test binary in the gate runs under `go test -exec "evener-dev dev
test-cpu-exec"`. The wrapper runs the binary with the caller's stdio, forwards
the signals that stop a run, keeps the binary's exit status, and prints the
binary's CPU seconds as a line of the package's own output, which
`evener-dev timing-parse` turns into the package's `CPU` row beside its `SUM`
(wall) row. A sharded package (`agent`, `cmd/evener-hub`, `cmd/evener`) sums
its shard processes' CPU into one `CPU` row; its `SUM` row is the shard phase's
wall time. A Go package that ran tests and has no `CPU` row is a broken
measurement, nonzero in every mode, never judged by its wall time instead.

### Scaling by the Runner's Speed

Runners differ: on one commit an EPYC 9V45 runner ran the root lane about 25%
faster than a Xeon 8370C or EPYC 7763, in CPU and wall time alike. Failure
limits therefore scale by the runner's slowdown, the median measured/budget
ratio of the other packages it measured, when above 1, so a uniformly slow
runner does not fail the gate while one package far above its neighbours still
does. A package's own ratio stays out of its median, or one that got more
expensive would raise its own limit. Each measure has its own median: the CPU
median scales the CPU limit, and the wall median scales the wall backstop, the
wall rule for rows without CPU, and the named per-test ceilings, which are wall
times.

The parts of a lane run on different runners, so the check gets one rows file
per part and judges each by its own medians. A slow runner excuses only what it
measured, and a package split over several parts is held to its budget by the
sum of its shares, each scaled by its own runner. Only a package that the part
measured whole and that is budgeted above the 2s floor counts toward a median:
the floor says nothing about what a package costs. With fewer than three such
neighbours a package is held to the plain limits, because one or two ratios
cannot tell a slow runner from a package that got more expensive. The parts that
run a single package (`root-hub-*`, `root-cli`, `root-repo`, `root-index`,
`agent-*`) and the frontend's are always in that case.

Warnings stay on the raw ratio. Across five runs of one commit on three CPU
models, a package's CPU after scaling varied by at most 1.14x run to run
(`internal/plugins`, which drives real git, 1.27x), its wall time by up to
1.93x.

### Per-Test Ceilings Are Named Per Test

A per-test ceiling checks a test's own wall time, independent of its package's
budget: one runaway test is a defect on its own. `testing-budget.json`'s
`perTestCeiling` maps a test name to its ceiling in seconds (a subtest inherits
the ceiling of the nearest test it is under). Each ceiling is the union of that
test's largest CI observations across two CI runs plus 25%, rounded up to a
multiple of five seconds, so a 48-second test is not held to a 3-second number
and a test that doubles still trips its ceiling.

The map is flat on purpose. It used to group the same numbers under seven named
classes; a class name only decided which tests shared a ceiling, and every
ceiling is per test anyway, so the grouping carried no enforcement of its own.
The names below cover the same work the classes did.

| tests | ceiling | what they cover |
| --- | --- | --- |
| `TestAcceptedDelegateAttentionTrigger*`, `TestDelegateIdleRelease_*` | 40s | delegate attention and idle lifecycles |
| `TestHostDeployFilesystemSafety`, `TestHubRPCThreadListServesRemoteHost*`, `TestValidateDeployBinary*` | 30s | host deploy and remote-host attach |
| `TestSessionActivity*` | 30s | session-activity tree capture |
| `TestDaemonRetirementProcess*` | 30s | daemon retirement lifecycles |
| `TestMemoryEvalIsolation`, `TestPromptEvalTasks`, `TestOriginalTestsPass*` | 20s | memory and prompt evals |
| `TestGitCloneSurvivesAHook*`, `TestMaterializeBundledPlugin_Sweeps*` | 15s | plugin materialization over real git |
| `TestE2E_*` | 15s | hub end-to-end suite |

`make test-hub-integration` runs the deploy-host, retirement, and live-stack E2E
tests: the default gate and the timing ratchet skip exactly those, and the gate
runs them without a ratchet. The `gatesurface` tests pin the shell and Go run
lists to the set `testing-budget.json` names. The `race-root` hub parts
set `EVENER_GATE_KEEP_HUB_INTEGRATION=1`, so the deploy-host cases still run
under `-race`; the `-short`-gated retirement and live-stack E2E cases skip there,
as they did before. The gate itself is not `-race`.

A wall ceiling on a test whose time tracks runner load measures the runner, not
the code, so such tests are deliberately unnamed: dev-tool compile and CLI tests,
install tests, large transcript fixtures, gate-runner integration, and
bounded-wait unit tests whose whole job is to sit out a wait. A live-stack E2E
that runs several runner-bound stacks at once
(`TestE2E_RetireOverlappedByAnotherOwnershipAction`) measures the runner's
capacity to host them rather than its own code, so it stays unnamed too. A
parallel test whose wall time tracks its package's parallel load
(`TestLoadSessionJobActivityTree_TuesdayFullyFoldsAndFullyPaginates`) stays out
for the same reason. A ceiling of one member is a smell, so the web repo-audit
test is split into one case per slice of the tracked TypeScript test files and
stays unnamed.

A test named in the map is compared **strictly**: a breach is nonzero under
`CHECK=1` in a CI-shaped environment. A test named **nowhere** keeps the flat
`perTestCeilingSeconds` (currently 3s; 2s when a budget file names none) and is
**warn-only in every mode**, `CHECK=1` included, so the unnamed backlog cannot
red the gate; name the test in the map to enforce it. A name listed twice is a
config error that fails the run in every mode, because a JSON object would
otherwise keep the last one silently. A ceiling that is not a finite,
float-convertible number fails in every mode, naming the test and the field; a
huge but finite value is a legitimate ceiling that simply disables that test's.

A new ceiling, or a changed number, needs Jesse's approval on the specific
value before `testing-budget.json` is edited. A named test that breaches
under contention is evidence its margin is too small for that test; bring
the measurement to Jesse rather than bumping the number yourself.

Enforcement of the package ratios is conditional. A local run only warns. A
package over its limits is nonzero only under `CHECK=1` in a CI-shaped
environment (`$CI` set, or `--strict`). A `testing-budget.json` that is missing,
or whose `packages` and `wallPackages` maps are both empty, is an explicit warn
state, so `CHECK=1` exits zero until `make test-rebaseline` lands a measured
baseline. A file that cannot be parsed, or whose top level, `packages`,
`wallPackages`, `perTestCeilingSeconds` or `perTestCeiling` has the wrong
type, or whose package budget is not a finite number, is a broken config and
fails in every mode, naming the file and the entry.

The checked-in baseline carries the `"metric": "package-cpu-seconds"` marker, so
per-package ratios, the `"web"` row included, are enforced under `CHECK=1` in CI.
Each number is the slowest seen across recent green CI runs on main, floored at
2s for Go packages so sub-second packages do not trip the ratio on runner noise:
`packages` holds CPU seconds and `wallPackages` wall seconds. The first CPU
budgets were taken once, when the CPU measure was introduced and no run on main
had CPU rows yet, as the per-package maximum over that change's own CI runs (its
first run of the tests lanes and three reruns of the same commit); its
`wallPackages` kept the wall budgets recorded on main. Every later rebaseline
follows the rule above.

A package whose tests compile Go as a child process (`go build`, `go test -c`,
`go run`, `go vet`, a cross-compile) counts that compile as its own CPU, and a
compile costs more on a cold build cache, which CI runs on whenever its cache is
evicted or a toolchain bump changes the key. The slowest legitimate observation
for such a package is therefore a cold one: its CPU budget is the larger of its
warm and cold-cache measurements. Those packages are the root package,
`agent`, `cmd/evener`, `cmd/evener-dev`, `cmd/evener-hub` and its `sshconn`,
`cmd/evener-internalcheck`, the `mcp-server` extension example and
`tools/tool-fluency/cmd/evener-fluency`. In practice the gap is small: most of
what a test's child compile needs, the enclosing `go test` has just compiled
into the same cache. On a run whose cache restored nothing, the largest
difference was the `mcp-server` example, about 20% above its warm runs and still
under its 2s floor. A budget file without the marker holds numbers in
other units and downgrades every ratio failure to a warning with its numbers; a
full rebaseline on a CI-class host records the marker, while a narrowed
`--modules`/`--no-web` rebaseline never adds it and only preserves one already
stamped.

A broken measurement is not conditional. `go list` or `go test` exiting nonzero,
a package `go list` reported that the `go test -json` stream never mentions, or a
Go package that ran tests with no `CPU` row is nonzero in every mode, and
`--bless` refuses rather than record a budget from a
stream that may have stopped early. `--measured` takes an already-measured file,
so nothing vouches for the packages a bless would record, and `--bless` with it is
refused for that reason. A bless writes every package it measured and preserves
the rest of the file, so a narrowed run (`--modules`, `--no-web`, or a frontend
that is not checked out) refreshes part of the file instead of deleting the
entries it did not measure.

Enforcement reads the gate's own run, not a second one. When
`EVENER_GATE_TIMING_TSV` names a file, `make test`'s runner captures the ratchet's
rows from the tests it already runs (plain modules through `go test -json` under
`test-cpu-exec`, a sharded package from its shards' own `-test.v` logs and the
shard runner's CPU sum, the frontend from the vitest JSON reporter) and writes
them there on a green run. `make merge-approval-gate`
passes that file to `--check --measured`, so the budget is enforced there without
a second non-fuzz run. In CI every `tests-parts` and `web-unit` part uploads the
rows its own tests produced, as `gate-timing-<part>-<run>`, and the
`timing-budget` job checks them all. The check adds up the rows that name the
same package, so a package whose shards ran on several runners is held to its
whole budget. A part that writes no file fails rather than leaving its packages
unbudgeted. A breach is in the uploaded rows, so re-running `timing-budget` alone
repeats it; re-run the part that measured the package.

The budget blocks a pull request's run and a push to main. A merge-group run
checks with the warn-only policy (`--local`): it reports a breach without
failing the job, and still fails on a broken measurement. Each member's
pull-request run already enforced the budget on that change, and a wall-time
breach in the group would remove every member from the queue.

The frontend's row is one number for the whole suite, so it cannot say which
test file grew. Each vitest part of `web-unit` keeps the JSON report the number was
rolled up from as its `gate-timing-web-<part>-<run>` artifact, pass or fail, for
seven days: each entry in its `testResults` carries the file's `startTime` and
`endTime`, which rank the slow files.

## Browser E2E Smoke Suite

`make test-web-browser` runs the `@playwright/test` smoke suite under
`cmd/evener-hub/frontend/e2e/` in real Chromium against a real built
`evener hub` (serving the embedded `frontend/dist`), real `evener` daemons, and
a deterministic scripted `fakellm` provider started by
`evener-dev dev web-e2e-server`.

The suite stays intentionally small and high-signal (session lifecycle, tool
execution, reload persistence, sidebar navigation, Overview and Settings, file
attachments, and desktop/mobile responsive checks). It is required by CI's `web`
job (`web-browser` lane) and kept separate from `make lint` and `make test` so
those default gates do not require Chromium.

See [web-testing.md](web-testing.md) for the full web unit and Playwright E2E
playbook: what belongs in Vitest vs. Playwright, what not to test (including
CSS-text assertions and design tweaks), and how to run and inspect traces
locally.

When a full `make test-web` fails on unrelated files while the box is loaded,
judge it by [Flakes and Timeouts](#flakes-and-timeouts) before calling it a
regression: rerun the failing files in isolation and check the base checkout.

CI runs Chromium only; WebKit/Safari behavior (including iOS Safari viewport
chrome) remains manual on-device verification.

## A Test That Never Runs

A test that does not execute is worse than a missing test: it reports the coverage
without providing it, and the suite stays green either way. Several shapes in
this repo produce one, and none announces itself.

**Registered `check*` functions.** `internal/launchconfig` drives its behavioral
contracts through a fuzz entry point that replays one check selected by the fuzz
input, `FuzzLaunchConfigBehaviorProgram`. A `check*(t *testing.T)` function in
that package runs **only** if it appears in the target's `checks :=
[]func(*testing.T){…}` seed table. Write one, forget the table entry, and `go
test` passes without ever calling it.

The reachability proxy is `golangci-lint run ./path/to/pkg/`, whose `unused`
linter reports the unregistered check as a dead function:

```
api_log_test.go:33:6: func checkMerge_APILog is unused (unused)
```

`go vet` does **not** catch this. Run the linter after adding a check, and state
which table each new check is registered in when handing work off.

**A shell test that redirects `TMPDIR`.** macOS `mktemp -t` resolves against the
per-user temp path (`confstr(_CS_DARWIN_USER_TEMP_DIR)`) and ignores `TMPDIR`, so a
test that sets `TMPDIR=$scratch` to observe a script's temp handling observes
nothing: the script writes to the real temp dir and every run litters the
machine. Fake the `mktemp` binary on `PATH` instead of faking the environment.

**A stylesheet text test.** Do not add new tests that read `.module.css` files
with `fs.readFileSync` and grep or regex-match CSS text (see
[web-testing.md](web-testing.md)). CSS text checks match comments, lock in
implementation details, and prove nothing about real browser layout.

The general rule: **prove a new test can fail.** Break the thing it covers, watch
it go red, then put it back. A test you have only ever seen pass has not been
tested. Two corollaries:

- "No tests" is not "tests passed". A broken file makes vitest print `Tests no
  tests` next to a transform error; a grep for `Tests ` reads that as benign.
  Check exit codes, never a grep of piped output.
- Assert the mechanism, not a side effect a broken implementation also produces.
  An "onAdd called once" assertion passes with validation entirely removed if
  committing the add unmounts the panel either way. Asserting the validate call
  itself distinguishes them.

**A fixture whose content nothing reads.** `execenv.detectDocumentFormat` decides
a document's format on the FILENAME first (`.pdf` wins outright) and only sniffs
the five-byte `%PDF-` signature when the extension does not claim a PDF;
downstream, `tool.dispatchedResult` exempts `application/pdf` from raster decoding
entirely, so nothing past the environment looks at the bytes again. That
exemption is deliberate (a PDF is not something `llm.RasterMediaType` can decode)
and is stated as a contract next to the fixture, in
`session_tools_core_exact_fuzz_test.go`. That file is `//go:build evenerfuzz`, so
`make fuzz-seeds` reads it and `make test` does not; several untagged tests hold
the same rule.

So a document test named `*.pdf` cannot be byte-sensitive, whatever you put in it.
The only oracle that reads the content is the same path with an extension that
does NOT claim a PDF, run twice against different bytes
(`TestReadFile_RealPDF_DetectedByItsBytes`). And a passing case licenses a small
claim: five bytes are checked, so "handles a real PDF" means "accepts the
signature". A fixture is only honestly a PDF if something proved it parses:
`validPDFFixture` computes its cross-reference offsets from the bytes as they are
written and `TestValidPDFFixtureCrossReferencesResolve` resolves them back.
Grepping for `%PDF`/`xref`/`trailer`/`startxref` markers is not validation.

**A `//go:build evenerfuzz` file the untagged gates never compile.** `go
build ./...`, `go vet ./...` and `go test ./...` do not type-check files
carrying the tag, so a change that deletes or reshapes a shared
test-support symbol — a field on a type in `agent/internal/agenttest`, say
— can strand tagged construction literals while every untagged gate stays
green. `make lint` catches it through the tagged compile floor (`make
lint-evenerfuzz`: `go vet -tags evenerfuzz` per module for the host, Linux
and Windows GOOS, plus the tagliatelle naming pass), but a bare
`go vet`/`go test` loop does not. When touching an exported or shared
surface that tagged files might use, run the tagged check before pushing:
`make lint-evenerfuzz`, or at minimum `go vet -tags evenerfuzz
./agent/...`.

## A Subprocess Can Outlive Its Context

A context on `exec.CommandContext` bounds the child, not the pipes. Captured
stdout and stderr are read until EOF, and EOF waits for every process holding the
write end: a child that backgrounds anything (a wrapper script, a shell rc file, a
hook, ssh's ProxyCommand) hands it to a grandchild the context never kills, and
`Wait` lasts as long as that grandchild. So an Evener call that captures a child's
output must set `cmd.WaitDelay`, which caps how long exec waits for the pipes once
the context ends or the child exits, and passes the result through
`orphanpipe.ChildErr`, which reads `exec.ErrWaitDelay` after a successful exit as
the success it was.

Prove the bound with `execsupport/orphanpipe/orphanpipetest` rather than a
stopwatch. `New` stages the FIFOs, `WriteScript` writes the fake executable,
`Spawn` is the shell fragment that backgrounds a grandchild holding the script's
stdout and stderr, `AwaitStarted` waits until it holds them, and `Await` returns
the call's result while the grandchild still does, failing the test if the call
only returned once the grandchild was released.

## Prove a Wait with a Signal, Not a Window

"X does not happen while Y is held" is tempting to test by holding Y for a second
or two and checking that X did not happen. That window is a guess: on a loaded
host a broken implementation can take longer than the window to do the wrong
thing, so the test passes anyway. Give the code a test-only seam that fires at the
moment in question instead, nil in production, and let the test hold the work
until the seam says the code is waiting:
`SessionConfig.testOnly.closeAwaitingEnvWork` fires when a close blocks at its
environment-work join; the shard runner's `shardsConfig.slotWait` fires when it
holds a shard back for a free slot. A seam that fires just before the wait it
reports needs its own test that the wait really follows: see
`TestEnvWorkJoinWaitsAfterSignallingUntilItsBudgetEnds`, which spends the join's
budget from inside the seam and requires the warning only a parked join can
produce.

## Real `git` in Worktree Tests

`git` is an external dependency like the LLM provider, and the same boundary rule
applies: keep it real when git's own behavior is the thing under test, and script
it when git is only a way to reach an Evener decision.

A real-git worktree test costs roughly thirty times a scripted one (about a second
and a dozen `git` subprocesses against a few hundredths of a second), nearly all
of it process spawn rather than assertions, so the choice matters for suite time.

### Which harness

Use the **real-git** harness (`newWorktreeRepo` and friends, in
`agent/session_tools_worktree_create_test.go`) when the assertion depends on
something only git can produce:

- real registry effects: `worktree add/remove/lock/unlock/prune` actually landing,
  `.git` pointer file contents, deregistration
- real ancestry or patch-equivalence: `merge-base --is-ancestor`, `git cherry`,
  merged/unmerged/adopted outcomes over real commits. The scripted model refuses
  these outright, so a converted test fails loudly rather than reading as merged.
- dirtiness from a *modified or staged tracked file*, real ahead-counts, and git's
  own refusal to remove a dirty worktree without `--force`. The scripted model
  derives dirtiness from untracked files it can see on disk, so an untracked-file
  assertion may stay scripted; it refuses to answer `rev-list --count` at all
  (like the ancestry verdicts above), so an ahead-count assertion belongs on real
  git.
- the real `--porcelain` output shape, including flags like `prunable` and a
  reasonless `worktree lock`
- git's ref rules, e.g. that it rejects the branch name `HEAD`
- symlink canonicalization against git's canonical registry path
- `ResolveMainRepoRoot`'s structural walk and its git-binary fallback
- concurrency that relies on git's own index/ref locking to serialize

Use the **scripted** boundary (`scriptedLaneRepo` in
`agent/worktree_scripted_lane_test.go`, or `scriptedWorktreeSession` in
`agent/session_tools_worktree_scripted_test.go`) when the subject is Evener's own
behavior:

- which validation or refusal rung fires (asserted as a sentinel or code, never as
  error text)
- what event or warning was emitted, and how many times
- what Evener wrote to its own state: sidecars, jobstore records, disposed marks,
  gate flags, `SessionMeta`
- control flow: budget expiry, ordering, retries, "declined to touch"
- argument validation that returns before any git call

Both harnesses keep sidecars and `.git` pointer files as real files on disk. Only
the `git` subprocess boundary is replaced, via
`SessionConfig.testOnly.worktreeGitRunner`.

### The failure mode to avoid

`scriptedWorktreeGit` is a *semantic model* of git, not git. If you script a
behavior the model does not really implement, the test passes while proving
nothing. For example, a model arm for `check-ref-format --branch` that hardcoded a
rejection of `HEAD` would let a test whose entire purpose is "real git rejects the
reserved name HEAD" pass against the fake regardless of git's actual rules, so
that test stays on real git.

The model's unknown-argv arms return an `unsupported argv` error **on purpose**.
If a converted test reaches a command the model does not implement, it fails
loudly rather than silently passing. When that happens, either model the command
honestly or leave the test on real git; never stub the specific answer the
assertion is looking for. `merge-base --is-ancestor` and `cherry` refuse for the
same reason even though the model recognizes them: their answer is a verdict over
a commit graph the model does not have, so any answer would be that stub.

### Building a real repository

Build real-git fixtures with `gittest` (`gittest.Run`, `gittest.NewLinkedWorktree`)
instead of writing a local `runGit`. It runs git under `gittest.Env`: ambient
`GIT_DIR`, injected `GIT_CONFIG_*` and the developer's global config cannot reach
the fixture. Code in the `identifier` module cannot import it (that module depends
on nothing else in the repository) and keeps its own helper. A fixture builder
that wants to prove it never copies a repository while git maintenance is still
writing into it wraps its runner in `gittest.MaintenanceProbe`.

`gittest.Env` covers only the fixture's own commands. Code under test spawns git
with the process environment, so a package whose tests run that code against a
real repository calls `gittest.IsolateProcess` from `TestMain`: it points
`GIT_CONFIG_GLOBAL` at one file with automatic maintenance and gc off, sets
`GIT_CONFIG_NOSYSTEM`, and drops ambient config injection, so every git the
process spawns is isolated the same way. A detached maintenance writer would
otherwise outlive the command and race the test's cleanup. Pin the wiring with
`gittest.RequireIsolated`, passing the runner the code under test uses. The
`agent`, `agent/execenv`, `internal/plugins`, `cmd/evener-hub` and
`tools/tool-fluency/cmd/evener-fluency` test binaries do this.

### Adding a worktree test

Default to the scripted boundary. Reach for real git only when you can name the
git behavior the assertion depends on, and say so in the test's comment so the
next reader does not "optimize" it onto the fake.

## Seeding Hub Fixtures

A hub fixture's session and project identifiers are encodings, not names: a
session id is a 22-character base62 UUIDv7 payload, and a project directory is
`<readable>-<10 base62>`. A hand-written placeholder that looks plausible is
rejected, and `PastIndex.Rebuild` then leaves the seeded session out of the
index, so the fixture is invisible rather than wrong, and the test failure points
nowhere near the id.

Mint them with `cmd/evener-hub/internal/hubtest` instead of writing them out:

```go
sessionID := hubtest.SessionID(t)            // e.g. 02wMz5Txv1C3Hut0M8GCeB
projectDir := hubtest.ProjectID(t, "alpha")  // alpha-0123456789
```

When the fixture has a real checkout on disk, use `identifier.ResolveProject`
instead: the hub cross-checks a project's id against its working directory, and
only the resolved id matches.

Rebuild names what it refused to index and why, so a seeding mistake that does
slip through shows up on the hub's stderr:

```
[hub] past index: skipped /…/projects/alpha-0123456789/sessions/placeholder.meta.json: invalid session id (want a 22-character base62 UUIDv7 payload): invalid UUID payload
```

## Driving Turns from a Go Fixture

A session runs one turn at a time. A `turn/start` during an active turn is
refused with `turn is already active`, so a fixture must wait for each turn to
finish before starting the next.

To wait on the turn lifecycle, call `thread/read` with `ThreadReadParams{Ref: ref,
Subscribe: true}` on the same daemon connection before `TurnStart`. Without
`Subscribe: true` the read returns a snapshot and subscribes to nothing, so
`Client.Notifications()` never carries that thread's `thread/status/changed` or
`history/updated`.

## One Consumer for a Served Session's Events

An agent-package test that both serves a session and asserts on its captured
events needs exactly one event consumer. The serve helpers (`serveSession`,
`serveSessionWithMutationStore` in `agent/session_active_turn_test.go`)
register the session's authoritative drain through `ConsumeEventsLossless`;
stacking `captureEvents(s)` (`agent/session_skill_activation_test.go`) on
top puts a second goroutine on the same event channel, and each emitted
event is delivered to exactly one of them. Assertions over the captured
slice flake nondeterministically: an event "missing" that the emit path
demonstrably produced was consumed by the serve drain. The session enforces
the rule with a panic — `ConsumeEventsLossless` in `agent/session_events.go`
refuses a second consumer because it would silently split the stream —
pinned by `TestConsumeEventsLosslessRejectsASecondConsumer`.

A served test that must also assert on events serves through its own
consumer: `s.ConsumeEventsLossless(func(ev) { append under a mutex },
func() { close(drained) })` registers the authoritative consumer and marks
the session served in one call, and `s.ensureClientMutationStore()` adds the
mutation queue when the test needs it. After the inputs finish, `s.Close()`,
then `<-drained`, then read the slice under the mutex. Never combine
`captureEvents` with a serve helper in one test.

## Provider Replay Prefix Byte Tests

`agent/session_prefix_replay_http_test.go` drives the real Responses and Chat
Completions clients against a loopback `httptest.Server` and compares the raw
request bytes, so a change to request shaping names the exact item that moved.
Across turns, a cold restore, an env swap, a model switch-back and a root fork,
the launch prompt, the tools and every earlier item must go out unchanged.

## A Disposable Hub Needs Its Own HOME

The hub is a host singleton guarded by an exclusive flock on
`$XDG_STATE_HOME/evener/hub.lock` (`$HOME/.local/state/evener/hub.lock` when
`XDG_STATE_HOME` is unset), and that path is deliberately not independently
overridable: the lock, the run dir, the state root, and the auth token all derive
from `userdirs.DefaultStateRoot()` (an absolute XDG_STATE_HOME, else an absolute
`$HOME`, else the account database's home when HOME is unset, else an error), so
they only stay coherent when they move **together**. Unsetting HOME does not
isolate anything: the resolvers then find the real account home. A test that
needs "no home" sets HOME to a relative path, which names none. The blessed way
to run a second, disposable hub (an e2e harness, a scratch verification hub) is a
fresh HOME **plus** clearing every variable that can redirect evener away from it.
Both halves matter: `HOME=$(mktemp -d)` alone moves nothing when `XDG_STATE_HOME`
is exported (`userdirs.DefaultStateRoot` prefers it over `$HOME`), so the
"disposable" hub silently claims the real `$XDG_STATE_HOME/evener`; and
`EVENER_PROVIDERS_CONFIG`/`EVENER_CREDENTIALS_CONFIG` outrank
`$HOME/.config/evener`, so a stub `providers.toml` in the throwaway HOME is
overridden and the daemon calls the real provider. The recipe below routes through
`e2e_isolate_home`, the same helper the e2e harnesses use, so it cannot drift from
that list:

```bash
set -euo pipefail
run_dir=$(mktemp -d "${TMPDIR:-/tmp}/evener-disposable-hub.XXXXXX")
. scripts/lib/e2e-lib.sh
e2e_isolate_home "$run_dir"
./evener hub -addr 127.0.0.1:0 -evener ./evener
```

Never point a test hub at the real HOME "just for a quick check": if the real hub
happens to be running you collide (the flock error names the lock file it lost);
if it happens to be **stopped**, the test hub silently claims the real
`~/.local/state/evener`, the dangerous case, because nothing fails. A
lock-path-only override is rejected for exactly that reason: it would unbundle the
singleton guard from the state it guards.

## A Live Run Uses the Machine's Build Cache

None of the live-test commands carries a `GOCACHE=` prefix, and adding one is a
regression. A per-command cache under `/tmp` duplicates the machine's warm cache
on the checkout's volume, which can fill it. There is nothing to isolate, either:
the build cache is content-addressed, so a live run and the default suite cannot
corrupt each other's entries. A stalled cache volume surfaces as an ordinary hung
`go` command, as with any other unmounted-volume failure.

## MCP Server E2E

The MCP manager has opt-in live tests against `npx -y
@modelcontextprotocol/server-everything`. They are intentionally not part of the
default suite because they depend on an ambient Node/npm toolchain and may fetch
or use cached packages outside the repository.

Run:

```sh
EVENER_MCP_E2E=1 go test ./agent/internal/mcp -run 'TestRealMCP_' -count=1 -v
```

`EVENER_LIVE_TESTS=1` also enables these tests with the other live test suites.

## Environment Variable Tests

Supported runtime environment variables are defined in the `envvars` package and
documented in `docs/developing-evener/environment.md`. Production code, help text,
and test helpers should use those rows instead of hard-coded env names.

When adding a runtime env var:

- Add one `envvars.Var` row.
- Use the row's `Name`, `Getenv`, `LookupEnv`, `Trimmed`, or `Assignment` helper at
  call sites.
- Document it in `docs/developing-evener/environment.md`.
- Keep live-test opt-in gates explicit; a provider credential alone must not make a
  default test issue network requests.

## Test File Layout

A test file covers one topic and stays under roughly 2,500 lines. The cap is a
guide, not a gate: a lint on file length makes every large test addition a
rule fight. Split a file that has outgrown it, and split before adding to one
that is already far past it.

- Name a file for the behavior it covers (`app_rpc_deletion_fence_test.go`),
  never a sprint, round, pass or coverage label.
- Shared helpers live in one `<area>_helpers_test.go` (Go) or
  `<area>Fixtures.ts` / `<area>TestHarness.tsx` (TypeScript) beside the tests.
  A helper used by one topical file stays in that file.
- Topical files import the helpers file. Helpers never import topical files,
  and topical files never import each other; a helper two of them need moves
  to the helpers file.
- A split moves tests whole. It never merges, deletes or rewrites one, so the
  test names are the same before and after. Where a file has `describe`
  blocks, a block moves whole. Where it has none, group by the first noun in
  the test names, and add a `describe` in the new file only when the group
  already shares a `beforeEach`.
- Mocks that vitest hoists (`vi.mock`) move with the tests that need them.

Before removing a helper from a shared helpers file because your change left
it unused, count its references across the whole current base of that file —
including declarations other branches still hold — not just the cluster you
worked in. A helper one branch stopped using can still be required by a
declaration another branch retains, and an integration merge that drops it
breaks that branch. When any outside-owned use remains, restore the helper
and its type or import, and leave the cleanup to the integrating writer.

A helper parameterized over its reporting sink takes the minimal interface
its body uses, never a wide standard one. `skillGuardMilestoneDetail`
(`cmd/evener-hub/skill_composer_browser_test.go`) takes exactly `Helper()`
and `Fatalf(string, ...any)` rather than `testing.TB`, so the browser
guards' `backgroundAssertionSink` — a failure recorder that supports those
methods but implements little of `testing.TB` — can drive owner-level
assertions directly and record their verdicts. A helper typed against a
larger interface than it calls hides which reports it uses and locks out
every caller that is not a `*testing.T`.

Prove a split lost nothing with `scripts/ops/test-inventory.sh`: list the
test names before, list them after, and diff. The diff must be empty, and the
PR description carries it.

```sh
scripts/ops/test-inventory.sh go cmd/evener-hub > before.txt
# ...move tests...
scripts/ops/test-inventory.sh go cmd/evener-hub > after.txt
scripts/ops/test-inventory.sh diff before.txt after.txt
```

## Deleting and Consolidating Tests

Deleting a test, or merging tests into one test or table, is its own kind of
change, separate from a file split. Three kinds of test are candidates:

- a test that executes lines and asserts nothing meaningful about them,
- a test that repeats another test's scenario, and
- a test whose subject is test-only code.

The change proves no behavior coverage was lost, and the PR description carries
the proof:

- A seeded mutation of the behavior the removed test covered still fails a
  remaining test. Name the mutation and the test that catches it.
- The package's statement coverage under `go test -cover` is the same before
  and after a merge or the removal of a duplicate.
- Removing a test that asserted nothing can lower statement coverage. List the
  statements it alone executed and show that the removed test passed against a
  seeded mutation of them: it caught nothing there, so nothing is lost.

Here the `scripts/ops/test-inventory.sh` diff lists the names that went away, and
it goes in the PR description beside the proof. A test folded into a table as
a subtest appears in that diff as removed; name the subtest that replaces it.

That diff is provenance evidence, not an audit to satisfy. A merge or
delivery review must not compare test names as sets: main legitimately
rewrites tests a branch still holds, and no gate requires a branch's test
names to be a superset of its base's. When a name in the diff went away,
establish its provenance against the common base and the current main,
preserve the names only your delivery introduced, and evaluate an explicit
replacement against the merged behavior it claims to cover — never restore
a stale name solely to make a set comparison pass.

### Finding candidates and building the proof

`go run ./cmd/evener-dev/bin dev test-redundancy` (run with no command for the
full help) finds the candidates and produces that proof for one package. It
builds the package's cover test binary, runs each named test alone with
`-test.coverprofile`, and caches every profile by the binary's content, so a
rerun on an unchanged package profiles nothing. The key is the binary alone:
after changing testdata or the environment the tests read, pass a fresh
`-cache`. Export `GOFLAGS=-trimpath` so worktrees share build-cache entries,
and set `GOMAXPROCS` to bound the load.

```sh
export GOFLAGS=-trimpath
dev="go run ./cmd/evener-dev/bin dev test-redundancy"
$dev unique -pkg agent -tests batch.txt   # statements only each test reaches
$dev pairs  -pkg agent -tests batch.txt   # duplicate pairs: containment, then assertions
$dev cover  -pkg agent -o before.cov      # before the batch
# ...delete or fold the tests...
$dev cover  -pkg agent -o after.cov
$dev mutate -pkg agent -spec mutations.json -o mutations.out.json
$dev proof  -pkg agent -before before.cov -after after.cov -mutations mutations.out.json
```

- `unique` runs the package once without the named tests and reports, for each
  one, the statements neither that run nor another named test reaches, and the
  statements only other named tests also reach. Deleting every named test
  loses both kinds, so a batch can delete all of its tests without lowering
  coverage only when every row is zero in both columns.
- `mutate` applies each seeded mutation alone, runs the tests its `run` pattern
  selects, and restores the file with a file-scoped `git restore`. It refuses a
  file git does not track or reports modified, which the restore could not put
  back. A mutation the selected tests fail on is `caught`. One that does not
  apply or build, selects no test or every test, or whose tests already fail
  on the unmutated source is `invalid`, never caught.
- `proof` prints the coverage table, every statement lost or gained, and the
  mutation results as Markdown for the PR description. It exits 1 when the
  batch lost more statements than `-noise` (default 4, the agent package's
  run-to-run variation). Measure the band with two `cover` runs into separate
  `-cache` directories, since a second run into the same cache returns the
  first profile.

## Targets

<!-- BEGIN GENERATED: make targets. Edit make/testing.mk, then run `make generate`. -->
| Command | Summary | What it proves | Trigger | Requires | Fails when |
| --- | --- | --- | --- | --- | --- |
| `make test-web` | The frontend's single gate entry point: typecheck, unit tests, then lint, run concurrently. | jsdom/unit-level frontend behavior, type safety, and source lint. | Local pre-merge; required CI web job. | The Go toolchain (the gate is the prebuilt evener-dev) and the installed Node dependencies; deterministic after those. Each check owns a private process home plus temporary/XDG roots and disables Node's compile cache; no real browser, provider, or network service. WEB_PART splits the gate across CI's runners: k/n runs the k-th of n vitest shards, and checks runs everything else. | Any of the three streams is nonzero; a missing or unhealthy frontend install fails preflight. |
| `make test-web-browser` | The Playwright E2E smoke suite against a real built `evener hub` and scripted `fakellm` provider. | The built frontend, AppWire WebSocket protocol, real Chromium rendering, and `evener` daemon runtime integrate cleanly across core user journeys (session lifecycle, reload persistence, navigation, attachments, and desktop/mobile responsive layouts). | Required CI web job; local pre-merge on a Chromium-capable host. | Go, Node 22+, frontend dependencies, and Playwright Chromium (`make web-preflight` then `(cd cmd/evener-hub/frontend && ./node_modules/.bin/playwright install chromium)`). | Any Playwright journey fails, reports runtime console/page errors, or cannot launch Chromium or the local hub server. |
| `make test-hub-integration` | The hub's runner-bound integration tests, outside the timing ratchet. | The hub's daemon-retirement, host-deploy, live-stack E2E, and remote-hub source-budget tests pass with the full stack. | Required CI hub-integration job; local `make merge-approval-gate`. | Go and the live-stack binaries built by TestMain; an enforcing bwrap sandbox on CI. The default gate skips this exact set. | Any selected test fails, or the pattern matches no test. |
| `make check-mermaid-freshness` | Fail if the committed mermaid bundle is stale (matches no rebuild). | src/generated/mermaidPage.ts equals `npx tsx scripts/build-mermaid-page.mts`, so the offline WebView page matches the generator and the shared sanitize constants it substitutes. | Local pre-merge when the generator, mermaid, DOMPurify, or the shared sanitize constants change; merge-approval-gate. | mobile-native's real node_modules install (esbuild, tsx). | The committed module differs from a rebuild; the message names the regeneration command. |
| `make test-native` | The Expo Android app gate. | Metro bundles the real Android entry point, the native Vitest suites plus strict native TypeScript compilation pass against the checked-in Expo/React Native sources, the `mobile-native/src` sources match the native Biome formatter config (`mobile-native/biome.jsonc`, the `npm run lint` step), and the hand-run scripts/*.mts tools still resolve their module graph under tsx. | Native CI; local pre-merge when native sources change. | Node 22.13+ and an already-installed mobile-native dependency tree; does not contact a hub or provider - script resolution is checked without loading anything, since every one of those scripts opens a socket the moment its body runs. | Bundling, native tests, native typechecking, formatting, or script module resolution fail. |
| `make test-native-checks` | The native gate without its Vitest suites; CI runs it on its own runner. | Metro bundles the real Android entry point, the strict native TypeScript compilation passes, the sources match the native Biome config, and the hand-run scripts/*.mts tools resolve their module graph under tsx. | Native CI; make test-native. | The same installed dependency tree as test-native. | Bundling, typechecking, formatting, or script module resolution fails. |
| `make test-native-unit` | The native Vitest suites. | The native Vitest suites pass against the checked-in Expo/React Native sources. NATIVE_SHARD=k/n runs the k-th of Vitest's n shards of them, which is how CI splits the suites across runners. | Native CI; make test-native. | The same installed dependency tree as test-native. | Any suite of the shard fails. |
| `make native-preflight` | Ensure the mobile-native dependency install is present, real, and lockfile-compatible before any native target runs. | mobile-native/node_modules exists as a real directory, matches package-lock.json, and holds an executable .bin/expo, so Metro bundles with the pinned Expo instead of whatever `npx` finds on PATH. | Setup prerequisite for the native gates. | Node 22.13+; never installs, refusing instead with the command to run. | node_modules is missing, is a symlink (the bundler resolves no module through one, whatever the lockfiles say), is older than package-lock.json, or has no executable .bin/expo; the message names `cd mobile-native && npm ci`. |
| `make test-native-bundle` | The Android app's Metro bundling gate. | Metro resolves every specifier the real Android entry point reaches — the app's own sources, the frontend sources its resolveRequest redirects, and the AppWire client wherever that package lives — and the export writes an Android bundle. | Native CI (via make test-native); local pre-merge when native sources or metro.config.js change. | Node 22.13+ and an already-installed mobile-native dependency tree; no device, simulator, packager, hub, or provider. Runs with a private process home plus temporary and XDG roots and passes --clear, so the verdict never comes from a warm Metro cache. ~10s on a developer Mac, bounded by `timeout 900` where coreutils provides it (the ubuntu runner, or a Mac with gtimeout); without it the run is unbounded and the CI step's timeout-minutes is the backstop. | Metro cannot resolve a module, the export fails, or the export writes no Android bundle. |
| `make api-package-preflight` | Ensure the appwire-client/typescript dependency install is present and healthy before the qualification runner starts. | node_modules carries every dependency package-lock.json declares (optional entries aside), including the pinned tsc and the ws the qualification runner imports, or is repaired with npm ci. | Setup prerequisite for test-api-package. | Node 22+; never runs npm ci through a symlinked node_modules. | node_modules is missing and npm ci fails, is a mismatched symlink, or is newer than the lockfile yet incomplete — lacking a working tsc, the ws, or any other declared dependency; on a real install the message names `cd appwire-client/typescript && npm ci`, and on a symlinked one it names the shared install instead. |
| `make test-api-package` | The independently consumable AppWire package qualification gate. | A packed package installs outside the checkout, exposes ESM and CommonJS runtime/type entry points, and executes its shipped read-only example against a scripted local WebSocket server. | Package CI; local pre-merge when protocol sources change. | Node 22+ and the protocol package's installed development dependencies (installed by api-package-preflight); qualification makes no external network requests. | Build, pack, outside-checkout install, runtime import/require, declaration checking, example protocol exchange or output validation fails. |
| `make test` | The default local test gate: Go modules (short mode) plus the frontend, run concurrently. | Root short-mode tests, other module tests, and frontend typecheck/Vitest/Biome all pass. | Local quick check; included by the merge gate. | Scripted/fake external boundaries for default tests; runs ZERO fuzz-family tests, even at reduced depth. WEB=0 skips the frontend stream. TEST_SCOPE picks the Go modules: all (default), root (the root module alone), agent (the agent module alone) or nonroot (every module but the root one). TEST_ROOT_PART (root scope only) splits the root module: all (default), hub-k/m (part k of m of cmd/evener-hub's shards), cli (cmd/evener), repo (the repository's own test package), index (internal/transcriptindex), internal (the other packages under internal/), or rest (every other root package). TEST_AGENT_PART splits the agent module: all (default), k/m (part k of m of the agent package's equally weighted shards; agent scope), or subpackages (its other packages; agent or nonroot scope). CI runs each part on its own runner. | Any module, frontend stream, or setup failure is nonzero. |
| `make merge-approval-gate` | The canonical serial post-merge gate: lint, build, full tests, and native/package qualification. | make lint, make build, ROOT_FULL=1 make test, the timing budget checked against the rows that same test run produced, make test-hub-integration, make test-native and make test-api-package all pass, in that order. | Local pre-merge/post-merge; CI keeps equivalent checks in separate named jobs. | Does not run fuzz search, race testing, provider calls, or browser E2E smoke tests; those have separate owners. The timing check reads the gate's own run (EVENER_GATE_TIMING_TSV), so no test executes twice; it is strict where the ratchet's own policy is (CI) and warn-only on a local run; a named per-test ceiling breach is nonzero there, while an unnamed test over the flat ceiling only warns (#4601). | The first failing phase stops the gate and returns nonzero; do not infer a verdict from partial logs. |
| `make test-race` | The permanent -race gate across every non-fuzz module. | Data races in the non-fuzz modules surface; frontend is intentionally not duplicated. | Required CI; local diagnostic. | A race-capable Go toolchain and more CPU/memory; WEB=0, AGENT_SHARDS=0 (unless RACE_AGENT_PART splits it) and AGENT_PARALLEL=6 to cap test concurrency under -race's ~10x slowdown, while cmd/evener-hub and cmd/evener stay sharded (12 hub shards, no cost survey: under -race the survey costs as much as the run). RACE_SCOPE defaults to all; CI uses the root, agent and nonagent scopes, the first two in parts, each on its own runner. The agent and nonagent scopes derive from GO_MODULES; nonroot remains the local aggregate. RACE_ROOT_PART (root scope only) splits the root module as make test's TEST_ROOT_PART does, and RACE_AGENT_PART the agent module as TEST_AGENT_PART does, except that all (the default) runs it as one unsharded go test. | Any race report, test failure, or setup failure is nonzero. |
| `make vet` | go vet across every non-fuzz workspace module. | go vet diagnostics for every module, independent of the tagged lint floors. | Required CI; local diagnostic. | Deterministic Go analysis; no provider calls. | Any module's vet failure is nonzero. |
| `make test-timing-budget` | Ratchet per-package test CPU time, with a wall-time backstop, against testing-budget.json. | A timing regression does not silently erode the suite's runtime wins — fail at 1.5x the checked-in CPU budget, warn at 1.1x, fail at 2.5x the wall budget (a package slowed by waiting), plus a per-test ceiling: a test named in the map is compared strictly against its ceiling (a breach is nonzero under CHECK=1 in a CI-shaped environment), while a test named nowhere keeps the flat perTestCeilingSeconds and is warn-only in every mode, CHECK=1 included, so the unnamed backlog cannot red the gate (#4601). The checked-in budget carries the package-cpu-seconds metric marker, so per-package ratios are enforced; the frontend "web" row, which has no CPU measurement, keeps 1.5x/1.1x of its wall budget. A budget file without the marker downgrades every ratio failure to a warning. | Local/on-demand. merge-approval-gate runs the check through --measured over the rows its own ROOT_FULL=1 make test run captured, so enforcing the budget no longer needs a second full test run (issue #144); invoked bare it still measures by running the suite itself. CHECK=1 enforces the ratios; bare invocation only measures and prints them, except for a broken measurement, which is nonzero either way. | Deterministic; no provider calls. Reuses gate-surface-lib.sh, so it measures the same surface ROOT_FULL=1 make test proves. | A broken measurement — go list or go test exiting nonzero, a go list package with no terminal event in the stream, or a Go package that ran tests with no CPU row — is nonzero in every mode, and --bless refuses it. A narrowed bless refreshes the packages it measured and preserves the rest of the file instead of deleting entries it did not measure; a full rebaseline also drops entries go list no longer reports. Under CHECK=1 in a CI-shaped environment a Go package over 1.5x its CPU budget or 2.5x its wall budget is nonzero once the budget file carries the CPU metric marker; while the marker is absent those ratios warn, the "web" row among them. A named per-test ceiling breach is nonzero under CHECK=1; a test named nowhere that is over the flat ceiling is reported but nonzero in no mode. A missing budget file, or one whose packages and wallPackages maps are both empty, always exits zero; a malformed budget file (a top-level value that is not an object, invalid JSON, a packages or wallPackages value that is present but not an object, a package budget value that is not a finite number, a perTestCeilingSeconds that is present but not a finite number, a perTestCeiling that is present but not an object, or a per-test ceiling that is not a finite, float-convertible number including an integer too large to convert) is a broken config and is nonzero in every mode, naming the file and the entry (#4609, #4614, #4618, #4622, #4629). |

### Other targets

| Command | Summary |
| --- | --- |
| `make test-rebaseline` | Reset testing-budget.json to what a clean-host run just measured. Run deliberately, on an otherwise idle box, and review the diff in the same commit as whatever change earned it — never to invent a baseline. Not part of any gate. |
<!-- END GENERATED -->
