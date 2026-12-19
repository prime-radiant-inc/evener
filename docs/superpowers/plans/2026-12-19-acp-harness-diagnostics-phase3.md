# ACP Harness Launch Diagnostics (Phase 3a) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A failed New Session or Resume returns the failed launch's diagnostic on its error, whether the worker failed or the hub refused before launching. A delegated child that fails to start settles its run with the failure class and the Summary tier. Web, iPhone and Android show the class headline and next step, with the Detail tier behind a disclosure.

**Architecture:** `appwire.HarnessMissingErrorData` gains an optional `diagnostic` (phase 2's `appwire.HarnessDiagnostic`). The hub carries an `acpdiag.Diagnostic` up its error chain in a small wrapper error:
- A worker failure's diagnostic comes from the per-launch file that `spawnDaemonWithProviderConfig` already consumes.
- A hub refusal's diagnostic comes from `acpdiag.Build` with the profile unresolved. That covers a failed Lookup and an `admitACPLaunch` refusal because the ACP process cannot enforce the sandbox, which gets the new `sandbox_refused` class. Any other admission error keeps its own wire error with no diagnostic.

`thread/start` and `thread/resume` attach that diagnostic to whichever wire error they return. The delegate driver keeps the diagnostic it already records and uses it for the child's `Ending`. Each client reads `data.diagnostic` off the error and renders it with existing components.

**Tech Stack:** Go 1.27 (go.work workspace); TypeScript (React web in `cmd/evener-hub/frontend`, shared `appwire-client/typescript`, Expo Android in `mobile-native`); Swift/SwiftUI (`ios/Packages/EvenerKit`, `ios/Packages/EvenerUI`).

**Spec:** `docs/superpowers/specs/2026-12-17-acp-harness-diagnostics-design.md`, Phasing item 3: wire errors, hub refusals, delegate refusals and their rendering. Thread diagnostics are in `docs/superpowers/plans/2026-12-19-acp-harness-diagnostics-phase3b.md`. Read the spec first. The phase-1 plan (`2026-12-17-acp-harness-diagnostics-phase1.md`) is history; where it disagrees with the code, the code wins (see Global Constraints).

**Depends on (rebase onto these before starting):**
- **Phase 2** (`feat/harness-diag-phase2`) defines two things this plan uses and does not redefine:
  - `appwire.HarnessDiagnostic`: camelCase, mirrors `acpdiag.Diagnostic`, with the Detail fields `omitempty`.
  - The hub converter `harnessDiagnosticWire(d acpdiag.Diagnostic) appwire.HarnessDiagnostic`.

  If phase 2 added a web component that renders a diagnostic's Detail tier (the Settings expand), Task 6 shares it instead of writing a second one.
- **Follow-ups PR** (`feat/harness-diag-followups`). If it lands first, adapt the steps marked **[follow-ups]**. It:
  - moves `acpdiag.Build`/`classify` into a shared launch entry point package;
  - makes `Diagnostic.Exit`/`Peer` acpdiag-owned types with the same field names;
  - gives the hub's per-launch diagnostic file one owner type in `spawn.go`.

## Controller rulings (binding over the task text below)

- **Execution order:** 2, 6, 7, 8 run first, on this branch as rebased onto phase 2. Tasks 1, 3, 4 and 5 run after the follow-ups PR and phase 2 land on `origin/main` and this branch is rebased onto it. That PR moves `classify`/`Build` (Task 1) and replaces `consumeLaunchDiagnostic` with a launch-file owner type (Tasks 3 and 4). Then tasks 1, 3, 4 and 5 use the moved code directly instead of the **[follow-ups]** adaptations.
- **Headline:** phase 2 already carries a Go-rendered `headline` on `appwire.HarnessDiagnostic` (`acpdiag.Headline`, set by `harnessDiagnosticWire`). Task 2's headline steps are skipped. `acpdiag.Diagnostic` gains no `Headline` field, and the record JSON does not change.
- **Detail is rendered text, the same as Settings:** clients never build per-field Detail rows. `HarnessMissingErrorData` gains `DiagnosticText string "diagnosticText,omitempty"`, set by the hub to `acpdiag.Render(d)` whenever it sets `Diagnostic`. It is the same text Settings' `evener/harness/diagnostic` returns. Every client shows `headline` and `nextStep`, with the Detail behind a disclosure as one monospace, selectable, copyable block of `diagnosticText`. Wording then lives in one place (`acpdiag.Render`) instead of three clients. Tasks 2, 3, 6, 7 and 8 below are amended to match.
- **Admission refusals:** `sandbox_refused` applies only when `errors.Is(err, launchconfig.ErrACPSandboxRequired)`. Any other `admitACPLaunch` error, such as a malformed `launch.toml`, keeps its own wire error and carries no diagnostic. Tasks 1, 3 and 4 follow this.

## Global Constraints

- Branch `feat/harness-diag-phase3`, rebased onto phase 2. Do not change what resolution chooses, `Lookup`'s errors, the Settings action set, or the refused/uncertain rule (`LaunchError.Refused`, exit codes 80 and 81 = `cmdutil.ExitACPStartRefused`).
- The worker learns its per-launch file from the environment variable `EVENER_ACP_DIAGNOSTIC_FILE` (`envvars.EVENERACPDiagnosticFile`). The file is `<daemon log path>.diagnostic.json`. Only fresh ACP starts get it; resume and native spawns never do. The phase-1 plan's `--acp-diagnostic-file` flag is stale.
- Code facts that differ from the phase-1 plan:
  - `acpdiag.Render(d Diagnostic) string` takes no tier. A summary surface renders `d.Summary()`.
  - `acpdiag.Diagnostic` also has `NextStep` and `Error` (Detail).
  - Record JSON is snake_case.
- Tiers:
  - New Session and Resume errors carry Detail.
  - A delegate's settled run carries `acpdiag.Render(d.Summary())`.
  - Hub log lines keep phase 1's id/class/step/exit and nothing else.
- No `err.Error()`, wire `message`, hub log line, or delegate reason/text may contain harness stderr or peer message/data. Those appear only inside `diagnostic`.
- Hub-side refusals build a diagnostic, write no profile record, and never run the agent or its version probe.
- `HarnessMissingErrorData` keeps `program` and `install`. `diagnostic` is optional and `omitempty`. No AppWire protocol-version bump, because the change is additive (`docs/developing-evener/README.md`).
- After any AppWire change, run `make generate`. It regenerates `docs/appwire-protocol.md`, `appwire-client/typescript/types.gen.ts`, `ios/Packages/EvenerKit/Sources/AppWireTypes/Generated`, and the Swift conformance fixtures and codecs. Commit the diff; `make lint-generated` gates it.
- Web UI uses existing widgets from the `src/widgets` barrel only: `InlineNotice`, `Disclosure`, `PropertyList`, `CodeBlock`. No new widget or widget prop (`docs/developing-evener/design-system.md`). A pane-level component composed of widgets is not a widget.
  - iPhone: SwiftUI `DisclosureGroup`, `.textStyle(...)`, `Theme`, `.dockCardSurface()`, and an `accessibilityIdentifier` on every element a test reads (`ios/AGENTS.md`).
  - Android: existing components only: `Button` from `sheet/Grouped`, the styles in `ui.tsx` and `design/tokens.ts`.
- Tests never assert on copy (`AGENTS.md`, `docs/developing-evener/testing.md#copy-is-not-a-test-oracle`). Marker strings placed in fixtures (`HEADLINE-MARKER`, `diagnosticMarker`, `harnessTextMarker`) are data. Default tests are deterministic and offline. Run targeted tests locally and let CI run the full suite. Swift tests run on macOS CI (`.github/workflows/ios-swift.yml`; `ios/scripts/test-kit.sh` on a Mac), because this Linux host has no Swift toolchain. Use `set -o pipefail` whenever you pipe test output.
- Every production symbol has a production caller. Comments state invariants; history goes in commit messages. Extract a shared helper only when it has at least three callers (`AGENTS.md`).
- Delegate text is runtime tool-result text the parent model reads: follow `docs/developing-evener/system-prompting.md`.
- Product docs stay evergreen and change in the same task as the code.
- Linux and Darwin only.

## Review Focus

1. A keyed start whose `session/new` got no answer is uncertain and retry-blocked, and it must still carry the diagnostic (Task 3: `TestThreadStartUncertainCarriesDiagnostic`).
2. A sandbox refusal must never start the agent's version probe on a host that requires isolation (Task 1: `TestBuildSandboxRefusedNeverRunsAgent`; Task 3: `TestThreadStartSandboxRefusalCarriesDiagnostic` checks the agent's marker file stays absent).
3. A remote host's refusal must reach the browser through the controller hub with its diagnostic. `RemoteHubSource.fromRemoteThreadStartError` (`cmd/evener-hub/internal/appsource/remote_hub_refs.go:93`) returns a non-partial wire unchanged (Task 3: `TestRemoteThreadStartKeepsHarnessDiagnostic`, expected to pass without production change).
4. A Resume the hub refused leaves the thread resumable and writes no record (Task 4: `TestResumeRefusalCarriesDiagnosticAndStaysResumable`).
5. The person can retry after a refused start: the draft stays, Start re-enables, and a stale diagnostic does not linger once they try again (Task 6: `a refused harness start shows its diagnostic and keeps the draft retryable`, `the next start clears the harness diagnostic`).

