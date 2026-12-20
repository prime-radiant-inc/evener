# ACP Harness Launch Diagnostics Gaps Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close the 14 gaps recorded in the bodies of #9047, #9048, #9051 and #9055 (issue #9022), so every harness diagnostic is captured whole, judged only from what Evener can read, shown on the right surface for as long as it describes the failure in front of the person, and carried at the right tier.

**Architecture:** Each fix lands where its rule lives:
- the Summary tier in `internal/acpdiag`;
- record clearing in the hub's harness admin `run`;
- the `session/new` verdict and peer-error attribution in `acpclient`'s reply watcher and prompt pipe;
- stderr capture in `acpclient.Session.Close`;
- the failure-title re-read in `server`'s ACP status setter;
- the saved thread diagnostic in the hub's saved read and the worker's resume branch;
- the missing-child refusal in the delegate driver's admission check;
- client lifetime and layout in `mobile-native` and `ios/Packages`.

No AppWire change, so no `make generate`.

**Tech Stack:** Go 1.27 (go.work workspace); TypeScript in `mobile-native` (Expo React Native, Vitest, Biome); Swift/SwiftUI in `ios/Packages` (compiled only in CI).

**Spec:** `docs/superpowers/specs/2026-12-17-acp-harness-diagnostics-design.md`, plus `.superpowers/gaps-brief.md` (the 14 gaps verbatim) and the PR bodies it quotes (`gh pr view <N> --json body --jq .body` for 9047, 9048, 9051, 9055). The earlier plans `docs/superpowers/plans/2026-12-19-acp-harness-diagnostics-{followups,phase2,phase3,phase3b}.md` are history; where they disagree with the code, the code wins.

## Product decisions (Jesse chose A on all three)

Three gaps were product choices. Jesse chose option A for Q1, Q2 and Q3, so each task marked **[depends on Q1/Q2/Q3]** is built as written.

**Q1. Should Disable clear a harness's last recorded failure, as well as Remove? (G2, Task 2)**
Today a disabled or removed row in Settings keeps its dated "Last failure" block, and its next step tells you to run a check on a harness you just turned off.
- **A. Disable and Remove both clear it.** One rule: tearing down the profile's setup ends the failure that setup had, the same way a successful launch or Check ends it. Cost: if you disable a broken harness to park it, `evener doctor harnesses` no longer shows its last failure; re-enabling and running Check records a fresh one.
- **B. Remove clears it; Disable keeps it, and the Settings row hides the failure while the harness is disabled.** Keeps the evidence for doctor and for re-enabling. Cost: two rules instead of one, and the hidden record comes back on re-enable until the next Check.
- **C. Leave it (drop G2).** The block is dated and the next launch or Check replaces it.

**Decision: A (Jesse).** It is one line per action and matches how a successful Check already clears the record.

**Q2. How long should iPhone and Android show a failed New Session's diagnostic? (G6, Task 9)**
Web shows it only for the draft, host and harness that failed. iPhone and Android keep it, with the hub's message, until the next Start, even after you switch to another host or harness. So you can be looking at codex with pi's failure on screen.
- **A. Match web's scope: clear the diagnostic when the form's host or harness changes.** The hub's message keeps its current lifetime. Unlike web, switching back to the failed harness does not bring the diagnostic back, but the next Start produces it again. Small change in both stores.
- **B. Full web parity, including bringing it back when you switch back.** Each store has to remember which host and harness the diagnostic belongs to. More state for little gain.
- **C. Leave it (drop G6).** The diagnostic lives as long as the hub's message, which is how mobile already treats start errors.

**Decision: A (Jesse).**

**Q3. What should happen when a parent harness's allowed child harness is missing a program? (G8, Task 8)**
The parent session starts fine, because the hub skips that child on purpose so the healthy parent keeps working (`cmd/evener-hub/spawn.go:411-430`). The silent part comes later: when the parent asks to start that child, `delegate_start` refuses with code `not_installed` and the text "harness X is not installed" (`agent/acpdelegate/admission.go:91-92`). Neither the parent model nor you learn which program is missing or where to get it, although the inventory knows both (`cmd/evener/serve_acp_delegates.go:261-280` reads them and drops them).
- **A. The `not_installed` refusal names the missing program and where to install it,** using the same next-step text a `program_missing` diagnostic gives. No record is written, matching the hub's own resolution refusals. About 25 production lines across the delegate driver and controller.
- **B. Build a full `program_missing` diagnostic for the refusal (Summary tier, rendered).** Adds connector, agent and shadowed-copy facts that do not help with a missing program. More plumbing.
- **C. Leave it (drop G8).** `doctor_evener harnesses` already shows the missing program and install pointer to a parent that thinks to call it.
- Failing the parent's own launch when a child is missing is ruled out: it stops a healthy harness because of an optional one.

**Decision: A (Jesse).**

## Global Constraints

- Work in `.worktrees/harness-diag-gaps` on `feat/harness-diag-gaps`, branched from `origin/main`. Commit only there.
- Refused versus uncertain (Jesse, 2026-12-17): a fresh start is refused when Evener provably created no session and the harness is confirmed exited, meaning `session/new` was never sent, or was answered with an error or without a session id. Otherwise it is uncertain. Binding rule: refuse only when Evener can prove no session was created. Doubt stays uncertain.
- No backward-compatibility code. No AppWire wire change and no `make generate`: every change is to Go behavior, client stores and views, or tests. The record JSON format does not change.
- No `err.Error()`, wire message, hub log line, delegate reason, or delegate refusal may carry harness stderr or the peer's message or data. Evener's own next-step text and the recipe's install pointer are not harness output.
- A recorded failure never gates a launch. Hub-side resolution and admission refusals write no record.
- No diagnostic path may delay teardown. The only allowed wait is the existing 500 ms stderr grace (`stderrWait`, `internal/acpclient/session.go:91`), and only for a harness that ended on its own.
- Tests: no assertion on copy (`AGENTS.md`; `docs/developing-evener/testing.md#copy-is-not-a-test-oracle`). Markers, paths, profile ids, install pointers read from inventory at test time, and refusal codes are data. Default tests are deterministic and offline. Run targeted tests locally and let CI run the full suites. Use `set -o pipefail` whenever you pipe test output.
- Go tests run locally.
- Android is `mobile-native` (Expo React Native, TypeScript, no Kotlin sources). Its Vitest suites run on this host (Node 22.23):
  - Run `cd mobile-native && [ -L node_modules ] && echo symlinked` first. If `node_modules` is a symlink, remove the link; never run `npm ci` through it (`docs/developing-evener/frontend-gates.md`).
  - Then run `cd mobile-native && npm ci` once for a real install.
  - Run Biome only from `mobile-native` (`npm run lint`), never `npx biome` at the repository root.
  - CI's native lane runs `make test-native`, including the Metro bundle.
