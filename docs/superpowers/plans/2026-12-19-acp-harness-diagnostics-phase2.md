# ACP Harness Launch Diagnostics (Phase 2: Settings) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Settings → External harnesses shows each harness's shadowed agent and Node copies and its latest recorded launch failure, and expanding that failure fetches the full diagnostic from the selected host so it can be read and copied.

**Architecture:** `evener/harness/list` (polled every 2 s) gains `shadowed`, mapped from phase 1's inventory, and `lastFailure`, the Summary tier of the profile's record read with `acpdiag.Load`. A new hub read, `evener/harness/diagnostic {id}`, answers with the Detail tier and `text` from `acpdiag.Render`. It joins the host-request catalog, so a remote host answers from its own record. One converter, `harnessDiagnosticWire`, turns `acpdiag.Diagnostic` into `appwire.HarnessDiagnostic` for both requests, and Phase 3 reuses it. The web row composes existing widgets only. The TypeScript and Swift clients are regenerated from AppWire.

**Tech Stack:** Go 1.27 (go.work workspace), AppWire generators (`internal/appwirets`, `internal/appwireswift`, `internal/appwiredoc`, run by `make generate`), React and TypeScript in `cmd/evener-hub/frontend` (Vitest + jsdom, Biome).

**Spec:** `docs/superpowers/specs/2026-12-17-acp-harness-diagnostics-design.md` (Phasing item 2; read "The diagnostic", "Where each diagnostic goes", "Surfaces and audience" and the Settings mock). Phase 1 shipped as PR #9044; its plan is `docs/superpowers/plans/2026-12-17-acp-harness-diagnostics-phase1.md`. The plan argues from the spec.

## Global Constraints