---

### Task 1: `sandbox_refused` in `internal/acpdiag`

`sandbox_refused` does not exist today (`internal/acpdiag/classify.go:12-24` has eleven classes). **[follow-ups]** If `Build`/`classify` have moved, make these changes in their new package.

**Files:**
- Modify: `internal/acpdiag/classify.go`, `internal/acpdiag/diagnostic.go` (`Input`, `Build`), `internal/acpdiag/render.go` (`nextStep`)
- Test: `internal/acpdiag/classify_test.go`, `internal/acpdiag/diagnostic_test.go`

**Interfaces:**
- Produces:
  - `ClassSandboxRefused Class = "sandbox_refused"`.
  - `Input.SandboxRefused bool`, documented as "the hub's launch admission refused the launch; no harness ran".
  - `classify(r Resolution, sandboxRefused, registered, resolved bool, inspectErr, err error) Class` returns `ClassSandboxRefused` before every other check, matching the spec's class table order 1.
- When `in.SandboxRefused` is set, `Build` treats the launch as unresolved, whatever `in.Resolved` says. It never calls `Profile.Version`, `Profile.NewCommand` or `Profile.DeclaredEnv`. It still reads `acpprofile.Inspect` for the resolution facts.
- Ruling: an `admitACPLaunch` refusal is `sandbox_refused` only when `errors.Is(err, launchconfig.ErrACPSandboxRequired)`. Any other admission error, such as a malformed `launch.toml`, keeps its own wire error and carries no diagnostic, so the error names the cause. `prepareACPProbeDir` (`cmd/evener-hub/app_harness_probe.go:30-33`) is a separate path and keeps its own handling.

