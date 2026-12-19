# ACP Harness Launch Diagnostics Follow-ups Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close the follow-ups #9044 left open: registry validation errors name their file, next steps name the profile, a `session/new` answer without a session id read before the bind deadline is refused, the hub's per-launch diagnostic file has one owner, and `internal/acpdiag` (with `agent/doctor` above it) no longer depends on `internal/acpclient` or the ACP SDK.

**Architecture:** Each item lands where its rule lives: registry errors in `internal/acpprofile`'s two readers, next steps in `acpdiag`'s renderer, the `session/new` verdict in `acpclient`'s reply watcher, the launch file's lifetime in one hub type. `acpdiag` keeps the diagnostic's types, tiers, rendering and records and gains its own `Exit` and `PeerError`; the builder that reads a `*acpclient.LaunchError` (`Build`, `classify`, `Input`) moves to a new `internal/acplaunch`. `acpprofile`'s one SDK use moves to `acplaunch`, so `agent/go.mod` drops the SDK.

**Tech Stack:** Go 1.27 (go.work workspace), `github.com/coder/acp-go-sdk` (prime-radiant fork, root module only after Task 6).

**Spec:** `docs/superpowers/specs/2026-12-17-acp-harness-diagnostics-design.md`, plus the "Known follow-ups" and "Deferred from review" sections of PR #9044's description. The phase-1 plan (`docs/superpowers/plans/2026-12-17-acp-harness-diagnostics-phase1.md`) is history; where it disagrees with the code (it names a `--acp-diagnostic-file` flag), the code and the design win.

## Global Constraints

- Work in `.worktrees/harness-diag-followups` on `feat/harness-diag-followups`, branched from `origin/main` at #9044's merge. Do not change what resolution chooses, `Lookup`'s error identities (`*MissingError`; a registry error that is not `os.ErrNotExist`; `os.ErrNotExist` for "not available"), `HarnessMissingErrorData`, or the Settings action set.
- Refused versus uncertain (Jesse, 2026-12-17, design "Decisions and contracts"): a fresh start is refused when Evener provably created no session and the harness is confirmed exited: `session/new` was never sent, or it was answered (with an error, or without a session id). It is uncertain when `session/new` was sent and no answer arrived, or when the exit could not be confirmed.
- Record file: `harness-diagnostics/<id>.json` under `userdirs.DefaultStateRoot()`, mode 0600, written whole with `execsupport/fsatomic`, no read-modify-write, no lock. Per-launch file: `<daemon log path>.diagnostic.json`, mode 0600, named to the worker in `EVENER_ACP_DIAGNOSTIC_FILE`, set on ACP fresh-start workers only.
- The record's JSON stays byte-identical: files written before this change decode and re-encode unchanged, with no compatibility code.
- Exit codes: 80 is the refused auth requirement; 81 is `cmdutil.ExitACPStartRefused`.
- No error string (`err.Error()`), wire message, hub log line, or delegate refusal may contain harness stderr or peer message/data. A recorded failure never gates a launch; hub-side resolution and admission refusals write no record.
- Phase 2 (a separate branch) adds `harnessDiagnosticWire(d acpdiag.Diagnostic) appwire.HarnessDiagnostic`, reading `Diagnostic` fields by name. Keep every `Diagnostic` field name and JSON tag, and the signatures of `Render`, `Load`, `Record`, `Clear` and `Summary`. The full list of exported `acpdiag` changes is under "acpdiag API changes" below.
- Layering after Task 6: `internal/acpdiag` imports neither `internal/acpclient` nor `github.com/coder/acp-go-sdk`; `internal/acpprofile` imports no SDK; the `agent` module requires no SDK. `make lint-go-module-consumer` keeps this true: an SDK import reachable from `agent/doctor` fails it as a missing requirement.
- `go.mod` files are hand-written; `go mod tidy` cannot maintain them (`docs/developing-evener/conventions/go-workspace.md`).
- Shared abstractions follow `AGENTS.md`: extract only when it deletes more production lines than it adds across at least three callers with the same lifecycle; never wrap two callers in a policy-bag generic.
- Tests: no assertion on copy (`AGENTS.md`, `docs/developing-evener/testing.md#copy-is-not-a-test-oracle`); paths, profile ids, registry keys and markers in test data are data. Default tests are deterministic and offline. Run targeted tests locally; CI runs the full suite. Pipe test output only with `set -o pipefail`.
- Comments state invariants; history and review notes go in commit messages. Linux and Darwin only. Plan steps use no helper scripts, python, or multi-line heredocs.

## Rulings