- Swift does not compile on this host. iOS tasks are verified by the PR's `ios-swift.yml` run: "Check client behavior" runs `ios/scripts/test-kit.sh` for EvenerKit, and the simulator step runs `-only-testing:EvenerViewTests`. Red cannot be observed locally, so write each test before its implementation, and the reviewer confirms by reading that the test fails against the old code.
- Product docs stay evergreen and change in the same task as the behavior (`docs/product/acp-harnesses.md`, and the design doc where it states the changed contract). Present tense, no dates or PR history.
- Delegate refusal text is runtime tool-result text the parent model reads. Read `docs/developing-evener/system-prompting.md` § "Actionable tool results" before Task 8.
- Every production symbol has a production caller. Comments state invariants; history goes in commit messages. Linux and Darwin only. Plan steps use single-line commands: no helper scripts, python, or multi-line heredocs. Run `git status --short` before each `git add`, and stage by path.

## Controller rulings (binding over the task text below)

- **G1 is in scope without a question.** The design's Summary list (`docs/superpowers/specs/2026-12-17-acp-harness-diagnostics-design.md:68-73`) names no registry error. `Render`'s own contract (`internal/acpdiag/render.go:11-13`) says a summary holds no Evener error text. `RegistryError` is exactly that: `inspectErr.Error()`, set at `internal/acplaunch/diagnose.go:50-51`. BurntSushi/toml quotes the offending token for some parse errors (`lexBool`, `lex.go:1141` in v1.6.0), so a mistyped unquoted value from a manual entry, possibly a secret argument, can reach the Summary surfaces: `doctor_evener` (every session), delegate settlements, and the 2 s Settings poll. Moving it to Detail also matches the `registry_unreadable` next step, which already sends the operator to `evener doctor harnesses` for the error (`render.go:120`).
- **G3 and G4 are one rule.** Once `session/new` is recorded, a line from which the watcher cannot read an id ends judging without a verdict. That covers a line that is not JSON at all, a JSON value that is not an object, and a line longer than the watcher keeps. Blank lines are skipped, as the SDK skips them (`connection.go:434` in the pinned fork). A line read before `session/new` is recorded cannot answer it and is ignored. Matching the SDK's 10 MiB line limit instead (`connection.go:425`) was rejected: it doubles a 10 MiB buffer during binding to turn a rare doubt into a verdict.
- **G5 counts only error replies routed to the binding request in flight.** That request is `initialize`, `session/new` or `session/resume`, recorded by `promptPipe.Write` when written. This removes the misattribution the gap names. Not planned: when a peer's error reply and the bind deadline become ready together, the SDK can return its own context error and record that text as the peer's message. The class (`harness_error`) is still right. That case is not one of the 14 gaps and needs no harness that breaks JSON-RPC.
- **G8: the hub's silent skip stays** (healthy parts keep working, `spawn.go:411-413`). The fix is at `delegate_start` admission, where the child is actually refused.
- **G13 is fixed at the producer.** `Server.SetACPHarnessFailure` publishes the failure title, which is snapshot-only like the diagnostic, with only a `thread/status/changed` frame (`server/appwire_acp_status.go:10-25`). `SetACPHarnessDiagnostic` already sends `evener/thread/resync` for the same reason (`:27-46`). With a resync after the title too, the read that follows the later of the two publishes sees both on every client. The client failure bars keep requiring the title, and no client changes.
- **G14: `Close` waits like `Ended`.** Once `Close` has confirmed the reap, a harness that ended on its own (`!exit.ByEvener`) gets the same bounded `awaitStderrEnd` before the read end is released. A harness `Close` itself ends does not wait. The grace is measured from the reap, so a `Close` long after it returns at once and a later shutdown pays nothing. This is the design's own rule (`design:109`, "finalizing waits for stderr EOF or a 500 ms grace") applied to the settlement path. A deterministic test of the lost bytes would need a seam that pauses the drain. Instead, the test pins the wait the way `TestGrandchildHoldingStderrDoesNotDelayTeardown` does: with a lower bound on elapsed time.
- **G7 is reachable only for the hub message.** The hub attaches a diagnostic to an uncertain start only with a blocked retry (`appwire.MutationUnknown`), and `reconciledRetryProblem` returns early for a blocked start, so a diagnostic was never dropped. Its retry-safe branch keeps what the start reported (a hub message) instead of rebuilding a bare problem. When an authoritative refresh removes retry support, a carried problem with failure details stops promising a safe retry (`retrySafe: false`); a bare problem from a reopened draft still turns into `earlierUnconfirmed`. Start gating reads `startMayRepeat`, not the problem, so nothing can start twice.
- **G9 is style wiring only.** The geometry is not checked: there is no Android emulator on this host. This is the same limit `ConversationScreen.notesAndBottomBar.test.tsx:77-101` documents.
- **G12 uses a pure value in EvenerUI,** the pattern `ConversationState` uses (`ios/Packages/EvenerUI/Tests/EvenerViewTests/ConversationStateTests.swift`). There is no view-inspection library in the package.

## Review Focus

1. A harness that prints a startup banner, or blank lines, on stdout must still be refused when it answers `session/new` with an error. Blank lines are skipped. A banner read before `session/new` was written cannot be its answer (Task 3: the blank-line row and `TestReplyWatcherDoubtsOnlyLinesReadAfterSessionNew`).
2. A Remove that fails partway must keep the latest failure. The rule is "cleared on success" (Task 2: `TestHarnessFailedRemoveKeepsTheLatestFailure`).
3. A metadata preview of a saved thread whose metadata file is unreadable must not carry the 16 KiB report (Task 6: the metadata-read half of `TestSavedACPReadKeepsHarnessFailureWhenTheMetaFileIsUnreadable`).
4. A child that is only disabled, with nothing missing, must get no install step. A child missing a program must get one naming it (Task 8: both rows of `TestDelegateAdmissionNamesTheMissingProgram`).
5. Stop, shutdown and every `Close` of a running harness must never wait on stderr held open by a descendant (Task 4: `TestCleanCloseDoesNotWaitForStderr` and `TestEndedAfterCloseIsEvenersKill` stay green beside the new test).

---

### Task 1: The Summary tier omits the registry error (G1)

**Root cause:** `Diagnostic.Summary()` copies the whole `Resolution`, `RegistryError` included (`internal/acpdiag/diagnostic.go:119-127`, field at `:44`). Every Summary surface carries it.

**Files:**
- Modify: `internal/acpdiag/diagnostic.go:28-45` (`Resolution.RegistryError` doc: Detail tier), `:116-127` (`Summary`); `internal/acpdiag/render.go:11-13` (the doc comment lists the registry error among what a summary lacks)
- Modify test data: `internal/acpdiag/diagfixture/diagfixture.go:33,47` (`registry_error` becomes `"REGISTRY-ERROR-MARKER-7d1"`, added to `Markers`)
- Test: `internal/acpdiag/diagnostic_test.go:29` (`TestSummaryKeepsExactlyTheSummaryTier`), `agent/session_tools_doctor_test.go:817` (`TestDoctorEvenerHarnessesReturnsSummaryOnly`)
- Docs: design `:66-79` (Detail gains "the registry's read error"); `docs/product/acp-harnesses.md:114` (the Detail list gains the registry error)