- [ ] **Step 1: Write the failing tests.**
  - Add a `TestClassifyFirstMatchWins` row: `sandboxRefused: true` with `Missing: &MissingFact{Program: "pi"}` gives `ClassSandboxRefused`.
  - `TestBuildSandboxRefusedNeverRunsAgent` sets up a temp state root with a manual profile whose `command` is a script that creates a marker file whenever it runs, with any arguments. It calls `Build` with `Profile` from `acpprofile.Lookup`, `Resolved: true` and `SandboxRefused: true`. Expect:
    - `d.Class == ClassSandboxRefused`;
    - the marker file is absent;
    - `d.AgentVersion == ""`;
    - `d.DeclaredEnv == nil`;
    - `d.NextStep != ""`.
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpdiag/ -run 'ClassifyFirstMatch|SandboxRefused'` → FAIL.
- [ ] **Step 3: Implement** the class, the field, the `classify` parameter (update its one caller in `Build` and the test table), and a `nextStep` case. The wording is yours. It says the host's or project's launch configuration requires Evener's sandbox, which an ACP harness cannot run under.
- [ ] **Step 4: Run** `go test -count=1 ./internal/acpdiag/` → PASS.
- [ ] **Step 5: Commit** `feat(acp): classify a refused launch admission as sandbox_refused`.

### Task 2: The diagnostic on the wire, with a rendered headline

Ruling: each client shows the headline Go renders, the same way it already shows `nextStep`. Then the class-to-words mapping lives in one place (`render.go:headline`) instead of three. If phase 2 already carries a rendered headline on `HarnessDiagnostic`, skip the headline steps.

**Files:**
- Modify:
  - `internal/acpdiag/diagnostic.go`: `Diagnostic.Headline`, set in `Build`, kept by `Summary`.
  - `internal/acpdiag/record.go`: `ConsumeTimedOutLaunchFile` recomputes `Headline` alongside `NextStep`.
  - `appwire/errors.go:1289-1306`: `HarnessMissingErrorData.Diagnostic`.
  - Phase 2's `appwire.HarnessDiagnostic`: add `Headline`.
  - Phase 2's `harnessDiagnosticWire`: copy `Headline`.
  - Regenerated outputs from `make generate`.
- Test: `internal/acpdiag/diagnostic_test.go`, `internal/acpdiag/record_test.go`, `appwire/errors_test.go`

**Interfaces:**
- Produces:
  - `acpdiag.Diagnostic.Headline string` with json tag `headline,omitempty`, equal to `headline(d)` once class, step, elapsed time and exit are set.
  - `appwire.HarnessDiagnostic.Headline string` with json tag `headline,omitempty`.
  - `appwire.HarnessMissingErrorData.Diagnostic *HarnessDiagnostic` with json tag `diagnostic,omitempty`, documented as "the failed launch's diagnostic at the Detail tier; absent from an older hub and when the failure built none".
  - `appwire.HarnessMissingErrorData.DiagnosticText string` with json tag `diagnosticText,omitempty`, documented as "the diagnostic rendered for reading and copying; present exactly when `diagnostic` is".
- **Amended by the controller rulings:** only the `HarnessMissingErrorData` fields are in this task. Skip the `Diagnostic.Headline`, `HarnessDiagnostic.Headline`, `Summary` and `ConsumeTimedOutLaunchFile` steps and their three tests. `TestHarnessMissingErrorDataDiagnosticIsOptional` also asserts that `diagnosticText` is absent when unset and round-trips when set.

- [ ] **Step 1: Write the failing tests:**
  - `TestBuildHeadlineLeadsRender`: for a `harness_error` launch, `d.Headline != ""` and `strings.HasPrefix(Render(d), d.Headline)`.
  - `TestSummaryKeepsHeadline`: `d.Summary().Headline == d.Headline`.
  - `TestConsumeTimedOutLaunchFileRecomputesHeadline`: after `ConsumeTimedOutLaunchFile`, `strings.HasPrefix(Render(got), got.Headline)` and `got.Class == ClassTimedOut`.
  - `TestHarnessMissingErrorDataDiagnosticIsOptional` (appwire):
    - marshaling `HarnessUnavailable(...)` yields no `"diagnostic"` key;
    - with `Diagnostic` set, unmarshaling into a generic map gives `data["diagnostic"].(map[string]any)["class"]` equal to the class set.
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpdiag/ ./appwire/ -run 'Headline|DiagnosticIsOptional'` → FAIL.
- [ ] **Step 3: Implement** the fields and the converter line.
- [ ] **Step 4: Run** `make generate`. Review the diff:
  - `types.gen.ts` and the Swift `HarnessMissingErrorData` gain `diagnostic`;
  - `HarnessDiagnostic` gains `headline`.
- [ ] **Step 5: Run** `go test -count=1 ./internal/acpdiag/ ./appwire/... ./internal/appwireswift/ ./internal/appwirets/` → PASS. If an `appwire` `Test*Golden` reports a diff caused only by the new fields, run `make fuzz-goldens` and include the goldens.
- [ ] **Step 6: Commit** `feat(appwire): carry the launch diagnostic on harness launch errors`.

### Task 3: Hub: New Session errors carry the diagnostic

**Files:**
- Create: `cmd/evener-hub/harness_launch_diagnostic.go`, `cmd/evener-hub/harness_launch_diagnostic_test.go`
- Modify:
  - `cmd/evener-hub/spawn.go`:
    - `consumeLaunchDiagnostic` returns what it consumed.
    - Wrap the three pre-rendezvous failure returns in `spawnDaemonWithProviderConfig` (`:776-828`).
    - `HubSpawner.Spawn`'s `lookupACPProfile` and `acpChildProfiles` failures (`:311-319`).
  - `cmd/evener-hub/app_threadlifecycle.go`:
    - `localThreadStart`'s spawn-error mapping (`:213-229`).
    - `prepareLocalSpawn`'s lookup and admission refusals (`:745-751`).
- Test: also `cmd/evener-hub/spawn_test.go`, `cmd/evener-hub/acp_launch_test.go`, `cmd/evener-hub/internal/appsource/session_creation_test.go`

