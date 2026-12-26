# ACP Harness Launch Diagnostics (Phase 1) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every failed ACP harness launch (session start, resume, delegated child, Settings check) produces a scrubbed, structured diagnostic that lands in a per-profile host record, and `evener doctor harnesses`, the `doctor_evener` tool, and `evener harness check` can show it.

**Architecture:** `internal/acpprofile`'s inventory (from #9037) gains the resolved Node path and the shadowed copies of the agent and Node. `internal/acpclient` captures stderr, exit attribution, the peer error and the `session/new` state on a scrubbed `*LaunchError`. A new `internal/acpdiag` package turns a launch error plus the profile's inventory facts into a tiered `Diagnostic`, classifies and renders it, and owns the record files. The worker and hub forward these unchanged. The hub collects a fresh start's diagnostic through a per-launch file named on the worker's command line.

**Tech Stack:** Go 1.27 (go.work workspace), `github.com/coder/acp-go-sdk` (prime-radiant fork), `execsupport` module (stdlib only).

**Spec:** `docs/superpowers/specs/2026-12-17-acp-harness-diagnostics-design.md` (Phasing item 1). Read it first, then `docs/superpowers/specs/2026-12-18-acp-operator-owned-harnesses-design.md` for the resolution this builds on. The plan argues from the spec.

## Global Constraints

- #9037 (operator-owned agents, Evener-managed connectors) is on `origin/main`; branch from `origin/main`. Do not change what resolution chooses, `Lookup`'s errors (`*MissingError`, the registry error, `os.ErrNotExist`), `HarnessMissingErrorData`, or the Settings action set.
- Stderr tail: 16 KiB, byte-bounded. Peer error `data`: capped at 4 KiB. Stderr finalize grace: 500 ms. Secret floor: values shorter than 8 bytes are never replaced.
- Record file: `harness-diagnostics/<id>.json` under `userdirs.DefaultStateRoot()`, mode 0600, written whole with `execsupport/fsatomic`, no read-modify-write, no lock. Per-launch file: `<daemon log path>.diagnostic.json`, mode 0600.
- Exit codes: 80 stays the refused auth requirement; 81 becomes `cmdutil.ExitACPStartRefused` ("provably created no session").
- No error string (`err.Error()`), wire message, hub log line, or delegate refusal may contain harness stderr or peer message/data.
- A recorded failure never gates a launch. Hub-side resolution and admission refusals write no record.
- Shared abstractions follow `AGENTS.md`: extract only when it deletes more production lines than it adds across at least three callers with the same lifecycle.
- Tests: no assertion on copy (`AGENTS.md`, `docs/developing-evener/testing.md#copy-is-not-a-test-oracle`); markers in test data are data, not copy. Default tests are deterministic and offline. Run targeted tests locally; CI runs the full suite. Pipe test output only with `set -o pipefail`.
- Comments state invariants; history and review notes go in commit messages. Linux and Darwin only.
- Before editing tool definitions or the bundled doctoring-evener skill, read `docs/developing-evener/system-prompting.md`.

## Review Focus

1. A harness that writes megabytes of stderr before answering `initialize` must still open normally (Task 2: `TestChattyStderrDoesNotBlockOpen`).
2. Stderr with ANSI color codes and invalid UTF-8 must come out as plain, valid UTF-8 (Task 3: `TestScrubStripsEscapesAndForcesUTF8`).
3. A secret cut in half by the 16 KiB tail boundary must not survive as a fragment (Task 3: `TestWrappedTailStartsAfterFirstNewline`).
4. A hand-edited or truncated record file must not crash doctor or affect a launch; doctor reports it unreadable (Task 5: `TestLoadReportsUnreadableRecord`; Task 8: `TestRun_HarnessesUnreadableRecord`).
5. A malformed `acp-harnesses.toml` or `acp-harnesses-managed.toml` must name the file and the parser's position instead of "not available" (Task 4: `TestRegistryErrorNamesFile`; Task 5: `registry_unreadable` row).

---

### Task 1: Shared tail buffer in `execsupport`

**Files:**
- Create: `execsupport/tailbuf/tailbuf.go`, `execsupport/tailbuf/tailbuf_test.go`
- Modify: `execsupport/README.md` (module list), `cmd/evener-hub/spawn.go:1055-1079` (delete `tailBuffer`), `cmd/evener-hub/spawn_daemonlog.go:294-309` (`tail` uses `tailbuf`), `agent/internal/codemode/pool.go:1195-1232` (delete `boundedTailBuffer`; its constructor call uses `tailbuf.New`)

**Interfaces:**
- Produces: `tailbuf.New(limit int) *tailbuf.Buffer`; `(*Buffer).Write([]byte) (int, error)`; `(*Buffer).String() string`; `(*Buffer).Wrapped() bool` (true once any byte was dropped). Mutex-guarded; `limit <= 0` discards everything.
- Third caller: Task 2's stderr drain. The task must delete more production lines than it adds once Task 2 lands.

- [ ] **Step 1: Write the failing tests** in `execsupport/tailbuf/tailbuf_test.go`:
  - `TestBufferKeepsLastBytes`: `New(4)`, write `"abc"`, `"defg"` → `String() == "defg"`, `Wrapped() == true`.
  - `TestBufferUnderLimitIsNotWrapped`: `New(8)`, write `"abc"` → `"abc"`, `Wrapped() == false`.
  - `TestBufferZeroLimitDiscards`: `New(0)`, write `"abc"` → `String() == ""`, `Write` returns `3, nil`.
  - `TestBufferConcurrentWrites`: 16 goroutines × 100 writes of 7 bytes into `New(64)`; afterwards `len(String()) == 64`.