- **Item 3, `session/new` read before the deadline.** `bind` marks `session/new` pending before sending (`internal/acpclient/session.go:381`) and answered when the reply is delivered without a session id, or when an error reply was seen on the wire (`session.go:384`). The SDK returns the context error when the deadline fires even if the reply was already read (`waitForResponse`, `connection.go:868-890` in the pinned fork), and the reply watcher scans every frame before the SDK sees it (`launch_error.go:120-126`) but counts only error replies (`launch_error.go:144`). So a result without a session id read in that window leaves the start uncertain, which contradicts the rule. Task 3 fixes that gap only. A result carrying a session id in the window stays uncertain, as the rule requires, and `launchError` already forces pending when binding succeeded and only the deadline came late (`session.go:196-200`). No peer can make the SDK's select between a ready reply and an expired deadline deterministic, so the watcher's verdict is pinned by a unit table rather than an end-to-end test.
- **Item 4a, one launch entry point: left out.** The four compositions do not share a lifecycle. The worker starts its MCP service between `Lookup` and `Open` and diagnoses non-`Open` failures (MCP setup, a missing vendor id) through the same `reportOutcome` (`cmd/evener/serve_acp.go:162-230, 645-700`). The hub's Check resolves before admission and records nothing when `Lookup` fails (`cmd/evener-hub/app_harness_admin.go:292-306`). The delegate driver keeps a failed `Open`'s handle for its stop instead of closing it (`cmd/evener/serve_acp_delegates.go:486-496`). Only the hub probe and the CLI check open-and-close. A function serving all four would need an optional pre-resolved profile, MCP servers, observer, resume id, initial options, command context, a handle policy and a keep-cancelled flag. That is about 40 production lines to remove about 15 from the two callers that share a lifecycle, so it is the two-caller policy bag `AGENTS.md` forbids. Task 6 corrects the design's "two callers" sentence.
- **Where `Build` goes without 4a.** A new `internal/acplaunch` holds `Input`, `Build` (renamed `Diagnose`) and `classify`. It is the one package that reads `acpclient`, `acpprofile` and `acpdiag` together. Putting them in `acpclient` would make the transport import the record package.
- **Item 4b, double removal.** Today a recorded launch file is removed twice: by `acpdiag`'s consume (`internal/acpdiag/record.go:109`) and by the hub's deferred remove (`cmd/evener-hub/spawn.go:843`). Task 4 makes the hub type the only remover. `acpdiag`'s two consume functions keep their read-and-record job under names that say so.
- **Item 4c, types.** `acpdiag.Exit` and `acpdiag.PeerError` copy `acpclient`'s field sets exactly, so `acplaunch` converts with Go struct conversion, and a field added to one side alone fails to compile. `acpclient.Exit` and `PeerError` lose their JSON tags because nothing encodes them outside `acpdiag`. `FromSessionConfigOptions` moves to `internal/acplaunch` as `AdvertisedOptions` (controller ruling): `acpclient` takes secrets as plain strings precisely so the transport never imports `acpprofile`, and `acplaunch` is already the one package that reads the SDK-facing client and the profile together. Task 5 creates the package; Task 6 adds `Diagnose` to it.
- **The `session/new` write that fails (controller ruling: in scope).** The rule refuses a start whose `session/new` was never sent. `bind` marks it pending before the write, so a write that fails because the harness closed its stdin leaves the start uncertain. Task 3 also covers this, provided the harness provably never received a complete `session/new` line; see Task 3's write-path steps.
- **Item 2, ids.** A next step names `d.ID` only when `acpprofile.ValidID(d.ID)` holds. `evener harness check` passes its argument through unvalidated (`cmd/evener/providers.go:68-83`), and a suggested command must not carry shell metacharacters back to the operator.
- **The write-failure refusal counts only a partial frame.** A failed `session/new` write counts as never sent only when `!json.Valid(frame[:n])`, where `n` is the number of bytes written. A complete JSON request missing only its newline could still be acted on by the harness, so that start stays uncertain.
- **The reply watcher judges one response.** It reads only frames that decode as the SDK decodes a message (`anyMessage`, `connection.go:24-31` in the pinned fork), and stops at the first response the SDK may route to `session/new` under its canonical id rule (`canonicalJSONRPCIDKey`, `connection.go:201`). It judges that response only when its id equals the recorded `session/new` request id byte for byte (trimmed); one routed under another spelling of the id, such as `2.0`, ends judging without a verdict, so the start stays uncertain. A frame the SDK drops as malformed but that names the `session/new` id also ends judging without a verdict: it may be the harness's real answer, perhaps carrying a session id, so a later valid error reply no longer proves that no session exists. This replaced the id-agnostic counters (`replyCounts`, `counts()`, `answeredWithoutSession(before)`) that Task 3's interface text names; that interface text is superseded.

## acpdiag API changes

- Unchanged: every `Diagnostic` field name and JSON tag; `Summary`, `Render`, `Load`, `Record`, `Clear`, `WriteLaunchFile`, `Resolution`, `ResolutionFrom`, `EnvName`, `Launcher*`, `Class*`, `LookupEnv`.
- Retyped: `Diagnostic.Exit` from `acpclient.Exit` to `acpdiag.Exit`; `Diagnostic.Peer` from `*acpclient.PeerError` to `*acpdiag.PeerError`. Phase 2 code that reads fields compiles unchanged. Phase 2 tests that build a `Diagnostic` literal with `acpclient.Exit` or `acpclient.PeerError` switch to the `acpdiag` types.
- Added: `acpdiag.Exit`, `acpdiag.PeerError`, `acpdiag.NextStep` (was the unexported `nextStep`).
- Renamed: `ConsumeLaunchFile` → `RecordLaunchFile`, `ConsumeTimedOutLaunchFile` → `RecordTimedOutLaunchFile`; neither removes the launch file any more.
- Moved: `acpdiag.Input` → `acplaunch.Input`; `acpdiag.Build` → `acplaunch.Diagnose`.

## Review Focus