**Interfaces:**
- Consumes: `harnessDiagnosticWire` (phase 2); `acpdiag.Build`, `Input.SandboxRefused` (Task 1); `HarnessMissingErrorData.Diagnostic` (Task 2).
- Produces (package `hub`):
  - `type launchDiagnosticError struct { err error; diagnostic acpdiag.Diagnostic }` with `Error()` returning `err.Error()` and `Unwrap()` returning `err`.
  - `func withLaunchDiagnostic(err error, d acpdiag.Diagnostic, ok bool) error` returns `err` unchanged when `!ok`.
  - `func launchDiagnosticOf(err error) (acpdiag.Diagnostic, bool)`.
  - `func hubRefusalDiagnostic(ctx context.Context, id string, launcher acpdiag.Launcher, workingDir string, err error, sandboxRefused bool) (acpdiag.Diagnostic, bool)`:
    - takes the root from `userdirs.DefaultStateRoot()`, and returns false if that fails;
    - calls `acpdiag.Build` with `Resolved: false`, `Env: os.Environ()` (Build reads only `PATH` from it when unresolved), and `Now: time.Now()`;
    - never calls `acpdiag.Record`.
  - `func withWireDiagnostic(wire appwire.WireError, d acpdiag.Diagnostic, ok bool) appwire.WireError`. When `ok`, it replaces `wire.Data` with a `HarnessMissingErrorData` built as follows:
    - its `ErrorData` is `appwire.ErrorDataOf(wire.Data)`;
    - it keeps `Program` and `Install` when `wire.Data` already was a `HarnessMissingErrorData`;
    - it sets `Diagnostic` to `harnessDiagnosticWire(d)` and `DiagnosticText` to `acpdiag.Render(d)`.

    Code and message stay. Otherwise it returns `wire` unchanged.
  - `consumeLaunchDiagnostic(hubLog io.Writer, path string, consume func(root, path string) (acpdiag.Diagnostic, bool, error)) (acpdiag.Diagnostic, bool)`. **[follow-ups]** This becomes a method on the launch-file owner type.
- Error-chain invariant: `spawnRefusedBeforeCreation`, `preExecSpawnError` and `*exec.ExitError` lookups keep working through `launchDiagnosticError.Unwrap`.
- `localThreadStart` applies `withWireDiagnostic` with `launchDiagnosticOf(err)` to the final wire on all three branches:
  - unkeyed;
  - keyed refused: `wire.NotAccepted(id)`;
  - keyed uncertain: `appwire.MutationUnknown(id, err.Error())`.
- `prepareLocalSpawn` wraps both refusals. The lookup refusal becomes `withWireDiagnostic(harnessLaunchRefusal(err), …)` with `LauncherSession`. The admission refusal goes through `admissionRefusal`: `sandbox_refused` when `errors.Is(err, launchconfig.ErrACPSandboxRequired)`, otherwise `appserver.WireError(err)` unchanged with no diagnostic. `startRefused` then marks it `notAccepted` and keeps the data.