- [ ] **Step 2: Run** `cd execsupport && GOWORK=off go test -race -count=1 ./tailbuf/` → FAIL (package missing).
- [ ] **Step 3: Implement `tailbuf.Buffer`** with the trimming write loop the two existing copies share, under a mutex, plus the `wrapped` flag. Add a `tailbuf` line to `execsupport/README.md`.
- [ ] **Step 4: Run** the Step 2 command → PASS.
- [ ] **Step 5: Replace both copies.** `daemonLog.tail` builds `tailbuf.New(limit)`; codemode's `stderrTail` field becomes `*tailbuf.Buffer`. Delete `tailBuffer` and `boundedTailBuffer`.
- [ ] **Step 6: Run** `go build ./... && go vet ./cmd/evener-hub/ ./agent/internal/codemode/` and `go test -count=1 ./cmd/evener-hub/ -run 'DaemonLog|LaunchFailure'` and `go test -count=1 ./agent/internal/codemode/ -run 'Stderr|Tail'` → PASS.
- [ ] **Step 7: Commit** `refactor(execsupport): share one bounded tail buffer`.

### Task 2: `*LaunchError` in `internal/acpclient`

**Files:**
- Create: `internal/acpclient/launch_error.go`, `internal/acpclient/launch_error_test.go`
- Modify: `internal/acpclient/session.go` (`Session`, `Open`, `startHarness`, `connectHarness`, `initialize`, `bind`, `supervise`, `Close`), `internal/acpclient/options.go` (shares stderr capture, builds no `LaunchError`), `internal/acpclient/session_test.go` (new peer modes in `peer()`)

**Interfaces:**
- Consumes: `tailbuf.New` (Task 1).
- Produces (all in `acpclient`):
  - `type Step string` with `StepSpawn = "spawn"`, `StepInitialize = "initialize"`, `StepSessionNew = "session_new"`, `StepSessionResume = "session_resume"`, `StepRunning = "running"`.
  - `type SessionNewState int` with `SessionNewNotSent`, `SessionNewPending`, `SessionNewAnswered`.
  - `type Exit struct { Code int; Signal string; ByEvener, Confirmed bool }`.
  - `type PeerError struct { Code int; Message string; Data json.RawMessage }` (Data ≤ 4 KiB).
  - `type LaunchError struct { Step Step; Fresh bool; SessionNew SessionNewState; Elapsed time.Duration; Exit Exit; DeadlineExceeded, ProtocolMismatch bool; Peer *PeerError; Stderr string; InitializeName, InitializeVersion string }` with `Error() string`, `Unwrap() error`, `Refused() bool`. `InitializeName`/`InitializeVersion` are `initialize`'s `agentInfo`: whatever speaks ACP (a connector or a native harness).
  - `(*Session).AgentInfo() (name, version string)`.
- `Refused()` is `Fresh && Exit.Confirmed && SessionNew != SessionNewPending` (spec, "Refused versus uncertain").
- `Error()` is `"ACP harness failed at <step>"` plus, when present, `": "` and the wrapped Evener-side error (a sentinel or the exec error). It never includes `Peer` or `Stderr`.
- `Unwrap()` keeps today's `errors.Is` results: `ErrAuthenticationRequired` on an auth reply; `ErrStartAuthRequired` when additionally `Fresh`, `Exit.Confirmed` and not `DeadlineExceeded` (today's condition, `session.go:110-113`); `ErrStartFailed` plus the exec error when `cmd.Start` failed.

- [ ] **Step 1: Add peer modes** to `peer()` in `session_test.go`: `stderr-then-exit` (write `"stderr-canary\n"` to stderr, exit 7 without reading), `stall-new` (answer `initialize`, never answer `session/new`), `no-session-id` (answer `session/new` with `{}`), `chatty-stderr` (write 1 MiB to stderr, then behave normally), `grandchild-stderr` (start the `descendant` mode with inherited stderr, then exit 1), `last-line` (answer `initialize`, write `"final-canary\n"` to stderr, exit 3).
- [ ] **Step 2: Write the failing tests** in `launch_error_test.go`, each asserting `var le *LaunchError; errors.As(err, &le)` first:
  - `TestExitBeforeInitializeIsRefused` (`stderr-then-exit`): `le.Step == StepInitialize`, `le.SessionNew == SessionNewNotSent`, `le.Exit.Code == 7`, `!le.Exit.ByEvener`, `strings.Contains(le.Stderr, "stderr-canary")`, `le.Refused()`, `!strings.Contains(err.Error(), "stderr-canary")`.
  - `TestSessionNewErrorIsRefusedAndPrivate` (`reject:session/new`, code `-32603`): `le.SessionNew == SessionNewAnswered`, `le.Peer.Message == "peer-message-canary"`, `le.Exit.ByEvener`, `le.Refused()`, error text contains neither canary.
  - `TestSessionNewHangIsUncertain` (`stall-new`, 1 s context): `le.SessionNew == SessionNewPending`, `le.DeadlineExceeded`, `!le.Refused()`.
  - `TestInitializeHangIsRefused` (`stall`, 1 s context): `le.Step == StepInitialize`, `le.DeadlineExceeded`, `le.Refused()`.
  - `TestAnswerWithoutSessionIDIsRefused` (`no-session-id`): `le.SessionNew == SessionNewAnswered`, `le.Refused()`.
  - `TestResumeFailureIsNeverRefused` (`reject:session/resume`, resume id set): `!le.Fresh`, `!le.Refused()`.
  - `TestContextCancelIsAttributedToEvener`: a `stall` command built with `exec.CommandContext`; cancel its context after start → `le.Exit.ByEvener`.
  - `TestLastStderrLineIsCaptured` (`last-line`): `strings.Contains(le.Stderr, "final-canary")`.
  - `TestChattyStderrDoesNotBlockOpen` (`chatty-stderr`): `Open` succeeds within the 5 s test deadline.
  - `TestGrandchildHoldingStderrDoesNotDelayTeardown` (`grandchild-stderr`): `Open` returns within `closeLimit + 500ms` of the start.
  - `TestCleanCloseDoesNotWaitForStderr`: open a normal peer, `Close()` returns in under 500 ms.
  - `TestProtocolMismatchIsRefused` (existing `bad-version` mode): `le.ProtocolMismatch`, `le.Step == StepInitialize`, `le.Refused()`.
  - Existing `TestBindReportsAuthenticationWithoutVendorDiagnostics` and `TestOpenClassifiesAHarnessThatNeverStarted` keep passing unchanged.
