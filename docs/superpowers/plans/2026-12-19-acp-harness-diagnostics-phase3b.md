# ACP Harness Launch Diagnostics (Phase 3b) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** When an ACP thread's harness exits on its own mid-session, or `session/resume` cannot restore the session, the worker saves the Detail diagnostic beside the thread and records it in the profile history. The thread's read serves the diagnostic, and deleting the thread removes it. Web, iPhone and Android render it with the components phase 3a built.

**Architecture:**
- `internal/acpclient` reports how a bound harness ended as a `*LaunchError` at step `running`.
- The worker turns that report into an `acpdiag.Diagnostic`. It does the same with the restore failure it already builds. It then:
  - saves the diagnostic as `acp-harness-failure.json` in the thread's session directory (a new `internal/acpbridge` file, next to `acp.json` and `acp-vendor-group.json`);
  - records it in the profile history;
  - publishes it on the live owner's envelope.
- A new snapshot-only field, `EvenerThread.HarnessFailure`, carries the diagnostic on `thread/read`. The live owner serves it, and so does the hub's saved-thread read from the file. `thread/list` rows never carry it.
- A later successful resume clears the file. Deleting the session directory removes it.

**Tech Stack:** Go 1.27 (go.work workspace); TypeScript (`appwire-client/typescript`, `cmd/evener-hub/frontend`, `mobile-native`); Swift/SwiftUI (`ios/Packages`).

**Spec:** `docs/superpowers/specs/2026-12-17-acp-harness-diagnostics-design.md`, Phasing item 3 (thread diagnostics), § "Where each diagnostic goes" ("The thread, when the failure changes the thread"), and § "Left to the builder". Also read `docs/product/session-activity.md`.

**Depends on:**
- **Phase 3a** (`docs/superpowers/plans/2026-12-19-acp-harness-diagnostics-phase3.md`). Branch from it once it has merged or is ready. This plan uses:
  - `acpdiag.Diagnostic.Headline`;
  - the web `HarnessDiagnosticNotice`;
  - the iPhone `HarnessDiagnosticView`;
  - the Android `HarnessDiagnosticDetails`;
  - `recordLaunchDiagnostic` returning `(acpdiag.Diagnostic, bool)`.
- **Phase 2** provides `appwire.HarnessDiagnostic` and `harnessDiagnosticWire`.
- **Follow-ups PR**: adapt the steps marked **[follow-ups]** (they call `Build` or rely on `Diagnostic.Exit`).

## Controller rulings (binding over the task text below)