- [ ] **Step 1: Write the failing tests:**
  - In `spawn_test.go`:
    - `TestSpawnACPFailureCarriesLaunchDiagnostic`: `spawnACPFresh(diagnosticWritingWorker(t, dir), …)` gives an error where `launchDiagnosticOf(err)` is ok, `Class == ClassHarnessError`, `strings.Contains(d.Stderr, diagnosticMarker)`, and `spawnRefusedBeforeCreation(err, "pi")` still holds.
    - `TestSpawnACPStartupTimeoutCarriesTimedOutDiagnostic`: drive `stalledACPWorker` the way `TestSpawnACPStartupTimeoutRecordsTimedOut` does. `launchDiagnosticOf(err)` gives `ClassTimedOut`.
  - In `harness_launch_diagnostic_test.go`:
    - `TestWithWireDiagnosticKeepsErrorDataAndMissingFact`: `HarnessUnavailable(msg, "node", url).NotAccepted("m1")` keeps `Program == "node"`, `MutationOutcome == notAccepted`, `ClientMutationID == "m1"` and gains `Diagnostic.Class`. `MutationUnknown("m2", msg)` keeps `RetryDisposition == blocked` and gains `Diagnostic`. With `ok == false` the wire is returned unchanged.
    - The RPC tests below set up `managedPi(t)` and `acpprofile.Enable(root, "pi")`, with `fakeRPCSpawner`, `newHubRPCTestServer` and `testWebConfig(…, HubStateRoot: t.TempDir(), LaunchConfigRoot: t.TempDir())` as in `TestHarnessSpawnMissingProgramReachesTheWire` and `TestThreadStartIdempotencyPreSpawnAndPreExecRefusals`. The spawner returns an error wrapped with `withLaunchDiagnostic(…, d, true)`, where `d` holds `Headline: "HEADLINE-MARKER"` and `Stderr: diagnosticMarker`. Decode `wire.Data` with `json.Marshal` into a struct holding `appwire.ErrorData` fields and `Diagnostic *appwire.HarnessDiagnostic`:
      - `TestThreadStartRefusedCarriesDiagnostic`: keyed, with the error also wrapped by `wrapPreExecSpawnError`. Expect `mutationOutcome == notAccepted` and `diagnostic.headline == "HEADLINE-MARKER"`.
      - `TestThreadStartUncertainCarriesDiagnostic`: keyed, plain error. Expect `mutationOutcome == unknown`, `retryDisposition == blocked`, and the diagnostic present.
      - `TestThreadStartUnkeyedCarriesDiagnostic`: no mutation id. Expect the diagnostic present.
      - `TestThreadStartLookupRefusalCarriesDiagnostic`: extend `TestHarnessLaunchMissingProgramReachesTheWire`'s setup. Expect `program == "node"`, `diagnostic.class == "program_missing"`, `acpdiag.Load(root, "pi")` gives `found == false`, and the spawner is never called.
      - `TestThreadStartRegistryUnreadableCarriesDiagnostic`: a malformed `acp-harnesses.toml` gives `diagnostic.class == "registry_unreadable"`.
  - In `acp_launch_test.go`, beside `TestACPStartSandboxAdmission`:
    - `TestThreadStartSandboxRefusalCarriesDiagnostic`: `launch.toml` holds `sandbox='restricted'`. The registered profile's command is a script that creates a marker file when run. Expect `diagnostic.class == "sandbox_refused"`, the marker absent, and no record.
  - In `session_creation_test.go`:
    - `TestRemoteThreadStartKeepsHarnessDiagnostic`: use `TestRemoteThreadStartErrorPreservesIdempotencyFields`'s fixture. The owner returns `HarnessMissingErrorData{…, Diagnostic: &HarnessDiagnostic{Class: "exited"}}`. `source.StartThread`'s error data still decodes with that class.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener-hub/ -run 'CarriesLaunchDiagnostic|CarriesTimedOutDiagnostic|WithWireDiagnostic|ThreadStart.*CarriesDiagnostic'` → FAIL. The remote test passes already; it pins pass-through.
- [ ] **Step 3: Implement** the new file and the call sites above. **[follow-ups]** `hubRefusalDiagnostic` calls `acpdiag.Build`, and the spawn branches touch the launch-file code.
- [ ] **Step 4: Run** the Step 2 command plus `go test -count=1 ./cmd/evener-hub/ -run 'Harness|ACP|ThreadStartIdempotency|NotAccepted|SpawnACP'` and `go test -count=1 ./cmd/evener-hub/internal/appsource/ -run RemoteThreadStart` → PASS.
- [ ] **Step 5: Commit** `feat(acp): return the launch diagnostic on New Session errors`.

### Task 4: Hub: Resume errors carry the diagnostic, and the thread stays resumable

A worker-side restore failure never reaches the Resume error. The worker registers and serves read-only history (`cmd/evener/serve_acp.go:580-583`), so that case belongs to phase 3b's thread diagnostic. The Resume error carries the hub's own refusals and any worker failure before rendezvous.

**Files:**
- Modify:
  - `cmd/evener-hub/spawn.go` (`HubSpawner.Resume`'s `lookupACPProfile` and `acpResumeChildren` failures, `:449-458`).
  - `cmd/evener-hub/app_threadlifecycle.go`:
    - the resume admission refusal (`:1315-1319`);
    - the resume error mapping (`:1355-1362`);
    - `joinPendingResume`'s failure (`:1386-1388`).
  - `docs/product/acp-harnesses.md` ("Diagnose a harness that will not start", and the Resume paragraph at `:316`).
  - `docs/product/subsystems.md` (S21 row, `:616`).
- Test: `cmd/evener-hub/acp_archive_test.go`, `cmd/evener-hub/app_harness_launch_test.go`

**Interfaces:**
- Consumes: `hubRefusalDiagnostic`, `withLaunchDiagnostic`, `launchDiagnosticOf`, `withWireDiagnostic` (Task 3).
- The two lookups use `LauncherResume`. The admission refusal goes through `admissionRefusal` and keeps its code (`CodeInvalidParams`); only an `ErrACPSandboxRequired` refusal carries `sandbox_refused`, and any other admission error carries no diagnostic.

- [ ] **Step 1: Write the failing tests:**
  - `TestResumeRefusalCarriesDiagnosticAndStaysResumable` extends `TestSavedACPReplacementSandboxAdmission`'s table and its real `HubSpawner`:
    - The refusing rows expect `diagnostic.class == "sandbox_refused"`.
    - The "network preference only" row reaches `HubSpawner.Resume`, whose `fixture` lookup fails, and expects `diagnostic.class == "not_enabled"`.
    - A new row registers a manual `fixture` entry whose `command` names a missing path and expects `diagnostic.class == "spawn_failed"`. This is the spec's "harness no longer resolves" Resume case; a built-in id's `program_missing` follows the same `hubRefusalDiagnostic` path that `TestThreadStartLookupRefusalCarriesDiagnostic` covers.
    - After each refusal, a `thread/read` of the same ref has `Evener.ResumeRequired == true`, and `acpdiag.Load(root, "fixture")` gives `found == false`.
  - `TestResumeMissingProgramCarriesDiagnostic`, beside `TestResumeMissingProgramReachesTheWire`: the fake resume returns `withLaunchDiagnostic(missingProgramError(…), d, true)`. Expect `program` kept and `diagnostic.class` equal to `d.Class`.
  - `TestJoinedResumeCarriesDiagnostic`: a second caller joins a pending launch whose `Settle` error carries a diagnostic, using the fixtures in `cmd/evener-hub/pending_launch_hub_test.go`. The joined caller's error carries the diagnostic.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener-hub/ -run 'ResumeRefusalCarries|ResumeMissingProgramCarries|JoinedResumeCarries'` → FAIL.
- [ ] **Step 3: Implement.** **[follow-ups]** `hubRefusalDiagnostic` calls `Build`.
- [ ] **Step 4: Edit the product docs.** In `acp-harnesses.md`, say:
  - A failed New Session or Resume returns the diagnostic at the Detail tier, with the hub's own refusals included (`sandbox_refused`, and the resolution classes).
  - Those refusals write no record.
  - A Resume the hub refused leaves the thread resumable.

  Add the same surfaces to the S21 row in `subsystems.md`. Present tense, no dates.
- [ ] **Step 5: Run** Step 2 plus `go test -count=1 ./cmd/evener-hub/ -run 'Resume|SavedACP'` → PASS.
- [ ] **Step 6: Commit** `feat(acp): return the launch diagnostic on Resume refusals`.

### Task 5: Delegated child spawn failures carry the class and the Summary tier

Spec correction: a child's start failure does not refuse `delegate_start`. `delegate_start` has already admitted the child and answered a receipt (`agent/acpdelegate/controller.go:268`). The failure settles the child's run through `terminalFor` (`controller.go:893`), and the parent reads it with `delegate_read`. `Ending` is that settlement, so `Ending` carries the class and Summary.

