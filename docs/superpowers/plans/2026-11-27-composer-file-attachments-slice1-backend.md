# Composer File Attachments — Slice 1 (Backend, AppWire & Transport) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Enable Evener's AppWire protocol, session daemon, and hub (local and remote SSH) to accept arbitrary file attachments up to 20 MiB on session start and every turn, materialize them atomically into `$EVENER_SCRATCH_DIR/uploads/`, pair them with inline markers in a hidden model manifest, and project clickable file metadata through transcripts and `/doc/file`.

**Architecture:** Extend `appwire.InputItem` with `type: "file"` (gated by `FileInput` capabilities without bumping `evener-appwire-v7`), materialize both files and images into `$EVENER_SCRATCH_DIR/uploads/` via two-phase temp staging (`os.CreateTemp` + `os.Link`) outside `s.clientMutations.mu`, keep `mutations/<sessionID>.json` and `transcript.jsonl` free of raw file bytes via a canonical hash-matched journal payload, add `evener/mutation/status` for ID-only reconnect checks, and add two minimal transport safeguards (256 KiB chunked Go WS writes and shared-write SSH `StreamTransport` disconnect protection).

**Tech Stack:** Go (`appwire`, `agent`, `server`, `internal/apptranscript`, `cmd/evener-hub`), `coder/websocket`, `make generate` (TypeScript wire types + AppWire protocol docs).

**Spec:** `docs/superpowers/specs/2026-11-27-composer-file-attachments-design.md` (Slice 1 of 3; Slices 2 [Shared TS + Web] and 3 [iOS Native + Share Extension] get their own plans once Slice 1 lands).

## Global Constraints

- **Version skew (`docs/product/README.md`):** Do not bump `appwire.ProtocolVersion` (`evener-appwire-v7`); hubs must tolerate older daemons and older remote hubs; persisted transcripts and mutation snapshots from older builds stay readable; do not add new fields to `TurnCancelQueuedResponse` (older iOS `exactObject` validator).
- **Attachment caps:** Combined `image + file <= 8`, per-image `<= 8 MiB`, per-file `<= 20 MiB`, cumulative `file` bytes `<= 20 MiB`, combined `image + file` raw bytes `<= 64 MiB`. Zero-byte (`[]byte{}`) `type: "file"` inputs are valid.
- **Security & lock ordering:** Reject client-supplied `Path`, `Text`, `URL`, `Mentions`, or `VoicePresentation` and non-`"marker"` `Metadata` keys on external `type: "file"` ingress; never derive staging filenames from `clientMutationId`; never follow symlinks or overwrite existing entries on promotion (`os.Link`, not `os.Rename`); never wait on `s.mu` or `s.metaSaveMu` while holding `s.clientMutations.mu`; keep `sha256(record.Payload) == record.PayloadHash` invariant.
- **Sandbox & platforms:** Linux and Darwin only (`AGENTS.md`); keep `GOOS=windows` cross-vet compiling via `_other.go` stubs. `$EVENER_SCRATCH_DIR/uploads/` must be readable and announced across `off`, `read-only`, `workspace-write`, and `restricted` sandboxes (`fileToolsCanRead` folds `WithSessionScratch`).
- **Testing rules (`docs/developing-evener/testing.md`):** Deterministic tests only (scripted `llm.ProviderAdapter` at LLM boundary). Never assert on human-readable copy or Go error message substrings (`Copy Is Not a Test Oracle`): assert structured fields, sentinel errors (`errors.Is`/`errors.As`), WireError codes, and side effects; pin `agent/prompts/system.md.tmpl` edits via `-update-prompt` goldens.
- **Worktree & commit hygiene:** Execute in an isolated git worktree branched from `origin/main`, leaving the main checkout untouched.

## Review Focus

1. **Duplicate original filenames in the same turn (e.g. two different `report.csv` files carrying markers `1` and `2`):** Both materialize without clobbering (`report.csv` and `report-<sha8>.csv`), both appear in `schema.Turn.Files` and the model's `<system-notification>` paired to their distinct marker numbers (`attached file 1` vs `attached file 2`), and identical-byte retries dedupe cleanly. *(Pinned in Task 3 & Task 5)*
2. **Precondition rejection + `InFlight` crash takeover with files:** A rejected `turn/start` (`turn is already active`) leaves zero `.staging-*` or final files in `uploads/`, whereas a retry taking over an interrupted `OperationState == InFlight` record stages and promotes idempotently without losing `Files`. *(Pinned in Task 4)*
3. **File-only turn in `restricted` sandbox across reload, fork, titles, and activity:** A session started with a 0-byte or non-empty file and no prose text announces the scratch path to the model in `restricted` mode, lets `read_file` read it, keeps `<system-notification>` out of `ThreadItem.Text`, `ForkSessionAtUserTurn`, `SessionMeta.OriginalPrompt`, and `liveActivitySessionLabel`, and serves the file via `/doc/file`. *(Pinned in Task 5 & Task 6)*
4. **Remote SSH upload with client tab disconnect + internal write timeout:** Canceling a single caller's `ctx` mid-write on a shared SSH `StreamTransport` does not poison the bridge for sibling RPCs, while an internal write timeout with caller `ctx.Err() == nil` maps to `SessionUnavailable` / `mutationOutcomeUnknown` rather than raw `context.DeadlineExceeded`. *(Pinned in Task 2 & Task 6)*
5. **Host reboot clears `/tmp` scratch before a queued or steered file turn runs:** Claiming a queued `turn/queue` or steered `turn/steer` whose scratch file vanished fails terminally (`TurnFailure` / `recordFailedSteeringSelection`) and retires the mutation instead of entering an infinite `returnClaimedQueuedMutation` requeue loop. *(Pinned in Task 4)*