**Interfaces:**
- Produces: `Summary()` returns `Resolution` with `RegistryError == ""` and every other `Resolution` field unchanged. `Render`, `Load`, `Record` and the record JSON are unchanged.

- [ ] **Step 1: Write the failing tests.**
  - `TestSummaryKeepsExactlyTheSummaryTier`: the fixture's `Resolution` gains `RegistryError: "registry-error"`. Replace the `reflect.DeepEqual(s.Resolution, d.Resolution)` check with a comparison against `want := d.Resolution; want.RegistryError = ""`, and assert `s.Resolution.RegistryError == ""`.
  - Change the fixture data in `diagfixture.go`. The existing Summary marker checks then cover the wire and the Settings row: `TestHarnessDiagnosticWireSummaryOmitsDetail` (`internal/acpdiag/diagwire/wire_test.go:135`) and `TestHarnessListCarriesTheLatestFailureSummary` (`cmd/evener-hub/app_harness_admin_test.go:716`).
  - `TestDoctorEvenerHarnessesReturnsSummaryOnly`: the recorded failure gains `Resolution: acpdiag.Resolution{RegistryError: "registry-error-marker"}`, and `"registry-error-marker"` joins the marker list at `:849`.
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpdiag/... ./cmd/evener-hub/ -run 'TestSummary|TestHarnessDiagnosticWire|TestHarnessList'`, then `go test -count=1 ./agent/ -run TestDoctorEvenerHarnessesReturnsSummaryOnly`. Expected: FAIL in the four tests named above.
- [ ] **Step 3: Implement** in `Summary`: build the Summary `Resolution` with `Resolution.summary()`, which names each field it keeps (every field except `RegistryError`), so a field added later stays out of summaries by default. `TestSummaryKeepsExactlyTheSummaryTier` also guards `Resolution`'s fields: one not named in the kept list must be zero in the Summary.
- [ ] **Step 4: Run** Step 2's commands plus `go test -count=1 ./internal/acplaunch/ ./agent/doctor/ ./cmd/evener-doctor/ -run 'Harness|Diagnose|Registry'`. Expected: PASS. `TestDiagnoseUnreadableRegistryNamesFile` still reads `RegistryError` on the full diagnostic.
- [ ] **Step 5: Edit docs** as listed in Files.
- [ ] **Step 6: Commit**
  ```bash
  git add internal/acpdiag/diagnostic.go internal/acpdiag/render.go internal/acpdiag/diagfixture/diagfixture.go internal/acpdiag/diagnostic_test.go agent/session_tools_doctor_test.go docs/superpowers/specs/2026-12-17-acp-harness-diagnostics-design.md docs/product/acp-harnesses.md
  git commit -m "fix(acpdiag): keep the registry error out of the Summary tier"
  ```

### Task 2: Disable and Remove clear the latest failure (G2) [depends on Q1]

**Root cause:** `harnessAdmin.run` clears the record only after a Check opens (`cmd/evener-hub/app_harness_admin.go:338-342`). Its `disable` (`:319-321`) and `remove` (`:366-378`) cases never touch it.

**Files:**
- Modify: `cmd/evener-hub/app_harness_admin.go` (`run`; new `clearDiagnostic`)
- Test: `cmd/evener-hub/app_harness_admin_test.go` (rename `runCheck` at `:478` to `runHarnessAction`, update its three callers; add two tests)
- Docs: `docs/product/acp-harnesses.md:110`

**Interfaces:**
- Produces: `func (h *harnessAdmin) clearDiagnostic(root, id string)`. It calls `acpdiag.Clear` and logs a failure with the same `Warn` line the check path uses today. The check's success path, a successful `disable`, and a successful `remove` call it. A failed action clears nothing.
- Test helper: `runHarnessAction(t *testing.T, h *harnessAdmin, row func() appwire.HarnessEntry, id, action string) appwire.HarnessOperation`.

- [ ] **Step 1: Write the failing tests.**
  - `TestHarnessDisableAndRemoveClearTheLatestFailure`, a table over `"disable"` and `"remove"`. Each row takes a fresh `managedCodex(t)`, runs `acpdiag.Record(root, acpdiag.Diagnostic{ID: "codex", Class: acpdiag.ClassExited})`, and calls `runHarnessAction(..., "codex", action)`. It asserts `op.Stage == "complete"`, and that `acpdiag.Load(root, "codex")` returns `found == false` with a nil error.
  - `TestHarnessFailedRemoveKeepsTheLatestFailure`:
    - set up `managedCodex(t)` and a recorded failure;
    - call `testperm.RequireUnwritableDirEnforced(t)`;
    - `os.Chmod(filepath.Join(root, "harnesses"), 0o500)`, with a `t.Cleanup` that restores `0o700`;
    - run `"remove"`.

    The operation stage is `"failed"`, and `Load` still finds the record.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener-hub/ -run 'TestHarness(DisableAndRemove|FailedRemove|Check)'`. Expected: FAIL in both `disable` and `remove` rows.
- [ ] **Step 3: Implement** `clearDiagnostic` and the two calls. Each call runs only when the action's `err == nil`.
- [ ] **Step 4: Run** Step 2's command plus `go test -count=1 ./cmd/evener-hub/ -run 'TestHarness'`. Expected: PASS.
- [ ] **Step 5: Edit** `acp-harnesses.md:110`: a successful launch, a successful Settings check, **Disable** or **Remove** deletes the record.
- [ ] **Step 6: Commit**
  ```bash
  git add cmd/evener-hub/app_harness_admin.go cmd/evener-hub/app_harness_admin_test.go docs/product/acp-harnesses.md
  git commit -m "fix(hub): clear a harness's latest failure when Settings disables or removes it"
  ```

### Task 3: The reply watcher judges only what it can read (G3, G4, G5)

**Root causes:**
- G3: `judge` returns without a verdict change when a line is not JSON, because the `named` decode fails too (`internal/acpclient/launch_error.go:175-186`). A later error reply for `session/new` then sets `sessionNewDeclined` (`:198-202`).
- G4: an overlong line is dropped and its newline clears `overlong` without ending judging (`:159-168`).
- G5: `errorReplies` counts an error reply for any id (`:191-193`). `notePeerError` then records the SDK's local failure as the peer's (`internal/acpclient/session.go:423-437`).