**Files:**
- Modify:
  - `cmd/evener/serve_acp.go`: `recordLaunchDiagnostic` returns the diagnostic it built.
  - `cmd/evener/serve_acp_delegates.go`:
    - `recordLaunchFailure` returns it;
    - `bindChild` wraps its Lookup and `acpclient.Open` failures;
    - `Spawn` uses `spawnFailure`;
    - delete `spawnReason` (`:958-965`).
  - `agent/acpdelegate/driver.go:23-34`: `Ending` field comments.
  - `docs/product/acp-harnesses.md`: "Delegate to another harness".
- Test: `cmd/evener/serve_acp_delegation_lifecycle_test.go`

**Interfaces:**
- Produces (package `main` in `cmd/evener`):
  - `func recordLaunchDiagnostic(ctx context.Context, out io.Writer, in acpdiag.Input) (acpdiag.Diagnostic, bool)`.
  - `func (d *acpDelegateDriver) recordLaunchFailure(ctx context.Context, in acpdiag.Input) (acpdiag.Diagnostic, bool)`.
  - `type childLaunchError struct { err error; diagnostic acpdiag.Diagnostic }` with `Error()` returning `err.Error()` and `Unwrap()`.
  - `func spawnFailure(err error) acpdelegate.Ending`:
    - when the error is a `childLaunchError`: `Ending{Status: OutcomeFailed, Reason: string(diagnostic.Class), Error: acpdiag.Render(diagnostic.Summary())}`;
    - otherwise: `spawnFailed("unavailable", err)`.
- A spawn-time login requirement now settles with reason `login_required`. A mid-run login requirement keeps `"auth"` (`serve_acp_delegates.go:684`). No client reads either string.
- `errSpawnCancelled` is unchanged and records nothing.