---

### Task 1: AppWire Types, Input Normalization, Capabilities, and Generated Contracts

**Files:**
- Modify: `appwire/types_turn.go` (`AttachedFile`, `ThreadItem.Files`, `MutationStatusParams`, `MutationStatusResponse`)
- Modify: `appwire/types_thread.go` (`ThreadCapabilities.FileInput`, `QueueState.FileCounts`)
- Modify: `appwire/types_session.go` (`FeatureSet.FileInput`, `FeatureSet.MutationStatusV1`)
- Modify: `appwire/types_models_nav.go` (`HarnessDescriptor.FileInput`)
- Modify: `appwire/types_hosts.go` (`HostRow.FileInput *bool`)
- Modify: `appwire/types_protocol.go` (`MethodEvenerMutationStatus = "evener/mutation/status"`)
- Modify: `appwire/protocol.go` (register `MethodEvenerMutationStatus` with `ScopeBoth`)
- Modify: `appwire/input.go` (`NormalizeMutationInput` for `type: "file"` and optional `marker`, `ValidateFileInputSupport`)
- Modify: `appwire/clone.go` (`CloneThreadItem` cloning `Files`)
- Modify: `appwire/output_images.go` (`MergeInputFiles`)
- Regenerate: `appwire-client/typescript/types.gen.ts`, `docs/appwire-protocol.md`
- Test: `appwire/input_test.go`, `appwire/clone_test.go`, `appwire/output_images_test.go`

**Interfaces:**
- Consumes: existing `appwire.InputItem`, `appwire.ThreadItem`, `appwire.MutationReceipt`, `appwire.QueueState`.
- Produces:
  - `type AttachedFile struct { Name, MediaType string; Size int64; SHA, Path string; Marker int }`
  - `ThreadItem.Files []AttachedFile` (`json:"files,omitempty"`)
  - `QueueState.FileCounts []int` (`json:"fileCounts,omitempty"`)
  - `ThreadCapabilities.FileInput bool` (`json:"fileInput,omitempty"`)
  - `FeatureSet.FileInput bool`, `FeatureSet.MutationStatusV1 bool`
  - `HarnessDescriptor.FileInput bool`, `HostRow.FileInput *bool`
  - `const MethodEvenerMutationStatus = "evener/mutation/status"`
  - `type MutationStatusParams struct { Ref, ThreadID string; ClientMutationIDs []string }`
  - `type MutationStatusResponse struct { Receipts []MutationReceipt }`
  - `func ValidateFileInputSupport(items []InputItem, supported bool) error`
  - `func MergeInputFiles(existing, incoming []AttachedFile) []AttachedFile`

- [ ] **Step 1: Write failing tests in `appwire/input_test.go`, `appwire/clone_test.go`, and `appwire/output_images_test.go`**