- [ ] **Step 3: Run** `go test -count=1 ./internal/acpclient/ -run 'Refused|Uncertain|Private|Attributed|Captured|Chatty|Grandchild|CleanClose|Mismatch'` → FAIL.
- [ ] **Step 4: Implement.**
  - `connectHarness` creates a stderr `os.Pipe`; the session owns a drain goroutine copying into `tailbuf.New(16 << 10)`.
  - `startHarness` wraps a non-nil `cmd.Cancel` so the context-driven kill sets an Evener-kill flag before calling the original.
  - `supervise` records the exit: `ByEvener` when `life.Done()` fired before `conn.Done()`, or the Cancel wrapper ran; `Code` and `Signal` come from `cmd.ProcessState`.
  - `initialize` and `bind` return their raw `*acp.RequestError` and the step to `Open` (`rpcError` stays the sentinel mapping); `initialize`'s version check sets `ProtocolMismatch`. `bind` marks `session/new` pending before sending and answered on any reply, including one without a session id.
  - `Open` builds the `*LaunchError` once. `Exit.Confirmed` is `closeErr == nil`. Before snapshotting `Stderr`, it waits for stderr EOF or 500 ms after the reap. `InitializeName`/`InitializeVersion` come from a successful `initialize`.
  - `Close` on a healthy session closes the stderr read end without waiting.
- [ ] **Step 5: Run** `go test -count=1 ./internal/acpclient/` → PASS (all existing tests too).
- [ ] **Step 6: Commit** `feat(acp): capture stderr, exit attribution and session/new state on LaunchError`.

### Task 3: Scrubbing in `internal/acpclient`

**Files:**
- Create: `internal/acpclient/scrub.go`, `internal/acpclient/scrub_test.go`
- Modify: `internal/acpclient/session.go` (`Open` signature), every `acpclient.Open` caller (`cmd/evener/serve_acp.go:222`, `cmd/evener/serve_acp_delegates.go:479`, `cmd/evener-hub/app_harness_probe.go:41`, tests)

**Interfaces:**
- Consumes: `LaunchError` (Task 2).
- Produces: `func Open(ctx context.Context, cmd *exec.Cmd, cwd, resumeID string, mcpServers []acp.McpServer, observer Observer, secrets map[string]string, initialConfig ...acp.InitialSessionConfigOption) (*Session, error)`. `secrets` maps a secret value to its placeholder. `Open` adds `value → "$" + name` for each `mcpServers` stdio env entry. `LaunchError.Stderr`, `Peer.Message` and `Peer.Data` are scrubbed before `Open` returns. A plain map keeps `acpclient` free of an `acpprofile` import.