- [ ] **Step 1: Write the failing tests:**
  - `TestServeACPDelegationSpawnFailureClosesChild` rows gain `wantReason`:
    - `auth-refused` gives `string(acpdiag.ClassLoginRequired)`;
    - `session-new-exit` gives `string(acpdiag.ClassExited)`.
  - `TestDelegateChildFailureRecordsHistory` additionally asserts:
    - `settled.Reason == string(got.Class)`;
    - `settled.Text != ""`;
    - when `got.PATH != ""`, `!strings.Contains(settled.Text, got.PATH)`, because PATH is a Detail field;
    - the existing check that `harnessTextMarker` is absent still holds.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener/ -run 'DelegationSpawnFailure|DelegateChildFailure'` → FAIL.
- [ ] **Step 3: Implement.** Update the `Ending` comments:
  - `Reason` lists "a harness diagnostic class for a failed start".
  - `Error` says it explains a failed run and, for a failed start, holds the diagnostic's Summary tier as text.

  Read `system-prompting.md` § "Actionable tool results". The Summary text is Evener's own prose rendered by `acpdiag.Render`. Review its next-step lines as a parent model would read them.
- [ ] **Step 4: Edit** the delegate section of `acp-harnesses.md`. A child that fails to start settles its run failed. The reason is the failure class and the text is the diagnostic's summary, which the parent reads with `delegate_read`. The harness's own output stays in the host record.
- [ ] **Step 5: Run** `go test -count=1 ./cmd/evener/ -run 'Delegation|DelegateChild|ACPStart|ACPResume'` → PASS.
- [ ] **Step 6: Commit** `feat(acp): settle a failed delegated start with its diagnostic class and summary`.

### Task 6: Web: New Session and Resume failures render the diagnostic

**Files:**
- Modify:
  - `appwire-client/typescript/errors.ts`: `harnessDiagnosticOf`, next to `mutationErrorData` at `:480`.
  - `appwire-client/typescript/index.ts`: export it.
  - `cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx`:
    - `reportStartFailure` (`:2965`);
    - `handleSpawn` (`:2974`);
    - the notice area near the Start reason (`:3485-3545`).
  - `cmd/evener-hub/frontend/src/panes/session/ConversationBody.tsx`: `HarnessReconnect` (`:968-990`).
- Create: `cmd/evener-hub/frontend/src/panes/harness/HarnessDiagnosticNotice.tsx`, with a `.test.tsx` and, if needed, a `.module.css`.
- Test: `appwire-client/typescript/errors.test.ts`, `cmd/evener-hub/frontend/src/panes/spawn/Spawn.submit.test.tsx`, `cmd/evener-hub/frontend/src/panes/session/Session.resume.test.tsx`

**Interfaces:**
- Consumes: the generated `HarnessDiagnostic` type (phase 2, with `headline` from Task 2).
- Produces:
  - `export function harnessDiagnosticOf(error: unknown): { diagnostic: HarnessDiagnostic; text: string } | undefined`. It applies only to a `WireError` whose `data.diagnostic` is an object with a string `class`. `text` is `data.diagnosticText`, or `""` when that is absent.
  - `export function HarnessDiagnosticNotice(props: { diagnostic: HarnessDiagnostic; text: string; "data-testid"?: string }): JSX.Element`:
    - an `InlineNotice` with `tone="danger"`, `live="alert"`, `title={diagnostic.headline}`, and `diagnostic.nextStep` as its body;
    - when `text` is non-empty, a controlled, initially closed `Disclosure` holding one `<CodeBlock text={text} copyLabel="Copy diagnostics" fold={false} />`. This matches phase 2's Settings expand (`src/panes/settings/sections/harnessLastFailure.tsx`). No per-field rows.
- `Spawn.tsx` keeps a `startDiagnostic` state:
  - `reportStartFailure` sets it from `harnessDiagnosticOf(err)`, alongside the existing toast;
  - `handleSpawn` clears it when it dispatches;
  - a change of the selected harness clears it;
  - it renders as `<HarnessDiagnosticNotice data-testid="spawn-harness-diagnostic" …/>`.
- `HarnessReconnect` keeps a `diagnostic` state. It is set in the `catch`, alongside the existing toast, and cleared when Resume is pressed. It renders below the button with `data-testid="resume-harness-diagnostic"`.

- [ ] **Step 1: Write the failing tests:**
  - `errors.test.ts`, `harnessDiagnosticOf`:
    - returns the object for `new WireError(…, {diagnostic: {class: "exited", …}})`;
    - returns `undefined` for no data, non-object `diagnostic`, a missing `class`, and a non-`WireError`.
  - `HarnessDiagnosticNotice.test.tsx`:
    - `shows the headline and next step it is given`: the fixture uses the markers `HEADLINE-MARKER` and `NEXT-STEP-MARKER`.
    - `keeps harness output behind the disclosure`: `text` holds `STDERR-MARKER`. The marker is not in the document until the disclosure summary is clicked, and then it is. Clicking the copy control writes `text` to the clipboard (install `navigator.clipboard` as phase 2's Settings test does).
    - `renders no disclosure without text`: with `text: ""`, the headline and next step render and there is no `summary` element.
  - `Spawn.submit.test.tsx`:
    - `a refused harness start shows its diagnostic and keeps the draft retryable`: the fake `thread/start` throws a `WireError` with `{mutationOutcome: "notAccepted", clientMutationId, diagnostic}`. Expect:
      - `findByTestId("spawn-harness-diagnostic")` contains `HEADLINE-MARKER`;
      - Start is enabled;
      - the prompt keeps its text;
      - `pendingStart` is `null`.
    - `an uncertain harness start shows its diagnostic`: `{mutationOutcome: "unknown", retryDisposition: "blocked", diagnostic}`.
    - `the next start clears the harness diagnostic`: the second `thread/start` hangs, and the notice is gone after Start is pressed again.
  - `Session.resume.test.tsx`, beside the test at `:690`:
    - `a refused resume shows its diagnostic`: the `thread/resume` handler throws a `WireError` with `diagnostic`. Expect `resume-harness-diagnostic` to contain `HEADLINE-MARKER` and the Resume harness button enabled again.
- [ ] **Step 2: Run** these, each → FAIL:
  - `cd cmd/evener-hub/frontend && npx vitest run src/panes/harness src/panes/spawn/Spawn.submit.test.tsx src/panes/session/Session.resume.test.tsx`
  - `cd appwire-client/typescript && npx vitest run errors.test.ts`
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the Step 2 commands, then `cd cmd/evener-hub/frontend && npx biome check --write <touched paths> && npm run typecheck` → PASS.
- [ ] **Step 5: Commit** `feat(web): show the harness diagnostic on New Session and Resume failures`.

### Task 7: iPhone: New Session and Resume failures render the diagnostic

**Files:**
- Modify:
  - `ios/Packages/EvenerKit/Sources/AppWire/WireErrors.swift`: `WireCallError.harnessDiagnostic`.
  - `ios/Packages/EvenerKit/Sources/EvenerCore/Launch/LaunchStore.swift`: `LaunchProblem` (`:52-64`) and the `thread/start` catch (`:1243-1268`).
  - `ios/Packages/EvenerUI/Sources/EvenerUI/NewSession/NewSessionSheet.swift`: `LaunchStatusSection` (`:240-300`), including `words(for:)` and `hubMessage` patterns.
  - `ios/Packages/EvenerUI/Sources/EvenerUI/Composer/HarnessReconnectBar.swift`.
- Create: `ios/Packages/EvenerUI/Sources/EvenerUI/Composer/HarnessDiagnosticView.swift`
- Test: `ios/Packages/EvenerKit/Tests/AppWireTests/WireCallErrorTests.swift`, `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Launch/LaunchStoreTests.swift`, `ios/Packages/EvenerUI/Tests/EvenerViewTests/HarnessDiagnosticViewTests.swift`

**Interfaces:**
- Consumes: generated `HarnessMissingErrorData.diagnostic: HarnessDiagnostic?` (Task 2).
- Produces:
  - `public var harnessDiagnostic: HarnessDiagnostic?` on `WireCallError`, which decodes `HarnessMissingErrorData` from `data`.
  - `LaunchProblem.notStarted(hubMessage: String, diagnostic: HarnessDiagnostic? = nil)` and `.uncertain(hubMessage: String?, retrySafe: Bool, diagnostic: HarnessDiagnostic? = nil)`. Both branches of the catch pass `wire?.harnessDiagnostic`.
  - `public var harnessDiagnosticText: String?` on `WireCallError`, which is `diagnosticText` from the same decode.
  - `struct HarnessDiagnosticView: View { let diagnostic: HarnessDiagnostic; let text: String? }`:
    - shows `headline` and `nextStep` in `.textStyle(.supporting)`;
    - when `text` is non-empty, it then shows a `DisclosureGroup` holding `Text(text)` in `.textStyle(.code)` with `.textSelection(.enabled)`;
    - no per-field rows;
    - identifiers `harness.diagnostic` and `harness.diagnostic.details`.
  - `LaunchProblem` carries the text alongside the diagnostic (`diagnosticText: String? = nil` on both cases).
  - `NewSessionSheet` shows the view under the problem's `StatusLine` when the problem has a diagnostic.
  - `HarnessReconnectBar` keeps `@State var diagnostic: HarnessDiagnostic?` from `(error as? WireCallError)?.harnessDiagnostic` and shows the view below the existing failed line.

- [ ] **Step 1: Write the failing tests:**
  - `WireCallErrorTests`:
    - `aHarnessRefusalCarriesItsDiagnostic`: data `{"evenerErrorInfo":"actionUnavailable","diagnostic":{"class":"exited","headline":"H"}}` gives `.harnessDiagnostic?.class == "exited"`.
    - `anErrorWithoutADiagnosticHasNone`.
  - `LaunchStoreTests`, beside the `notAccepted` test at `:1394`:
    - `aRefusedStartKeepsTheHarnessDiagnostic`: `store.problem == .notStarted(hubMessage: …, diagnostic: expected)`.
    - `anUncertainStartKeepsTheHarnessDiagnostic`.
  - `WireCallErrorTests`: `aHarnessRefusalCarriesItsDiagnosticText`. With data `{"diagnostic":{"class":"exited"},"diagnosticText":"T-MARKER"}`, `.harnessDiagnosticText == "T-MARKER"`. Drop `HarnessDiagnosticViewTests`, because the view has no logic beyond its inputs. If `ios/Packages/EvenerUI` has a snapshot or view-inspection pattern already in use, use it instead to assert that the details identifier is absent when `text` is nil.
- [ ] **Step 2: Implement** the property, the enum change (update every pattern match), the view and the two call sites.
- [ ] **Step 3: Verify on macOS CI:** push and confirm the `ios-swift.yml` job passes. On a Mac, run `ios/scripts/test-kit.sh --filter WireCallErrorTests`, `--filter LaunchStoreTests`, and `swift test --package-path ios/Packages/EvenerUI --filter HarnessDiagnosticViewTests` → PASS.
- [ ] **Step 4: Commit** `feat(ios): show the harness diagnostic on New Session and Resume failures`.

### Task 8: Android: New Session and Resume failures render the diagnostic

Android has no disclosure component. The Detail block is a local toggle built from the existing `Button` (`sheet/Grouped`). Jesse may prefer another presentation; see the question in the hand-off.

**Files:**
- Modify:
  - `mobile-native/src/newSession.ts`: `NewSessionForm` state at `:85`; the catch at `:661-695`.
  - `mobile-native/src/newSession/NewSessionForm.tsx`: next to `start-error` at `:280`.
  - `mobile-native/src/sessionControls.ts`: `ControlsState` at `:244`; the `run` catch at `:702`.
  - `mobile-native/src/screens.tsx`: the `reconnectHarness` notice at `:4159-4166`.
- Create: `mobile-native/src/session/HarnessDiagnosticDetails.tsx`, `mobile-native/src/session/HarnessDiagnosticDetails.test.tsx`
- Test: `mobile-native/src/newSession.test.ts`, `mobile-native/src/sessionControls.test.ts`

**Interfaces:**
- Consumes: `harnessDiagnosticOf` (Task 6), `HarnessDiagnostic` from `@evener/appwire-client`.
- Produces:
  - `NewSessionForm.diagnostic: { diagnostic: HarnessDiagnostic; text: string } | null`. Both failure branches set it from `harnessDiagnosticOf(error)`, and a new submit clears it.
  - `ControlsState.harnessDiagnostic: { diagnostic: HarnessDiagnostic; text: string } | null`. The catch sets it when `kind === "resume"`. The `run` publish that starts an action clears it.
  - `export function HarnessDiagnosticDetails(props: { diagnostic: HarnessDiagnostic; text: string; testID?: string }): JSX.Element`:
    - shows the headline and next step as `Text`;
    - when `text` is non-empty, a compact `Button` toggles one selectable `Text` of `text` in the `machine` mono style from `design/tokens.ts:138`;
    - no per-field rows.
- `NewSessionForm.tsx` renders it with `testID="start-harness-diagnostic"`. `screens.tsx` renders it under the `reconnectHarness` notice with `testID="resume-harness-diagnostic"` when `controlsState.lastAction === "resume"`.

- [ ] **Step 1: Write the failing tests:**
  - `newSession.test.ts`:
    - `a refused start keeps the harness diagnostic`: a `notAccepted` `WireError` with `diagnostic` gives `form.diagnostic.class` equal to the fixture's class, and the input is kept.
    - `a start failure without a diagnostic has none`.
  - `sessionControls.test.ts`: `a refused resume keeps the harness diagnostic`.
  - `HarnessDiagnosticDetails.test.tsx`: `keeps harness output behind its toggle`. `text` holds `STDERR-MARKER`, which is absent until the toggle is pressed and then present. With `text: ""` there is no toggle. Render with `renderNative.testkit.tsx`.
- [ ] **Step 2: Run** `cd mobile-native && npx vitest run src/newSession.test.ts src/sessionControls.test.ts src/session/HarnessDiagnosticDetails.test.tsx` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the Step 2 command, then `cd mobile-native && npm run check && npm run lint` → PASS.
- [ ] **Step 5: Commit** `feat(android): show the harness diagnostic on New Session and Resume failures`.

### Task 9: Branch gate and screenshots for Jesse

- [ ] **Step 1: Run** `make lint` once for the branch → PASS (it includes `lint-generated`).
- [ ] **Step 2: Render each surface in a dev build for screenshots.**

  Setup:
  1. Run `make build-runtime`.
  2. Start a disposable hub with the recipe in `docs/developing-evener/testing.md` § "A Disposable Hub Needs Its Own HOME" (`e2e_isolate_home "$run_dir"; ./evener hub -addr 127.0.0.1:0 -evener ./evener`).
  3. In the isolated `$HOME/.local/state/evener/acp-harnesses.toml`, register a manual entry `id = "broken"` whose `command` is an executable script that runs `echo broken-harness-output >&2; exit 7`.

  Surfaces:
  - **New Session, worker failure:** pick host and harness `broken`, then Start. The class is `exited`, and the draft stays retryable.
  - **New Session, hub refusal:** write `sandbox='restricted'` to the hub's user `launch.toml`, then Start. The class is `sandbox_refused`.
  - **Resume, hub refusal:**
    1. Create a thread with a harness that binds (for example an installed `opencode`, registered as `[[harness]] id = "opencode"`).
    2. Shut the session down from its menu.
    3. Remove its registry entry.
    4. Choose Resume harness. The class is `not_enabled`, and the thread still offers Resume harness.
  - **iPhone and Android:** pair the simulator or emulator dev clients with this hub and repeat the three recipes.
  - **Delegate:** opt a root into children with `[mcp.opencode] tools = true` and `children = ["broken"]`. Ask it to start a `broken` child and read the result; the settled run's reason is `exited`.
- [ ] **Step 3: Commit** nothing; attach the screenshots to the PR description.