Add table-driven cases asserting:
1. `NormalizeMutationInput` accepts `{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: []byte("a,b"), Metadata: map[string]string{"marker": "2"}}` and 0-byte `{Type: "file", Name: "empty.txt", Data: []byte{}}`, trimming `Name` and cloning `Data`/`Metadata`.
2. `NormalizeMutationInput` rejects `type: "file"` when `Name` is blank, `Path`/`URL`/`Text`/`Mentions`/`VoicePresentation` is set, or `Metadata` carries any key other than `"marker"` or a non-positive-integer `"marker"`.
3. `NormalizeMutationInput` allows valid `"marker"` on `type: "image"` and rejects invalid `"marker"`.
4. `ValidateFileInputSupport(items, false)` returns non-nil error when any item has `Type == "file"`, and `nil` when `supported == true` or no `"file"` items exist.
5. `CloneThreadItem` deep-copies `item.Files` (mutating the clone leaves original unchanged).
6. `MergeInputFiles(existing, nil)` and `MergeInputFiles(existing, []AttachedFile{})` keep `existing`, while non-empty `incoming` replaces `existing`.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./appwire -run 'TestNormalizeMutationInput|TestValidateFileInputSupport|TestCloneThreadItem|TestMergeInputFiles'`
Expected: FAIL (compile error: undefined symbols `AttachedFile`, `ValidateFileInputSupport`, `MergeInputFiles`).

- [ ] **Step 3: Implement AppWire types, normalization, clone, merge, and catalog registration**

Update `appwire/types_turn.go`, `types_thread.go`, `types_session.go`, `types_models_nav.go`, `types_hosts.go`, `types_protocol.go`, `protocol.go`, `input.go`, `clone.go`, and `output_images.go` with the exact structs and functions listed under **Produces**. In `NormalizeMutationInput`, allow `case "file":` validating trimmed non-blank `Name`, disallowing `Text`/`URL`/`Path`/`Mentions`/`VoicePresentation`, validating optional `Metadata` keys (`"marker"` only, base-10 integer `>= 1`), and allowing `len(Data) == 0`. For `case "image":`, if `Metadata["marker"]` is set, validate it as a positive integer `>= 1`. Cap `MutationStatusParams.ClientMutationIDs` validation helper at 64 IDs. Run `make generate` to regenerate `appwire-client/typescript/types.gen.ts` and `docs/appwire-protocol.md`.

- [ ] **Step 4: Run `go test ./appwire/...` and check generated output freshness**

Run: `go test ./appwire/...`
Expected: PASS (all existing + new tests green, including protocol golden/catalog tests).

- [ ] **Step 5: Commit**

```bash
git add appwire/ appwire-client/typescript/types.gen.ts docs/appwire-protocol.md
git commit -m "feat(appwire): add file input item, AttachedFile, FileInput capabilities, and evener/mutation/status"
```

---

### Task 2: Minimal Transport Safety (256 KiB Chunked Go WS Writes & Shared-Write SSH `StreamTransport`)

**Files:**
- Modify: `appwire/ws_transport.go:83-111` (`WSTransport.Send` chunked via `conn.Writer` for `> 256 KiB`)
- Modify: `appwire/stream_transport.go:13-75, 195-245` (`ErrStreamWriteTimeout`, `NewSharedStreamTransport`)
- Modify: `cmd/evener-hub/internal/sshconn/ensure.go:1110-1128` (use `NewSharedStreamTransport` with `m.baseCtx` and `60 * time.Second`)
- Test: `appwire/ws_transport_test.go`, `appwire/stream_transport_test.go`, `cmd/evener-hub/internal/sshconn/ensure_test.go` (or sibling test file)

**Interfaces:**
- Consumes: `appwire.WSTransport`, `appwire.StreamTransport`, `sshconn.Manager`.
- Produces:
  - `const wsSendChunkBytes = 256 << 10` in `appwire/ws_transport.go`
  - `var ErrStreamWriteTimeout = errors.New("appwire stream: write timed out")` (must NOT wrap `context.DeadlineExceeded` or `context.Canceled`)
  - `func NewSharedStreamTransport(rw io.ReadWriteCloser, channelCtx context.Context, writeTimeout time.Duration) *StreamTransport`

- [ ] **Step 1: Write failing tests in `appwire/ws_transport_test.go` and `appwire/stream_transport_test.go`**

Assert:
1. `TestWSTransportSendFragmentsLargePayloadAndAllowsPing`: sending a >1 MiB `Message` over a real loopback `coder/websocket` pair succeeds as one decoded `Message`, AND an interleaved peer `Ping` completes while a slow writer streams fragments (proving `writeFrameMu` is released between 256 KiB chunks).
2. `TestSharedStreamTransportCallerCancelDoesNotPoisonChannel`: with a blocking `io.ReadWriteCloser` inside `Write`, canceling caller #1's `ctx` after `Write` begins does NOT close or poison the shared `StreamTransport`; once `Write` unblocks, caller #2's `Send` succeeds cleanly. Also verify that canceling caller `ctx` BEFORE `Write` starts returns `ctx.Err()` immediately without writing.
3. `TestSharedStreamTransportInternalTimeoutLatchesNonContextError`: when `writeTimeout` expires during a wedged `Write` while caller `ctx.Err() == nil`, `Send` returns an error matching `errors.Is(err, ErrStreamWriteTimeout)` AND `!errors.Is(err, context.DeadlineExceeded)` AND `!errors.Is(err, context.Canceled)`. Same non-`context` check when `channelCtx` cancels while caller `ctx.Err() == nil` (`errors.Is(err, ErrStreamClosed)`).

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./appwire -run 'TestWSTransportSendFragments|TestSharedStreamTransport'`
Expected: FAIL (`NewSharedStreamTransport` / `ErrStreamWriteTimeout` undefined).

- [ ] **Step 3: Implement chunked WS writes and `NewSharedStreamTransport`, and wire `sshconn.Manager.attach`**

- In `appwire/ws_transport.go`: when `len(data) > wsSendChunkBytes`, write via `t.conn.Writer(writeCtx, websocket.MessageText)` looping in `wsSendChunkBytes` slices and calling `mw.Close()`, keeping existing `writeWebSocket` seam for small frames so existing unit tests stay unchanged.
- In `appwire/stream_transport.go`: add optional `sharedChannelCtx context.Context` and `sharedWriteTimeout time.Duration` fields on `StreamTransport` populated by `NewSharedStreamTransport`. In `Send(ctx, msg)`: keep existing pre-write `if err := ctx.Err(); err != nil { return err }`; when `sharedChannelCtx != nil`, derive a write context from `sharedChannelCtx` with `sharedWriteTimeout`, install `context.AfterFunc` latching `ErrStreamWriteTimeout` (if the write deadline fired) or `ErrStreamClosed` (if `sharedChannelCtx` ended) — never raw `context.DeadlineExceeded`/`context.Canceled` — so `RemoteHubSource.mapCallError` classifies it as transport loss.
- In `cmd/evener-hub/internal/sshconn/ensure.go:1112`: replace `appwire.NewStreamTransport(monitor)` with `appwire.NewSharedStreamTransport(monitor, m.baseCtx, 60*time.Second)`.

- [ ] **Step 4: Run tests to verify pass**

Run: `go test ./appwire/... ./cmd/evener-hub/internal/sshconn/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add appwire/ws_transport.go appwire/ws_transport_test.go appwire/stream_transport.go appwire/stream_transport_test.go cmd/evener-hub/internal/sshconn/
git commit -m "feat(appwire,sshconn): fragment large WS writes and protect shared SSH StreamTransport from caller cancel"
```

---

### Task 3: Eager Named Scratch (`EnsureSessionScratch`), Schema/Events Types, and Unified `$EVENER_SCRATCH_DIR/uploads/` Materialization