- **Code shape after the follow-ups PR (#9048, merged):**
  - `acpdiag.Build` is `acplaunch.Diagnose(ctx, acplaunch.Input{...})`. `classify` lives in `internal/acplaunch`.
  - `acpdiag.Exit` and `PeerError` are acpdiag-owned types with the same fields.
  - `acpdiag.Load` derives `NextStep`.
  - In `cmd/evener`, `recordLaunchDiagnostic` takes `acplaunch.Input` and returns `(acpdiag.Diagnostic, bool)` (phase 3a Task 5).
- **No `Diagnostic.Headline` field.** The wire `headline` comes from `acpdiag.Headline`, set by the converter.
- **Detail renders as text, as in phase 3a.** `EvenerThread` gains two fields:
  - `HarnessFailure *HarnessDiagnostic`;
  - `HarnessFailureText string` (`harnessFailureText,omitempty`), equal to `acpdiag.Render(d)`.

  Both are set together and cleared together. Clients render them with phase 3a's components, which take `{diagnostic, text}`: the web `HarnessDiagnosticNotice`, the Android `HarnessDiagnosticDetails`, and the iPhone `HarnessDiagnosticView(diagnostic:text:)`.
- **Task 2 target: `internal/acpdiag/diagwire`, not `acpdiag`.** `appwire` pulls in websocket, jsonschema, x/image and agent-module packages. `acpdiag` stays a lean leaf that `agent/doctor` imports, so the shared converter goes in a new package, `internal/acpdiag/diagwire`.
  - `func Wire(d acpdiag.Diagnostic) appwire.HarnessDiagnostic` is the verbatim move.
  - `func Text(d acpdiag.Diagnostic) string` equals `acpdiag.Render(d)`. It exists only if it saves a call site's import; otherwise callers use `acpdiag.Render`.
  - The hub and the worker import `diagwire`. Check that `go list -deps ./internal/acpdiag/` does not contain `appwire`.
- **Open clients re-read when the owner publishes a thread diagnostic.** Android's conversation store and iPhone's `ThreadStore` fold `thread/status/changed` without requesting a snapshot, so that notification alone never shows the report. The existing `evener/thread/resync` notification (`appwire.NotifyEvenerThreadResync`) is the server's signal that makes clients re-read a thread. The owner sends it after setting the snapshot field. Phase 3b adds a test that opens the conversation before the failure and sees the report appear without reopening.
- **Phase 3a's Task 9 recipes apply.** Screenshots are web only on this host, which has no iPhone simulator or Android emulator.

## Global Constraints

Phase 3a's Global Constraints apply unchanged. In addition:

- The thread diagnostic is the Detail tier. It is snapshot-only: no notification carries its content, and the owner re-announces `thread/status/changed` when the diagnostic is set. It appears on `thread/read`, never on `thread/list` rows. Clients clear it when a read omits it, the same way they handle `failureTitle`.
- The worker stores and records a diagnostic only when the harness ended on its own: the exit is confirmed, `!Exit.ByEvener`, and the worker's context is live. Shutdown, Stop retirement and journal-fault retirement store nothing.
- Building the diagnostic never delays the existing failure title, and it never holds `w.mu`. The worker's context bounds the agent version probe, so shutdown cancels it (spec anti-goal: no diagnostic path may block or delay teardown).
- A failure to save or record a diagnostic never changes the thread's outcome. Log it with `serveLogf` and name no harness text.
- Delegated child threads are out of scope. A child's death settles its run, and the parent reads that settlement. The child's own thread read carries no diagnostic.

## Review Focus

1. A harness that dies while a turn is running must leave the diagnostic, even when settlement took the uncertain branch first and the worker is already `dead` (Task 5: `TestACPHarnessDeathDuringTurnStoresThreadDiagnostic`).
2. Reopening the conversation after the owner exited, or from a second page, must still show why it died (Task 6: `TestSavedACPReadServesHarnessFailure`).
3. A successful Resume must not keep showing a stale failure (Task 5: `TestACPResumeSuccessClearsThreadDiagnostic`).
4. Session lists must stay light: a failed thread's row never carries 16 KiB of stderr (Task 4: `TestHarnessFailureStaysOffThreadList`; Task 6: list half of `TestSavedACPReadServesHarnessFailure`).
5. A corrupt or truncated `acp-harness-failure.json` must not break reading the thread (Task 6: `TestSavedACPReadSkipsUnreadableHarnessFailure`).

---

### Task 1: `acpclient`: report how a bound harness ended

**Files:**
- Modify: `internal/acpclient/launch_error.go` (`StepRunning`), `internal/acpclient/session.go` (`Session` fields `begin`, `secrets`; `Open` sets them; new `Ended`)
- Test: `internal/acpclient/launch_error_test.go`, `internal/acpclient/session_test.go` (new peer mode in `peer()`)

**Interfaces:**
- Produces:
  - `StepRunning Step = "running"`.
  - `func (s *Session) Ended() *LaunchError`. It returns nil until `Done()` has closed. After that, it waits up to `stderrWait` for stderr to end, then returns:
    - `Step: StepRunning`, `Fresh: false`;
    - `Elapsed` since `Open` began;
    - `Exit: s.exit` with `Confirmed: true`;
    - `Stderr` and `Peer` scrubbed with the same secrets `Open` scrubbed with, using `le.scrub(…, s.stderrTail.Wrapped())`.

    Its `Error()` is `"ACP harness failed at running"`.
- **[follow-ups]** If `Exit` moved to acpdiag, keep the field names.

- [ ] **Step 1: Add the peer mode** `exit-after-bind` to `peer()`. It answers `initialize` and `session/new`, writes its argv and `"ended-canary\n"` to stderr, then exits 5.
- [ ] **Step 2: Write the failing tests:**
  - `TestEndedReportsAHarnessThatExitedAfterBind`: after `<-s.Done()`, `le := s.Ended()` gives:
    - `le.Step == StepRunning`;
    - `le.Exit.Code == 5`, `le.Exit.Confirmed`, `!le.Exit.ByEvener`;
    - `strings.Contains(le.Stderr, "ended-canary")`.
  - `TestEndedScrubsHandedSecrets`: `Open` receives a `secrets` entry for a long argument the peer prints. `le.Stderr` holds the placeholder and not the value.
  - `TestEndedAfterCloseIsEvenersKill`: with a normal peer, `Close()` then `Ended().Exit.ByEvener`.
  - `TestEndedBeforeDoneIsNil`.
- [ ] **Step 3: Run** `go test -count=1 ./internal/acpclient/ -run Ended` → FAIL.
- [ ] **Step 4: Implement.**
- [ ] **Step 5: Run** `go test -count=1 ./internal/acpclient/` → PASS.
- [ ] **Step 6: Commit** `feat(acp): report how a bound harness ended`.

### Task 2: Move the wire converter into `acpdiag`

The worker (`cmd/evener`) now needs the same conversion the hub uses. One converter serves both, so phase 2's hub-only `harnessDiagnosticWire` moves; there is no behavior change. `appwire` does not import `acpdiag`; check with `go list -deps ./appwire`.

**Files:**
- Create: `internal/acpdiag/wire.go`, and move phase 2's converter test into `internal/acpdiag/wire_test.go`.
- Modify: every hub caller of `harnessDiagnosticWire` (phase 2's, plus phase 3a's `withWireDiagnostic`). Delete the hub copy.

**Interfaces:**
- Produces: `func Wire(d Diagnostic) appwire.HarnessDiagnostic`, a verbatim move.

- [ ] **Step 1: Move** the function and its test. Update callers.
- [ ] **Step 2: Run** `go build ./... && go test -count=1 ./internal/acpdiag/ ./cmd/evener-hub/ -run 'Wire|Harness'` → PASS.
- [ ] **Step 3: Commit** `refactor(acp): share the harness diagnostic wire converter`.

### Task 3: `acpbridge`: the thread's harness failure file

Ruling: the file sits next to `acp.json`; it does not go inside it. A write that faults `acp.json` would fault the thread's receipts (`Store.save` sets `fault`). A diagnostic write must never retire a healthy session, which matters most for the clear after a successful resume. `acp-vendor-group.json` already sets the precedent for a sibling file (`internal/acpbridge/vendor_group.go:29-35`).

**Files:**
- Create: `internal/acpbridge/harness_failure.go`, `internal/acpbridge/harness_failure_test.go`

**Interfaces:**
- Produces:
  - `func SaveHarnessFailure(stateDir, sessionID string, d acpdiag.Diagnostic) error` writes `<schema.SessionDir(stateDir, sessionID)>/acp-harness-failure.json` whole, mode 0600, through `acpdiag.WriteLaunchFile`.
  - `func LoadHarnessFailure(stateDir, sessionID string) (d acpdiag.Diagnostic, found bool, err error)`. A missing file gives `found == false` with a nil error. It reads with `identifier.OpenRegularNoFollow`, as `readJournal` does.
  - `func ClearHarnessFailure(stateDir, sessionID string) error`. A missing file is not an error.

- [ ] **Step 1: Write the failing tests:**
  - `TestHarnessFailureRoundTrip`: save then load gives an equal diagnostic, `found`, and mode `0600`. Clear then load gives `found == false, err == nil`.
  - `TestClearMissingHarnessFailure`: clearing with no file returns nil.
  - `TestLoadUnreadableHarnessFailure`: a truncated file gives a non-nil error and `found == false`.
  - `TestHarnessFailureRejectsBadSessionID`: an id that `schema.SessionDir` rejects gives an error and writes nothing.
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpbridge/ -run HarnessFailure` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -count=1 ./internal/acpbridge/` → PASS.
- [ ] **Step 5: Commit** `feat(acp): keep a thread's harness failure beside its owner journal`.

### Task 4: `EvenerThread.HarnessFailure` and the owner's setter

**Files:**
- Modify:
  - `appwire/types_thread.go`: add the field near `Failure` at `:261`.
  - `server/thread_envelope.go`: add the field to `threadEnvelope`.
  - `server/appwire_acp_status.go`: `SetACPHarnessDiagnostic`.
  - `server/appwire_thread_projection.go`: the read projection at `:170`.
  - `server/appwire_read_handlers.go`: `handleAppThreadList` strips the field.
  - Regenerated outputs from `make generate`.
- Test: `server/appwire_acp_capabilities_test.go`

**Interfaces:**
- Produces:
  - `appwire.EvenerThread.HarnessFailure *HarnessDiagnostic` with json tag `harnessFailure,omitempty`, documented as: "the Detail-tier diagnostic of the harness failure this ACP thread rests on: its harness exited on its own, or session/resume could not restore it. Served by thread/read from the live owner and from a saved thread; never on thread/list rows. Snapshot-only."
  - `func (s *Server) SetACPHarnessDiagnostic(d *appwire.HarnessDiagnostic)`. It sets the envelope field inside `CommitProjection` and records `thread/status/changed` with the current status, the same way `SetACPHarnessFailure` does.
- `handleAppThreadList` builds its row from the same projection (`appwire_read_handlers.go:115`), so it sets `Evener.HarnessFailure = nil` on that row.

- [ ] **Step 1: Write the failing tests:**
  - `TestACPHarnessDiagnosticServesThreadRead`: `NewServer(ServerConfig{ACPHarness: "pi"})`, `SetACPHarnessFailure("fixture")`, then `SetACPHarnessDiagnostic(&appwire.HarnessDiagnostic{Class: "exited"})`. `s.appThread().Evener.HarnessFailure.Class == "exited"`, and status is `systemError`.
  - `TestHarnessFailureStaysOffThreadList`: the `thread/list` handler's row for the same server has `Evener.HarnessFailure == nil`.
- [ ] **Step 2: Run** `go test -count=1 ./server/ -run 'HarnessDiagnostic|HarnessFailureStaysOff'` → FAIL.
- [ ] **Step 3: Implement**, then run `make generate`. Review the TS and Swift additions to `EvenerThread`.
- [ ] **Step 4: Run** Step 2 plus `go test -count=1 ./appwire/... ./internal/appwireswift/ ./internal/appwirets/` → PASS. Use `make fuzz-goldens` only for a golden diff caused by the new field.
- [ ] **Step 5: Commit** `feat(appwire): serve an ACP thread's harness failure on thread/read`.

### Task 5: Worker: store, record and serve the thread diagnostic

**Files:**
- Modify:
  - `cmd/evener/serve_acp.go`:
    - `acpLaunchProgress.reportOutcome` returns `(acpdiag.Diagnostic, bool)` from its resume branch;
    - the `!harnessBound` resume branch (`:580-583`) saves, records and publishes;
    - a bound resume clears.
  - `cmd/evener/serve_acp_worker.go`: `acpWorker` keeps what `Build` needs; `observeExit` (`:330-345`) builds after `<-child.Done()`.
  - Hand the launch facts (`root`, profile, `env`, launcher, `cwd`) from `serve_acp.go` to the worker, alongside `w.turnObservation`.
- Test: `cmd/evener/serve_acp_integration_test.go`

**Interfaces:**
- Consumes:
  - `Session.Ended` (Task 1), `acpdiag.Wire` (Task 2);
  - `acpbridge.SaveHarnessFailure`, `ClearHarnessFailure` (Task 3);
  - `Server.SetACPHarnessDiagnostic` (Task 4);
  - `recordLaunchDiagnostic` (phase 3a).
- Produces:
  - `func (l acpLaunchProgress) reportOutcome(ctx context.Context, out io.Writer, profileID, resume, cwd, diagnosticFile string, openErr error) (acpdiag.Diagnostic, bool)`. It returns ok only for a recorded resume failure.
  - `func (w *acpWorker) recordHarnessEnd(ended *acpclient.LaunchError)`. It runs from `observeExit` outside `w.mu`, after `observeExit`'s existing title logic. When the harness ended on its own and `w.ctx` is live, it:
    1. builds with `acpdiag.Build(w.ctx, Input{Root, ID, Profile, Resolved: true, Env, Launcher, WorkingDir, Err: ended, Now: time.Now()})`;
    2. calls `acpdiag.Record`;
    3. calls `acpbridge.SaveHarnessFailure(w.stateDir, w.id, d)`;
    4. publishes with `w.srv.Load().SetACPHarnessDiagnostic(ptr(acpdiag.Wire(d)))`.

    `Launcher` is `LauncherResume` for a resumed owner and `LauncherSession` otherwise.
- On a failed resume, publish the diagnostic before calling `SetACPHarnessFailure(…)`.
- On a bound resume, call `acpbridge.ClearHarnessFailure(stateDir, id)` before registration. A clear error is logged and does not stop the resume.
- **[follow-ups]** Both paths call `acpdiag.Build` (directly, or through `recordLaunchDiagnostic`).

- [ ] **Step 1: Extend the wire peer.** Its `crash` branch (`serve_acp_integration_test.go:189`) writes `harnessTextMarker` to stderr before exiting.
- [ ] **Step 2: Write the failing tests.** Use `newACPStartRun`, `registerWirePeer` and `start`, with an AppWire client on the registered entry as `TestACPResumeFailureRecordsHistoryNotLaunchFile` does:
  - `TestACPHarnessDeathWhileIdleStoresThreadDiagnostic`: after bind, send SIGTERM to the pid in the peer's `peer-pid` file (`readProcessIDFile(t, r.wd, "peer-pid")`). `testwait.Until` a `thread/read` with `Evener.HarnessFailure != nil`. Then:
    - its `class == "exited"`;
    - `acpbridge.LoadHarnessFailure(r.state, id)` finds it;
    - `acpdiag.Load(r.root, "fixture")` finds a record with class exited;
    - `harnessTextMarker` does not appear in `Evener.Failure.Title`.
  - `TestACPHarnessDeathDuringTurnStoresThreadDiagnostic`: send prompt `"crash"`, then wait for `HarnessFailure`. Its `stderr` contains `harnessTextMarker`, and no turn receipt's reason does.
  - `TestACPShutdownStoresNoThreadDiagnostic`: stop the worker normally. `LoadHarnessFailure` gives `found == false`.
  - `TestACPResumeFailureStoresThreadDiagnostic` extends `TestACPResumeFailureRecordsHistoryNotLaunchFile`. The resumed worker's `thread/read` has `HarnessFailure.launcher == "resume"` and status `systemError`, and `LoadHarnessFailure` finds it.
  - `TestACPResumeSuccessClearsThreadDiagnostic`: register the resumable peer with `writeHarnessConfig(t, r.root, exe, []string{"-test.run=^TestServeACPWirePeer$", "--", "acp-wire-resumable-peer"})`, start, and stop. Save a harness failure for the session, then resume. `LoadHarnessFailure` gives `found == false`, and `thread/read`'s `HarnessFailure == nil`.
- [ ] **Step 3: Run** `go test -count=1 ./cmd/evener/ -run 'ThreadDiagnostic'` → FAIL.
- [ ] **Step 4: Implement.**
- [ ] **Step 5: Run** Step 3 plus `go test -count=1 ./cmd/evener/ -run 'ServeACP|ACPStart|ACPResume'` → PASS.
- [ ] **Step 6: Commit** `feat(acp): keep the diagnostic of a harness that died or could not resume on its thread`.

### Task 6: Hub: the saved read serves the thread diagnostic; deletion removes it

**Files:**
- Modify: `cmd/evener-hub/app_threadread.go` (`projectPastEntryThread`, `:2397`), plus `docs/product/acp-harnesses.md`:
  - the Resume and "cannot restore" paragraphs (`:316`, `:320`);
  - "Diagnose a harness that will not start".
- Also modify `docs/product/subsystems.md` (S21 row).
- Test: `cmd/evener-hub/acp_archive_test.go`, `cmd/evener-hub/app_delete_strict_reap_test.go`

**Interfaces:**
- When `projectPastEntryThread`'s archive harness is non-empty, it sets `thread.Evener.HarnessFailure` from `acpbridge.LoadHarnessFailure(entry.StateDir, row.ID)` through `acpdiag.Wire`. A load error leaves the field nil and does not fail the read.
- `pastEntryThreadForList` stays untouched, so saved list rows never carry the field.
- Deletion needs no code: removing the session directory removes the file. The test pins that.

- [ ] **Step 1: Write the failing tests:**
  - `TestSavedACPReadServesHarnessFailure`: `savedACPThread(t)`, then `acpbridge.SaveHarnessFailure` into the state dir `savedACPThreadWithReceipts` creates. A hub `thread/read` of the ref gives `Evener.HarnessFailure.Class` equal to the saved class and `ResumeRequired == true`. A `thread/list` row for it has `HarnessFailure == nil`.
  - `TestSavedACPReadSkipsUnreadableHarnessFailure`: a truncated file means the read succeeds with `HarnessFailure == nil`.
  - `TestSessionDeleteRemovesHarnessFailure`: delete through the hub path `TestSessionDeleteReapsACPSubtreeVendorGroups` uses. `LoadHarnessFailure` then gives `found == false`.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener-hub/ -run 'SavedACPRead.*HarnessFailure|SessionDeleteRemovesHarnessFailure'` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Edit the product docs:**
  - When a harness exits on its own or a resume cannot restore, the conversation keeps the diagnostic. It shows beside the failure, and with Resume harness after the owner exits.
  - A successful Resume clears it, and deleting the thread removes it.
  - The worker records these failures in the profile history.

  Update the S21 row. Present tense.
- [ ] **Step 5: Run** Step 2 plus `go test -count=1 ./cmd/evener-hub/ -run 'SavedACP|ACPArchive|SessionDelete'` → PASS.
- [ ] **Step 6: Commit** `feat(acp): serve a saved ACP thread's harness failure`.

### Task 7: Web and Android render the thread diagnostic

**Files:**
- Modify:
  - `appwire-client/typescript/model.ts`: `ThreadModel.harnessFailure` next to `failureTitle` at `:474`.
  - `appwire-client/typescript/transcriptItems.ts`: map it at `:576`.
  - `appwire-client/typescript/transcriptHistory.ts`: clear on absence beside `failureTitle` at `:1296` and `:1880`.
  - `cmd/evener-hub/frontend/src/panes/session/ConversationBody.tsx`: `ConversationRecoveryNotices` (`:943-966`) and `HarnessReconnect`.
  - `mobile-native/src/screens.tsx`: the `reconnectHarness` and `harnessFailed` notices at `:4159-4168`.
- Test: `appwire-client/typescript/transcriptItems.test.ts`, `cmd/evener-hub/frontend/src/panes/session/Session.recovery.test.tsx`, `mobile-native/src/ConversationScreen.recovery.test.tsx`

**Interfaces:**
- Produces: `ThreadModel.harnessFailure?: HarnessDiagnostic`. It is snapshot-authoritative like `failureTitle`: a read without it clears it.
- Web: `ConversationRecoveryNotices` renders `<HarnessDiagnosticNotice data-testid="thread-harness-diagnostic" diagnostic={model.harnessFailure} />` whenever the model holds one: under the failure notice, or under Resume harness. `HarnessReconnect`'s own Resume-error diagnostic (phase 3a) replaces it while present.
- Android: `HarnessDiagnosticDetails` with `testID="thread-harness-diagnostic"`, under whichever of the two notices shows. The resume-error diagnostic takes precedence the same way.

- [ ] **Step 1: Write the failing tests:**
  - `transcriptItems.test.ts`: `a read carries the thread's harness failure and a later read without it clears it`.
  - `Session.recovery.test.tsx`, beside `a conversation whose harness generation failed explains itself` (`:551`):
    - `a failed harness generation shows its diagnostic`: the read holds `systemError`, `failure.title` and `harnessFailure` with `HEADLINE-MARKER`, so `thread-harness-diagnostic` contains the marker.
    - `a saved thread shows its last harness failure beside Resume harness`: `resumeRequired`, a foreign harness, and `harnessFailure`.
  - `ConversationScreen.recovery.test.tsx`: `a failed harness generation shows its diagnostic`.
- [ ] **Step 2: Run** these, each → FAIL:
  - `cd appwire-client/typescript && npx vitest run transcriptItems.test.ts`
  - `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/Session.recovery.test.tsx`
  - `cd mobile-native && npx vitest run src/ConversationScreen.recovery.test.tsx`
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the Step 2 commands. Then run `cd cmd/evener-hub/frontend && npx biome check --write <touched paths> && npm run typecheck`, and `cd mobile-native && npm run check && npm run lint` → PASS.
- [ ] **Step 5: Commit** `feat(web,android): show a thread's harness failure diagnostic`.

### Task 8: iPhone renders the thread diagnostic

**Files:**
- Modify:
  - `ios/Packages/EvenerKit/Sources/EvenerCore/Model/ThreadModel.swift`: `harnessFailure: HarnessDiagnostic?` near `failureTitle` at `:30`, with the initializer at `:156`.
  - `ios/Packages/EvenerKit/Sources/EvenerCore/Thread/HistoryReads.swift:19`: map it.
  - `ios/Packages/EvenerUI/Sources/EvenerUI/Composer/HarnessFailureBar.swift`.
  - `ios/Packages/EvenerUI/Sources/EvenerUI/Composer/HarnessReconnectBar.swift`.
- Test: `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Thread/AcpProjectionTests.swift`

**Interfaces:**
- `HarnessFailureBar` shows `HarnessDiagnosticView` (phase 3a) under the title when `model.harnessFailure` is set.
- `HarnessReconnectBar` shows its Resume-error diagnostic when present, otherwise `model.harnessFailure`.

- [ ] **Step 1: Write the failing test** `aReadCarriesTheHarnessFailureAndALaterReadClearsIt` in `AcpProjectionTests`.
- [ ] **Step 2: Implement.**
- [ ] **Step 3: Verify on macOS CI** (`ios-swift.yml`). On a Mac: `ios/scripts/test-kit.sh --filter AcpProjectionTests` → PASS.
- [ ] **Step 4: Commit** `feat(ios): show a thread's harness failure diagnostic`.

### Task 9: Branch gate and screenshots for Jesse

- [ ] **Step 1: Run** `make lint` once for the branch → PASS.
- [ ] **Step 2: Render each thread surface in a dev build.**

  Setup: use phase 3a Task 9's disposable hub and registry. Add a harness that binds, for example an installed `opencode` registered as `[[harness]] id = "opencode"`.

  Surfaces:
  - **Harness died mid-session:**
    1. Start an `opencode` thread.
    2. Find its vendor process group in the session directory's `acp-vendor-group.json`.
    3. Run `kill -TERM -<pgid>`.

    The conversation shows the failure title and the diagnostic, with class `exited`.
  - **Resume could not restore:**
    1. Start a thread under a manual entry whose `command` is the real `opencode` with `args = ["acp"]`.
    2. Shut the session down from its menu.
    3. Change that entry's `command` to phase 3a's failing script.
    4. Choose Resume harness.

    The hub's lookup passes and the worker's open fails, so the thread becomes read-only with the diagnostic (launcher `resume`).
  - **Saved thread after the owner exits:** shut down the read-only owner from the previous recipe and reopen the conversation. Resume harness shows with the last diagnostic.
  - **iPhone and Android:** repeat the three recipes with the dev clients paired to this hub.
- [ ] **Step 3: Commit** nothing; attach the screenshots to the PR description.