- Phase 1 (#9044) and #9037 are on `origin/main`; branch from `origin/main`. Do not change what resolution chooses, `Lookup`'s errors, the Settings action set, capture, scrubbing, classification, or when records are written or cleared.
- Record file: `harness-diagnostics/<id>.json` under `userdirs.DefaultStateRoot()`, read only through `acpdiag.Load` (`internal/acpdiag/record.go:41`). A missing file is `found == false`. Nothing in this phase writes or deletes a record.
- The `evener/harness/list` path stays cheap: one `acpdiag.Load` per row. It never runs an agent, `Profile.Version`, or `acpdiag.Build`.
- Tiers: the Settings row carries `Diagnostic.Summary()` only (no `path`, `account`, `declaredEnv`, `peer`, `stderr`, `error`). Only `evener/harness/diagnostic` returns the Detail tier.
- `Connection` keeps meaning the last Check result. A recorded failure never changes `Connection`, an action, or availability.
- Parallel lanes. A follow-ups PR changes `acpdiag.Diagnostic`'s `Exit` and `Peer` field types to acpdiag-owned types (same field names and JSON) and moves `acpdiag.Build`, `classify` and `acpprofile.FromSessionConfigOptions`. Phase 2 code reads those fields by field access, never names an `acpclient` type, never calls `Build`, and does not edit `acpdiag.Diagnostic`, `Summary`, `Build` or `classify`. Its only `internal/acpdiag` edit is exporting `headline` as `Headline` (Task 2). Phase 3 reuses `appwire.HarnessDiagnostic` and `harnessDiagnosticWire` exactly as Task 2 defines them.
- Wire conventions: camelCase JSON in `appwire/`, times as Unix epoch milliseconds, Detail fields `omitempty`. No AppWire protocol-version bump: the additions are optional fields and one new method (`docs/developing-evener/README.md`, "First contribution").
- Generated outputs (`docs/appwire-protocol.md`, `appwire-client/typescript/types.gen.ts`, `ios/Packages/EvenerKit/Sources/AppWireTypes/Generated`, `ios/Packages/EvenerKit/Tests/AppWireTypesTests/Generated`, `ios/Packages/EvenerKit/Tests/AppWireTypesTests/Fixtures/conformance.json`) come only from `make generate` (`make/repo.mk:72`, directives at `appwire/doc.go:29-31`). Commit them with the wire change that produced them; never hand-edit them. `make lint-generated` (`make/linting.mk:240`) fails on stale output. Swift compiles only in CI (`.github/workflows/ios-swift.yml`); this host has no `swift`.
- Web UI: build from `src/widgets` through its barrel. Use existing widgets and props only: `PropertyList`, `Disclosure` (controlled), `CodeBlock`, `ShellCommandBlock`, `InlineNotice`, `Loader`, `formatAbsoluteTime`. No new widget, widget prop, raw `<button>`/`<input>`/`<select>`/`<textarea>`, or CSS reaching into a widget. Layout CSS uses tokens only. `node scripts/ds-audit.mjs` counts must not rise.
- Phase 2 renders on the web only. `mobile-native` has no harness Settings screen: no file under `mobile-native/src` reads `evener/harness/list` or `HarnessEntry`, and no Swift outside `Generated/` uses them. Regenerated types reach both trees unused.
- Tests: no assertion on copy (`AGENTS.md`; `docs/developing-evener/testing.md#copy-is-not-a-test-oracle`). Markers and sentinels in fixtures are data, and the `evener doctor harnesses --harness <id>` invocation is a CLI contract. The Copy test compares the clipboard value with the response's `text`. The frontend has no jest-dom; assert on the DOM directly. Run targeted tests locally and let CI run the full suites. Pipe test output only under `set -o pipefail`.
- Frontend setup: if `cmd/evener-hub/frontend/node_modules` is absent, follow `docs/developing-evener/testing.md` "Frontend setup boundary" (`cmp` this tree's `package-lock.json` against a lockfile-matched install, then `ln -s`) or run `make web-preflight`. Never `npm ci` through a symlinked `node_modules`. Run Biome only from `cmd/evener-hub/frontend`, never `npx biome` at the root.
- Every production symbol has a production caller. Comments state invariants; history goes in commit messages. Linux and Darwin only.
- Steps use single-line commands: no helper scripts, python, or multi-line heredocs. Run `git status --short` before each `git add` and stage by path.
- Product docs change in the same PR (Task 6), including `docs/product/browser-data-flows.md`, because the browser gains a new read.

## Review Focus

1. Output from an earlier failure must never appear under a newer one. A failure recorded while the row is expanded collapses the old output, and the next expand fetches the new failure (Task 5: `a new failure replaces the expanded output with its own`).
2. A record cleared by a successful launch between the poll and the expand must read as "nothing recorded", without an endless loader or an empty copy (Task 3: `TestHarnessDiagnosticRequestWithoutRecordIsEmpty`; Task 5: `a cleared record reads as cleared, with nothing to copy`).
3. A truncated or hand-edited record must not break the 2 s poll or other rows, and the expand must report it without echoing the file (Task 2: `TestHarnessListOmitsUnreadableRecord`; Task 3: `TestHarnessDiagnosticRequestUnreadableRecordIsUnavailable`).
4. A record without a time (zero `Time`) must not render a 1970 date (Task 2: the converter omits `time`, `TestHarnessDiagnosticWireOmitsZeroTime`; Task 4: `a failure without a time renders no time`).
5. A remote host's row must read that host's record through the proxy, never the controller's (Task 3: the handler reads only the answering hub's state root, and the proxy policy table forwards the method; Task 5 asserts the forwarded `host`).

---

### Task 1: Shadowed copies on the harness row

**Files:**
- Create: `cmd/evener-hub/harness_wire.go`
- Modify: `appwire/types_harness_admin.go:18-51` (`HarnessEntry.Shadowed`, new `HarnessCandidate`), `cmd/evener-hub/app_harness_admin.go:39-56` (`harnessEntry`), generated outputs (Global Constraints)
- Test: `cmd/evener-hub/app_harness_admin_test.go:25` (`TestHarnessEntryCarriesResolutionFacts`)

**Interfaces:**
- Consumes: `acpprofile.InventoryEntry.Shadowed []acpprofile.Candidate` and `Candidate{Program, Path string; State CandidateState}` (phase 1, `internal/acpprofile/candidates.go:23`).
- Produces:
  - `type HarnessCandidate struct { Program string \`json:"program"\`; Path string \`json:"path"\`; State string \`json:"state"\` }`, where `State` is `"shadowed"` or `"not_executable"`.
  - `HarnessEntry.Shadowed []HarnessCandidate \`json:"shadowed,omitempty"\``.
  - `func harnessCandidatesWire(cs []acpprofile.Candidate) []appwire.HarnessCandidate` in `harness_wire.go`. It returns nil for an empty input. Task 2 reuses it.

- [ ] **Step 1: Extend `TestHarnessEntryCarriesResolutionFacts`.** Add `Shadowed: []acpprofile.Candidate{{Program: "codex", Path: "/opt/homebrew/bin/codex", State: acpprofile.CandidateShadowed}, {Program: "node", Path: "/usr/bin/node", State: acpprofile.CandidateNotExecutable}}` to the input. Assert `entry.Shadowed` equals `[]appwire.HarnessCandidate{{"codex", "/opt/homebrew/bin/codex", "shadowed"}, {"node", "/usr/bin/node", "not_executable"}}`. Add a second `harnessEntry` call with no `Shadowed` and assert `entry.Shadowed == nil`.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener-hub/ -run '^TestHarnessEntryCarriesResolutionFacts$'`. Expect a build failure: `Shadowed` is undefined on `appwire.HarnessEntry`.
- [ ] **Step 3: Implement.** Add the type and field. `harnessEntry` sets `r.Shadowed = harnessCandidatesWire(e.Shadowed)`.
- [ ] **Step 4: Run** Step 2's command → PASS. Then run `go vet ./cmd/evener-hub/ ./appwire/`.
- [ ] **Step 5: Regenerate** with `make generate`. Then run `git status --short` and confirm only the files listed above and the generated outputs changed.
- [ ] **Step 6: Commit** the files above plus the generated outputs: `feat(hub): report shadowed agent and Node copies on harness rows`.

### Task 2: The wire diagnostic and the row's latest failure

**Files:**
- Modify: `appwire/types_harness_admin.go` (new wire types, `HarnessEntry.LastFailure`), `cmd/evener-hub/harness_wire.go` (converter and `harnessMissingWire`), `cmd/evener-hub/app_harness_admin.go:39-111` (`harnessEntry` uses `harnessMissingWire`; `list` reads the record), `internal/acpdiag/render.go:16,79` (export `headline` as `Headline`), generated outputs
- Create: `cmd/evener-hub/harness_wire_test.go`, `cmd/evener-hub/harness_diagnostic_helpers_test.go`
- Test: `cmd/evener-hub/app_harness_admin_test.go`

**Interfaces:**
- Consumes: `acpdiag.Diagnostic`, `Summary()`, `Load(root, id string) (Diagnostic, bool, error)`, `Render(d Diagnostic) string` (phase 1); `harnessCandidatesWire` (Task 1).
- Produces (all names are Phase 3's contract):
  - `func Headline(d Diagnostic) string` in `internal/acpdiag/render.go`: the existing `headline` renamed, its one call in `Render` updated, and a doc comment saying it is the line `Render` leads with.
  - `appwire.HarnessDiagnostic`, with camelCase keys that mirror the record's snake_case keys one-for-one, plus one derived key, `headline`:
    `ID string "id"`; `Time int64 "time,omitempty"` (epoch ms, omitted when the Go time is zero); `Launcher string "launcher"`; `WorkingDir string "workingDir,omitempty"`; `Class string "class"`; `Headline string "headline"`; `NextStep string "nextStep"`; `Step string "step,omitempty"`; `ElapsedMS int64 "elapsedMs"`; `Exit HarnessExit "exit"`; `Resolution HarnessResolution "resolution"`; `InitializeName string "initializeName,omitempty"`; `InitializeVersion string "initializeVersion,omitempty"`; `AgentVersion string "agentVersion,omitempty"`. Detail tier: `Path string "path,omitempty"` (the `PATH` the harness received); `Account string "account,omitempty"`; `DeclaredEnv []HarnessEnvName "declaredEnv,omitempty"`; `Peer *HarnessPeerError "peer,omitempty"`; `Stderr string "stderr,omitempty"`; `Error string "error,omitempty"`.
  - `HarnessExit { Code int "code"; Signal string "signal"; ByEvener bool "byEvener"; Confirmed bool "confirmed" }`.
  - `HarnessPeerError { Code int "code"; Message string "message"; Data json.RawMessage "data,omitempty" }`.
  - `HarnessEnvName { Name string "name"; Set bool "set" }`.
  - `HarnessResolution`, every key `omitempty`: `source`, `registryPath`, `connector`, `connectorVersion`, `agent`, `agentPath`, `command`, `agentRealPath`, `node`, `missing *HarnessMissing`, `launchBlocked bool`, `shadowed []HarnessCandidate`, `registryError`.
  - `Class` and `Launcher` are plain strings, not generated enums, so Phase 3's `sandbox_refused` needs no client change.
  - `HarnessEntry.LastFailure *HarnessDiagnostic \`json:"lastFailure,omitempty"\``.
  - `func harnessDiagnosticWire(d acpdiag.Diagnostic) appwire.HarnessDiagnostic`, written entirely by field access (`d.Exit.Code`, `d.Peer.Message`, `json.RawMessage(d.Peer.Data)`, ...), with `Headline: acpdiag.Headline(d)`.
  - `func harnessMissingWire(m *acpprofile.MissingFact) *appwire.HarnessMissing` (nil in, nil out). `harnessEntry` and the converter both use it, replacing the inline mapping at `app_harness_admin.go:46-48`.
- `list` adds, after `r := harnessEntry(entry)`: when `acpdiag.Load(root, entry.ID)` returns `found` with no error, `r.LastFailure` is the converted `d.Summary()`. An error leaves `LastFailure` nil and logs nothing, because the poll runs every 2 s. Task 3's request and `evener doctor harnesses` report the unreadable record.

- [ ] **Step 1: Write the fixture helper.** In `harness_diagnostic_helpers_test.go`, `recordedDiagnostic(t *testing.T, id string) acpdiag.Diagnostic` unmarshals a JSON literal in the record format (the tags in `internal/acpdiag/diagnostic.go`) that sets every field to a non-zero value, with `class` `"harness_error"`. That includes every `exit` boolean, `peer` with `data`, `resolution.missing`, one `resolution.shadowed` entry, `resolution.launch_blocked: true`, and one `declared_env` with `set: true`. The markers are `stderr` `"STDERR-MARKER-7d1\n"`, `peer.message` `"PEER-MARKER-7d1"`, `error` `"ERROR-MARKER-7d1"`, `account` `"ACCOUNT-MARKER-7d1"` and `path` `"/marker-7d1/bin"`. Unmarshalling the record format, instead of writing a Go literal, keeps the tests free of `acpclient` type names.
- [ ] **Step 2: Write the failing tests** in `harness_wire_test.go`:
  - `TestHarnessDiagnosticWireMirrorsTheRecord`: for each pair, from `acpdiag.Diagnostic` to `appwire.HarnessDiagnostic`, `Resolution` to `HarnessResolution`, and the types of the `Exit`, `Peer` (element), `DeclaredEnv` (element), `Resolution.Missing` (element) and `Resolution.Shadowed` (element) fields to `HarnessExit`, `HarnessPeerError`, `HarnessEnvName`, `HarnessMissing` and `HarnessCandidate`, reflect over the JSON tag names. Convert each Go snake_case key to camelCase and assert that the set equals the wire set. The only extra wire key allowed is `headline` on `HarnessDiagnostic`. Field types come from `reflect.TypeFor[acpdiag.Diagnostic]().FieldByName(...)`, so no `acpclient` name appears.
  - `TestHarnessDiagnosticWireCarriesEveryField`: `w := harnessDiagnosticWire(recordedDiagnostic(t, "fixture"))`. A reflective walk finds no zero leaf in `w`. `w.Time == d.Time.UnixMilli()`, `w.Headline == acpdiag.Headline(d)`, and `w.Peer.Data` holds JSON equal to the fixture's `data`.
  - `TestHarnessDiagnosticWireSummaryOmitsDetail`: marshal `harnessDiagnosticWire(d.Summary())` and decode it into `map[string]json.RawMessage`. The keys `path`, `account`, `declaredEnv`, `peer`, `stderr` and `error` are absent, and `class`, `headline`, `nextStep`, `exit` and `resolution` are present. The marshalled bytes contain none of the five markers.
  - `TestHarnessDiagnosticWireOmitsZeroTime`: marshal `harnessDiagnosticWire(acpdiag.Diagnostic{ID: "fixture"})`. It has no `time` key.
- [ ] **Step 3: Write the failing list tests** in `app_harness_admin_test.go`. Each uses `acpTestHost(t)`, which registers the manual `fixture` row, plus `h := new(harnessAdmin)` and `harnessRow`:
  - `TestHarnessListCarriesTheLatestFailureSummary`: `acpdiag.Record(root, recordedDiagnostic(t, "fixture"))`. The `fixture` row's `LastFailure` is non-nil with `Class == "harness_error"` (the fixture's class), a non-empty `Headline`, and empty `Path`, `Account`, `Stderr` and `Error`, with nil `Peer` and nil `DeclaredEnv`. The marshalled row contains no marker. The `opencode` row has nil `LastFailure`.
  - `TestHarnessListOmitsUnreadableRecord`: write `{"id":"fixture","stderr":"RECORD-MARKER` (truncated) to `filepath.Join(root, "harness-diagnostics", "fixture.json")`, mode 0600. `h.list` returns no error, the `fixture` row has nil `LastFailure`, and the other rows are listed.
  - `TestHarnessListNeverRunsTheAgent`: put an executable `opencode` on `PATH` (`t.Setenv`) whose body is `#!/bin/sh` followed by appending a line to a temp count file. Record a diagnostic for `opencode`, then call `h.list` twice. The count file does not exist.