**Files:**
- Modify: `internal/acpclient/launch_error.go:107-204` (`replyWatcher`, `scan`, `judge`; doc comments for the new rules)
- Modify: `internal/acpclient/session.go:95-166` (`promptPipe`: record the binding request id; share the id comparison)
- Test: `internal/acpclient/launch_error_test.go:229-309`; peer mode in `internal/acpclient/session_test.go` (`session/new` branch, `:156-222`)
- Docs: `docs/product/acp-harnesses.md:116`

**Interfaces (unexported, `acpclient`):**
- `promptPipe.bindingID atomic.Pointer[json.RawMessage]`: the trimmed id of the last binding request written (`bindingMethods`: `initialize`, `session/new`, `session/resume`). It is recorded before the write, as `sessionNewID` is. Write's decode prefilter (`namesBindingMethod`) matches any binding method.
- `func routesTo(sent *json.RawMessage, id json.RawMessage) bool`: the float comparison `routesToSessionNew` did. `routesToSessionNew(id)` is `routesTo(w.sessionNewID.Load(), id)`, and `routesToBindingRequest(id)` is `routesTo(w.bindingID.Load(), id)`.
- `func (w *replyWatcher) doubt()`: sets `judgingEnded` (the field once named `sessionNewReplied`) when `w.requests.sessionNewID.Load() != nil`.
- `scan` calls `doubt()` for a line longer than `maxWatchedLine`, however the reads split it: at the newline that ends a dropped overlong line, and for a complete line over the limit read in one chunk.
- `judge`:
  - returns early on a whitespace-only line;
  - calls `doubt()` when the `named` decode fails, when a malformed frame names session/new's id, and when a frame the SDK drops (malformed, or a response that does not route to session/new) carries a session id in its result;
  - counts `errorReplies` only when `w.requests.routesToBindingRequest(f.ID)`.
- The watcher's verdict is authoritative for the delivered outcomes: `bind` marks `SessionNewAnswered` from `answeredWithoutSession()` alone, for an error reply and for a result without a session id.
- `launchError` returns `ErrStartAuthRequired` only for a refused start (`le.Refused()`), so a doubted auth answer is uncertain. The hub's Settings Check reports `loginRequired` from `ErrAuthenticationRequired` itself, so a Check keeps its sign-in result either way.

- [ ] **Step 1: Write the failing tests.**
  - New rows in `TestReplyWatcherRecognizesAnswersThatCreateNoSession`, where `errorReply` is the table's existing `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`:

    | Frame | Want |
    | --- | --- |
    | `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"vendor-7"` + "\n" + errorReply (a truncated answer) | false |
    | `starting harness` + "\n" + errorReply | false |
    | `[1]` + "\n" + errorReply | false |
    | `   ` + "\n" + errorReply (a blank line) | true |
  - Rename `TestReplyWatcherSkipsTheRestOfAnOverlongLine` to `TestReplyWatcherEndsJudgingAtAnOverlongLine`. Both rows now want `false`, and its comment says why: the watcher cannot tell whether the line it dropped was the answer.
  - `TestReplyWatcherDoubtsOnlyLinesReadAfterSessionNew`:
    - build `w := newReplyWatcher(strings.NewReader(""), requests)` over a `promptPipe` with nothing recorded;
    - call `w.scan([]byte("starting harness\n"))`;
    - call `w.scan([]byte(strings.Repeat(" ", maxWatchedLine+1)))` then `w.scan([]byte("tail\n"))`;
    - record the table's `session/new` frame with `requests.Write`;
    - call `w.scan([]byte(errorReply + "\n"))`.

    Assert `w.answeredWithoutSession() == true`.
  - Peer mode `foreign-error-then-exit` in the `session/new` branch: write `{"jsonrpc":"2.0","id":99,"error":{"code":-32000,"message":"peer-message-canary"}}` to stdout, then `return 3`.
  - `TestForeignErrorReplyIsNotThePeersError`: `le, _ := openFailure(deadline(t), t, command(t, "foreign-error-then-exit"), "")`. Assert:
    - `le.Peer == nil`;
    - `le.Step == StepSessionNew`;
    - `le.Exit.Confirmed && !le.Exit.ByEvener`;
    - `le.SessionNew == SessionNewPending`.
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpclient/ -run 'TestReplyWatcher|TestForeignErrorReply'`. Expected: FAIL on the three `false` rows, both overlong rows' new expectations, and `le.Peer != nil`.
- [ ] **Step 3: Implement** the interfaces above. Update the doc comments on `replyWatcher` (`:107-114`), `overlong` (`:118-121`) and `maxWatchedLine` (`:135-137`) to state the doubt rule.
- [ ] **Step 4: Run** `go test -count=1 ./internal/acpclient/`. Expected: PASS. That includes `FuzzPromptPipeWrite`'s seeds and the delivered-reply tests `TestSessionNewErrorIsRefusedAndPrivate`, `TestAnswerWithoutSessionIDIsRefused`, `TestResumeFailureIsNeverRefused` and `TestSessionNewWriteFailureIsRefused`.
- [ ] **Step 5: Edit** `acp-harnesses.md:116`: an answer Evener cannot read, such as stdout output that is not JSON or a line longer than Evener reads, leaves the start uncertain.
- [ ] **Step 6: Commit**
  ```bash
  git add internal/acpclient/launch_error.go internal/acpclient/session.go internal/acpclient/launch_error_test.go internal/acpclient/session_test.go docs/product/acp-harnesses.md
  git commit -m "fix(acpclient): judge session/new only from lines Evener can read, and attribute only the binding request's error to the peer"
  ```

### Task 4: Closing a harness that ended on its own waits for its last stderr (G14)

**Root cause:** `Session.Close` releases the stderr read end right after the reap (`internal/acpclient/session.go:584-588`). When a turn's prompt fails because the harness exited, settlement calls `Close` (`cmd/evener/serve_acp_worker.go:229-231`). That can happen before the drain (`session.go:380-387`) reads the last bytes. The drain then ends on the closed descriptor, and `Ended`'s wait (`:305-307`) returns with a short tail.

**Files:**
- Modify: `internal/acpclient/session.go:582-588` (`Close` and its doc comment)
- Test: `internal/acpclient/launch_error_test.go`; peer mode in `internal/acpclient/session_test.go`
- Docs: design `:109` (a `Close` after the harness ended on its own waits the same way; a `Close` that ends a running harness releases immediately)

**Interfaces:**
- `Close` keeps its signature. After `closeProcess` returns nil (done has closed, so `s.exit` is written), it calls `s.awaitStderrEnd()` when `!s.exit.ByEvener`, then `releaseStderr()`.
- The grace is measured from the reap: `supervise` records `reapedAt` before closing `done`, and `awaitStderrEnd` waits at most until `reapedAt + stderrWait`. A `Close` right after the reap gets the rest of the grace; a `Close` that begins after it returns at once, and overlapping waits share one deadline. `TestLateCloseAfterTheHarnessEndedDoesNotWaitForStderr` covers the late `Close`.

- [ ] **Step 1: Write the failing test.**
  - Peer mode `exit-after-bind-stderr-holder`:
    - it calls `holdStderrOpen()` at the top switch (`session_test.go:59-77`), as `stderr-holder` does;
    - its `session/new` handling is `exit-after-bind`'s (answer, print the canary, `return 5`).
  - `TestCloseAfterTheHarnessEndedWaitsForItsStderr`:
    - `cmd := command(t, "exit-after-bind-stderr-holder")`, then `killStderrHolderAtCleanup(t, cmd.Dir)`;
    - `s, err := Open(deadline(t), cmd, cmd.Dir, "", nil, nil, nil)` must succeed;
    - call `waitDone(t, s)`, then time `s.Close()`.

    Expect `elapsed >= 400*time.Millisecond && elapsed <= 10*time.Second`, with the comment `TestGrandchildHoldingStderrDoesNotDelayTeardown` uses for the bounds.
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpclient/ -run TestCloseAfterTheHarnessEndedWaitsForItsStderr`. Expected: FAIL, because `Close` returns at once.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test -count=1 ./internal/acpclient/`, then `go test -count=1 ./cmd/evener/ -run 'ThreadDiagnostic|ACPHarnessDeath|ServeACPDelegation'`. Expected: PASS, including `TestCleanCloseDoesNotWaitForStderr`, `TestEndedAfterCloseIsEvenersKill` and `TestEndedReportsAHarnessThatExitedAfterBind`.
- [ ] **Step 5: Edit** the design doc line.
- [ ] **Step 6: Commit**
  ```bash
  git add internal/acpclient/session.go internal/acpclient/launch_error_test.go internal/acpclient/session_test.go docs/superpowers/specs/2026-12-17-acp-harness-diagnostics-design.md
  git commit -m "fix(acpclient): keep a self-exited harness's last stderr when its session closes"
  ```

### Task 5: Publishing the failure title asks open clients to re-read (G13)

**Root cause:** `SetACPHarnessFailure` sets the envelope's `Failure.Title`, which only `thread/read` serves, and announces only `thread/status/changed` (`server/appwire_acp_status.go:10-25`). iPhone and Android fold that frame without reading. Mid-turn, the diagnostic's resync (`:32-46`) can trigger a read that lands before settlement publishes the title (`cmd/evener/serve_acp_worker.go:229-235`). After that, nothing makes them read again, and their failure bars require the title (`ios/Packages/EvenerUI/Sources/EvenerUI/Composer/HarnessFailureBar.swift:16`; `mobile-native/src/screens.tsx:2019-2020`).

**Files:**
- Modify: `server/appwire_acp_status.go:10-25`
- Test: `server/appwire_acp_capabilities_test.go`
- Docs: `docs/product/acp-harnesses.md:120`. An open conversation re-reads when the owner publishes the failure or its diagnostic, so it shows both without reopening.

**Interfaces:**
- `SetACPHarnessFailure(reason string)` keeps its signature. Its notifications become the status frame followed by `s.appResyncNotificationLocked(id, ref, s.appHistories.get(id))`, built under `s.mu` as in `SetACPHarnessDiagnostic`.

- [ ] **Step 1: Write the failing test** `TestACPHarnessFailureAsksOpenClientsToReread`. Mirror `TestACPHarnessDiagnosticAsksOpenClientsToReread` (`:133-155`), calling `s.SetACPHarnessFailure("fixture")`. Exactly one `evener/thread/resync` after the cursor, targeting `th_1` / `local:th_1`.
- [ ] **Step 2: Run** `go test -count=1 ./server/ -run 'TestACPHarness'`. Expected: FAIL (0 resyncs).
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -count=1 ./server/ -run 'ACP|Resync|Status'` and `go test -count=1 ./cmd/evener/ -run 'ThreadDiagnostic|ACPResume|ACPHarnessDeath'`. Expected: PASS.
- [ ] **Step 5: Edit** the product doc line.
- [ ] **Step 6: Commit**
  ```bash
  git add server/appwire_acp_status.go server/appwire_acp_capabilities_test.go docs/product/acp-harnesses.md
  git commit -m "fix(server): ask open clients to re-read when an ACP harness failure title is published"
  ```