1. A record written by the current release, with its `exit` and `peer` objects, must load and re-encode byte for byte after the type move (Task 6: `TestRecordJSONIsStable`).
2. A registry decode error already names its file, and the new wrap must not name it a second time (Task 1: `strings.Count(err.Error(), path) == 1`).
3. `evener harness check 'Bad;ID'` against an unreadable registry must not paste the raw argument into a suggested command (Task 2: the invalid-id rows of `TestNextStepNamesTheProfile`).
4. A `session/new` result whose `sessionId` is not a string, read inside the deadline window, must stay uncertain (Task 3: the `undecodable session id` row).
5. The hub's launch file settles by its launch's fate: discard removes it and records nothing, record and record timed out record it (the latter as `timed_out`) and remove it, and the zero launch file is a no-op (Task 4: `TestLaunchFileSettle` and `TestZeroLaunchFileSettleIsANoOp`, which call `settle` on a launch file holding a real diagnostic). A spawn-level test cannot pre-create the file, because its name is minted inside the spawn, so a spawn whose worker never ran has no way to fail on it.

---

### Task 1: Registry validation errors name their file

**Files:**
- Modify: `internal/acpprofile/profile.go:68-141` (`manualProfiles`), `internal/acpprofile/managed.go:106-128` (`managedIDs`)
- Modify docs: `docs/product/acp-harnesses.md:106`, `cmd/evener-doctor/README.md:49`, design doc class table row 2 (`docs/superpowers/specs/2026-12-17-acp-harness-diagnostics-design.md:85`)
- Test: `internal/acpprofile/candidates_test.go:155` (`TestRegistryErrorNamesFile`), `cmd/evener-doctor/main_test.go` (beside `TestRun_HarnessesMalformedRegistry` at :1866)

**Interfaces:**
- Produces: every error `registry()` returns from reading `acp-harnesses.toml` or `acp-harnesses-managed.toml`, whether a decode or a validation error, begins with that file's absolute path exactly once, then `": "` and the original error. It never unwraps to `os.ErrNotExist`. `Lookup`, `Load`, `Inventory` and `Inspect` inherit it, so `evener doctor harnesses` (`cmd/evener-doctor/main.go:782-784`) and the diagnostic's `RegistryError` need no change. Unchanged: a missing file is no error; the non-absolute state-dir error carries no path.

- [ ] **Step 1: Turn `TestRegistryErrorNamesFile` into a table.** Columns: file, body, token. Rows:
  - `acp-harnesses.toml`: `this is = = not toml` (token empty); `bogus_key = 1` (`bogus_key`); a harness `id = "Bad ID"` with `command = "/bin/true"` (`Bad ID`); `id = "office"` with `command = "bin/office"` (`office`); `id = "office"` with no command (`office`).
  - `managedFile`: `this is = = not toml`; `bogus_key = 1` (`bogus_key`); `enabled = ["nope"]` (`nope`).

  Each row writes the body, calls `Inventory(root)`, and asserts:
  ```go
  if err == nil { t.Fatal("Inventory accepted the registry") }
  if n := strings.Count(err.Error(), path); n != 1 { t.Fatalf("error %q names %s %d times", err, path, n) }
  if tc.token != "" && !strings.Contains(err.Error(), tc.token) { t.Fatalf("error %q lost the reason's %q", err, tc.token) }
  if errors.Is(err, os.ErrNotExist) { t.Fatalf("error %v unwraps to os.ErrNotExist", err) }
  ```
- [ ] **Step 2: Add `TestRun_HarnessesRegistryValidationErrorNamesFile`** in `cmd/evener-doctor/main_test.go`. For each of `acp-harnesses.toml` and `acp-harnesses-managed.toml` under `harnessesRoot(t)`, with body `bogus_key = 1\n` and `t.Setenv("PATH", t.TempDir())`, `runHarnessesJSON(t)` returns code 1, and the combined output contains the file's path and `bogus_key`.
- [ ] **Step 3: Run** `go test -count=1 ./internal/acpprofile/ -run TestRegistryErrorNamesFile` and `go test -count=1 ./cmd/evener-doctor/ -run 'TestRun_Harnesses(MalformedRegistry|RegistryValidationErrorNamesFile)'`. Expected: FAIL on the validation rows; the malformed rows already pass.
- [ ] **Step 4: Implement.** Each of `manualProfiles` and `managedIDs` adds its file's path at a single site on its boundary, for example a deferred wrap of a named error result installed after the path is known and before the missing-file return. The explicit decode wraps at `profile.go:85` and `managed.go:116` go away, so the path appears once.
- [ ] **Step 5: Edit docs.**
  - `acp-harnesses.md:106`: a registry it cannot read is reported with that file's path and the reason.
  - `README.md:49`: same, inside the exit-1 sentence.
  - Design table row 2: `registry_unreadable` derives from "the registry could not be read: a parse or validation error, reported with the file's path".