**Files:**
- Modify: `agent/execenv/local_scratch.go` (`EnsureSessionScratch`)
- Modify: `agent/schema/turn.go` (`AttachedFile`, `Turn.Files`)
- Modify: `agent/events/payloads.go` (`UserInputFile`, `UserInputData.Files`)
- Create: `agent/attachment_persist.go` (evolve/replace `agent/image_persist.go`: staging, `os.Link` promotion, filename sanitization, MIME fallback, `uploads/` materialization, `fileToolsCanRead` folding `WithSessionScratch`, restore temp sweep)
- Modify/Remove: `agent/image_persist.go` (delegate or consolidate cleanly into `agent/attachment_persist.go` with zero duplicate code)
- Test: `agent/execenv/local_env_test.go` (or `agent/execenv/local_scratch_test.go`), `agent/image_persist_test.go`, `agent/image_persist_nonregular_unix_test.go`, `agent/attachment_persist_test.go`

**Interfaces:**
- Consumes: `agent/sandbox.OpenSessionScratch`, `agent/execenv.OpenRegularNoFollow`, `agent/sandbox.ResolvedPolicy.WithSessionScratch`.
- Produces:
  - `func (e *LocalExecutionEnvironment) EnsureSessionScratch() (dir string, created bool, err error)`
  - `type schema.AttachedFile struct { Name, MediaType string; Size int64; SHA, Path string; Marker int }` (JSON tags `name`, `media_type`, `size`, `sha`, `path`, `marker`)
  - `Turn.Files []AttachedFile` (`json:"files,omitempty"`)
  - `type events.UserInputFile struct { Name, MediaType string; Size int64; SHA, Path string; Marker int }`
  - `UserInputData.Files []UserInputFile` (`json:"files,omitempty"`)
  - `type stagedAttachmentFile struct { TempPath, OrigName, MediaType, SHA string; Size int64; Marker int }`
  - `func stageAttachmentBytes(uploadsDir string, data []byte, origName, mediaType string, marker int) (stagedAttachmentFile, error)`
  - `func promoteStagedAttachment(uploadsDir string, staged stagedAttachmentFile) (schema.AttachedFile, error)`
  - `func sweepStagedAttachmentTemps(uploadsDir string)`
  - `func (s *Session) ensureUploadsDir() (uploadsDir string, createdScratch bool, err error)`
  - `func (s *Session) fileToolsCanRead(path string) bool` (folding `le.Sandbox.WithSessionScratch(le.SessionScratchDir())`)

- [ ] **Step 1: Write failing tests for `EnsureSessionScratch`, staging/`os.Link` promotion, collision naming, symlink refusal, and `restricted` `fileToolsCanRead`**