- [ ] **Step 4: Run** `go test -count=1 ./cmd/evener-hub/ -run 'TestHarnessDiagnosticWire|TestHarnessList'`. Expect a build failure: the wire types, `harnessDiagnosticWire` and `acpdiag.Headline` are undefined.
- [ ] **Step 5: Implement** the types, `Headline`, the converter, `harnessMissingWire`, and the `list` read described above.
- [ ] **Step 6: Run** Step 4's command plus `go test -count=1 ./internal/acpdiag/ ./cmd/evener-hub/ -run 'TestHarnessEntry|Render'` → PASS.
- [ ] **Step 7: Regenerate** with `make generate`. Run `go test -count=1 ./appwire/ ./internal/appwirets/ ./internal/appwireswift/` → PASS. Run `git status --short` and confirm the changed set.
- [ ] **Step 8: Commit** the files above plus the generated outputs: `feat(hub): carry each harness's latest failure on the Settings inventory`.

### Task 3: `evener/harness/diagnostic`

**Files:**
- Modify: `appwire/types_protocol.go:146-148` (constant), `appwire/protocol.go:245-247` (catalog row), `appwire/types_harness_admin.go` (params and response), `appwire/host_request.go:17-19,92-100` (allow-list row and rationale), `cmd/evener-hub/app_host_admin.go:42-47` (read-only remainder comment), `cmd/evener-hub/app_harness_admin.go` (handler), `cmd/evener-hub/app_rpc.go:1453-1455` (registration), generated outputs
- Test: `cmd/evener-hub/app_harness_admin_test.go`, `cmd/evener-hub/app_host_admin_test.go:484-487` (policy table), `:781-783` (settings-pane list), `:1850-1877` (`readOnly`), `cmd/evener-hub/app_rpc_test.go:1408-1411` (handler set)