- [ ] **Step 6: Run** the Step 3 commands plus `go test -count=1 ./internal/acpprofile/ ./internal/acpdiag/`. Expected: PASS (`acpdiag`'s `TestBuildUnreadableRegistryNamesFile` included).
- [ ] **Step 7: Commit**
  ```bash
  git add internal/acpprofile/profile.go internal/acpprofile/managed.go internal/acpprofile/candidates_test.go cmd/evener-doctor/main_test.go cmd/evener-doctor/README.md docs/product/acp-harnesses.md docs/superpowers/specs/2026-12-17-acp-harness-diagnostics-design.md
  git commit -m "fix(acp): name the registry file on registry validation errors"
  ```

### Task 2: Next steps name the profile

**Files:**
- Modify: `internal/acpdiag/render.go:104-137` (`nextStep`)
- Test: `internal/acpdiag/render_test.go`

**Interfaces:**
- Produces: the next steps that suggest a command build it from `d.ID` when `acpprofile.ValidID(d.ID)`, and keep the `<id>` placeholder otherwise. Those are `registry_unreadable`, `harness_error`, `exited` and the default (`unknown`). `Build` and `ConsumeTimedOutLaunchFile` already call `nextStep` with `ID` set (`diagnostic.go:141,167`, `record.go:95`).

- [ ] **Step 1: Write `TestNextStepNamesTheProfile`:**
  ```go
  for _, class := range []Class{ClassRegistryUnreadable, ClassHarnessError, ClassExited, ClassUnknown} {
  	if step := nextStep(Diagnostic{ID: "office-7", Class: class}); !strings.Contains(step, "office-7") {
  		t.Errorf("%s next step does not name the profile: %q", class, step)
  	}
  	if step := nextStep(Diagnostic{ID: "Bad;ID", Class: class}); strings.Contains(step, "Bad;ID") {
  		t.Errorf("%s next step carries an invalid id: %q", class, step)
  	}
  }
  ```
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpdiag/ -run TestNextStepNamesTheProfile`. Expected: FAIL on the valid-id rows.
- [ ] **Step 3: Implement** in `nextStep`.
- [ ] **Step 4: Run** `go test -count=1 ./internal/acpdiag/`. Expected: PASS.
- [ ] **Step 5: Commit**
  ```bash
  git add internal/acpdiag/render.go internal/acpdiag/render_test.go
  git commit -m "fix(acpdiag): name the profile in suggested commands"
  ```

### Task 3: A `session/new` answer without a session id, read before the bind deadline, is refused

**Files:**
- Modify: `internal/acpclient/launch_error.go:99-162` (`replyWatcher`), `internal/acpclient/session.go:379-391` (`bind`'s `session/new` branch)
- Test: `internal/acpclient/launch_error_test.go`

**Interfaces (unexported, `acpclient`; superseded by the Rulings "The reply watcher judges one response"):**
- `replyWatcher` gains `sessionlessResults atomic.Int64`. It counts response frames (no method, a non-null id, no non-null error) whose `result`, decoded the way `SendRequest` decodes it, into `acp.NewSessionResponse` with an absent result as the zero response, has an empty `SessionId`. An undecodable result is not counted. With that rule the watcher reaches the same verdict as a delivered reply, including the existing `{"sessionId":5}` and `"error":null` cases.
- `type replyCounts struct{ errors, sessionless int64 }`; `func (w *replyWatcher) counts() replyCounts`; `func (w *replyWatcher) answeredWithoutSession(before replyCounts) bool` reports whether an error reply or a sessionless result arrived after `before`.
- `bind` snapshots `before := s.replies.counts()` before `NewSession`. It marks `SessionNewAnswered` when `(err == nil && r.SessionId == "") || (err != nil && s.replies.answeredWithoutSession(before))`, and calls `notePeerError(err, before.errors)`. Initialize and resume keep `errorReplied`.

- [ ] **Step 1: Write `TestReplyWatcherRecognizesAnswersThatCreateNoSession`.** It is a table of one frame each. Each row builds `w := newReplyWatcher(strings.NewReader(frame + "\n"))`, takes `before := w.counts()`, drains `w` with `io.Copy(io.Discard, w)`, and asserts `w.answeredWithoutSession(before) == want`:

  | Frame | Want |
  | --- | --- |
  | `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}` | true |
  | `{"jsonrpc":"2.0","id":2,"result":{}}` | true |
  | `{"jsonrpc":"2.0","id":2,"result":{"sessionId":""}}` | true |
  | `{"jsonrpc":"2.0","id":2,"result":null}` | true |
  | `{"jsonrpc":"2.0","id":2}` | true |
  | `{"jsonrpc":"2.0","id":2,"result":{},"error":null}` | true |
  | `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"vendor-7"}}` | false |
  | `{"jsonrpc":"2.0","id":2,"result":{"sessionId":5}}` (undecodable session id) | false |
  | `{"jsonrpc":"2.0","method":"session/update","params":{}}` | false |
  | `{"jsonrpc":"2.0","id":null,"result":{}}` | false |
  | `{"jsonrpc":"2.0","id":9,"method":"fs/read_text_file","params":{}}` | false |
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpclient/ -run TestReplyWatcher`. Expected: FAIL (`counts` and `answeredWithoutSession` undefined).
- [ ] **Step 3: Implement** the counter, `counts`, `answeredWithoutSession` and the `bind` condition. Update the `SessionNewAnswered` doc comment (`launch_error.go:30-33`) to say the reply may be one read before the deadline.
- [ ] **Step 4: Run** `go test -count=1 ./internal/acpclient/`. Expected: PASS. The delivered-reply paths stay covered by `TestAnswerWithoutSessionIDIsRefused`, `TestUndecodableSuccessReplyIsUncertain`, `TestNullErrorOnSuccessReplyIsNotAnErrorReply`, `TestSessionNewHangIsUncertain`, `TestSessionNewErrorIsRefusedAndPrivate` and `TestResumeFailureIsNeverRefused`.
- [ ] **Step 5: Commit**
  ```bash
  git add internal/acpclient/launch_error.go internal/acpclient/session.go internal/acpclient/launch_error_test.go
  git commit -m "fix(acpclient): refuse a start whose session/new answer without a session id was read before the deadline"
  ```