- [ ] **Step 1: Write the failing tests:**
  - `TestScrubReplacesHandedSecrets`: peer mode `echo-secrets` prints `$EVENER_TEST_SECRET`, its argv, and the MCP env value it received in `session/new` to stderr, then exits 1. Pass `secrets` entries for the env value (`"$EVENER_TEST_SECRET"`) and an arg (`"<arg 1>"`), plus an `mcpServers` entry whose env carries `"grant-canary-0123"`. `le.Stderr` contains none of the three raw values and contains `"$EVENER_TEST_SECRET"`.
  - `TestScrubLeavesShortValues`: a 5-byte secret stays in `le.Stderr`.
  - `TestScrubLongestValueFirst`: secrets `"abcdefgh"→"$A"` and `"abcdefghij"→"$B"`, stderr `"abcdefghij"` → `le.Stderr` contains `"$B"` and not `"$A"`.
  - `TestScrubStripsEscapesAndForcesUTF8`: peer writes `"\x1b[31mred\x1b[0m\xff\n"`; `le.Stderr` has no `0x1b` byte, `utf8.ValidString(le.Stderr)`, and contains `"red"`.
  - `TestWrappedTailStartsAfterFirstNewline`: peer writes 20 KiB of lines placed so the 16 KiB cut lands inside a line holding a secret; `le.Stderr` contains no suffix of the secret 4 bytes or longer, and its first byte follows a newline in the original stream.
  - `TestPeerErrorIsScrubbed`: `reject:session/new` with the peer echoing a secret in `message`; `le.Peer.Message` holds the placeholder.
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpclient/ -run Scrub` → FAIL.
- [ ] **Step 3: Implement `scrub(text string, secrets map[string]string, wrapped bool) string`** in `scrub.go`. If `wrapped`, drop through the first `\n`. Strip ANSI CSI/OSC sequences and C0 controls except `\n` and `\t`. Use `strings.ToValidUTF8`. Then replace each secret of at least `minSecretLen = 8` bytes, longest first. Change the `Open` signature and every caller; callers pass `nil` until Task 4 provides `Profile.Secrets`.
- [ ] **Step 4: Run** `go test -count=1 ./internal/acpclient/` → PASS; `go build ./...` → OK.
- [ ] **Step 5: Commit** `feat(acp): scrub harness output before it leaves acpclient`.

### Task 4: Inventory facts and secrets in `internal/acpprofile`

**Files:**
- Create: `internal/acpprofile/candidates.go`, `internal/acpprofile/candidates_test.go`, `internal/acpprofile/secrets.go`, `internal/acpprofile/secrets_test.go`
- Modify: `internal/acpprofile/managed.go` (`resolveCommand` takes its choice from the candidate walk; `registry()` records shadowed copies; `InventoryEntry` and `inventoryEntry`; `managedIDs` error), `internal/acpprofile/profile.go:73-78` (`manualProfiles` error), `Open` callers from Task 3 (pass `profile.Secrets(cmd)`)

**Interfaces:**
- Produces:
  - `type CandidateState string` (`CandidateShadowed = "shadowed"`, `CandidateNotExecutable = "not_executable"`).
  - `type Candidate struct { Program, Path string; State CandidateState }`.
  - `InventoryEntry` gains `Node string` (the resolved Node path, for node-based connector rows) and `Shadowed []Candidate` (other existing copies of the agent and, for node-based connectors, Node; nil for manual rows).
  - `func (p Profile) Secrets(cmd *exec.Cmd) map[string]string`: the values in `cmd.Env` for the profile's declared `env` names (placeholder `"$NAME"`), and each `cmd.Args[1:]` entry (placeholder `"<arg N>"`).
  - `func (p Profile) DeclaredEnv() []string`.
  - A registry read error names its file: `"<path>: <parser error>"`, still not `os.ErrNotExist`.
- One walk over absolute `PATH` entries serves both: an entry where `os.Lstat` finds the name and `exec.LookPath` accepts it is executable, the first executable one is chosen (what `resolveCommand` returns today), later executable ones are `shadowed`, and present-but-rejected ones (including a dangling symlink) are `not_executable`. Which copy wins does not change. `Lookup` and `lookupACPProfile` are not modified.

- [ ] **Step 1: Write the failing tests** (temp root, temp `PATH` dirs with `t.Setenv("PATH", ...)`, connectors staged with `installAdapter` and `enableManaged`, read with `inventoryByID`):
  - `TestInventoryListsShadowedAgent`: pi connector staged, two executable `pi` in two `PATH` dirs, a `node` stub → `AgentPath` is the first `pi`, `Shadowed` holds the second with `CandidateShadowed`.
  - `TestInventoryMarksNonExecutableAgentCopy`: a non-executable `pi` earlier on `PATH` and an executable one later → the later is `AgentPath`, the earlier is `CandidateNotExecutable`.
  - `TestInventoryDanglingSymlinkIsNotExecutable`: a dangling `pi` symlink and no other copy → `Missing.Program == "pi"` and `Shadowed` lists the link as `CandidateNotExecutable`.
  - `TestInventoryReportsNodePath`: a `node` stub on `PATH` → the pi row's `Node` is its path; the claude row's `Node` is empty.
  - `TestInventoryManualRowHasNoShadowed`: a manual entry with an explicit command → `Shadowed == nil`.
  - `TestRegistryErrorNamesFile`: malformed `acp-harnesses.toml` → `Inventory` error contains that file's path; `errors.Is(err, os.ErrNotExist) == false`. Same for `acp-harnesses-managed.toml`.
  - `TestSecretsCoverDeclaredEnvAndArgs`: a manual profile with `env = ["OFFICE_TOKEN"]`, `args = ["--key", "longsecretvalue"]` → `Secrets(cmd)` maps the env value to `"$OFFICE_TOKEN"` and `"longsecretvalue"` to `"<arg 2>"`.
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpprofile/ -run 'Shadowed|NonExecutable|Dangling|NodePath|RegistryErrorNamesFile|Secrets'` → FAIL.
- [ ] **Step 3: Implement** the walk in `candidates.go` and route `resolveCommand` through it. `registry()` keeps the agent's and Node's non-chosen candidates on the row; `inventoryEntry` copies `Node` and `Shadowed`. Wrap the two `toml.DecodeFile` errors with their paths. Add `Secrets` and `DeclaredEnv`. Callers of `acpclient.Open` pass `profile.Secrets(cmd)`.
- [ ] **Step 4: Run** `go test -count=1 ./internal/acpprofile/` and `go test -count=1 ./cmd/evener-hub/ -run 'ACP|Harness'` → PASS (all #9037 tests too).
- [ ] **Step 5: Commit** `feat(acp): report shadowed agent and Node copies in harness inventory`.

### Task 5: `internal/acpdiag`: diagnostic, classes, tiers, records

**Files:**
- Create: `internal/acpdiag/diagnostic.go`, `internal/acpdiag/classify.go`, `internal/acpdiag/record.go`, `internal/acpdiag/render.go`, and a `_test.go` beside each

**Interfaces:**
- Consumes: `acpclient.LaunchError`, `acpclient.Exit`, `acpclient.PeerError` (Task 2); `acpprofile.Inspect`, `InventoryEntry`, `MissingFact`, `Candidate`, `Profile.DeclaredEnv` (Task 4), `Profile.Version` (#9037).
- Produces:
  - `type Tier int` (`TierSummary`, `TierDetail`).
  - `type Launcher string` (`LauncherCheck = "check"`, `LauncherSession = "session"`, `LauncherResume = "resume"`, `LauncherDelegate = "delegate"`).
  - `type Class string` with the spec's classes except `sandbox_refused` (phase 3): `registry_unreadable`, `not_enabled`, `program_missing`, `connector_unavailable`, `spawn_failed`, `login_required`, `protocol_mismatch`, `harness_error`, `timed_out`, `exited`, `unknown`.
  - `type Resolution struct { Source, RegistryPath, Connector, ConnectorVersion, Agent, AgentPath, AgentRealPath, Node string; Missing *acpprofile.MissingFact; LaunchBlocked bool; Shadowed []acpprofile.Candidate; RegistryError string }`, JSON-tagged.
  - `func ResolutionFrom(root string, e acpprofile.InventoryEntry) Resolution` (registry path for manual rows; `AgentRealPath` via `filepath.EvalSymlinks`).
  - `type EnvName struct { Name string; Set bool }`.
  - `type Diagnostic struct { ID string; Time time.Time; Launcher Launcher; WorkingDir string; Class Class; Step string; Elapsed time.Duration; Exit acpclient.Exit; Resolution Resolution; InitializeName, InitializeVersion, AgentVersion string; PATH, Account string; DeclaredEnv []EnvName; Peer *acpclient.PeerError; Stderr string }`, JSON-tagged. `PATH`, `Account`, `DeclaredEnv`, `Peer` and `Stderr` are the Detail tier.
  - `type Input struct { Root, ID string; Profile acpprofile.Profile; Resolved bool; Env []string; Launcher Launcher; WorkingDir string; Err error; Now time.Time }`. `Resolved` is true when `Lookup` succeeded and `Profile` is the launched profile.
  - `func Build(ctx context.Context, in Input) (Diagnostic, bool)` returns false when `in.Err` is nil or `errors.Is(in.Err, context.Canceled)`; a caller that stopped the launch itself (the delegate driver's `errSpawnCancelled`) does not call `Build`.
  - `func (d Diagnostic) Summary() Diagnostic` zeroes the Detail fields.
  - `func Path(root, id string) string`.
  - `func Record(root string, d Diagnostic) error`.
  - `func Load(root, id string) (d Diagnostic, found bool, err error)`.
  - `func Clear(root, id string) error`.
  - `func WriteLaunchFile(path string, d Diagnostic) error`.
  - `func ConsumeLaunchFile(root, path string) (Diagnostic, bool)` records the file into history and removes it.
  - `func Render(d Diagnostic, tier Tier) string`.
- `Build` always reads `acpprofile.Inspect(in.Root, in.ID)` for the resolution facts. When `Resolved`, it also runs `in.Profile.Version(ctx)` for `AgentVersion` (bounded by #9037). It reads `PATH` from `in.Env`, marks each `Profile.DeclaredEnv()` name set or unset in `in.Env`, and takes `Account` from `os/user`.
- Classification is the spec's first-match table in an unexported `classify(r Resolution, found, resolved bool, inspectErr, err error) Class`. When not `resolved`: an `inspectErr` → `registry_unreadable`; not found or not registered → `not_enabled`; `Missing != nil` → `program_missing`; a connector recipe (`ConnectorVersion != ""`) with no `Connector` or `LaunchBlocked` → `connector_unavailable`; else `unknown`. When `resolved`, `errors.As` on `*acpclient.LaunchError` drives the rest; `exited` requires `!Exit.ByEvener`, and `Step` tells before from after bind.

- [ ] **Step 1: Write the failing tests:**
  - `TestClassifyFirstMatchWins` (table over `classify`): inspect error → `registry_unreadable`; unregistered → `not_enabled`; `Missing{Program: "pi"}` → `program_missing`; `Missing` and an absent connector together → `program_missing`; connector recipe with no connector → `connector_unavailable`; `LaunchBlocked` → `connector_unavailable`; `LaunchError` wrapping `ErrStartFailed` → `spawn_failed`; wrapping `ErrAuthenticationRequired` → `login_required`; `ProtocolMismatch` → `protocol_mismatch`; `Peer != nil` with `Exit.ByEvener == false` (the harness answered an error, then exited) → `harness_error`; `DeadlineExceeded` → `timed_out`; `!Exit.ByEvener` with no peer → `exited`; anything else → `unknown`.
  - `TestBuildMatchesSettingsFacts`: a temp root with a registered pi row whose agent is missing → `Build` gives `program_missing` and `Resolution.Missing` equals `inventoryEntry`'s `Missing` for the same root.
  - `TestBuildSkipsCancellation`: `Err: context.Canceled` → `ok == false`.
  - `TestSummaryHasNoDetail`: `Summary()` has empty `Stderr`, `PATH`, `Account`, nil `Peer`, nil `DeclaredEnv`.
  - `TestRenderSummaryOmitsHarnessOutput`: `Render(d, TierSummary)` does not contain `d.Stderr`'s marker or `d.Peer.Message`'s marker; `Render(d, TierDetail)` contains both.
  - `TestRecordLoadClearRoundTrip`: `Record` then `Load` returns an equal diagnostic, found; file mode is `0600`; `Clear` then `Load` gives `found == false, err == nil`.
  - `TestLoadReportsUnreadableRecord`: a truncated file → `Load` returns a non-nil error and `found == false`.
  - `TestConcurrentRecordsNeverTear`: 8 goroutines `Record` different diagnostics for one id; `Load` afterwards parses without error.
  - `TestConsumeLaunchFileRecordsAndRemoves`: `WriteLaunchFile` then `ConsumeLaunchFile` → returns it, `Load` finds it, the launch file is gone; a missing launch file → `ok == false`, and history stays untouched.
- [ ] **Step 2: Run** `go test -count=1 ./internal/acpdiag/` → FAIL.
- [ ] **Step 3: Implement** the four files. `Render` writes a readable block: class headline and next step, then connector, agent (with shadowed copies), Node, versions, launcher and time, then Detail (`PATH`, account, env names, peer error, stderr) only at `TierDetail`. The `program_missing` next step names the program and its install pointer and says the hub resolves on its service's `PATH`; `connector_unavailable` points at the Settings connector action. Other wording is the implementer's.
- [ ] **Step 4: Run** Step 2 → PASS.
- [ ] **Step 5: Commit** `feat(acp): add acpdiag diagnostics, classes and host records`.

### Task 6: Worker wiring (`evener serve`, delegates, exit codes)

**Files:**
- Modify: `cmdutil/cmdutil.go:24-29` (rename `ExitACPStartFailed` → `ExitACPStartRefused`, new comment), `cmd/evener-hub/spawn.go:73-79` (comment: "provably created no session"), `cmd/evener/serve.go` (flag `--acp-diagnostic-file`), `cmd/evener/serve_acp.go:36-50` (allowlist the flag), `cmd/evener/serve_acp.go:153-258` (`open()` and the failure mapping), `cmd/evener/serve_acp_delegates.go:465-500` (record and clear), all references to the old constant (including `cmd/evener-hub/spawn_test.go:628`, `cmd/evener/serve_acp_integration_test.go:881`)
- Test: `cmd/evener/serve_acp_integration_test.go`, `cmd/evener/serve_acp_delegation_lifecycle_test.go`

**Interfaces:**
- Consumes: `acpdiag.Build/Record/Clear/WriteLaunchFile` (Task 5), `*acpclient.LaunchError.Refused` (Task 2).
- Produces: worker flag `--acp-diagnostic-file <path>`, used only by fresh starts. On a fresh-start failure the worker writes the diagnostic there when the flag is set, and otherwise `Record`s it. Exit code: 80 when `errors.Is(err, acpclient.ErrStartAuthRequired)`; 81 when `open()` failed before calling `acpclient.Open` (a `Lookup` error, or MCP service setup: no harness process ran) or the error is a `LaunchError` with `Refused()`; otherwise the plain error (uncertain). Resume failures always `Record`. A successful bind `Clear`s.

- [ ] **Step 1: Write the failing tests** (extend the existing scripted-harness integration tests; stage operator programs and connectors the way #9037's serve tests do):
  - `TestACPStartErrorReplyExitsRefused`: harness answers `session/new` with `-32603` → worker exits `cmdutil.ExitACPStartRefused`; with `--acp-diagnostic-file` set, the file parses via `acpdiag` with `Class == harness_error`; no history file exists.
  - `TestACPStartExitBeforeInitializeExitsRefused`: harness exits 7 at once → exit 81, `Class == exited`.
  - `TestACPStartHangAtSessionNewStaysUncertain`: exit is neither 80 nor 81.
  - `TestACPStartUnknownProfileExitsRefused`: unknown profile id → exit 81, `Class == not_enabled`.
  - `TestACPStartMissingAgentExitsRefused`: a registered connector row whose agent is not on `PATH` → exit 81, `Class == program_missing`.
  - `TestACPStartWithoutDiagnosticFileRecordsHistory`: same failure, no flag → `acpdiag.Load(root, id)` finds it.
  - `TestACPStartSuccessClearsHistory`: a pre-existing record is gone after a successful start.
  - `TestACPWorkerStderrNeverReachesDiagnosticOutput`: harness stderr and peer error carry a marker; the worker's diagnostic output does not contain it.
  - `TestDelegateChildFailureRecordsHistory`: a failing child writes the child profile's record, and the `delegate_start` refusal text does not contain the harness's stderr marker.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener/ -run 'ACPStart|ACPWorkerStderr|DelegateChildFailure'` → FAIL.
- [ ] **Step 3: Implement.**
  - `open()` reports whether it reached `acpclient.Open` and keeps `Lookup`'s and `Open`'s errors intact.
  - The fresh-start failure branch builds the diagnostic with `acpdiag.Build` (`Launcher: LauncherSession`, `Env: cmd.Env` when a command was built, else the profile's `Environment(os.Environ())`), delivers it per the rule above, and picks the exit code.
  - The resume branch records with `LauncherResume`.
  - The delegate driver records failures (not `errSpawnCancelled`) with `LauncherDelegate` and clears on success.
  - Rename the constant everywhere.
- [ ] **Step 4: Run** Step 2 plus `go test -count=1 ./cmd/evener-hub/ -run 'Refus|ExitCode'` → PASS.
- [ ] **Step 5: Commit** `feat(acp): refuse starts that created no session and record worker diagnostics`.

### Task 7: Hub wiring (per-launch file, Check, log line)

**Files:**
- Modify: `cmd/evener-hub/spawn.go:704-795` (`spawnDaemonWithProviderConfig`: open the daemon log before building the command; for ACP add `--acp-diagnostic-file <dlog path>.diagnostic.json`; consume it on every pre-rendezvous failure; remove it on success), `cmd/evener-hub/app_harness_probe.go:35` (`probeResolvedHarness` returns the diagnostic), `cmd/evener-hub/app_harness_admin.go:291-315` (the `check` case records or clears)
- Test: `cmd/evener-hub/spawn_test.go`, `cmd/evener-hub/app_harness_admin_test.go`

**Interfaces:**
- Consumes: `acpdiag.ConsumeLaunchFile/Record/Clear/Build` (Task 5), worker flag (Task 6).
- Produces: `func probeResolvedHarness(ctx context.Context, cfg hubcore.WebConfig, profile acpprofile.Profile) (outcome string, d acpdiag.Diagnostic, record bool)`. `outcome` keeps `"opened"`, `"loginRequired"` and `"failed"`. `record` is true for a harness failure (including a login requirement) and false for a sandbox refusal, which records nothing; `"opened"` clears the record. The `check` case keeps #9037's `Lookup` failure handling (no record) and its agent-version caching. One hub log line per recorded failure: profile id, class, step and exit, with no harness text.

- [ ] **Step 1: Write the failing tests:**
  - `TestSpawnACPFailureConsumesLaunchDiagnostic`: a stub worker that writes the file named by `--acp-diagnostic-file` and exits 81 → afterwards `acpdiag.Load` finds the record and the launch file is gone.
  - `TestSpawnACPSuccessLeavesNoLaunchFile`: a successful spawn leaves no `*.diagnostic.json` in the run dir's log directory.
  - `TestSpawnACPArgsCarryDiagnosticFile`: the built argv contains `--acp-diagnostic-file` for ACP fresh starts only, and not for native or resume.
  - `TestHarnessCheckFailureRecordsHistory` and `TestHarnessCheckSuccessClearsHistory` against a scripted harness.
  - `TestHarnessCheckLookupFailureRecordsNothing`: a registered row whose agent is missing → the operation fails as today and no record exists.
  - `TestHubLogLineCarriesNoHarnessOutput`: a stderr marker never appears in the hub log writer.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener-hub/ -run 'LaunchDiagnostic|LaunchFile|DiagnosticFile|HarnessCheck|HubLogLine'` → FAIL.
- [ ] **Step 3: Implement** as above. `ConsumeLaunchFile` runs before `dlog.removeIfPending()` on each failure branch.
- [ ] **Step 4: Run** Step 2 → PASS.
- [ ] **Step 5: Commit** `feat(acp): collect fresh-start and Check diagnostics in the hub`.

### Task 8: `evener doctor harnesses` and `doctor_evener`

**Files:**
- Create: `agent/doctor/harnesses.go`, `agent/doctor/harnesses_test.go`
- Modify: `cmd/evener-doctor/main.go` (usage comment, `case "harnesses"`, `cmdHarnesses`), `cmd/evener-doctor/main_test.go`, `agent/internal/tool/definitions.go:1086` (`DoctorEvenerCommands`, `harness` property, selector and `state_dir` descriptions), `agent/session_tools_doctor.go:51-57` (add to `doctorSelectorlessCommands` and `doctorNoStateRootCommands`, dispatch), `cmd/evener-doctor/README.md` (table row and example)

**Interfaces:**
- Consumes: `acpprofile.Inventory` (with Task 4's fields); `acpdiag.ResolutionFrom`, `Load`, `Render`, `Summary` (Task 5); `userdirs.DefaultStateRoot()`.
- Produces:
  - `type HarnessProfileReport struct { ID string; Registered, Launchable bool; Resolution acpdiag.Resolution; LastFailure *acpdiag.Diagnostic; RecordError string; ShellDiffers bool }`. `Launchable` is `Installed && !LaunchBlocked`.
  - `type HarnessReport struct { Root string; Profiles []HarnessProfileReport }`.
  - `func Harnesses(root, filter string) (HarnessReport, error)`.
  - `func RenderHarnesses(r HarnessReport, tier acpdiag.Tier) string`.
  - `func (r HarnessReport) Summary() HarnessReport`.
  - `ShellDiffers` is true when this process's `Connector`, `AgentPath` or `PATH` differs from the recorded failure's.
- CLI: `evener doctor harnesses [--harness <id>] [--json]`. It takes no selector and no `--state-dir`. It exits 1 when any registered profile is not launchable; failure history alone never changes the exit code. A registry read error is printed with its file and position and exits 1.
- Tool: `doctor_evener` command `harnesses` with an optional `harness` string. It rejects `selector` and `state_dir` and returns `HarnessReport.Summary()`.

- [ ] **Step 1: Write the failing tests:**
  - `TestHarnessesReportsRecordedFailure`: a temp root with a registered manual profile and a `Record`ed diagnostic → the report's profile carries it.
  - `TestHarnessesFilter`: `filter` restricts to one id.
  - `TestHarnessesShellDiffers`: a record with a different `PATH` → `ShellDiffers`.
  - `TestRun_HarnessesExitStatus`: a registered connector row whose agent is missing → exit 1; a launchable profile with a recorded failure → exit 0.
  - `TestRun_HarnessesPrintsRoot`: `--json` output's `Root` equals the temp `XDG_STATE_HOME/evener`.
  - `TestRun_CommandRejections` row `harnesses rejects state dir`: `--state-dir x` → exit 2.
  - `TestRun_HarnessesUnreadableRecord`: a truncated record → exit 0, `RecordError` is non-empty, other profiles still reported.
  - `TestRun_HarnessesMalformedRegistry`: a malformed `acp-harnesses.toml` → exit 1 and the output contains that file's path.
  - `TestDoctorEvenerHarnessesReturnsSummaryOnly`: the tool result for a record with stderr and a peer marker contains neither marker; passing `selector` errors.
- [ ] **Step 2: Run** `go test -count=1 ./agent/doctor/ -run Harnesses` and `go test -count=1 ./cmd/evener-doctor/ -run 'Harnesses|^TestRun_CommandRejections$'` and `go test -count=1 ./agent/ -run DoctorEvenerHarnesses` → FAIL.
- [ ] **Step 3: Implement.** Follow the `lifecycle` precedent (`cmd/evener-doctor/main.go:735`) for flags and JSON output. The tool definition text follows `docs/developing-evener/system-prompting.md`. Add a README row and an example.
- [ ] **Step 4: Run** Step 2 → PASS.
- [ ] **Step 5: Commit** `feat(doctor): add doctor harnesses for ACP launch diagnostics`.

### Task 9: `evener harness check`

**Files:**
- Create: `cmd/evener/harness_check.go`, `cmd/evener/harness_check_test.go`
- Modify: `cmd/evener/main.go:518-546` (add `case "harness"` to the dispatcher plus the runner), the usage text in `cmd/evener/main.go`

**Interfaces:**
- Consumes: `acpprofile.Lookup`, `Profile.NewCommand`, `Profile.Secrets` (Task 4); `acpclient.Open` (Task 3); `acpdiag.Build`, `Render` (Task 5).
- Produces: `evener harness check <id> [--json]`. It creates and canonicalizes a temporary directory, opens and closes one ACP session there, prints the diagnostic (`TierDetail`) or `{"opened": true}`, and states that it ran with this shell's environment and without the hub's sandbox admission. Exit 0 when a session opened, otherwise 1. Usage errors exit 2. It writes nothing under the state root.

- [ ] **Step 1: Write the failing tests** (a manual registry in a temp `XDG_STATE_HOME` pointing at a scripted harness):
  - `TestHarnessCheckOpens`: a working harness → exit 0.
  - `TestHarnessCheckReportsFailure`: a harness that exits with a stderr marker → exit 1, and the `--json` output parses as `acpdiag.Diagnostic` with the marker in `Stderr`.
  - `TestHarnessCheckWritesNothing`: after a failing check, `acpdiag.Load` returns `found == false`, and the state root has no `harness-diagnostics` directory.
  - `TestHarnessCheckUnknownProfile`: exit 1 with `Class == not_enabled`.
- [ ] **Step 2: Run** `go test -count=1 ./cmd/evener/ -run HarnessCheck` → FAIL.
- [ ] **Step 3: Implement** by composing the calls above. There is no shared helper with the hub probe (two callers; `AGENTS.md`).
- [ ] **Step 4: Run** Step 2 → PASS.
- [ ] **Step 5: Commit** `feat(acp): add evener harness check`.

### Task 10: Documentation

**Files:**
- Modify: `docs/product/acp-harnesses.md` (replace the "without exposing vendor diagnostics" sentence at line 96; add a "Diagnose a harness that will not start" section covering `evener doctor harnesses`, `evener harness check`, the record file, refused versus uncertain starts, shadowed copies, and what the diagnostic contains and omits, linking the existing hub-service `PATH` paragraph instead of repeating it), `docs/product/subsystems.md` (S21 row names harness diagnostics; the ACP paragraph links the new section), `internal/bundled/skills/doctoring-evener/` (a harness-failure section pointing at both commands)

- [ ] **Step 1: Read** `docs/developing-evener/system-prompting.md` and the doctoring-evener skill.
- [ ] **Step 2: Edit** the three documents. Use present tense and evergreen wording, with no dates or rollout notes.
- [ ] **Step 3: Run** `go test -count=1 ./internal/bundled/... ./cmd/evener-doctor/ -run 'Skill|Runbook|Bundled'` → PASS.
- [ ] **Step 4: Run** `make lint` once for the branch → PASS.
- [ ] **Step 5: Commit** `docs(acp): document harness launch diagnostics`.