**Interfaces:**
- Consumes: `harnessDiagnosticWire` (Task 2); `acpdiag.Load`, `acpdiag.Render`; `acpprofile.ValidID` (`internal/acpprofile/profile.go:50`).
- Produces:
  - `appwire.MethodEvenerHarnessDiagnostic = "evener/harness/diagnostic"`, with a catalog row `{MethodEvenerHarnessDiagnostic, HarnessDiagnosticParams{}, HarnessDiagnosticResponse{}, ScopeHub, "<one-line description>"}`.
  - `HarnessDiagnosticParams { ID string \`json:"id"\` }`.
  - `HarnessDiagnosticResponse { Diagnostic *HarnessDiagnostic \`json:"diagnostic,omitempty"\`; Text string \`json:"text,omitempty"\` }`.
  - `func (h *harnessAdmin) diagnostic(_ context.Context, p appwire.HarnessDiagnosticParams) (appwire.HarnessDiagnosticResponse, error)`. It validates `acpprofile.ValidID(p.ID)` (else `appwire.InvalidParams`) and resolves `userdirs.DefaultStateRoot()` (else `appwire.Unavailable`, as `list` does). On `found`, it answers `Diagnostic: harnessDiagnosticWire(d)` (Detail) and `Text: acpdiag.Render(d)`. With no record it answers an empty response. A `Load` error becomes `appwire.Unavailable` with fixed text that never includes the error or the record's bytes.