- [ ] **Step 6: Check how the SDK writes a request.** Read the pinned fork's request write path (`connection.go` in the module `go list -m -f '{{.Dir}}' github.com/coder/acp-go-sdk` prints). Record in the report whether the frame and its trailing newline reach `promptPipe.Write` in one call. If they arrive in one call, a write of the `session/new` frame that returns an error with `n < len(frame)` proves the harness never received a complete line. If they arrive in separate calls, a failed write of the frame body proves it, but a failed newline write after a successful body does not. Only the provable case counts.
- [ ] **Step 7: Write the failing test** `TestSessionNewWriteFailureIsRefused` in `internal/acpclient/session_test.go`. Use the file's existing stub-peer pattern for a peer that answers `initialize` and then closes its stdin and exits, so the `session/new` write fails. Assert that `Open` fails, `errors.AsType[*LaunchError]` gives `SessionNew == SessionNewNotSent` and `Refused() == true`. If no deterministic peer can make the write fail (for example, because the pipe buffer absorbs the frame), test the recognition at the unit level instead. Use a `promptPipe` over a writer that fails after k bytes, and assert the recorded verdict for a `session/new` frame, for a `session/prompt` frame, and for a frame whose write succeeded.
- [ ] **Step 8: Implement.** `promptPipe.Write` already decodes each frame's method. When the method is `session/new` and the write proves the line incomplete (Step 6), it sets an atomic flag on the session. In `bind`, a `NewSession` error with that flag set marks `SessionNewNotSent` instead of leaving it pending. The flag is never set for a write that completed.
- [ ] **Step 9: Run** `go test -count=1 ./internal/acpclient/` → PASS, then commit `fix(acpclient): refuse a start whose session/new never reached the harness`.

### Task 4: One owner for the hub's per-launch diagnostic file

**Files:**
- Create: `cmd/evener-hub/spawn_launchfile.go`
- Modify: `cmd/evener-hub/spawn.go:726-739` (naming and env), `:755-760` (start failure), `:777-824` (rendezvous branches and success); delete `consumeLaunchDiagnostic` (`spawn.go:830-857`)
- Modify: `internal/acpdiag/record.go:81-110`, `internal/acpdiag/record_test.go`, `internal/acpdiag/record_fuzz_test.go`, `scripts/fuzz/fuzz-targets.txt:34`
- Test: `cmd/evener-hub/spawn_test.go`

**Interfaces:**
- `acpdiag`: `func RecordLaunchFile(root, path string) (d Diagnostic, ok bool, err error)` (was `ConsumeLaunchFile`) and `func RecordTimedOutLaunchFile(root, path string) (d Diagnostic, ok bool, err error)` (was `ConsumeTimedOutLaunchFile`). Both read `path` and record it, and never remove `path`. A missing or unreadable file gives `ok == false, err == nil`.
- Hub, in `spawn_launchfile.go`:
  ```go
  // acpLaunchFile owns the file a fresh ACP worker saves its failure diagnostic to,
  // from naming it to removing it. The zero value is a launch with no such file.
  type acpLaunchFile struct{ path string }
  func newACPLaunchFile(req hubcore.SpawnRequest, logPath string) acpLaunchFile // logPath + ".diagnostic.json" when req.ACPHarness != ""
  func (f acpLaunchFile) environ(env []string) []string // env (os.Environ() when nil) plus EVENER_ACP_DIAGNOSTIC_FILE; env unchanged for the zero value
  type launchFileFate int
  const (
  	launchFileDiscard        launchFileFate = iota // success, caller cancellation, or no worker ran
  	launchFileRecord                               // the worker exited before rendezvous
  	launchFileRecordTimedOut                       // the hub stopped the worker at its rendezvous deadline
  )
  func (f acpLaunchFile) settle(hubLog io.Writer, fate launchFileFate)
  ```
- `spawnDaemonWithProviderConfig` builds the value right after `openDaemonLog` and passes `environ(req.Env)` to `daemonProcessCommand`. It defers exactly one `settle` that reads a fate variable starting at `launchFileDiscard`. The exited-before-rendezvous branch sets `launchFileRecord`; the rendezvous-timeout branch sets `launchFileRecordTimedOut` when `ctx.Err() == nil`. `settle` absorbs `consumeLaunchDiagnostic`: the same hub log lines (id, class, step, exit code; no harness text), and one `os.Remove` of the file on every path, after any record attempt.