Assert:
1. `EnsureSessionScratch` on an unsandboxed env with `SetScratchIdentity(root, sess)` creates `<base>/evener-scratch-<root>/<sess>` (`created == true`), returns `created == false` on second call; when `OpenSessionScratch` fails transiently (e.g. lock contention or bad base), returns an error WITHOUT latching `unsandboxedScratchFailed = true` and WITHOUT creating a disposable `evener-sandbox-*` directory, so a retry after contention clears succeeds.
2. `stageAttachmentBytes` creates a unique `0600` `.staging-*` file via `os.CreateTemp` (even when called concurrently with identical names/bytes) and computes exact `SHA` and `Size` (including 0-byte files).
3. `promoteStagedAttachment` promotes `report.csv` via `os.Link` (removing the temp file):
   - Identical bytes promoted a second time reuse `<uploadsDir>/report.csv` (dedupe).
   - Different bytes with the same original filename `report.csv` promote to `<uploadsDir>/report-<sha8>.csv` without overwriting the first file (Review Focus #1).
   - A planted symlink at `<uploadsDir>/report.csv` is NOT overwritten or followed; promotion refuses the symlink and places the file at `<uploadsDir>/report-<sha8>.csv` (or errors if that is also non-regular).
4. `Session.fileToolsCanRead(filepath.Join(scratchDir, "uploads", "report.csv"))` returns `true` under `sandbox.ModeRestricted` AND `sandbox.ModeReadOnly`.
5. `persistInputImages` writes images into `<scratchDir>/uploads/` (updating existing `agent/image_persist_test.go` path expectations cleanly) and announces paths under `ModeRestricted`.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent/execenv -run TestEnsureSessionScratch` and `go test ./agent -run 'TestStageAndPromoteAttachment|TestFileToolsCanReadScratchRestricted'`
Expected: FAIL (undefined functions).

- [ ] **Step 3: Implement `EnsureSessionScratch`, schema/events structs, and `agent/attachment_persist.go`**

- Implement `EnsureSessionScratch()` in `agent/execenv/local_scratch.go` opening `sandbox.OpenSessionScratch` directly when named (`e.scratchRoot != "" && e.scratchSession != ""`), falling back to `NewSessionScratch` only for unnamed/test envs.
- Add `schema.AttachedFile` + `Turn.Files` (keep `schema.Turn` fields sorted alphabetically per comment at `agent/schema/turn.go:445`) and `events.UserInputFile` + `UserInputData.Files`.
- Implement `agent/attachment_persist.go` consolidating `agent/image_persist.go` helpers: `ensureUploadsDir` verifies real dir + `0700`; `sanitizeAttachmentFilename` preserves compound extensions like `.tar.gz`, caps stem at 120 bytes; `detectAttachmentMediaType` uses `mime.TypeByExtension` + `http.DetectContentType` fallback when empty/`application/octet-stream`; `promoteStagedAttachment` uses `os.Link` + `execenv.OpenRegularNoFollow` SHA verification + `fsyncAttachmentDir`; `sweepStagedAttachmentTemps` removes leftover `.staging-*` on restore; `fileToolsCanRead` folds `WithSessionScratch`.

- [ ] **Step 4: Run tests to verify pass**

Run: `go test ./agent/execenv/... ./agent/schema/... ./agent/events/...` and `go test ./agent -run 'TestImagePersist|TestStageAndPromote|TestFileToolsCanRead'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/execenv/local_scratch.go agent/execenv/*_test.go agent/schema/turn.go agent/events/payloads.go agent/attachment_persist.go agent/image_persist*.go
git commit -m "feat(agent): add EnsureSessionScratch and unified scratch uploads materialization"
```

---

### Task 4: Daemon Admission Materialization, Canonical-Hash Journal Hygiene, `agent/doctor`, and Missing-File Recovery

**Files:**
- Modify: `agent/session_client_mutation.go` (wire normalization -> outside-lock staging -> canonical journal payload -> inside-lock `os.Link` promotion; internal `clientMutationPendingExecution` wrapper; `ClientMutationStatus` & `ReadPersistedClientMutationStatus`)
- Modify: `agent/session_client_mutation_persist.go` (`Files []schema.AttachedFile` on persisted record, queue entry, and pending execution JSON; validate canonical payload hash intact)
- Modify: `agent/session_client_mutation_queue.go` (propagate `Files` through `queuedInputFromClientMutation`, `combineClientMutationInputs` for `drainAsSteer`, `AcceptClientMutationPromoteQueuedAsSteerAs`, `QueueChangedData.FileCounts`; extend `beginClientMutationFailure` & `recoverClientMutationFailures` to `clientMutationMethodQueue`)
- Modify: `agent/session_lifecycle.go` (missing-file pre-append failure for both `start` and `queue`)
- Modify: `agent/session_queue.go` (missing-file failure routed through `recordFailedSteeringSelection` in `consumeSteeringMessage`; `Files` on `queuedInput`)
- Modify: `agent/doctor/mutations.go` (add `Files []schema.AttachedFile` to all 3 `DisallowUnknownFields` mirror structs)
- Test: `agent/session_client_mutation_persist_test.go`, `agent/session_client_mutation_queue_test.go`, `agent/doctor/mutations_test.go`

**Interfaces:**
- Consumes: Task 1 (`appwire.InputItem`, `MutationReceipt`), Task 3 (`ensureUploadsDir`, `stageAttachmentBytes`, `promoteStagedAttachment`, `sweepStagedAttachmentTemps`, `schema.AttachedFile`).
- Produces:
  - `func (s *Session) ClientMutationStatus(ids []string) []appwire.MutationReceipt`
  - `func ReadPersistedClientMutationStatus(stateDir, sessionID string, ids []string) ([]appwire.MutationReceipt, error)`
  - `queuedInput.Files []schema.AttachedFile`
  - `events.QueueChangedData.FileCounts []int` (nil when all entries have 0 files)
  - Sanitized `EvenerThread.PendingMutations` (no raw `Data` and no host `Path` leaked on wire)

- [ ] **Step 1: Write failing tests covering journal invariants, preconditions, `InFlight` takeover, drain/promote, doctor, and missing-file failures**

Assert:
1. **Canonical journal hygiene & replay/conflict:** Accepting `turn/start` with a 1 MiB `type: "file"` stores `mutations/<sessionID>.json` under 10 KiB (zero base64 file bytes), passes `decodeClientMutationSnapshot` (`sha256(Payload) == PayloadHash`) AND `agent/doctor`'s `decodeClientMutationStore` (`DisallowUnknownFields`), replays cleanly on identical retry (same bytes), and returns conflict on retry with different bytes under the same `clientMutationId`.
2. **Precondition rejection cleans up staging (Review Focus #2):** Sending `turn/start` with a file while a turn is already active rejects the mutation and leaves zero `.staging-*` or final files in `<scratchDir>/uploads/`.
3. **`InFlight` takeover preserves files (Review Focus #2):** Using `s.faults.AfterReservation` to fail after committing `OperationState == InFlight`, retrying with the same `clientMutationId` and bytes does NOT skip staging, runs `effect`, promotes idempotently, and commits `Files` intact.
4. **Drain & promote preserve `Files`:** `AcceptClientMutationQueue` -> `AcceptClientMutationPromoteQueuedAsSteer` and `AcceptClientMutationDrainAsSteer` carry `Files` intact into steering execution, and `ClientMutationStatus` / `ReadPersistedClientMutationStatus` return matching receipts.
5. **Missing scratch file fails terminally across `start`, `queue`, and `steer` (Review Focus #5):** Removing a materialized scratch file before a queued `turn/queue` or steered `turn/steer` executes records a terminal failure (`TurnFailure` for `queue`, `recordFailedSteeringSelection` for `steer`) and retires the mutation without requeuing infinitely.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent -run 'TestClientMutationFile|TestMissingScratchFile'` and `go test ./agent/doctor -run TestMutations`
Expected: FAIL.

- [ ] **Step 3: Implement two-phase admission materialization, `Files` propagation, doctor mirrors, status readers, and missing-file failure paths**

- Inside `acceptClientMutation`:
  1. Run `appwire.NormalizeVoicePresentationInput` on external wire items first.
  2. Outside `s.clientMutations.mu`: check read-only snapshot; skip staging ONLY when `exists && record.OperationState != clientMutationOperationInFlight`. Otherwise call `s.ensureUploadsDir()`, call `s.saveMeta()` if scratch was newly created, stage each `file` item via `stageAttachmentBytes`, and `defer` removal of any unpromoted temp paths.
  3. Build an internal canonical journal payload struct storing `{Name, MediaType, Marker, SHA, Size}` in a typed `CanonicalFiles` slice with `Data: nil` on `file` items in `Input`, then compute `newClientMutationRequest` (`PayloadHash = sha256(canonicalPayload)`).
  4. Inside `executeAtomic`: after preconditions pass, promote staged files via `promoteStagedAttachment` inside `effect` and save `Files []schema.AttachedFile` onto `clientMutationRecord`, `clientMutationQueueEntry`, and the internal `clientMutationPendingExecution` wrapper (projecting `EvenerThread.PendingMutations` without host `Path` and with `Data: nil` on `file` items).
- Sweep `.staging-*` in `uploads/` on session restore.
- Propagate `Files` through `queuedInputFromClientMutation`, `combineClientMutationInputs`, `AcceptClientMutationPromoteQueuedAsSteerAs`, `recordClientMutationFailure`, and `QueueChangedData.FileCounts` (nil when all entries have 0 files).
- Extend `beginClientMutationFailure`, `recoverClientMutationFailures`, and `acceptUserInput` to accept `clientMutationMethodQueue`, and check file existence (`os.Stat` regular file) at execution claim for `start`, `queue`, and `consumeSteeringMessage` (`steer`/`drain`/`promote`).
- Implement `ClientMutationStatus` and `ReadPersistedClientMutationStatus` (mirroring `ReadPersistedHumanNote`).
- Update all 3 `clientMutationStore*` mirror structs in `agent/doctor/mutations.go`.

- [ ] **Step 4: Run tests to verify pass**

Run: `go test ./agent -run 'TestClientMutation|TestQueue|TestDrain|TestPromote|TestMissingScratchFile'` and `go test ./agent/doctor/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/session_client_mutation*.go agent/session_lifecycle.go agent/session_queue.go agent/doctor/mutations*.go
git commit -m "feat(agent,doctor): materialize file attachments at admission with canonical journal hashing and missing-file recovery"
```

---

### Task 5: Model Prompt Manifest, System Prompt Update, Transcript Projection (`UserFacingTextForTurn`), and Daemon Server Wiring

**Files:**
- Modify: `agent/input_message.go` (`inputHasContent`, `buildUserInputMessage`, `buildSelectedUserInputMessage`, unified `persistedAttachmentNote` pairing markers + paths + MIME + bytes)
- Modify: `agent/prompts/system.md.tmpl` (preserve user-uploaded files in `$EVENER_SCRATCH_DIR/uploads/` during scratch cleanup)
- Update goldens: `agent/testdata/finishingprompt/*.md` (verified by `agent/finishing_prompt_test.go` via `-update-prompt`)
- Modify: `internal/apptranscript/apptranscript.go` (`UserFacingTextForTurn`, project `turn.Files` -> `ThreadItem.Files` on `TurnUserInput` and `TurnSteering`)
- Modify: `internal/apptranscript/logical_turn.go` (`MergeInputFiles`)
- Modify: `agent/fork.go:116`, `agent/session.go:3052`, `agent/jobs_activity.go:785` (call `UserFacingTextForTurn`)
- Modify: `server/appwire_thread_projection.go` (`ThreadCapabilities.FileInput`, `QueueState.FileCounts`)
- Modify: `server/appwire_turn_handlers.go` (`ValidateFileInputSupport` on `start`/`steer`/`queue`/`drainAsSteer`)
- Modify: `server/appwire_read_handlers.go` (register `MethodEvenerMutationStatus`, advertise `FeatureSet.FileInput` and `FeatureSet.MutationStatusV1`)
- Create/Modify Tests: `agent/file_attachments_test.go`, `internal/apptranscript/user_facing_text_test.go`, `server/appwire_file_input_test.go`

**Interfaces:**
- Consumes: Task 1 (`AttachedFile`, `ValidateFileInputSupport`, `MergeInputFiles`, `MethodEvenerMutationStatus`), Task 3 (`schema.AttachedFile`, `fileToolsCanRead`), Task 4 (`ClientMutationStatus`, `queuedInput.Files`).
- Produces:
  - `func apptranscript.UserFacingTextForTurn(msg llm.Message, hasFiles bool) string`
  - Daemon `server.Server` handling `MethodEvenerMutationStatus`, advertising `ThreadCapabilities.FileInput`, `FeatureSet.FileInput`, `FeatureSet.MutationStatusV1`, and projecting `ThreadItem.Files` and `QueueState.FileCounts`.

- [ ] **Step 1: Write failing tests (scripted LLM provider + projection + daemon RPC)**

Assert (strictly behavioral, no prose-copy oracle assertions):
1. **End-to-end scripted turn in `restricted` sandbox (Review Focus #1 & #3):** Submitting two different `report.csv` files (markers `1` and `2`) with prose `"Compare (attached file 1: report.csv) and (attached file 2: report.csv)"` delivers a `llm.Message` whose trailing `Machinery: true` part contains both absolute scratch paths (under `$EVENER_SCRATCH_DIR/uploads/`), both marker numbers, MIME types, and exact byte sizes; scripted model calls `read_file` on both paths in `ModeRestricted` and receives exact file contents; `transcript.jsonl` stores `Turn.Files` with zero raw file bytes.
2. **File-only turn leakage guard (Review Focus #3):** Submitting a file-only turn (no prose text) produces `ThreadItem.Text == ""` and `len(ThreadItem.Files) == 1` via `apptranscript.ProjectTurn`, `ForkSessionAtUserTurn` returns `OriginalInput == ""`, `extractOriginalPrompt` returns the clean filename summary (never `<system-notification>`), and `liveActivitySessionLabel` never returns `<system-notification>`, while existing machinery-only daemon steering notice tests stay green.
3. **Daemon `server` wiring:** `Initialize` advertises `Features.FileInput == true` and `Features.MutationStatusV1 == true`; `ThreadRead` advertises `Capabilities.FileInput == true` and omits `Queue.FileCounts` when all queued items have 0 files; `evener/mutation/status` returns recorded `MutationReceipt`s; `turn/start` with `type: "file"` when `FileInput` is unwired rejects with `CodeInvalidParams`.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./agent -run TestFileAttachments` and `go test ./internal/apptranscript -run TestUserFacingTextForTurn` and `go test ./server -run TestAppWireFileInput`
Expected: FAIL.

- [ ] **Step 3: Implement prompt manifest, system prompt update, `UserFacingTextForTurn`, and daemon server handlers**

- Update `agent/input_message.go`: `inputHasContent` checks `len(files) > 0`; `buildUserInputMessage` handles file-only turns cleanly (carrying the `llm.MachineryText` manifest and keeping provider user messages valid) and formats one `<system-notification>` listing materialized images and files with marker label (when `Marker > 0`), name, absolute scratch path, MIME type, and exact byte size; record `turn.Files` and `events.UserInputData.Files` in `agent/session_lifecycle.go` and `agent/session_queue.go`.
- Update `agent/prompts/system.md.tmpl` finishing scratch-cleanup sentence to leave `$EVENER_SCRATCH_DIR/uploads/` untouched unless asked, and regenerate goldens via `go test ./agent -run TestFinishingPrompt -update-prompt` (`agent/finishing_prompt_test.go`).
- Implement `UserFacingTextForTurn(msg llm.Message, hasFiles bool)` in `internal/apptranscript/apptranscript.go`, project `turn.Files` onto `ThreadItem.Files`, call `MergeInputFiles` in `logical_turn.go`, and migrate all 4 callers (`apptranscript.go:654, 673`, `agent/fork.go:116`, `agent/session.go:3052`, `agent/jobs_activity.go:785`).
- Wire `server/appwire_thread_projection.go`, `server/appwire_turn_handlers.go`, and `server/appwire_read_handlers.go`.

- [ ] **Step 4: Run tests to verify pass**

Run: `go test ./agent/... ./internal/apptranscript/... ./server/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/ internal/apptranscript/ server/
git commit -m "feat(agent,apptranscript,server): add model file manifest, UserFacingTextForTurn, and daemon FileInput/mutation-status handlers"
```

---

### Task 6: Hub Ingress Caps, Fail-Closed Pre-Start Gating, Remote Forwarding, Bounded Paging, Cold `evener/mutation/status`, and Evergreen Docs

**Files:**
- Modify: `cmd/evener-hub/internal/hubcore/types.go` (`SendMaxAttachments = 8`, `SendMaxImageBytes = 8 MiB`, `SendMaxFileBytes = 20 MiB`, `SendMaxTotalFileBytes = 20 MiB`, `SendMaxTotalAttachmentBytes = 64 MiB`)
- Modify: `cmd/evener-hub/appwire_validation.go` (validate image+file count/size/total caps; add `containsFileInputItem` and `ValidateFileInputSupport` in `prepareInputMode`)
- Modify: `cmd/evener-hub/app_threadlifecycle.go` (pre-spawn `FileInput` validation in `prepareLocalSpawn` and `routeThreadStart` BEFORE `Spawner.Spawn` / SSH forwarding; re-stamp `ScratchDir` after `StartTurn` completes)
- Modify: `cmd/evener-hub/app_threadread.go` (cold/past `FileInput: true`)
- Modify: `cmd/evener-hub/app_rpc.go` (advertise `FeatureSet.FileInput` + `MutationStatusV1`; register `MethodEvenerMutationStatus` handler with live daemon, remote forwarding, and cold `ReadPersistedClientMutationStatus` fallback; add `MethodEvenerMutationStatus` to `ConcurrentRequest` per-host pool)
- Modify: `cmd/evener-hub/app_models.go` (`HarnessDescriptor.FileInput: true` for Evener, `false` for non-Evener harnesses)
- Modify: `cmd/evener-hub/app_host_rows.go` (live-only `HostRow.FileInput *bool` from `hs.Features.FileInput`, never persisted in offline `recordKnown`)
- Modify: `cmd/evener-hub/app_item_page_fit.go` (`transcriptWindowItemBodyBytes`, `transcriptWindowItemHasBody`, `transcriptWindowBodylessItem` for `item.Files`)
- Modify: `cmd/evener-hub/internal/appsource/remote_hub_refs.go` (`forwardedRemoteThreadCapabilities` + `maskRemoteThreadCapabilities` for `FileInput`)
- Modify: `cmd/evener-hub/internal/appsource/remote_hub_source.go` (forward `MethodEvenerMutationStatus`)
- Modify: `cmd/evener-hub/internal/appsource/local_daemon.go` (`gateSkillInputOnClient` also checking `FileInput`; forward `MethodEvenerMutationStatus`)
- Modify: `docs/product/subsystems.md`, `docs/product/session-input.md`
- Test: `cmd/evener-hub/appwire_validation_test.go`, `cmd/evener-hub/app_capability_parity_test.go`, `cmd/evener-hub/app_threadlifecycle_test.go` (or sibling), `cmd/evener-hub/remote_capabilities_test.go`, `cmd/evener-hub/app_item_page_fit_test.go`, `cmd/evener-hub/doc_scratch_serve_test.go`

**Interfaces:**
- Consumes: Tasks 1–5 (`ValidateFileInputSupport`, `MethodEvenerMutationStatus`, `ReadPersistedClientMutationStatus`, `AttachedFile`, `EnsureSessionScratch`, `NewSharedStreamTransport`).
- Produces: Complete backend Slice 1 ready for Slice 2 (Web + Shared TS) and Slice 3 (iOS).

- [ ] **Step 1: Write failing hub tests**

Assert:
1. `validateAppWireInputItems`: accepts `file <= 20 MiB`, cumulative files `<= 20 MiB`, 8 × 8 MiB images (`<= 64 MiB`); rejects single file `> 20 MiB`, two 11 MiB files (`> 20 MiB` cumulative files), 9 combined items, and `> 64 MiB` total.
2. Pre-start gating: `routeThreadStart` rejects `type: "file"` targeting a non-Evener harness or an attached remote hub whose `Features.FileInput == false` BEFORE spawning or calling `remote.StartThread`; `hubThreadStart` re-stamps `Thread.Evener.ScratchDir` after turn-1 unsandboxed file upload, and `/doc/file?format=raw` and `/doc/file?format=download` serve the uploaded scratch file (Review Focus #3).
3. Remote capability & auto-resume: `remote_hub_refs.go` masks `FileInput` when remote hub lacks `Features.FileInput` and advertises it when both remote hub and remote daemon support it; `gateSkillInputOnClient` rejects `type: "file"` on an auto-resumed older daemon without `FileInput`; `HostRow.FileInput` is populated only while attached and absent when offline.
4. `evener/mutation/status`: returns receipts for live local daemon, forwarded remote session, AND retired/cold local session (reading `mutations/<sessionID>.json` without spawning a daemon).
5. Bounded paging: `transcriptWindowItemHasBody` returns `true` for file-only items, `transcriptWindowItemBodyBytes` counts `item.Files`, and `transcriptWindowBodylessItem` clears `item.Files`.
6. Remote SSH transport error mapping (Review Focus #4): an `ErrStreamWriteTimeout` from `NewSharedStreamTransport` maps through `RemoteHubSource.mapCallError` / `remoteHubMutationCallError` to `SessionUnavailable` / `mutationOutcomeUnknown` (never raw `context.DeadlineExceeded`).

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./cmd/evener-hub/... -run 'TestValidateAppWireInput|TestFileInput|TestMutationStatus|TestTranscriptWindowItemFiles|TestRemoteStreamWriteTimeout'`
Expected: FAIL.

- [ ] **Step 3: Implement hub validation, pre-start gating, remote forwarding, cold `evener/mutation/status`, bounded paging, and evergreen docs**

Update all listed `cmd/evener-hub` files and update `docs/product/subsystems.md` (S05, S09, S10, S11, S13) and `docs/product/session-input.md` in the same change.

- [ ] **Step 4: Run targeted hub tests and `go vet`**

Run: `go test ./cmd/evener-hub/... ./appwire/... ./agent/... ./internal/apptranscript/... ./server/...`
Expected: PASS.
Run: `make vet`
Expected: Exit 0 (including `GOOS=windows` cross-vet).

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/ docs/product/subsystems.md docs/product/session-input.md
git commit -m "feat(hub,docs): enforce file caps, FileInput gating, cold mutation status, and bounded paging for attachments"
```

---

## Follow-On Plans (Written After Slice 1 Lands)

- **Slice 2 Plan (`docs/superpowers/plans/2026-11-27-composer-file-attachments-slice2-web.md`):** `@evener/appwire-client` dehydrated outbox, unified markers (`attachmentMarkerPattern`), `contentSha` recovery equality, pre-`markAttempted` + direct-send/`startThread` wire hydration, DOM-free `pendingMessages`, `ITEM_OMISSION_TOLERANT_FIELDS`, `transcriptValidators`, and Web UI (`AttachControl`, `Dropzone`, `clipboard`, `useAttachments`, `AttachmentTile`, `encodePng` guards, `skillDocument`, `Composer`, `Spawn`, `PendingRowStack`, `promoteQueuedAsSteer`, `UserMessageItem`, `openDoc` + `DocPane` `root: "attached"` + Download).
- **Slice 3 Plan (`docs/superpowers/plans/2026-11-27-composer-file-attachments-slice3-ios.md`):** `mobile-native` `expo-document-picker` + `Podfile.lock`, file-backed `${Paths.document}/draft-attachments/` + two-DB ref-counted GC, `Composer` + `NewSessionForm` (`startGate.ts`), `MutationRecoveryPanel` attachment-aware rejected recovery, `ghosts.ts`/`composerCommand.ts` guards, `TranscriptFiles` + full `Reader` (`documentMemory.ts`/`location.ts`), and iOS Share Extension streaming copy + Apple UTI ordering + transactional `ShareTargetSheet` (`placeShare`).