### Task 6: A saved read with unreadable metadata still serves the thread's diagnostic (G10)

**Root cause:** `readSaved` takes the degraded branch when `entry.MetaFor()` fails (`cmd/evener-hub/app_threadread.go:497-509`). `pastEntryThreadForDegradedRead` (`:2243-2257`) never loads `acp-harness-failure.json`. Only `projectPastEntryThread` does (`:2419-2426`).

**Files:**
- Modify: `cmd/evener-hub/app_threadread.go` (extract the block at `:2419-2426`; call it from both paths)
- Test: `cmd/evener-hub/acp_archive_test.go` (beside `TestSavedACPReadServesHarnessFailure` at `:566`)
- Docs: `docs/product/acp-harnesses.md:120` (a read whose metadata file cannot be read still shows the saved diagnostic)

**Interfaces:**
- `func stampSavedHarnessFailure(entry hubcore.PastEntry, thread appwire.Thread) appwire.Thread`. When `thread.Evener.Harness != ""` and `acpbridge.LoadHarnessFailure(entry.StateDir, entry.Row().ID)` finds a readable file, it sets `HarnessFailure` (through `diagwire.Wire`) and `HarnessFailureText` (`acpdiag.Render`). Otherwise it returns the thread unchanged. It follows the file's `stampSaved*` / `stampPast*` helpers.
- `projectPastEntryThread` calls it when `projection.harnessFailure`. `pastEntryThreadForDegradedRead` calls it when `!isMetadataRead(ctx)`.

- [ ] **Step 1: Write the failing test** `TestSavedACPReadKeepsHarnessFailureWhenTheMetaFileIsUnreadable`:
  - `savedACPThread(t)`, then `acpbridge.SaveHarnessFailure(entry.StateDir, id, savedHarnessFailureForTest())`;
  - overwrite `filepath.Join(entry.StateDir, "sessions", id+".meta.json")` with `{` (as `TestSavedReadServesTurnsWhenTheMetaFileIsUnreadable` does at `app_threadread_degraded_meta_test.go:73-76`).

  A hub `thread/read` succeeds with:
  - `HarnessFailure.Class` equal to the saved class;
  - a non-empty `HarnessFailureText`;
  - `ResumeRequired == true`.

  An `evener/thread/metadata/read` of the same ref carries neither field. If corrupting the file does not reach the degraded branch, follow that test's `cfg.Past.Rebuild()` step before the read. Before implementing, confirm the read fails on the `HarnessFailure` assertion and not on a read error.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener-hub/ -run 'TestSavedACPRead|TestSavedACPMetadataRead'`. Expected: the new test FAILS (`HarnessFailure == nil`).
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2's command plus `go test -count=1 ./cmd/evener-hub/ -run 'MetaFileIsUnreadable|SavedACP|ACPArchive'`. Expected: PASS.
- [ ] **Step 5: Edit** the product doc line.
- [ ] **Step 6: Commit**
  ```bash
  git add cmd/evener-hub/app_threadread.go cmd/evener-hub/acp_archive_test.go docs/product/acp-harnesses.md
  git commit -m "fix(hub): serve a saved ACP thread's harness failure when its metadata cannot be read"
  ```