- Catalog placement: the row joins `MethodEvenerHarnessList` and `MethodEvenerHarnessAction` at the top of `hostRequestMethods`, with a comment stating its audience. It carries harness stderr and the peer's error, scrubbed of the secrets Evener handed the harness but untrusted text that may hold secrets the harness read itself. Its readers are the same audience that can open this host's Settings and already reads the harness's transcripts. Reword the discovery block's sentence "none exposes a secret the admin families above do not already carry" so it stays true now that the admin families include harness output. The method is not added to `cmd/evener-hub/host_request_methods.txt` or `HOST_DEPENDENT_DISCOVERY_METHODS`, because Settings issues it, not the spawn form.
- A remote host answers from its own record: the proxy forwards the call unchanged, and the receiving hub's handler reads its own `userdirs.DefaultStateRoot()`.

- [ ] **Step 1: Write the failing tests.**
  - Add `"evener/harness/diagnostic": true` to the policy table, `appwire.MethodEvenerHarnessDiagnostic` to `TestHostAdminAllowListNamesEverySettingsPaneMethod`, to the `readOnly` set in `TestHostAdminMutationClassificationMatchesAllowList`, and to `TestHubRPCRegistersExpectedHandlerSet`'s expected list.
  - `TestHarnessDiagnosticRequestReturnsDetailAndText`: `acpTestHost`, then `acpdiag.Record(root, recordedDiagnostic(t, "fixture"))`. `h.diagnostic` for `fixture` returns a non-nil `Diagnostic` whose `Stderr` contains `STDERR-MARKER-7d1` and whose `Peer.Message` is `PEER-MARKER-7d1`. `Text` equals `acpdiag.Render(loaded)`, where `loaded` comes from `acpdiag.Load`, and contains `STDERR-MARKER-7d1`.
  - `TestHarnessDiagnosticRequestWithoutRecordIsEmpty`: no record → `Diagnostic == nil`, `Text == ""`, and a nil error.
  - `TestHarnessDiagnosticRequestRejectsANonProfileID`: `ID: "../escape"` → `assertWireCode(t, err, appwire.CodeInvalidParams)`.
  - `TestHarnessDiagnosticRequestUnreadableRecordIsUnavailable`: the truncated record from Task 2 → `assertWireCode(t, err, appwire.CodeUnavailable)`, and `err.Error()` does not contain `RECORD-MARKER`.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener-hub/ -run 'TestHarnessDiagnosticRequest|TestHostAdminAllowList|TestHostAdminMutationClassification|TestHubRPCRegistersExpectedHandlerSet'`. Expect a build failure: `MethodEvenerHarnessDiagnostic` and `h.diagnostic` are undefined.
- [ ] **Step 3: Implement** the constant, catalog row, types, allow-list row and rationale, the comment addition at `app_host_admin.go:42-47` (`harness/diagnostic` among the reads), the handler, and `appserver.HandleTyped(server.Router(), appwire.MethodEvenerHarnessDiagnostic, h.diagnostic)` beside `list` and `action`.
- [ ] **Step 4: Run** Step 2's command → PASS. Then run `go test -count=1 ./appwire/`.
- [ ] **Step 5: Regenerate** with `make generate`. Confirm that `appwire-client/typescript/types.gen.ts` lists `"evener/harness/diagnostic"` in `HOST_REQUEST_METHODS` and in `MethodTypes`. Run `go test -count=1 ./internal/appwirets/ ./internal/appwireswift/` → PASS, then `git status --short`.
- [ ] **Step 6: Commit** the files above plus the generated outputs: `feat(hub): add evener/harness/diagnostic for a harness's full failure`.