- [ ] **Step 1: Rewrite the `acpdiag` launch-file tests for the new contract.**
  - `TestRecordLaunchFileRecordsAndLeavesTheFile` (was `TestConsumeLaunchFileRecordsAndRemoves`): after `RecordLaunchFile`, `Load` finds the diagnostic and `os.Stat(path)` succeeds. A missing file gives `ok == false, err == nil` and no `harness-diagnostics` directory.
  - Fold `TestConsumeLaunchFileKeepsFileWhenRecordingFails` into it: an invalid id gives `ok == true`, a non-nil error, and the file still present.
  - `TestRecordTimedOutLaunchFileKeepsLaunchFacts`: the renamed timed-out test, asserting the file is still present.
  - `TestOverlappingLaunchFilesEachReachHistory`: calls `RecordLaunchFile` and drops its "file remains" check.
  - `FuzzConsumeLaunchFile` becomes `FuzzRecordLaunchFile` with this property: either no diagnostic with a nil error, or one that `Load` returns byte-identical; the file exists afterwards in every case. Update the `fuzz-targets.txt` row to `native:.:./internal/acpdiag:FuzzRecordLaunchFile`.
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpdiag/`. Expected: FAIL (`RecordLaunchFile` undefined).
- [ ] **Step 3: Implement** the rename in `record.go`. `consumeLaunchFile` loses its `fsatomic.Remove`. Each doc comment says the caller owns the file.
- [ ] **Step 4: Write `TestSpawnACPStartFailureLeavesNoLaunchFile`** in `spawn_test.go`. Call `spawnDaemonWithProviderConfig` with a missing `evener` binary and `hubcore.SpawnRequest{ACPHarness: "pi"}`. It returns an error, `launchDiagnosticFiles(t, runDir)` is empty, and `acpdiag.Load(root, "pi")` finds nothing. It passes before and after the refactor; it pins the early return that the deferred `settle` now covers.
- [ ] **Step 5: Implement** `spawn_launchfile.go` and rewire `spawn.go` as above, deleting `consumeLaunchDiagnostic` and the two direct `os.Remove(diagnosticFile)` calls.
- [ ] **Step 6: Run**
  - `go test -count=1 ./internal/acpdiag/` (runs the fuzz seeds)
  - `go test -count=1 ./cmd/evener-hub/ -run 'SpawnACP|HubLogLine|SpawnClassifies|DaemonLog'`
  - `make fuzz-registry-check`

  Expected: PASS. Existing coverage per path:
  - Naming beside the daemon log, and the variable on ACP fresh starts only (not native, not resume): `TestSpawnACPEnvCarriesDiagnosticFile`.
  - Rendezvous failure: `TestSpawnACPFailureConsumesLaunchDiagnostic`, `TestSpawnACPRemovesUnrecordableLaunchFile`, `TestHubLogLineCarriesNoHarnessOutput`.
  - Timeout: `TestSpawnACPStartupTimeoutRecordsTimedOut`.
  - Caller cancellation: `TestSpawnACPCallerCancelRecordsNothing`.
  - Success: `TestSpawnACPSuccessLeavesNoLaunchFile`.
  - Refusal exit codes: `TestSpawnClassifiesANeverStartedACPWorkerAsRefusedBeforeCreation`, `TestSpawnClassifiesAStoppedACPWorkerByItsOwnExitCode`.
- [ ] **Step 7: Commit**
  ```bash
  git add cmd/evener-hub/spawn_launchfile.go cmd/evener-hub/spawn.go cmd/evener-hub/spawn_test.go internal/acpdiag/record.go internal/acpdiag/record_test.go internal/acpdiag/record_fuzz_test.go scripts/fuzz/fuzz-targets.txt
  git commit -m "refactor(hub): give the ACP launch diagnostic file one owner"
  ```

### Task 5: `acpprofile` drops the ACP SDK

**Files:**
- Create: `internal/acplaunch/advertised.go` (package doc comment: `acplaunch` holds what Evener derives from launching a harness, reading the ACP client and the profile together), `internal/acplaunch/advertised_test.go`
- Modify: `internal/acpprofile/advertised.go:9,35-68` (delete `FromSessionConfigOptions` and the SDK import), `internal/acpprofile/advertised_test.go` (delete `TestFromSessionConfigOptions`; `TestAdvertisedOptionsEmptySliceIsCacheHit` saves `[]AdvertisedOption{}`; drop the SDK import)
- Modify callers: `cmd/evener/serve_acp.go:242`, `cmd/evener-hub/app_harness_probe.go:62`, `cmd/evener-hub/app_harness_options.go:53`

**Interfaces:**
- Produces: `func AdvertisedOptions(options []acp.SessionConfigOption) []acpprofile.AdvertisedOption` in `acplaunch`. The body moves unchanged: single-value selectors only, grouped values labeled `group / name`, and a non-nil empty slice when none. `acpclient` gains no `acpprofile` import.

- [ ] **Step 1: Move the tests** to `acplaunch/advertised_test.go`: `TestAdvertisedOptionsKeepsSingleValueSelectors` (the body of `TestFromSessionConfigOptions`, calling `AdvertisedOptions`) and `TestAdvertisedOptionsOfNoneIsEmptyNotNil` (`AdvertisedOptions(nil)` is non-nil with length 0).
- [ ] **Step 2: Run** `go test -count=1 ./internal/acplaunch/ -run TestAdvertisedOptions`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement.** Move the function, delete it from `acpprofile`, and update the three callers.
- [ ] **Step 4: Run** `go build ./...`, `go test -count=1 ./internal/acplaunch/ ./internal/acpprofile/`, `go list -deps ./internal/acpclient/ | grep internal/acpprofile` (expected: no output), `go test -count=1 ./cmd/evener-hub/ -run 'HarnessProbe|HarnessOptions|HarnessDescriptors'` and `go test -count=1 ./cmd/evener/ -run TestServeACPForwardsInitialConfigOptions`. Expected: PASS.
- [ ] **Step 5: Verify** `go list -test -deps ./internal/acpprofile/ | grep acp-go-sdk`. Expected: no output.
- [ ] **Step 6: Commit**
  ```bash
  git add internal/acplaunch/advertised.go internal/acplaunch/advertised_test.go internal/acpprofile/advertised.go internal/acpprofile/advertised_test.go cmd/evener/serve_acp.go cmd/evener-hub/app_harness_probe.go cmd/evener-hub/app_harness_options.go
  git commit -m "refactor(acp): project advertised options in acplaunch so acpprofile needs no SDK"
  ```

### Task 6: `acpdiag` owns its record types, diagnosis moves to `acplaunch`, and `agent` drops the SDK

**Files:**
- Create: `internal/acplaunch/diagnose.go` (`Input`, `Diagnose`), `internal/acplaunch/classify.go`, `internal/acplaunch/diagnose_test.go`, `internal/acplaunch/classify_test.go`
- Modify `internal/acpdiag`:
  - `diagnostic.go`: add `Exit` and `PeerError`; retype `Diagnostic.Exit` and `.Peer`; delete `Input`, `Build` and the `lookupEnv` wrapper; drop the `acpclient` import.
  - `classify.go`: keep `Class` and its constants; `classify` moves out.
  - `render.go`: an unexported `stepSpawn = "spawn"` replaces `acpclient.StepSpawn` at :93; `nextStep` becomes `NextStep`.
  - `record.go:95`: call `NextStep`.
  - `diagnostic_test.go`, `classify_test.go`, `render_test.go`, `record_test.go`: switch to the `acpdiag` types, and move the `Build` and `classify` tests to `acplaunch`.
- Modify: `internal/acpclient/launch_error.go:36-57` (drop the JSON tags on `Exit` and `PeerError`)
- Modify callers: `cmd/evener/harness_check.go:113`, `cmd/evener-hub/app_harness_probe.go:71`, `cmd/evener/serve_acp.go:645-700` (`acpLaunchProgress.reportOutcome`, `recordLaunchDiagnostic`), `cmd/evener/serve_acp_delegates.go:479,497,969`
- Modify agent tests: `agent/doctor/harnesses_test.go:185`, `agent/session_tools_doctor_test.go:831` (`acpdiag.PeerError`; drop the `acpclient` imports)
- Modify: `agent/go.mod:34` (SDK require), `agent/go.mod:51-52` (removal comment and `replace`), and the three `acp-go-sdk` lines in `agent/go.sum`
- Modify docs: design doc ("Capture" opening at :103-105; the CLI-check sentence at :160)

**Interfaces:**
- `acpdiag` produces:
  ```go
  type Exit struct {
  	Code      int    `json:"code"`
  	Signal    string `json:"signal"`
  	ByEvener  bool   `json:"by_evener"`
  	Confirmed bool   `json:"confirmed"`
  }
  type PeerError struct {
  	Code    int             `json:"code"`
  	Message string          `json:"message"`
  	Data    json.RawMessage `json:"data,omitempty"`
  }
  func NextStep(d Diagnostic) string
  ```
  `Diagnostic.Exit Exit`, `Diagnostic.Peer *PeerError`. The doc comments carry over from `acpclient` (Code and Signal valid only when Confirmed; Data omitted above 4 KiB).
- `acplaunch` produces `type Input` with `acpdiag.Input`'s fields moved unchanged (`Root, ID`, `Profile acpprofile.Profile`, `Resolved`, `Env`, `Launcher acpdiag.Launcher`, `WorkingDir`, `Err`, `Now`, `KeepCancelled`), and `func Diagnose(ctx context.Context, in Input) (acpdiag.Diagnostic, bool)` with `Build`'s body. Launch facts convert as `acpdiag.Exit(le.Exit)` and `(*acpdiag.PeerError)(le.Peer)`; `LookupEnv` comes from `acpdiag`; `ScrubIdentity` from `acpclient`. `classify` moves unchanged.

- [ ] **Step 1: Pin the record format on the current code.** Add `TestRecordJSONIsStable` to `record_test.go`. A golden JSON literal with every `Diagnostic` field set unmarshals into `Diagnostic` and re-marshals to identical bytes. The literal must include all four `exit` keys, `peer` with `data`, and `resolution` with `missing` and `shadowed`. Produce the literal once from the current code's `json.Marshal` of a fully populated fixture (for example, a first draft of the test that fails and prints the bytes), then commit a test that round-trips the literal only. It names no `acpclient` type, so the move leaves it unchanged.
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpdiag/ -run TestRecordJSONIsStable`. Expected: PASS on the current code.
- [ ] **Step 3: Move the tests to `acplaunch`.**
  - `TestBuild*` in `diagnostic_test.go` becomes `TestDiagnose*` in `diagnose_test.go`, with `registerMissingAgentPi`.
  - `TestClassifyFirstMatchWins` moves unchanged.
  - `TestDiagnoseCopiesLaunchFacts` compares by value: `d.Exit == acpdiag.Exit{Code: 3, Confirmed: true}` and `reflect.DeepEqual(d.Peer, &acpdiag.PeerError{Code: -32000, Message: "peer text"})`.
  - Add `TestDiagnoseSpawnFailureRendersNoExit`. Diagnose `&acpclient.LaunchError{Step: acpclient.StepSpawn, Exit: acpclient.Exit{Confirmed: true}}` under `Input{Root: t.TempDir(), ID: "x"}`. `acpdiag.Render(d)` must equal `Render` of `d` with `Exit` zeroed. As a control, the same with `acpclient.StepInitialize` must differ. This pins `acpdiag`'s `stepSpawn` to `acpclient.StepSpawn`.

  In `acpdiag`'s remaining tests, `acpclient.Exit` and `acpclient.PeerError` become the `acpdiag` types, and `render_test.go` uses `stepSpawn` and `"initialize"`.