### Task 7: A failed resume that builds no diagnostic clears the earlier one (G11)

**Root cause:** in the `!harnessBound` branch (`cmd/evener/serve_acp.go:581-588`), the worker saves a new diagnostic only when `resumeFailed`. `reportOutcome` returns false when the state root is unknown (`:678-680`) or when `Diagnose` declines (`internal/acplaunch/diagnose.go:39-41`). An earlier exit's `acp-harness-failure.json` then sits beside the new "could not restore" title. That branch is reached only by a resume: a fresh start that failed has already returned at `:252-266`.

**Files:**
- Modify: `cmd/evener/serve_acp.go:581-594`
- Test: `cmd/evener/serve_acp_integration_test.go` (beside `TestACPResumeSuccessClearsThreadDiagnostic` at `:1451`)
- Docs: `docs/product/acp-harnesses.md:120` (a failed resume that produces no diagnostic clears the earlier one)

**Interfaces:**
- When the binding failed and built a diagnostic, the worker keeps it (unchanged). Otherwise, any resume (`resume != ""`) clears the thread's file before registration. That covers both a bound resume and a failed resume with no diagnostic. The clear and its `serveLogf` line appear once.

- [ ] **Step 1: Write the failing test** `TestACPResumeWithoutADiagnosticClearsTheEarlierOne`:
  - `r := newACPStartRun(t)`, `r.registerWirePeer(t)`;
  - start fresh with `r.startRegistered(t, "--acp-harness", "fixture")`, then stop;
  - `acpbridge.SaveHarnessFailure(r.state, fresh.SessionID, acpdiag.Diagnostic{ID: "fixture", Class: acpdiag.ClassExited, Launcher: acpdiag.LauncherSession})`;
  - `t.Setenv("XDG_STATE_HOME", "")` and `t.Setenv("HOME", "")`, so the resumed worker's `open` cannot resolve a state root;
  - resume with `r.startRegistered(t, "--resume", fresh.SessionID, "--acp-harness", "fixture")`.

  Expect:
  - `requireNoHarnessFailure(t, r.state, entry.SessionID)`;
  - the owner's `thread/read` has status `systemError`, a non-empty `Failure.Title`, and nil `HarnessFailure`.

  If the worker cannot register without a state home for a reason unrelated to this change, stop and report it. Do not add a seam.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener/ -run TestACPResumeWithoutADiagnosticClearsTheEarlierOne`. Expected: FAIL (the file is still found).
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -count=1 ./cmd/evener/ -run 'ThreadDiagnostic|ACPResume|ACPStart'`. Expected: PASS.
- [ ] **Step 5: Edit** the product doc line.
- [ ] **Step 6: Commit**
  ```bash
  git add cmd/evener/serve_acp.go cmd/evener/serve_acp_integration_test.go docs/product/acp-harnesses.md
  git commit -m "fix(acp): clear an earlier thread diagnostic when a failed resume builds none"
  ```

### Task 8: `delegate_start` names a child's missing program (G8) [depends on Q3]

**Root cause:** `acpDelegateDriver.CheckAdmission` reads the inventory entry, `Missing` fact included. It returns only `LaunchNotInstalled` (`cmd/evener/serve_acp_delegates.go:261-280`), and the controller's refusal text has nothing more to say (`agent/acpdelegate/admission.go:91-92`).

**Files:**
- Modify: `agent/acpdelegate/driver.go:40-52,92` (new `LaunchCheck`; `CheckAdmission` returns it), `agent/acpdelegate/admission.go:84-104`, `cmd/evener/serve_acp_delegates.go:258-280`
- Modify stubs: `agent/acpdelegate/controller_test.go:25`, `cmd/evener/serve_acp_mcp_gates_test.go:329`
- Test: `agent/acpdelegate/controller_test.go`, `cmd/evener/serve_acp_delegation_lifecycle_test.go`
- Docs: `docs/product/acp-harnesses.md:264-266`

**Interfaces:**
- `agent/acpdelegate`: `type LaunchCheck struct { State LaunchState; NextStep string }`. `NextStep` is documented as "for `LaunchNotInstalled`, what the host operator installs when a program is missing; empty otherwise". `ChildDriver.CheckAdmission(ctx context.Context, harness string) (LaunchCheck, error)`. In `admitStartLocked`, the `not_installed` refusal's message carries `NextStep` after the existing sentence when it is non-empty. The package stays ACP-free: `NextStep` is a plain string.
- `cmd/evener`: when `entry.Registered && entry.Missing != nil` (`missingProgramNextStep`, `serve_acp_delegates.go:991`), `NextStep` is `acpdiag.NextStep(acpdiag.Diagnostic{ID: harness, Class: acpdiag.ClassProgramMissing, Resolution: acpdiag.ResolutionFrom(entry)})`. No record is written.