### Task 4: Web: shadowed copies, latest failure and doctor command on the row

**Files:**
- Create: `cmd/evener-hub/frontend/src/panes/settings/sections/harnessLastFailure.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/settings/sections/externalHarnesses.tsx:230-285` (shadowed lines after the agent path; the failure block after the connection line), `externalHarnesses.module.css` only if layout needs a class
- Test: `cmd/evener-hub/frontend/src/panes/settings/sections/externalHarnesses.test.tsx`

**Interfaces:**
- Consumes: generated `HarnessEntry.shadowed?: HarnessCandidate[]` and `HarnessEntry.lastFailure?: HarnessDiagnostic` (Tasks 1 and 2), imported as types from `@evener/appwire-client`.
- Produces: `export function HarnessLastFailure(props: { hostName: string; id: string; failure: HarnessDiagnostic })` in `harnessLastFailure.tsx`. `HarnessBody` renders it as `<HarnessLastFailure key={\`${entry.id}:${entry.lastFailure.time ?? ""}\`} ... />`, keyed so a new failure remounts it. Task 5 adds `client` and `host` props.
- Markup hooks: each shadowed copy is `<div data-shadowed={c.state}>` holding `<code>{c.path}</code>`. The failure block is `<div data-last-failure={failure.class}>` with children `[data-last-failure-time]` (only when `failure.time` is set, text from `formatAbsoluteTime(failure.time)`), the launcher and working directory, `[data-last-failure-headline]` (`failure.headline`) and `[data-last-failure-next-step]` (`failure.nextStep`). The doctor command is `<div data-doctor-command>` holding "on {hostName}:" and `<ShellCommandBlock command={\`evener doctor harnesses --harness ${id}\`} />`. Profile ids match `^[a-z0-9][a-z0-9_-]*$`, so they need no quoting. The copy around these values is the implementer's.

- [ ] **Step 1: Write the failing tests** with the file's existing `start`, `mount`, `row` and `action` helpers:
  - `a row lists the shadowed copies of its agent and Node from the wire`: the entry carries `shadowed: [{ program: "pi", path: "/shadow-fixture/pi", state: "shadowed" }, { program: "node", path: "/shadow-fixture/node", state: "not_executable" }]`. `row().querySelectorAll("[data-shadowed]")` has length 2, the `code` texts are the two paths, and the `data-shadowed` values are `"shadowed"` and `"not_executable"`. A second entry without `shadowed` or `lastFailure` has no `[data-shadowed]` and no `[data-last-failure]`.
  - `a row shows the latest failure and the doctor command without changing the connection result`: the entry has `connection: "opened"` and `lastFailure: { id, time: Date.UTC(2026, 11, 19, 14, 2), launcher: "session", workingDir: "/work/fixture-dir", class: "harness_error", headline: "HEADLINE-SENTINEL", nextStep: "NEXT-STEP-SENTINEL", elapsedMs: 800, exit: {...}, resolution: {} }`. `[data-last-failure]` has `data-last-failure="harness_error"`, the headline and next-step elements' `textContent` equal the sentinels, the block's `textContent` contains `/work/fixture-dir`, and `[data-last-failure-time]` exists. `row().querySelector("[data-doctor-command] pre")?.textContent` is `evener doctor harnesses --harness pi`. With the entry `{ ...pi, installed: true, registered: true }`, `[data-connection]` is still `"opened"`, and the row's `data-action` values are exactly `["disable", "check"]`, the same set `actions()` gives without a failure.
  - `a failure without a time renders no time`: the same failure without `time` → `[data-last-failure]` exists and `[data-last-failure-time]` is null.