- [ ] **Step 4: Run** `go test -count=1 ./internal/acplaunch/`. Expected: FAIL (package missing).
- [ ] **Step 5: Implement** the `acpdiag` and `acplaunch` changes, the `acpclient` tag removal, and the caller updates. `recordLaunchFailure` and `recordLaunchDiagnostic` take `acplaunch.Input`. Then edit the agent tests, `agent/go.mod` and `agent/go.sum`.
- [ ] **Step 6: Verify the dependency graph.**
  - `go build ./... && go vet ./internal/acpdiag/ ./internal/acplaunch/ ./internal/acpclient/ ./internal/acpprofile/` → OK
  - `go list -deps ./internal/acpdiag/ | grep -E 'acp-go-sdk|internal/acpclient'` → no output
  - `cd agent && go list -deps ./... | grep -E 'acp-go-sdk|internal/acpclient'` → no output
  - `scripts/gate/go-module-consumer-check.sh` → exit 0
  - `git status --short go.sum go.work.sum` → no output. The root `go.mod` keeps its SDK require and `replace`, and its removal comment (`go.mod:96`) never mentioned `agent`.
  - `.gitleaks.toml` needs no change: its one ACP path, `internal/acpclient/scrub_test.go`, does not move, and the fuzz manifest row changed in Task 4.