- [ ] **Step 1: Write the failing tests.**
  - `TestDelegateAdmissionNamesTheMissingProgram` in `cmd/evener`, calling `(&acpDelegateDriver{workingDir: t.TempDir()}).CheckAdmission(ctx, id)` directly:
    - **Missing program:** an enabled harness that then loses its program: the fixture installs the pi adapter, enables `pi`, then sets `t.Setenv("PATH", t.TempDir())`, with `row := inventoryRow(t, f.root, "pi")` (`Registered`, not `Installed`, `Missing != nil`). Expect `State == acpdelegate.LaunchNotInstalled`, and `NextStep` contains `row.Missing.Program` and `row.Missing.Install`. Both are inventory data read at test time.
    - **Not enabled and missing a program:** the unregistered `opencode` row with an empty `PATH`. Expect `State == LaunchNotInstalled` and `NextStep == ""`: installing the program would not admit a harness that is not enabled, so the refusal stays bare.
    - **Disabled:** use `TestServeACPDelegationDisabledManagedHarnessRefusesWithoutSpendingSlot`'s disabled-pi fixture (`:258-268`). Expect `State == LaunchNotInstalled` and `NextStep == ""`.
  - In `controller_test.go`, a stub returning `LaunchCheck{State: LaunchNotInstalled, NextStep: "NEXT-STEP-SENTINEL"}` makes `Start` return a `*RefusalError` with code `RefusalNotInstalled` whose message contains the sentinel.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener/ -run TestDelegateAdmissionNamesTheMissingProgram` and `go test -count=1 ./agent/acpdelegate/`. Expected: build failure (`LaunchCheck` undefined).
- [ ] **Step 3: Implement**, updating both stubs.
- [ ] **Step 4: Run** Step 2's commands plus `go test -count=1 ./cmd/evener/ -run 'ServeACPDelegation|DelegateChild|ServeACPMCP'`. Expected: PASS. The refusal matrix still answers `not_installed`.
- [ ] **Step 5: Edit** `acp-harnesses.md:264-266`: a harness that is not installed because the host lacks a program it needs is refused with the program's name and where to install it.
- [ ] **Step 6: Commit**
  ```bash
  git add agent/acpdelegate/driver.go agent/acpdelegate/admission.go agent/acpdelegate/controller_test.go cmd/evener/serve_acp_delegates.go cmd/evener/serve_acp_mcp_gates_test.go cmd/evener/serve_acp_delegation_lifecycle_test.go docs/product/acp-harnesses.md
  git commit -m "feat(acp): name a delegated child's missing program in its not_installed refusal"
  ```

### Task 9: Mobile New Session diagnostics follow the failed start (G6 [depends on Q2], G7)

**Root causes:**
- **G6 (iPhone):** `problem` and its diagnostic are cleared only at the next start (`LaunchStore.swift:1204-1207`) and in `emptyForm` (`:1386`). `selectProject` (`:753-777`), `selectHarness` (`:810-820`), `changeHost` (`:874-913`) and `applySetup` (`:915-`) leave them.
- **G6 (Android):** `diagnostic` is cleared only by `submit` (`newSession.ts:577`) and `discard` (`:788-830`). `selectHarness` (`:325-328`), `changeHost` (`:714-752`) and `applySetup` (`:754-`) leave it.
- **G7 (iPhone only):** `reconciledRetryProblem`'s retry-safe branch rebuilds a bare `.uncertain(hubMessage: nil, retrySafe: true)` (`LaunchStore.swift:575`), dropping the hub message and diagnostic. Android's `setSources` replaces only `error` (`newSession.ts:290-298`).

**Files:**
- Modify: `ios/Packages/EvenerKit/Sources/EvenerCore/Launch/LaunchStore.swift` (`LaunchProblem` at `:53-70`, the four setters, `reconciledRetryProblem` at `:572-579`); `mobile-native/src/newSession.ts` (three setters)
- Test: `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Launch/LaunchStoreTests.swift` (beside `:1414-1450`); `mobile-native/src/newSession.test.ts` (beside `:1820-1860`)
- Docs: `docs/product/acp-harnesses.md:118` (New Session shows a start's diagnostic only while the form keeps the host and harness that failed; on the web it also belongs to that draft)

**Interfaces:**
- iPhone: `var withoutDiagnostic: LaunchProblem` on `LaunchProblem`. It returns the same `notStarted` or `uncertain` case with `diagnostic` and `diagnosticText` nil, and returns every other case unchanged. Each setter that changes `source` or `harness` sets `problem = problem?.withoutDiagnostic` in its `update` block. `selectProject` does so only when the host changes. `applySetup` always does: iOS `LaunchSetup` has no harness, so it always resets the harness, and a native (empty-harness) start never carries an ACP diagnostic.
- iPhone, `reconciledRetryProblem`: the hub attaches a diagnostic to an uncertain start only with a blocked retry (`appwire.MutationUnknown`), and a blocked start returns early (`!lastStartBlocked`), so its problem, diagnostic included, is never rebuilt. In the retry-safe branch, the current `.uncertain(hubMessage, _, diagnostic, diagnosticText)` keeps what the start reported (in practice a hub message) with `retrySafe: true`. When an authoritative refresh removes retry support, a carried `.uncertain(hubMessage, true, ...)` with failure details becomes `retrySafe: false`; a bare problem from a reopened draft still becomes `earlierUnconfirmed`.
- Android: `selectHarness`, `changeHost` and `applySetup` set `diagnostic: null` when they change the host or the harness. `error` keeps its lifetime.

- [ ] **Step 1: Write the failing tests.**
  - **iPhone `aStartDiagnosticLeavesWithTheHarnessOrHostThatFailed`:**
    - load harnesses as `startsWithSavedManagerHarnessAndAnExplicitEmptyPluginList` does (`:111-120`), with two ACP harnesses, and select the first;
    - fail the start as `aRefusedStartKeepsTheHarnessDiagnostic` does;
    - `await store.selectHarness(<second>)`, then expect `store.problem == .notStarted(hubMessage: "harness refused")`;
    - in a second case, fail again and `await store.changeHost(...)` following `:544`'s host-move fixture, with the same expectation.
  - **iPhone `aBlockedUncertainStartKeepsItsHarnessDiagnosticWhenTheSourcesRefresh`** (a blocked ACP failure carrying a diagnostic):
    - `LaunchHub(features: idempotentHub, ...)`, `store.setSources([local idempotent])`, and an ACP harness chosen through `evener/harnesses/list` and `selectHarness`;
    - fail the start with data `{"mutationOutcome":"unknown","retryDisposition":"blocked","diagnostic":...,"diagnosticText":"TEXT-MARKER"}`, and check the `thread/start` request names that harness;
    - expect `.uncertain(hubMessage: "harness uncertain", retrySafe: false, diagnostic: expected, diagnosticText: "TEXT-MARKER")`;
    - `store.setSources(<a different list>)`; the problem is untouched, because a blocked start never reaches `reconciledRetryProblem`'s retry-safe branch.
  - **iPhone `aRetrySafeUncertainStartKeepsTheHubMessageWhenTheSourcesRefresh`** (a replayable failure carrying only the hub message):
    - the same hub and sources, with the start failing as `{"mutationOutcome":"unknown"}` and message `lost reply`;
    - expect `.uncertain(hubMessage: "lost reply", retrySafe: true)`, and the same problem after `store.setSources(<a different list>)`.
  - **iPhone `anUncertainRetryStopsPromisingASafeRetryWhenTheSourcesRemoveRetrySupport`:** a retry-safe uncertain start (hub message `lost reply`) whose host then loses retry support in the sources keeps its hub message and reports `retrySafe: false`.
  - Every test that injects a start diagnostic chooses an ACP harness first, since only an ACP harness's start carries one.
  - **Android `a start's diagnostic leaves with the harness or host that failed`:**
    - a `refusing`-style store (`:1789-1801`) whose stub also answers `evener/harnesses/list` with two ACP harnesses, as `:1512` does;
    - after `loadHarnesses`, select the first, set cwd and prompt, and submit a refused start with a diagnostic;
    - `selectHarness(<second>)`: `diagnostic` is null and `error` is unchanged;
    - a second case does the same with `changeHost("paradise-park", "paradise-park")`.