- [ ] **Step 2: Run** `cd cmd/evener-hub/frontend && npx vitest run src/panes/settings/sections/externalHarnesses.test.tsx` → the three new tests FAIL.
- [ ] **Step 3: Implement** `HarnessLastFailure` and the two insertions in `HarnessBody`.
- [ ] **Step 4: Run** Step 2's command → PASS. Then run `cd cmd/evener-hub/frontend && npm run typecheck` and `cd cmd/evener-hub/frontend && npx biome check --write src/panes/settings/sections/externalHarnesses.tsx src/panes/settings/sections/harnessLastFailure.tsx src/panes/settings/sections/externalHarnesses.test.tsx`.
- [ ] **Step 5: Commit** the touched frontend files: `feat(web): show shadowed copies and the latest harness failure in Settings`.

### Task 5: Web: expandable harness output with Copy diagnostics

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/settings/sections/harnessLastFailure.tsx`, `externalHarnesses.tsx` (pass `client` and `host`)
- Test: `cmd/evener-hub/frontend/src/panes/settings/sections/externalHarnesses.test.tsx`

**Interfaces:**
- Consumes: `hostRequest(client, host, "evener/harness/diagnostic", { id })` from `@evener/appwire-client` (`appwire-client/typescript/hostRouting.ts:84`), typed once Task 3's regenerated `HOST_REQUEST_METHODS` includes the method. `HarnessDiagnosticResponse` comes from Task 3.
- Produces: `HarnessLastFailure` gains `client: AppwireClientLike` and `host: string`, the routing key `HarnessBody` already holds. It renders a controlled `Disclosure` (`open`, `onOpenChange`, `data-testid={\`harness-output-${id}\`}`) whose summary names the harness output. Opening it issues one request when the component holds no ready reply, so a ready reply is reused until the component remounts for a new failure. The body is one element `[data-diagnostic-state]` in one of four states:
  - `loading`: `Loader`.
  - `unavailable`: `InlineNotice`. The request failed; the next open retries.
  - `cleared`: `InlineNotice`. The reply has no `diagnostic`.
  - `ready`: `<CodeBlock text={reply.text} copyLabel="Copy diagnostics" fold={false} />`. Its copy control writes `text`, and `fold={false}` because the output is what the reader opened.
  A reply that arrives after unmount is dropped, using the file's existing ticket pattern.
- Placement ruling: the copy control lives in the expanded output. `CopyButton` takes its text up front, and a clipboard write after an awaited fetch can lose the user gesture. The row-level button in the mock is a question for Jesse.

- [ ] **Step 1: Write the failing tests.** Each fake `evener/host/request` handler answers `evener/harness/list` with a `pi` entry carrying a `lastFailure` and records each `evener/harness/diagnostic` call's `{ host, params }`. Install a clipboard with `Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } })`, and reset it to `undefined` in `afterEach`. Open and close the disclosure by `fireEvent.click` on the `summary` inside `screen.getByTestId("harness-output-pi")`.
  - `expanding the harness output reads the selected host's diagnostic once and copies its text`: after the first render and one visibility-driven re-read (the hidden-to-visible `visibilitychange` pattern at `externalHarnesses.test.tsx:368-371`), zero diagnostic calls are recorded. Open the disclosure, and the reply is `{ diagnostic: {...}, text: "DIAGNOSTIC-TEXT-SENTINEL\nsecond line" }`. Await `[data-diagnostic-state="ready"]`. The calls equal `[{ host: "beta", params: { id: "pi" } }]`. Clicking the only button inside the ready element calls `writeText` exactly once with the reply's `text`. Close and reopen, and there is still one call.
  - `a failed diagnostic read reports in place and retries on the next expand`: the first call throws. `[data-diagnostic-state="unavailable"]` appears with no button inside it, and `[data-last-failure]` is still present. Close and reopen, and the second call succeeds and reaches `ready`.
  - `a cleared record reads as cleared, with nothing to copy`: the reply is `{}` → `[data-diagnostic-state="cleared"]`, no button inside it, and `writeText` never called.
  - `a new failure replaces the expanded output with its own`: open the disclosure and reach `ready` with text A. The list then answers a `lastFailure` with a later `time`. Trigger a visibility re-read, then wait until `[data-diagnostic-state]` is gone, which means the disclosure collapsed. Reopen, and a second call is recorded and the code block shows text B.