- [ ] **Step 7: Run the tests.**
  - `go test -count=1 ./internal/acpdiag/ ./internal/acplaunch/ ./internal/acpclient/ ./internal/acpprofile/`
  - `go test -count=1 ./agent/doctor/ -run 'Harness'`
  - `go test -count=1 ./agent/ -run TestDoctorEvenerHarnessesReturnsSummaryOnly`
  - `go test -count=1 ./cmd/evener-doctor/ -run Harnesses`
  - `go test -count=1 ./cmd/evener/ -run 'HarnessCheck|ACPStart|ACPResume|ACPWorkerStderr|DelegateChild'`
  - `go test -count=1 ./cmd/evener-hub/ -run 'HarnessCheck|HarnessProbe|SpawnACP|HubLogLine'`

  Expected: PASS. These are the existing behavior tests for every `Diagnose` caller:
  - Worker: `TestACPStart*`, `TestACPResumeFailureRecordsHistoryNotLaunchFile`, `TestACPWorkerStderrNeverReachesDiagnosticOutput`.
  - Delegate: `TestDelegateChildFailureRecordsHistory`, `TestDelegateChildSuccessClearsHistory`.
  - CLI check: `TestHarnessCheck*` in `cmd/evener`.
  - Hub check: `TestHarnessCheckFailureRecordsHistory`, `TestHarnessCheckSuccessClearsHistory`, `TestHarnessCheckLookupFailureRecordsNothing`.
- [ ] **Step 8: Edit the design doc.**
  - "Capture" opening: `internal/acpdiag` owns the diagnostic's types, tiers, rendering and record files, and imports neither `internal/acpclient` nor the ACP SDK, so read-only consumers such as `agent/doctor` build without the SDK. `internal/acplaunch` builds the diagnostic from a launch error and the inventory facts. Replace the stale line citations at :105 with the function names (`serve_acp.go`'s `open`, the delegate driver's spawn).
  - :160: the CLI check composes `acpprofile.Lookup`, `acpclient.Open` and `acplaunch.Diagnose`, as the worker, the delegate driver and the hub's Check do. A shared launch entry point would add more lines than it removes: the worker starts its MCP service between resolution and open, the hub's Check resolves before admission and records nothing when resolution fails, and the delegate driver keeps a failed open's handle for its stop (`AGENTS.md`).
- [ ] **Step 9: Run** `make lint` once for the branch. Expected: PASS.
- [ ] **Step 10: Commit**
  ```bash
  git add internal/acplaunch internal/acpdiag internal/acpclient/launch_error.go cmd/evener/harness_check.go cmd/evener-hub/app_harness_probe.go cmd/evener/serve_acp.go cmd/evener/serve_acp_delegates.go agent/doctor/harnesses_test.go agent/session_tools_doctor_test.go agent/go.mod agent/go.sum docs/superpowers/specs/2026-12-17-acp-harness-diagnostics-design.md
  git commit -m "refactor(acp): own diagnostic record types in acpdiag and drop the SDK from the agent module"
  ```

## After the tasks

The PR description says that #9044's compatibility note is retired: `agent/go.mod` no longer requires the SDK or carries its `replace`, and this PR adds no compatibility code. Run `par` and `/simplify-code` before opening the PR, per `docs/developing-evener/pr-shepherding.md`.