- [ ] **Step 2: Run** `cd mobile-native && npx vitest run src/newSession.test.ts`. Expected: the new Android test FAILS. The Swift tests cannot run here (Global Constraints).
- [ ] **Step 3: Implement** the interfaces in both trees. Update every `switch` on `LaunchProblem` the compiler would flag; `withoutDiagnostic` adds a property, not a case, so none should be affected.
- [ ] **Step 4: Run** `cd mobile-native && npx vitest run src/newSession.test.ts src/newSession`, then `cd mobile-native && npm run check && npm run lint`. Expected: PASS. iOS is verified on the PR's `ios-swift.yml` run (`ios/scripts/test-kit.sh --filter LaunchStoreTests` on a Mac).
- [ ] **Step 5: Edit** the product doc line.
- [ ] **Step 6: Commit**
  ```bash
  git add ios/Packages/EvenerKit/Sources/EvenerCore/Launch/LaunchStore.swift ios/Packages/EvenerKit/Tests/EvenerCoreTests/Launch/LaunchStoreTests.swift mobile-native/src/newSession.ts mobile-native/src/newSession.test.ts docs/product/acp-harnesses.md
  git commit -m "fix(mobile): keep a New Session diagnostic for the failed start it describes"
  ```

### Task 10: Android: the opened report shrinks within the bottom bar (G9)

**Root cause:** the bottom bar caps its height at four fifths of its room (`mobile-native/src/screens.tsx:3970-3982`). `HarnessDiagnosticDetails`' root view and its 220 dp `ScrollView` (`mobile-native/src/session/HarnessDiagnosticDetails.tsx:26,39-43`) keep React Native's default `flexShrink: 0`. On a short landscape screen the notice, headline, toggle and report overflow the cap instead of the report giving up height.

**Files:**
- Modify: `mobile-native/src/session/HarnessDiagnosticDetails.tsx`
- Test: `mobile-native/src/ConversationScreen.notesAndBottomBar.test.tsx` (beside `shows a failed harness generation's diagnostic` at `:352`, reusing `flatStyle` and `viewsUpToBottomArea` at `:77-90`)

**Interfaces:**
- The root `View` and the `ScrollView` gain `flexShrink: 1`. `REPORT_MAX_HEIGHT` stays the upper bound, and the headline, next step and toggle keep their height.

- [ ] **Step 1: Write the failing test** `a failed harness generation's opened report shrinks within the bottom bar`:
  - mount the same served thread as `:352-376`;
  - open the toggle by pressing the only `Pressable` inside the node with `testID="thread-harness-diagnostic"`;
  - find `scroll`, the `ScrollView` with `testID="thread-harness-diagnostic-scroll"`.

  Expect `flatStyle(scroll).flexShrink === 1`, and every style in `viewsUpToBottomArea(scroll)` to have `flexShrink === 1`. The list must be non-empty.
- [ ] **Step 2: Run** `cd mobile-native && npx vitest run src/ConversationScreen.notesAndBottomBar.test.tsx`. Expected: the new test FAILS.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** Step 2's command plus `cd mobile-native && npx vitest run src/session/HarnessDiagnosticDetails.test.tsx src/newSession && npm run check && npm run lint`. Expected: PASS.
- [ ] **Step 5: Commit**
  ```bash
  git add mobile-native/src/session/HarnessDiagnosticDetails.tsx mobile-native/src/ConversationScreen.notesAndBottomBar.test.tsx
  git commit -m "fix(android): let an opened harness report shrink within the bottom bar"
  ```

### Task 11: iOS: one tested choice of which bar shows which diagnostic (G12)

**Root cause:** the choice is inline in two SwiftUI bodies: the resume failure first, else the thread's (`ios/Packages/EvenerUI/Sources/EvenerUI/Composer/HarnessReconnectBar.swift:46-50`), and the thread's only when not waiting for Resume (`HarnessFailureBar.swift:23-25`). No test can reach it.

**Files:**
- Create: `ios/Packages/EvenerUI/Sources/EvenerUI/Composer/HarnessDiagnosticPlacement.swift`, `ios/Packages/EvenerUI/Tests/EvenerViewTests/HarnessDiagnosticPlacementTests.swift`
- Modify: `HarnessReconnectBar.swift`, `HarnessFailureBar.swift`

**Interfaces:**
```swift
enum HarnessDiagnosticPlacement: Equatable {
    case none
    case reconnectBarRefusedResume
    case reconnectBarSavedFailure
    case failureBarSavedFailure
    static func choose(needsHarnessReconnect: Bool, hasRefusedResume: Bool, hasSavedFailure: Bool) -> HarnessDiagnosticPlacement
}
```
- With `needsHarnessReconnect`, the reconnect bar shows the refused Resume's diagnostic when there is one, else the saved failure, else nothing. Without it, the failure bar shows the saved failure if there is one. The two bars never both show one.
- Each bar renders the diagnostic and text it already holds (`HarnessDiagnosticView(diagnostic:text:)`), so the selector carries no payload. The reconnect bar gives each source its own disclosure identity, so a newly shown report starts closed.

- [ ] **Step 1: Write the tests** in `HarnessDiagnosticPlacementTests` (`@Suite`):
  - `aThreadWaitingForResumeShowsItsSavedFailureOnTheReconnectBarOnly`;
  - `aRefusedResumesDiagnosticReplacesTheSavedFailure`;
  - `aFailedGenerationShowsItsFailureOnTheFailureBarOnly`;
  - `everyStateRoutesTheDiagnosticToExactlyTheBarItBelongsOn`: over every combination of the three inputs, the placement follows the rule above.
- [ ] **Step 2: Implement** the enum and switch both bars to it.
- [ ] **Step 3: Verify on CI:** the simulator step's `-only-testing:EvenerViewTests` passes on the PR (`ios/scripts/test-ci-simulator.sh SwiftSmoke -only-testing:EvenerViewTests` on a Mac).
- [ ] **Step 4: Commit**
  ```bash
  git add ios/Packages/EvenerUI/Sources/EvenerUI/Composer/HarnessDiagnosticPlacement.swift ios/Packages/EvenerUI/Tests/EvenerViewTests/HarnessDiagnosticPlacementTests.swift ios/Packages/EvenerUI/Sources/EvenerUI/Composer/HarnessReconnectBar.swift ios/Packages/EvenerUI/Sources/EvenerUI/Composer/HarnessFailureBar.swift
  git commit -m "test(ios): choose each composer bar's harness diagnostic in one tested place"
  ```

### Task 12: Branch gate

- [ ] **Step 1: Run** `make lint` once for the branch. Expected: PASS.
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpdiag/... ./internal/acplaunch/ ./internal/acpclient/ ./server/ -run 'ACP|Harness|Reply|Summary|Close|Ended'` as the local Go check. CI runs the rest.
- [ ] **Step 3:** Run `par` and `/simplify-code` per `docs/developing-evener/pr-shepherding.md`, then open the PR. The body lists each gap with its fix or drop and links Q1 to Q3's answers. It states that the PR adds no compatibility code. It names the G5 residual from the Controller rulings as not planned. Confirm `ios-swift.yml` and the native lane pass before asking for merge.