- [ ] **Step 2: Run** `cd cmd/evener-hub/frontend && npx vitest run src/panes/settings/sections/externalHarnesses.test.tsx` → the four new tests FAIL.
- [ ] **Step 3: Implement** as described in the Interfaces block.
- [ ] **Step 4: Run** Step 2's command → PASS. Then run `cd cmd/evener-hub/frontend && npm run typecheck`, `cd cmd/evener-hub/frontend && npx biome check --write src/panes/settings/sections/externalHarnesses.tsx src/panes/settings/sections/harnessLastFailure.tsx src/panes/settings/sections/externalHarnesses.test.tsx`, and `cd cmd/evener-hub/frontend && node scripts/ds-audit.mjs`. The audit counts must equal those on `origin/main`.
- [ ] **Step 5: Commit** the touched frontend files: `feat(web): expand a harness failure's output and copy its diagnostics`.

### Task 6: Product docs and final verification

**Files:**
- Modify: `docs/product/acp-harnesses.md:29` (row facts: shadowed copies and the latest failure's class and next step), `docs/product/acp-harnesses.md:102-112` (a Settings paragraph in "Diagnose a harness that will not start"; the Detail tier is shown by the host's `evener doctor harnesses` and by expanding the row's harness output, which reads the selected host's own record; Copy diagnostics copies the same text; `Connection` still reports the last Check), `docs/product/browser-data-flows.md:301-306` (Operations: the inventory poll carries only the failure's Summary, and expanding reads `evener/harness/diagnostic` from the selected host on demand), `docs/product/subsystems.md:616` (S21 row: Settings shows the latest failure and fetches its Detail on expand)

- [ ] **Step 1: Edit** the three documents in present tense, with no dates or rollout notes.
- [ ] **Step 2: Run** `make lint` once for the branch → PASS. It includes `lint-generated` and Biome.
- [ ] **Step 3: Commit** `docs(acp): document harness diagnostics in Settings`.
- [ ] **Step 4: Render a Settings row with a recorded failure for Jesse's screenshot.** This uses a dev build, a real hub and a real failing Check, with no mocks. The stub `opencode` in `bin1` fails before `initialize`, and its copy in `bin2` is the shadowed one. The env, files and hub flags are the ones `evener-dev dev web-e2e-server` uses (`cmd/evener-dev/webe2eserver.go:149-152,193,297-314`). Run from the worktree root:
  - `make build-runtime`
  - `lab=$(mktemp -d) && mkdir -p "$lab/home" "$lab/config/evener" "$lab/state/evener" "$lab/cache" "$lab/tmp" "$lab/bin1" "$lab/bin2"`
  - `printf '#!/bin/sh\necho "fixture harness: configuration rejected" >&2\nexit 3\n' > "$lab/bin1/opencode" && printf '#!/bin/sh\nexit 0\n' > "$lab/bin2/opencode" && chmod 0755 "$lab/bin1/opencode" "$lab/bin2/opencode"`
  - `printf 'enabled = ["opencode"]\n' > "$lab/state/evener/acp-harnesses-managed.toml" && printf 'sandbox = "off"\n' > "$lab/config/evener/launch.toml" && printf 'plugin_auto_upgrade = false\n' > "$lab/config/evener/hub.toml" && printf 'screenshot-token-7d1\n' > "$lab/state/evener/auth-token"`
  - `env -i PATH="$lab/bin1:$lab/bin2:/usr/bin:/bin" HOME="$lab/home" XDG_CONFIG_HOME="$lab/config" XDG_STATE_HOME="$lab/state" XDG_CACHE_HOME="$lab/cache" TMPDIR="$lab/tmp" EVENER_HOST_TEMP_BASES="$lab/tmp" EVENER_OFFLINE=1 timeout 1800 ./evener hub --addr 127.0.0.1:4190 --evener "$PWD/evener" --no-deploy` (on macOS use `gtimeout`). The hub logs to the terminal and stops after 30 minutes.
  - Open `http://127.0.0.1:4190/auth/screenshot-token-7d1`, go to Settings → External harnesses, and choose **Check connection** on the OpenCode row. When the operation reads failed, the row shows `Shadows $lab/bin2/opencode`, the latest failure (class `exited`) and the doctor command. Expand the harness output to show the rendered diagnostic, which ends with the stub's stderr line. Take screenshots collapsed and expanded, in light and dark themes, then stop the hub and `rm -rf "$lab"`.
  - If the row shows no failure, check whether Check was refused by sandbox admission, which records nothing (phase 1): confirm `$lab/config/evener/launch.toml` holds `sandbox = "off"`.
