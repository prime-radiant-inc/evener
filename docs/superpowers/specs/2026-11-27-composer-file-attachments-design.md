# Composer File Attachments

Status: Approved by Jesse (2026-11-27, 20 MiB file cap). Ready for implementation planning.

## Intent

People working with Evener regularly need to hand the agent files from their laptop or phone: PDFs, CSVs, logs, spreadsheets, configs, archives, or large images that do not live in the session's repository. Today Evener's composers accept images only (capped at 8 MiB and re-encoded to PNG/JPEG).

This design generalizes Evener's attachment pipeline across backend, shared TypeScript client, web (desktop and mobile web), and iOS native so users can attach arbitrary files both when starting a new session (`/new` / `NewSessionForm`) and on any subsequent turn (`Composer` send, steer, queue, and drain). Attached files are materialized into the session's scratch directory (`$EVENER_SCRATCH_DIR/uploads/`), every attachment gets an inline marker (`[image N]` or `[file N]`) so the user can refer to it naturally in prose, and the model receives a structured hidden metadata manifest pairing each reference to its on-disk path and metadata.

## Goals

- Accept arbitrary files (via picker, drag-and-drop, clipboard paste on web; Files picker, Photo Library, Camera, and iOS Share Extension on iOS) on both session start (`thread/start`) and any subsequent turn (`turn/start`, `turn/steer`, `turn/queue`, `turn/drainAsSteer`), across both local hosts and remote SSH hosts.
- Start with a **20 MiB per file** and **20 MiB cumulative file bytes per message** cap (matching Evener's 20 MiB `read_file` PDF limit), keeping **8 MiB per inline image** (post-encode), **8 combined attachments per message**, and **64 MiB total combined raw attachments** (preserving existing 8 × 8 MiB image tests) over the existing 128 MiB AppWire WebSocket and SSH stdio transports without adding an HTTP upload staging service or re-architecting hub dispatch / `ResumeLocks` / WebSocket keepalive loops.
- Use **one unified client and daemon attachment pipeline** across images and arbitrary files:
  - Raster images up to 25 MiB source that normalize within 8 MiB post-encode keep client-side normalization (`reencodeToPng` on web, `nativeImagePicker.encode` on iOS), ride inline as `llm.ContentImage` for immediate vision, and are materialized on disk in `$EVENER_SCRATCH_DIR/uploads/`.
  - All other files (PDFs, CSVs, text, code, JSON, archives, Office docs, binaries, SVGs, and images that exceed the pre-encode/post-encode vision caps up to 20 MiB) pass raw bytes untouched, materialize into `$EVENER_SCRATCH_DIR/uploads/`, and stay disk-only for the model to inspect on demand via `read_file` (which already handles text, images, and PDFs) or `run_shell_command`.
- Give **every** attachment an inline positional marker (`[image N]` for inline images, `[file N]` for files) from one shared monotonic counter so the user can write sentences like `"Compare [file 1] with the chart in [image 2]"` and the model receives unambiguous prose `(attached file 1: old.csv)` paired with its exact path and metadata in the hidden `<system-notification>`.
- Keep raw multi-megabyte file bytes out of `mutations/<sessionID>.json`, `transcript.jsonl`, `localStorage`, IndexedDB JSON payloads, and iOS SQLite tables (using IndexedDB `Blob`s on web and app-sandbox files in `${Paths.document}/draft-attachments/` on iOS, dehydrated out of `payload` / `optimisticDisplay` and rehydrated only at wire dispatch), and settle reconnect checks via ID-only `evener/mutation/status` instead of re-uploading attachments.
- Render delivered file attachments as clickable chips on user messages in web and iOS transcripts, opening in web `DocPane` (or downloading via `/doc/file?format=download`) and native `Reader`/share sheet across both local and remote sessions (including >8 MiB image fallback files).
- Deliver the full set (backend, web, and iOS) cleanly in three iterative slices.

## Non-Goals

- Uploads above 20 MiB per file (future out-of-band streaming/chunked upload lane if 50+ MiB uploads are needed later), or real-time upload progress bars over WebSocket.
- Re-architecting `internal/appserver`'s connection worker into 24-method per-ref FIFO lanes, splitting `ResumeLocks` into reader/writer locks, rewriting remote read pools, or adding `net.Conn` byte-progress keepalive wrappers (deliberately avoided by starting with the 20 MiB cap).
- Auto-inlining non-image file contents (PDFs, CSVs, text files) into the model prompt on turn 1; the agent already has `read_file` (text/image/PDF) and `run_shell_command`.
- Copying `$EVENER_SCRATCH_DIR/uploads/` when forking a session (`thread/fork`). Forked transcripts retain historical file metadata (`schema.Turn.Files`), and non-restricted sessions can still read the original path while it exists.
- Adding a CLI flag (e.g. `evener run --attach`) for non-interactive CLI runs; CLI users already sit on the host filesystem.
- Changing `@file` workspace mention autocomplete (`docs/superpowers/specs/2026-11-24-composer-file-mention-picker-design.md`); `@file` references repository files, while attachments upload external files from the user's device.

## Anti-Goals

- Bumping `appwire.ProtocolVersion` (`evener-appwire-v7`) or breaking older hubs/daemons for image attachments.
- Storing raw multi-megabyte file bytes inside `mutations/<sessionID>.json`, `transcript.jsonl`, `localStorage`, IndexedDB `payload`/`optimisticDisplay` copies, or iOS SQLite `TEXT`/`BLOB` columns.
- Re-uploading full file payloads on reconnect solely to check whether an accepted mutation settled in the daemon journal.
- Accepting client-supplied host filesystem `Path` values on incoming `InputItem`s or deriving staging filenames from unsanitized client strings like `clientMutationId`.
- Deleting user-uploaded files during the agent's routine scratch cleanup before finishing a task.
- Violating `docs/developing-evener/design-system.md` by adding raw `<button>`/`<input>` controls (outside the existing hidden file-picker `<input>`) or adding unapproved props to locked `src/widgets/` components.

## Constraints

- **Version skew (`docs/product/README.md`):**
  - New web and iOS clients must continue working against older hubs and daemons (which only accept `InputItem.Type == "image"`, reject `"file"`, and lack `evener/mutation/status`). Pre-start `/new` gating must fail closed when `fileInput` is absent (`undefined`) on older controller or remote hubs so clients never upload files and spawn empty orphaned daemons.
  - Hubs must work with older daemons; local hubs must work with older remote hubs over SSH.
  - Persisted transcripts, mutation snapshots, `agent/doctor/mutations.go` (`DisallowUnknownFields`), localStorage drafts, IndexedDB outbox records, and iOS SQLite drafts/outbox records written by older builds must remain readable without migration loss.
  - Older iOS builds validate `turn/cancelQueued` responses with strict `exactObject` keys (`mobile-native/src/conversation/services/conversation.ts:394-409`), so `TurnCancelQueuedResponse` must not gain un-gated fields.
- **AppWire transport frame budget:** `appWireWebSocketReadLimit` (`appwire/ws_transport.go:54`) and `defaultStreamFrameLimit` (`appwire/stream_transport.go:27`) are both `128 MiB` (`134,217,728` bytes). Base64 encoding `20 MiB` of files yields ~`26.67 MiB`, and encoding the combined ceiling (`64 MiB` raw) yields ~`85.33 MiB`, both well inside `128 MiB`. Client recovery merges, submit boundaries, and `hydratePayload` MUST enforce the count and byte caps so no client ever sends a >128 MiB poison-pill frame that trips `1009 StatusMessageTooBig` in a reconnect loop.
- **Minimal transport hygiene for 20 MiB frames:**
  - `coder/websocket@v1.8.14` holds `writeFrameMu` across an unfragmented `Conn.Write`, causing peer `opPing` -> `handleControl` (`read.go:289-322`) to fail after 5s on writes taking >5s. Fragmenting outbound Go WebSocket messages >256 KiB via `conn.Writer` in 256 KiB chunks releases `writeFrameMu` between fragments with ~15 lines of Go and zero protocol change.
  - `appwire.StreamTransport.Send` installs `context.AfterFunc(ctx, poison)` across `t.rw.Write(buf)`. Installing a small opt-in shared-write wrapper in `sshconn.Manager.attach` (`ensure.go:1112`) that checks `ctx.Err()` before write, then binds `t.rw.Write` to the channel's `baseCtx` + bounded write deadline (returning a non-`context` transport-loss error when the internal deadline/teardown fires while caller `ctx.Err() == nil`) prevents a tab refresh during a 20 MiB remote SSH upload from poisoning the host-wide SSH bridge, without touching `internal/appserver` dispatch or `ResumeLocks`.
- **Sandbox visibility, journal invariants, and lock ordering (`agent/execenv/local_scratch.go`, `agent/sandbox/bwrap.go`, `agent/session_client_mutation.go`):**
  - `$EVENER_SCRATCH_DIR` is readable and writable by both file tools (`sandboxFS`) and shell commands in every sandbox mode (`off`, `read-only`, `workspace-write`, `restricted`), whereas `<stateDir>/sessions/<id>/attachments/` is unreadable in `restricted` mode.
  - `le.Sandbox` alone holds the pre-scratch `ResolvedPolicy`; `fileToolsCanRead` must fold `le.SessionScratchDir()` via `WithSessionScratch` (matching `LocalExecutionEnvironment.sandbox()`).
  - `s.clientMutations.mu` must never wait on `s.mu` or `s.metaSaveMu`. `validateClientMutationSnapshot` strictly requires `sha256(record.Payload) == record.PayloadHash` whenever `len(record.Payload) > 0`. `executeAtomic` commits `inFlight` before running `effect`, so retries of an `inFlight` record take over and re-run `effect` rather than replaying.
  - Scratch trees live under `<tmp>/evener-scratch-<root>/<session>` (or user cache dir fallback), survive daemon retirement and resume with regenerable caches pruned, and are removed only when the root session is archived or deleted. (`/tmp` does not survive host reboots on tmpfs systems; inline images keep their bytes in `transcript.jsonl` as today.)
- **Document serving (`cmd/evener-hub/doc_serve.go`):** `/doc/file` (`format=raw` up to 512 KiB, `format=download` full file on local sessions) and `evener/session/document` (512 KiB preview for remote sessions) resolve scratch files via `scratchDocTarget` (named `evener-scratch-*` directories only — disposable `evener-sandbox-*` directories return 403 and are deleted on retirement). `/doc/image` enforces `outputImageMaxBytes = 8 MiB` (returning HTTP 404 above 8 MiB). `EvenerThread.ScratchDir` is intentionally local-only (`TestThreadReadLeavesRemoteArtifactsDirUnset`).
- **Design system (`docs/developing-evener/design-system.md`):** Web UI composes strictly from `src/widgets/` and `var(--token)` CSS variables. `node scripts/ds-audit.mjs` counts must stay flat or lower. `AttachmentTile.tsx` keeps one outer DOM shell and trailing remove button across pending and settled states so keyboard focus never drops.
- **iOS native (`mobile-native`):** Adding `expo-document-picker` introduces a native Expo module and requires updating `mobile-native/ios/Podfile.lock` (`make check-podfile-lock`). iOS Share Extensions run under a ~120 MB memory (jetsam) ceiling, so files must stream on disk (`loadFileRepresentation` + `FileManager.copyItem`) rather than loading into RAM, and Apple's UTI hierarchy has `UTType.plainText` and `UTType.url` both conforming to `UTType.data` (so `UTType.data` must NEVER precede `UTType.plainText` / `UTType.url`). Native drafts (`evener-drafts.db`) and mutations (`evener-mutations.db`) span two separate SQLite databases. Platforms are Linux and Darwin only (`AGENTS.md`); Go changes keep `GOOS=windows` cross-vet compiling via `_other.go` stubs.

## Approaches

We evaluated three architectures and sized the initial file cap after five adversarial review rounds:

1. **Approach 1: Additive `type: "file"` alongside a separate image pipeline (images keep `[image N]`, files have no markers).**
   - Splits composer staging, tiles, outbox, and recovery into two parallel concepts and omits inline markers for files, preventing referencing specific attached files inside a sentence.
2. **Approach 2 (Refined, Selected — 20 MiB cap over AppWire): Unified client and daemon attachment pipeline with inline markers for all attachments, 20 MiB per-file / 20 MiB file-total cap over AppWire, dehydrated client outboxes, file-backed iOS storage, lightweight `evener/mutation/status` reconnect check, and minimal transport safety (256 KiB WS fragmentation + shared-write SSH wrapper).**
   - Keeps client-side image normalization (`reencodeToPng` on web, `nativeImagePicker.encode` on iOS up to 25 MiB source) and inline vision for raster images <= 8 MiB post-encode, while handling all other files (and oversized/non-raster images up to 20 MiB) as disk files through one client pipeline and one daemon scratch materializer (`$EVENER_SCRATCH_DIR/uploads/`).
   - Preserves version skew cleanly by emitting `type: "image"` for inline vision images (working against every older hub/daemon) and `type: "file"` for disk-only files (gated fail-closed by `FileInput` capabilities before spawn/send).
   - Starting at 20 MiB (matching `read_file`'s 20 MiB PDF limit) avoids both a hub HTTP upload staging service AND invasive hub dispatch / `ResumeLocks` / `net.Conn` keepalive rewrites, while keeping the door cleanly open for a future out-of-band upload lane if 50+ MiB uploads are ever needed.
3. **Approach 2 with 50 MiB cap over shared RPC channel:**
   - Five adversarial review rounds showed that pushing 50 to 64 MiB (~85 MiB base64) frames over the shared control WebSocket/SSH channel forces deep hub surgery (24-method per-ref FIFO lanes, `receiveInbound` `turn/interrupt` fast-path, `ResumeLocks` reader/writer split, per-host remote read pools, and `Hijacker`/`brw.Writer.Reset` keepalive rewrites). Deferred in favor of starting cleanly at 20 MiB.
4. **Approach 3: Hub-staged HTTP multipart uploads (`POST /api/uploads` -> `uploadId`) + SSH chunk forwarding.**
   - Right path if 50+ MiB cellular uploads are ever prioritized later; unnecessary for the 20 MiB starting cap.

**Decision:** Jesse approved **Approach 2 with a 20 MiB file cap**: unified pipeline, inline markers for every attachment, `$EVENER_SCRATCH_DIR/uploads/` materialization, file-backed iOS attachment storage (outside SQLite columns), dehydrated client outboxes + `evener/mutation/status`, delivered iteratively across backend, web, and iOS.

## Detailed Design

### System Flow

```mermaid
flowchart LR
    Client[Web or iOS Composer / New Session] -->|Ingest: classify image vs file, enforce caps, insert marker, hash sha256| Stage[Unified Attachment Store: IDB Blob or iOS App-Sandbox File]
    Stage -->|Enqueue: dehydrated metadata + contentSha in outbox payload| Outbox[Dehydrated Outbox and Recovery]
    Outbox -->|Hydrate pre-markAttempted, strip client keys, 60s timeout| Wire[AppWire 256 KiB chunked WS / shared-write SSH, 128 MiB frame]
    Outbox -.->|Reconnect check: ID-only evener/mutation/status| Wire
    Wire -->|Hub validation + fail-closed FileInput gate| Daemon[Daemon Turn/Thread Admission]
    Daemon -->|Normalize wire input, stage temp file outside s.mu, verify preconditions, os.Link promote| Scratch[Atomic write to EVENER_SCRATCH_DIR/uploads/]
    Scratch -->|Persist canonical hash-matched payload + internal Files struct| Journal[Durable Mutation Journal and Queue]
    Journal -->|Turn execution| Turn[schema.Turn.Files + inline ContentImage + hidden MachineryText manifest]
    Turn -->|LLM request| Model[Model sees prose, images, and scratch paths]
    Turn -->|history/updated via apptranscript + apphistory| Transcript[UserMessageItem / Native Transcript clickable file chips]
    Transcript -->|Open attached-file path / Download| DocServe[Serving Hub resolveSessionFile and /doc/file]
```

The user attaches files via picker, drag-and-drop, clipboard paste, or the iOS Share Extension in either the New Session composer or the in-session composer. The unified ingestion pipeline validates count and byte caps (enforced again on recovery merges, submit boundaries, and inside `hydratePayload`), normalizes raster images (preserving iOS's 25 MiB source scaling and guarding web canvas limits) within 8 MiB post-encode while keeping raw bytes for all other files up to 20 MiB, inserts `[image N]` or `[file N]` at the caret, computes a deterministic `contentSha`, and stores bytes once (IndexedDB `Blob` on web, with `originalWireAttachments` frozen beside `originalWirePayload`; `${Paths.document}/draft-attachments/` on iOS). On submit, the outbox stores dehydrated metadata + `contentSha`; wire hydration runs **before** `markAttempted` in `MutationDispatcher.#drainTarget` (preserving existing attempt/inheritance uncertainty on permanent hydration errors, and mirrored at every direct-send fallback and `thread/start` call site), stripping all client-only metadata keys. Reconnect settlement checks query `evener/mutation/status` by ID (with cold-daemon fallback on the hub) instead of re-uploading payloads. Go WebSocket frames >256 KiB fragment via `conn.Writer` (eliminating `writeFrameMu` 5s control-frame timeouts), and shared SSH `StreamTransport` writes detach caller cancellation inside `sshconn.Manager.attach` so a tab refresh cannot poison the host channel. At daemon admission, external wire normalization runs first, raw file bytes stage to unique `os.CreateTemp` files inside a verified named scratch dir outside `s.clientMutations.mu` (skipped only for settled IDs, never `inFlight`), a canonical hash-matched internal payload keeps `sha256(Payload) == PayloadHash` invariant, and `executeAtomic` promotes files via non-overwriting `os.Link` only after preconditions pass. At turn execution, the daemon records `schema.Turn.Files` (no raw bytes in `transcript.jsonl`), builds inline `ContentImage` parts for images, and appends one hidden `llm.MachineryText` `<system-notification>` pairing each attachment reference with its exact scratch path and metadata. Delivered user messages flow through `history/updated` (`internal/apptranscript` + `internal/transcriptindex` + `internal/apphistory`, preserved across TypeScript omission-tolerant history merges) as clickable file chips opening directly against the serving hub's `resolveSessionFile` boundary.

---

### 1. Attachment Limits and Classification

Shared constants in Go (`cmd/evener-hub/internal/hubcore/types.go` and `appwire/input.go`) and TypeScript (`appwire-client/typescript/attachmentLimits.ts`):

| Constant | Value | Meaning |
|---|---|---|
| `MAX_ATTACHMENTS` / `SendMaxAttachments` | `8` | Combined count of images + files per message |
| `MAX_IMAGE_BYTES` / `SendMaxImageBytes` | `8 MiB` (`8,388,608`) | Max post-encode bytes per inline vision image |
| `MAX_IMAGE_SOURCE_BYTES` | `25 MiB` (`26,214,400`) | Max source bytes fed into client-side image normalization (preserving iOS 48MP HEIC/JPEG scaling `#3099`) |
| `MAX_FILE_BYTES` / `SendMaxFileBytes` | `20 MiB` (`20,971,520`) | Max raw bytes per non-image file (matching `read_file`'s 20 MiB PDF cap) |
| `MAX_TOTAL_FILE_BYTES` / `SendMaxTotalFileBytes` | `20 MiB` (`20,971,520`) | Cumulative raw bytes across `type: "file"` items per message |
| `MAX_TOTAL_ATTACHMENT_BYTES` / `SendMaxTotalAttachmentBytes` | `64 MiB` (`67,108,864`) | Cumulative raw/encoded bytes across all images + files per message (preserving existing 8 × 8 MiB image tests) |

**Classification at client ingest:**
- A file is attempted as `kind: "image"` when:
  1. Its MIME type is a raster image supported for client normalization (`image/png`, `image/jpeg`, `image/gif`, `image/webp`, `image/bmp`, plus `image/heic`/`image/heif` on iOS where `expo-image-manipulator` converts to JPEG), AND
  2. Its source byte size is `<= 25 MiB` (`MAX_IMAGE_SOURCE_BYTES`).
- Client-side normalization runs:
  - **Web (`encodePng.ts`):** `reencodeToPng` must explicitly reject when `canvas.getContext("2d")` returns `null` or when `img.width * img.height > 16_000_000` (16 Mpx Safari canvas ceiling), rather than silently resolving a blank transparent PNG.
  - **iOS (`nativeImagePicker.ts`):** keeps existing `LONG_EDGE = 2048` / `JPEG_QUALITY = 0.85` scaling (or lossless PNG passthrough when already <= 2048px and <= 8 MiB).
  - If normalization succeeds AND post-encode size is `<= 8 MiB`, the item settles as `kind: "image"`.
- Every other file settles as `kind: "file"` (up to `20 MiB`), including:
  - PDFs, text, Markdown, source code, CSV/TSV, JSON/YAML/TOML, logs, Office documents, ZIP/tar archives, SQLite DBs, audio/video, unknown binaries.
  - Non-raster images such as `image/svg+xml` (text XML, handled directly via `read_file`).
  - `[Author call]` Raster images whose decode/canvas fails (such as TIFF or >16 Mpx on web) or whose post-encode size exceeds `8 MiB`, when their raw size is `<= 20 MiB`: gracefully fall back to `kind: "file"` on disk (updating `[image N]` -> `[file N]` if reclassified after async decode).
- `[Author call]` Empty (0-byte) files are permitted as `kind: "file"`; a file exceeding `20 MiB`, pushing cumulative `file` bytes over `20 MiB`, pushing combined total bytes over `64 MiB`, or pushing combined count over `8` is rejected cleanly with one combined batch reason.
- **Cap enforcement beyond ingest:** Enforce `<= 8` items, `<= 20 MiB` cumulative file bytes, and `<= 64 MiB` total bytes on recovery merges (`sourceState.ts:909-920` on web, `draftDocument.ts:377, 792` on iOS — refusing an over-cap merge cleanly with an inline notice/toast rather than producing an unsendable draft), at every submit boundary (`useComposerActions.ts`, `draftDocument.ts`, `Spawn.tsx`, `newSession.ts`), and as a fail-closed guard inside `hydratePayload` (transferring any out-of-cap record to `"rejected"` recovery — preserving `wireDeliveryUncertain` from the row's existing attempt/inheritance provenance — rather than transmitting a >128 MiB frame that triggers `1009 StatusMessageTooBig`).

---

### 2. Inline Markers and Model Pairing

Generalize `appwire-client/typescript/textareaMarkers.ts` and `attachmentMarkers.ts` to support `AttachmentKind = "image" | "file"` (default `"image"` wherever omitted for full backward compatibility):

- **Shared monotonic counter:** One increment-only counter per composer draft assigns unique integer markers (`1, 2, 3, ...`) across both images and files. Removing a tile never reuses its number until all attachments are cleared after a successful send.
- **Editor literal syntax:**
  - `markerText(n, "image")` -> `[image N]`
  - `markerText(n, "file")` -> `[file N]`
- **Regex backward compatibility:**
  - Add `attachmentMarkerPattern()` returning `/\[(image|file) (\d+)\]/g` (group 1 = kind, group 2 = digits) and `attachmentMarkerRanges(text)` returning `AttachmentMarkerRange[]` with `{ kind, marker, start, end }`.
  - Keep existing `markerPattern()` matching `/\[image (\d+)\]/g` (and migrate all internal `Number(match[1])` callers to `attachmentMarkerRanges` / `attachmentMarkerPattern`) so no existing caller reading `Number(match[1])` can silently receive `NaN`.
- **Kind-qualified marker ranges and provenance (`AttachmentMarkerRange`):**
  - Extend `ImageMarkerRange` (kept as a type alias for `AttachmentMarkerRange`) with optional `kind?: AttachmentKind` (omitted means `"image"`).
  - `stripMarker(value, cursor, n, kind = "image")`, `stripMarkerAt`, `validMarkerRanges`, `reconcileMarkerRanges`, `adoptedMarkerRanges`, and ProseMirror's `stagedAnchor` / `stagedImage` marks (`skillDocument.ts`) all carry and match `(kind, marker)`.
  - `[Author call]` Persist kind-qualified `adoptedAttachmentRanges` (`AttachmentMarkerRange[]`) as the sole authority for adopted `[file N]` and `[image N]` markers, keeping legacy bare-integer `adoptedImageMarkers?: number[]` strictly scoped to `kind === "image"` so `[image 1]` and `[file 1]` are never conflated on restore, send refusal, or one-click repair.
- **Send-time translation (`translateAttachmentMarkers`):**
  - `[image N]` backed by staged attachment `N` (kind `"image"`) -> `(attached image N: name)` or `(attached image N)`.
  - `[file N]` backed by staged attachment `N` (kind `"file"`) -> `(attached file N: name)` or `(attached file N)`.
  - A literal whose `(kind, marker)` does not match a staged attachment stays verbatim.
  - Because `marker` is unique per attachment, every reference in user prose maps 1-to-1 to a single `InputItem` even when two attachments share the same filename.

---

### 3. AppWire Protocol, Capabilities, Reconnect Status, and Transport Safety

No `ProtocolVersion` bump (`evener-appwire-v7` stays). Regenerate `appwire-client/typescript/types.gen.ts` and `docs/appwire-protocol.md` via `make generate`.

#### 3.1 `appwire.InputItem` (`appwire/types_turn.go`, `appwire/input.go`)

- Allow `Type == "file"` in `NormalizeMutationInput`:
  - Allowed fields on external wire ingress for `type: "file"`: `Type`, `Name` (required, trimmed non-blank), `MediaType` (optional; daemon sniffs fallback), `Data` (raw bytes; may be empty `[]byte{}` for a 0-byte file, up to `20 MiB`), and optional `Metadata` (only allowed key `"marker"`, positive integer string).
  - Reject populated `Text`, `URL`, `Path`, `Mentions`, or `VoicePresentation` on external `type: "file"` wire ingress (`InvalidParams`). This guarantees clients cannot inject arbitrary host paths.
  - For `type: "image"`: keep existing normalization and allow optional `Metadata["marker"]` (positive integer string) so the daemon pairs `[image N]` with its materialized scratch path in the manifest.
  - Update `inputHasContent` (`agent/input_message.go`) so a file-only turn (no prose text) counts as valid content.

#### 3.2 `appwire.AttachedFile`, `ThreadItem.Files`, `QueueState.FileCounts`, and Bounded Paging

Add a typed descriptor for recorded/projected file attachments (never carrying raw bytes):

```go
type AttachedFile struct {
	Name      string `json:"name"`
	MediaType string `json:"mediaType,omitempty"`
	Size      int64  `json:"size"`
	SHA       string `json:"sha,omitempty"`
	Path      string `json:"path,omitempty"`
	Marker    int    `json:"marker,omitempty"`
}
```

- Add `Files []AttachedFile` (`json:"files,omitempty"`) to `appwire.ThreadItem`.
- Update `appwire.CloneThreadItem` (`appwire/clone.go`) to clone `item.Files`.
- Add `MergeInputFiles` in `appwire` / `internal/apptranscript/logical_turn.go` mirroring `MergeInputImages` (once present on a recorded item, an empty incoming slice never erases it).
- Update bounded transcript paging in `cmd/evener-hub/app_item_page_fit.go`:
  - `transcriptWindowItemBodyBytes`: include encoded `item.Files` bytes.
  - `transcriptWindowItemHasBody`: return `true` when `len(item.Files) > 0`.
  - `transcriptWindowBodylessItem`: clear `item.Files = nil` when eliding an oversized item.
- Add `FileCounts []int` (`json:"fileCounts,omitempty"`) beside `ImageCounts` on `appwire.QueueState` (`appwire/types_thread.go`). Omit `FileCounts` (`nil`) whenever every queued entry has 0 files so older clients running strict `validQueue` checks never break on fileless queues.
- Keep `TurnCancelQueuedResponse` (`appwire/types_turn.go:1128`) free of new keys so older iOS clients' `exactObject` validator (`mobile-native/src/conversation/services/conversation.ts:394-409`) stays green.

#### 3.3 Capability Gating (`FileInput`, Including Remote Forwarding, Auto-Resume, and Fail-Closed `/new`)

- **`ThreadCapabilities.FileInput bool` (`json:"fileInput,omitempty"`):**
  - Advertised by live daemons when `RetrySafeTurnFunctions` are wired (`server/appwire_thread_projection.go`); enforced by `appwire.ValidateFileInputSupport` in `server/appwire_turn_handlers.go` (`turn/start`, `turn/steer`, `turn/queue`, `turn/drainAsSteer`) and in hub `prepareInputMode` (`cmd/evener-hub/appwire_validation.go`).
  - **Remote capability allowlist (`cmd/evener-hub/internal/appsource/remote_hub_refs.go:140-208`):** Add `FileInput: features.FileInput` to `forwardedRemoteThreadCapabilities` and `FileInput: remote.FileInput && forwarded.FileInput` to `maskRemoteThreadCapabilities` so remote SSH sessions advertise `FileInput` when both remote hub and remote daemon support it.
  - **Auto-resume live daemon re-check (`cmd/evener-hub/internal/appsource/local_daemon.go:1734-1754`):** Extend `gateSkillInputOnClient` to also verify `FileInput` against the exact dialed/resumed daemon connection before sending files on auto-resumed cold local sessions.
  - **iOS capability retention (`mobile-native/src/conversation/services/conversation.ts:240-298`):** Extend `extractCapabilities` to retain optional `fileInput?: boolean`.
  - Cold/archived local hub projections advertise `FileInput: true`, while live mutations re-verify against the running daemon.
- **Pre-start fail-closed gating on `/new` (`[Author call]`):**
  - Add `FileInput bool` (`json:"fileInput,omitempty"`) to `appwire.FeatureSet` (`initialize`, `appwire/types_session.go`) and `FileInput bool` (`json:"fileInput,omitempty"`) to `appwire.HarnessDescriptor` (`evener/harnesses/list`, `appwire/types_models_nav.go`, `true` for Evener and `false` for non-Evener harnesses).
  - On `evener/host/list` (`MethodEvenerHostList`, `appwire/types_hosts.go` — which lists remote hosts only), add live-only `FileInput *bool` (`json:"fileInput,omitempty"`) on `appwire.HostRow`, populated from `hs.Features.FileInput` in `cmd/evener-hub/app_host_rows.go:121-127` ONLY while the remote host's SSH channel is attached (never persisted into offline `recordKnown`).
  - Validate `FileInput` in `prepareLocalSpawn` and `routeThreadStart` (`cmd/evener-hub/app_threadlifecycle.go`) **before** calling `cfg.Spawner.Spawn` or forwarding over SSH to an attached remote hub whose `FeatureSet.FileInput` is false. Keep `ValidateFileInputSupport` right after `ReadThread` in `hubThreadStart` as defense-in-depth.
  - **Fail-closed client rules (unconditionally checking the controller hub on ALL local and remote starts):**
    - **Web `Spawn.tsx`** (which does NOT import `hostsStore` and already queries per-host `evener/harnesses/list` via `hostRequest(client, submittedSource, "evener/harnesses/list", {})` at `:1571`): require `initialize.features.fileInput === true && harnessesHostSettled === submittedSource && selectedHarness?.fileInput === true` for BOTH local and remote starts. This fails closed against an older controller hub (`initialize.features.fileInput` absent), an older remote hub (`selectedHarness.fileInput` absent), and non-Evener harnesses (`selectedHarness.fileInput === false`) without adding a `hostsStore` dependency to `Spawn.tsx`.
    - **iOS `NewSessionForm.tsx` / `startGate.ts`** (which uses `evener/host/list` `HostRow` and never calls `evener/harnesses/list`):
      - For `local`: require `initialize.features.fileInput === true`.
      - For remote hosts: require `initialize.features.fileInput === true` unconditionally. While `hostRows === null` (`reach === "pending"` while `evener/host/list` is loading), hold Start quietly in `busy` (preventing both a misleading unsupported-host flash and a fail-open upload during load). Once settled, require `reach === "connected" && hostRow?.fileInput === true`, displaying the inline unsupported-host notice when `hostRow?.fileInput !== true`.
    - Whenever file Start is gated, preserve staged files in the draft and display an inline notice until the user removes them or switches to a supported target.
- **Hub ingress caps (`cmd/evener-hub/appwire_validation.go`):** Enforce `image + file <= 8`, each `image <= 8 MiB`, each `file <= 20 MiB`, cumulative `file` bytes `<= 20 MiB`, and cumulative `image + file` bytes `<= 64 MiB` on `thread/start`, `turn/start`, `turn/steer`, `turn/queue`, and `turn/drainAsSteer` before spawning or forwarding.

#### 3.4 Lightweight Reconnect Settlement Check (`evener/mutation/status`)

To avoid re-uploading 20 MiB file payloads in `MutationDispatcher.reconcileAcceptedCopiesNow` (`appwire-client/typescript/state/mutation/dispatcher.ts:251-269`) after a disconnect:

- Add read-only AppWire method `MethodEvenerMutationStatus = "evener/mutation/status"` (`ScopeBoth`, forwarded through hub to local daemon or remote hub via `ref`):
  - Params: `{ ref?: string, threadId?: string, clientMutationIds: string[] }` (capped at 64 IDs).
  - Response: `{ receipts: MutationReceipt[] }` returning each known ID's `MutationReceipt` (using its existing fields: `clientMutationId`, `projectionState`, `disposition`, `turnId`, etc.).
- **Non-blocking per-host off-worker admission:** Route `evener/mutation/status` through `ServerConfig.ConcurrentRequest` (`cmd/evener-hub/app_rpc.go`, keyed by target host name for remote refs and `"local"` for local refs), returning retryable `Unavailable` on per-host saturation so `Connection.runWorker` never stalls.
- **Cold/retired daemon fallback on the hub:** When no live daemon owns a local session (e.g. daemon retired while an iOS client was backgrounded), the hub reads `mutations/<sessionID>.json` directly (mirroring `ReadPersistedHumanNote` in `cmd/evener-hub/app_threadread.go:1492`) and builds the matching `MutationReceipt`s without waking the daemon.
- Advertise `MutationStatusV1 bool` on `FeatureSet` (`initialize`).
- On reconnect, `MutationDispatcher.reconcileAcceptedCopiesNow` queries `evener/mutation/status` by ID when supported. Against older hubs/daemons (lacking `MutationStatusV1` or returning `CodeMethodNotFound`), fall back to payload replay **with `hydratePayload(record)` invoked first** for image records (never sending dehydrated `data`-less images to an older daemon), and skip fallback replay for `file`-bearing records (older daemons never accepted `file` items).

#### 3.5 Minimal Transport Safety for 20 MiB Frames

Because file uploads start at 20 MiB (~26.7 MiB base64), the existing hub connection worker, `ResumeLocks`, and WebSocket keepalives stay completely untouched; only three small, localized transport safeguards are needed:

- **Client RPC timeout (`appwire-client/typescript/client.ts`, `state/mutation/dispatcher.ts`):** Export `ATTACHMENT_UPLOAD_TIMEOUT_MS = 60_000` (60 seconds) and apply it automatically when `thread/start`, `turn/start`, `turn/steer`, `turn/queue`, or `turn/drainAsSteer` carries any `type: "file"` item or > 4 MiB total attachment payload.
- **Chunked Go WebSocket writes (`appwire/ws_transport.go:101`):** For marshaled frames > `256 KiB`, write through `conn.Writer(writeCtx, websocket.MessageText)` in bounded **256 KiB** chunks followed by `mw.Close()` (~15 lines). Each fragment releases `c.writeFrameMu`, so RFC 6455 `opPing`/`opPong` control frames interleave cleanly instead of tripping `coder/websocket`'s 5s `writeControl` timeout on writes taking >5s.
- **Shared remote SSH `StreamTransport` disconnect protection (`appwire/stream_transport.go`, `cmd/evener-hub/internal/sshconn/ensure.go:1112`):** Install a small opt-in shared-write mode on `appwire.StreamTransport` inside `sshconn.Manager.attach` (preserving direct `NewStreamTransport`'s cancel-poisons contract for existing tests). Check `ctx.Err()` before starting `t.rw.Write(buf)` (preserving `RequestNotSentError`), then bind `context.AfterFunc` to the host channel's `baseCtx` + bounded 60s write deadline. When that internal deadline or `baseCtx` fires while caller `ctx.Err() == nil`, latch and return a dedicated non-`context` transport-loss error (`ErrStreamWriteTimeout` / `ErrStreamClosed`, NOT wrapping `context.DeadlineExceeded` or `context.Canceled`) so `RemoteHubSource.mapCallError` (`remote_hub_source.go:318`) and `remoteHubMutationCallError` map it to `SessionUnavailable` / `mutationOutcomeUnknown` cleanly.

---

### 4. Daemon Scratch Materialization, Journal Hygiene, and Prompt Format

#### 4.1 Eager On-Demand Scratch Provisioning (`agent/execenv/local_scratch.go`)

Today, sandboxed sessions allocate `$EVENER_SCRATCH_DIR` eagerly during `EnableSandbox`, while unsandboxed (`off`) sessions lazily provision it on first shell spawn (`unsandboxedScratchDir`).

- Add `EnsureSessionScratch() (string, error)` to `*execenv.LocalExecutionEnvironment`:
  - Returns `e.Wrapper.SessionTmp()` if present, else `e.ownedSessionTmp.Dir` if present, else `e.unsandboxedScratch.Dir` if already allocated.
  - **Do NOT delegate to `unsandboxedScratchDir()`** (which permanently latches `e.unsandboxedScratchFailed = true` on a single transient error and silently falls back to a disposable `evener-sandbox-*` directory that `/doc/file` rejects with HTTP 403 and `EndSessionScratch` deletes on retirement).
  - Instead, when `e.scratchRoot != "" && e.scratchSession != ""`, open the named scratch directly via `sandbox.OpenSessionScratch(e.sandboxTmpBase, SessionScratchWorkspaceRoot(e.RootDir), e.scratchRoot, e.scratchSession)` under `e.scratchMu`, store it in `e.unsandboxedScratch`, and return any error cleanly **without** latching `unsandboxedScratchFailed = true` and **without** falling back to a disposable scratch for named sessions (reserving disposable fallback strictly for unnamed/test environments).
  - If `unsandboxedScratch` was newly created, persist session metadata (`s.saveMeta()`) **outside `s.clientMutations.mu`** so `SessionMeta.ScratchTempDir` / `ScratchDirSessionID` / `ScratchTreeRootID` are written to `meta.json` and hub `/doc/file` can serve the uploaded files right away on turn 1.
  - In `hubThreadStart` (`cmd/evener-hub/app_threadlifecycle.go`), re-stamp `threadResp.Thread.Evener.ScratchDir = hubScratchDir(cfg, ref)` after `StartTurn` completes so turn-1 unsandboxed local sessions immediately report their newly created scratch root (`[Author call]`).
  - For a delegate sharing its parent's environment or a re-rooted worktree clone, `EnsureSessionScratch` resolves the exact scratch directory its tools and shell commands already use.

#### 4.2 Unified Materialization (`agent/attachment_persist.go`)

Evolve `agent/image_persist.go` into unified attachment materialization writing under `<scratchDir>/uploads/`:

- **Directory and atomic write safety:**
  - Create `<scratchDir>/uploads` with `0o700`, verify via `os.Lstat` that it is a real directory (not a symlink), and enforce `0o700`.
  - Stage bytes into a unique temp file created via `os.CreateTemp(uploadsDir, ".staging-*")` (`0o600`, zero client-controlled path characters, immune to path traversal, `ENAMETOOLONG`, and concurrent-retry collisions), `f.Sync()`, and `f.Close()`.
  - Promote via **`os.Link(tmpPath, finalPath)`** (never `os.Rename`, which silently overwrites existing files or symlinks on POSIX) followed by `os.Remove(tmpPath)` and directory `fsync`. If `os.Link` returns `os.ErrExist`, validate the existing entry via `execenv.OpenRegularNoFollow`: if it is a regular file with identical SHA-256 bytes, reuse it (idempotent across retries and `inFlight` crash takeovers); if it holds different bytes (or is a symlink/non-regular entry), retry `os.Link` at `<stem>-<sha8><ext>` (then `<sha16>`). Sweep any leftover `.staging-*` temp files on session restore.
- **Filename rules (`[Author call]`):**
  - Sanitize original basename: keep filesystem-safe ASCII (`a-zA-Z0-9._-`), replace other characters with `_`, trim leading/trailing `.` and `_`, reject empty/`.`/`..` (falling back to `"file"` or `"image"` plus media-type extension), cap stem length (120 bytes) while preserving the final extension (including compound extensions like `.tar.gz` when safe).
- **Media type detection:**
  - If `MediaType` is empty or `application/octet-stream`, derive a best-effort MIME type from extension (`mime.TypeByExtension`) and content sniffing (`http.DetectContentType` on the first 512 bytes), falling back to `application/octet-stream` for opaque binaries.
- **Sandbox readability check (`fileToolsCanRead`):**
  - Update `Session.fileToolsCanRead(path)` (`agent/image_persist.go:224-230` -> `agent/attachment_persist.go`) to fold the session scratch root before calling `FileToolCanRead`:
    ```go
    policy := le.Sandbox
    if scratch := le.SessionScratchDir(); scratch != "" {
        granted := policy.WithSessionScratch(scratch)
        policy = &granted
    }
    return policy.FileToolCanRead(path)
    ```
    This matches `LocalExecutionEnvironment.sandbox()` (`agent/execenv/local_scratch.go:48-55`) so paths in `$EVENER_SCRATCH_DIR/uploads/` return `true` in `restricted` and `read-only` sandboxes as well as `workspace-write` and `off`.
- **Images as well as files:**
  - Materialize `image` attachments into `<scratchDir>/uploads/` too (instead of `<stateDir>/sessions/<id>/attachments/`), so `read_file` and shell tools can access attached images in EVERY sandbox mode including `restricted` and `read-only`.
  - Images still carry inline `llm.ContentImage` bytes in the user turn (and `transcript.jsonl`), so `/s/<id>/images/<sha>`, lightbox previews, and transcript replay remain permanent even if `/tmp` clears after a reboot.
  - If a stateless test session has no scratch dir, images degrade as today (inline-only, no promised path); for `type: "file"`, missing/unwritable scratch fails the mutation cleanly because disk materialization *is* the delivery mechanism for files.

#### 4.3 Admission-Time Materialization, Journal Invariants, Lock Order, and Missing-File Recovery (`agent/session_client_mutation*.go`)

Respect every existing mutation-store invariant (`NormalizeMutationInput`'s `marker`-only ingress rule, `validateClientMutationSnapshot`'s `sha256(Payload) == PayloadHash`, `DisallowUnknownFields`, `agent/doctor/mutations.go`, `s.clientMutations.mu` never waiting on `s.mu`, `executeAtomic`'s `inFlight` takeover, and queue drain/promote propagation):

- **Exact ordering inside `acceptClientMutation`:**
  1. **Wire normalization first:** Run `appwire.NormalizeVoicePresentationInput(*spec.input, ...)` -> `appwire.NormalizeMutationInput` on the external wire `InputItem`s (enforcing `marker`-only `Metadata` and rejecting client-supplied `Path`).
  2. **Stage outside `s.clientMutations.mu`:** If the normalized input carries `type: "file"` items:
     - Perform a fast read-only snapshot lookup of `clientMutationId`: skip disk staging ONLY when the record already exists in a settled state (`OperationState == Applied || Rejected || Terminal`). **Never skip staging when `OperationState == InFlight`** (a retry taking over an interrupted reservation->effect transition still needs staged bytes to run `effect`).
     - Otherwise, call `EnsureSessionScratch()` + `s.saveMeta()` **outside `s.clientMutations.mu`** and write each file to a unique `os.CreateTemp(uploadsDir, ".staging-*")` file (`0o600`, `f.Sync()`), computing `sha256` and `size` while writing. Always `defer` cleanup of this attempt's unpromoted temp files outside `s.clientMutations.mu`.
  3. **Canonical journal payload (strictly after wire normalization, before `newClientMutationRequest`):**
     - Build a dedicated internal canonical journal payload struct (storing each file's `{name, mediaType, marker, sha256, size}` in its own typed slice outside `appwire.InputItem.Metadata`, with `Data: nil` on `file` items in `Input`) and pass that to `newClientMutationRequest`.
     - Because `PayloadHash = sha256(record.Payload)` holds verbatim on that canonical struct, `validateClientMutationSnapshot` (`agent/session_client_mutation_persist.go:349-365`), `validateClientMutationRequest`, snapshot reload, retirement checks, and `agent/doctor/mutations.go` all pass with zero weakened invariants, while retries with identical bytes match and retries with changed bytes conflict.
  4. **Preconditions & atomic promotion inside `s.clientMutations.mu` (`executeAtomic`):**
     - Run all admission preconditions (`turn is already active`, `queue revision changed`, `InterruptFence`, `MaxTurns`, duplicate ID check).
     - If preconditions **reject** the mutation: commit the rejection (or return error); the deferred cleanup outside the lock deletes this attempt's `.staging-*` files so rejected requests never leak orphaned files or claim clean basenames.
     - If preconditions **pass**: inside `effect`, atomically promote each temp file via `os.Link` (idempotent on identical SHA for `inFlight` takeover retries) + `os.Remove(tmp)` + dir `fsync`, store the finalized `Files []schema.AttachedFile` on the internal journal/queue/pending structs, and commit `mutations/<sessionID>.json`.
- **Internal journal / queue / pending structs & `agent/doctor`:**
  - Introduce an internal `clientMutationPendingExecution` wrapper struct (replacing direct `map[string]appwire.PendingMutation` storage) holding `Files []schema.AttachedFile` beside `appwire.PendingMutation`, projecting each file's staged attachment reference and content hash in `EvenerThread.PendingMutations` (while keeping `InputItem.Data = nil` on `file` items).
  - Add `Files []schema.AttachedFile` (`json:"files,omitempty"`) to `clientMutationRecord`, `clientMutationQueueEntry`, and `clientMutationPendingExecutionJSON`, AND to all three `DisallowUnknownFields` mirror structs (`clientMutationStoreRecord`, `clientMutationStoreQueueEntry`, `clientMutationStorePending`) in `agent/doctor/mutations.go:177-239`.
  - Propagate `Files []schema.AttachedFile` through `combineClientMutationInputs` (`AcceptClientMutationDrainAsSteerAs`), `AcceptClientMutationPromoteQueuedAsSteerAs`, `queuedInputFromClientMutation`, and `recordClientMutationFailure` so promoting or draining queued file messages preserves every attached file.
- **`[Author call]` Images stay inline in `mutations/<sessionID>.json`:** Keep `type: "image"` (<= 8 MiB) unchanged in the mutation journal so queued/pending images preserve existing reboot durability and test coverage.
- **`[Author call]` Missing scratch file at execution time (all turn methods):**
  - When a queued, pending-start, or pending-steer mutation executes after a host reboot or external deletion removed its materialized scratch file from `/tmp`, fail that mutation terminally with a clear diagnostic naming the missing file(s) so the user can re-attach:
    - Extend `beginClientMutationFailure`, `recoverClientMutationFailures`, and `acceptUserInput` (`agent/session_client_mutation_queue.go:1649-1676`, `agent/session_lifecycle.go:2291`) to handle **both** `clientMutationMethodStart` and `clientMutationMethodQueue` so a missing-file queued turn writes `TurnUserInput` + `TurnFailure` and retires cleanly (never falling into `returnClaimedQueuedMutation`'s infinite requeue loop).
    - Route missing-file failures for steering mutations (`turn/steer`, `turn/drainAsSteer`, `turn/promoteQueuedAsSteer`) through `recordFailedSteeringSelection` inside `consumeSteeringMessage` (`agent/session_queue.go:1035, 1222`), preserving `SteeringCarrier` / `AskResolution` / `AnswerToTurnIDs`.

#### 4.4 Transcript Schema, Live Projection (`history/updated`), and Model Prompt (`agent/schema`, `internal/apptranscript`, `agent/input_message.go`)

- **`schema.Turn` (`agent/schema/turn.go`):**
  - Add `Files []AttachedFile` (`json:"files,omitempty"`) on `schema.Turn` (`Name`, `MediaType`, `Size`, `SHA`, `Path`, `Marker`; never raw bytes).
- **Live and saved transcript projection:**
  - Live recorded user and steering items reach clients via `history/updated` through `schema.Turn` -> `internal/apptranscript` + `internal/transcriptindex` + `internal/apphistory` (`internal/appprojector` handles thread-level notifications only and holds no item state).
  - Update `internal/apptranscript/apptranscript.go` (`case schema.TurnUserInput` and `case schema.TurnSteering`) to project `turn.Files` onto `appwire.ThreadItem.Files`.
  - **Fix ALL `UserFacingText` callers for file-only turns:** Add `UserFacingTextForTurn(msg llm.Message, hasFiles bool)` (`internal/apptranscript/apptranscript.go:353-369`) so `b.Len() == 0 && !hasImage && !hasFiles` falls back to `msg.Text()` ONLY for machinery-only daemon steering notices, whereas a file-only turn (`hasFiles == true`) returns `""`. Update **all four** production callers:
    1. `internal/apptranscript/apptranscript.go:654, 673` (`TurnUserInput` and `TurnSteering` projection)
    2. `agent/fork.go:116` (`ForkSessionAtUserTurn`)
    3. `agent/session.go:3052` (`extractOriginalPrompt`, falling back to a concise filename summary like `report.csv` when a session opens with a file-only turn so titles/search stay clean)
    4. `agent/jobs_activity.go:785` (`liveActivitySessionLabel`)
  - Also populate optional `Files []events.UserInputFile` on `events.UserInputData` for hooks/diagnostics consumers (`UserPromptSubmit`, tests).
- **Model-facing prompt (`agent/input_message.go`):**
  - Append one `llm.MachineryText` `<system-notification>` part to the user/steering `llm.Message` whenever files or images were materialized to disk.
  - Example manifest seen by the model:
    ```xml
    <system-notification>
    Attached files for this message were saved in the session scratch directory ($EVENER_SCRATCH_DIR/uploads/). Preserve user-uploaded files during scratch cleanup unless asked to remove them. Inspect text, images, and PDFs with read_file, or use run_shell_command for other formats:
    - attached image 1: mockup.png -> /tmp/evener-scratch-<root>/<session>/uploads/mockup.png (image/png, 412,800 bytes)
    - attached file 2: report.csv -> /tmp/evener-scratch-<root>/<session>/uploads/report.csv (text/csv, 2,148,912 bytes)
    </system-notification>
    ```
  - If an attachment had no marker (e.g. programmatic API caller without marker metadata), omit the `attached <kind> N:` prefix and list `- report.csv -> <path> (<mediaType>, <size> bytes)`.
  - Only announce paths where the updated `s.fileToolsCanRead(path)` returns `true` (which is true for `$EVENER_SCRATCH_DIR/uploads/` across every sandbox mode, including `restricted` and `read-only`).
- **System prompt (`agent/prompts/system.md.tmpl`):**
  - Update the finishing scratch-cleanup sentence so the model leaves user-uploaded files in `$EVENER_SCRATCH_DIR/uploads/` untouched unless asked to remove them.

---

### 5. Shared TypeScript Client and Dehydrated Outbox (`@evener/appwire-client`)

- **`attachmentLimits.ts`:**
  - Export `MAX_ATTACHMENTS = 8`, `MAX_IMAGE_BYTES = 8 * 1024 * 1024`, `MAX_IMAGE_SOURCE_BYTES = 25 * 1024 * 1024`, `MAX_FILE_BYTES = 20 * 1024 * 1024`, `MAX_TOTAL_FILE_BYTES = 20 * 1024 * 1024`, `MAX_TOTAL_ATTACHMENT_BYTES = 64 * 1024 * 1024`.
  - `admissionRejection` / `sizeRejection` / `rejectionReason` accept any file type, validate count (`<= 8`), per-item size (`<= 8 MiB` post-encode for inline images; `<= 20 MiB` for files), cumulative file bytes (`<= 20 MiB`), and cumulative total bytes (`<= 64 MiB`).
- **`textareaMarkers.ts` & `attachmentMarkers.ts`:**
  - Generalize `markerText(n, kind = "image")`, add `attachmentMarkerPattern()` + `attachmentMarkerRanges(text)`, extend `AttachmentMarkerRange` with `kind`, and generalize `stripMarker`, `stripMarkerAt`, `validMarkerRanges`, `reconcileMarkerRanges`, `adoptedMarkerRanges`, and `translateAttachmentMarkers` to handle both `"image"` and `"file"` without breaking `markerPattern()`'s `match[1]` contract.
- **`composerInput.ts`, `state/mutation/records.ts`, `state/mutation/dispatcher.ts`, `composerRecovery.ts` (Dehydrated Outbox, Content Digest, Pre-Attempt Hydration, and Direct-Send Hydration):**
  - Extend `InputAttachment` and `MutationAttachmentRef` with `kind?: AttachmentKind` (default `"image"`), `size?: number`, and deterministic `contentSha?: string` (lowercase hex SHA-256 of the attachment's bytes, computed once at ingest/enqueue via Web Crypto `crypto.subtle.digest` on web and `expo-crypto` / native SHA-256 on iOS).
  - `buildDehydratedInput` (used when persisting `MutationIntent.payload`, `optimisticDisplay`, and `originalWirePayload`) stores **metadata-only attachment placeholders** (`{ type: "image"|"file", name, mediaType, metadata: { marker, attachmentRefId, contentSha, size } }` with `data` omitted) so neither IndexedDB JSON records nor iOS SQLite rows ever duplicate multi-megabyte base64 strings.
  - **`sameJsonShape` and `sameRecoveryComposition` (`mutationOutboxIndexedDB.ts:104-132, 2234-2262`):** Exclude ephemeral `presentationId` / `attachmentRefId` from equality comparisons and compare `(type, marker, name, mediaType, size, contentSha)` instead. Unedited delivery-uncertain resends inherit `clientMutationId` reliably (zero duplicate turns), while replacing a file with different bytes of the same name produces a different `contentSha` and mints a fresh `clientMutationId` (zero `PayloadHash` mismatch loops).
  - **Pre-`markAttempted` wire hydration (`MutationDispatcher.#drainTarget`, `dispatcher.ts:322-328`):** Call `hydratePayload(current)` **BEFORE** `markAttempted(current.clientMutationId)`:
    - `hydratePayload` enforces the `<= 8` / `<= 20 MiB` file / `<= 64 MiB` total fail-closed caps, reads bytes from the host store (`Blob` on web, `localUri` on iOS), base64-encodes them, populates `item.data`, and **strips all client-only placeholder keys** (`attachmentRefId`, `contentSha`, `size`) so the wire `InputItem` carries only allowed keys (`metadata: { marker }`). Older persisted records that already carry inline `data` inside `payload.input` pass through transparently.
    - On permanent hydration failures (missing file under `${Paths.document}/draft-attachments/`, missing/unreadable IndexedDB `Blob`, missing `attachmentRefId`, or cap violation), compute `wireDeliveryUncertain = current.attempted !== false || effectiveWireId(current) !== current.clientMutationId` (passing `false` ONLY for never-attempted fresh rows, preserving `originalWirePayload`/`originalWireAttachments` freeze when an earlier attempt may have reached the wire), call `transferToRecovery(current.clientMutationId, "rejected", reason, { wireDeliveryUncertain })`, and return `"advance"` so the user keeps their prose with an actionable error and the session's FIFO outbox never deadlocks.
    - On transient local I/O errors, leave `attempted` unmarked and return `"stop"` so Stop cancellation remains available and retries stay clean.
    - Also invoke `hydratePayload` inside `reconcileAcceptedCopiesNow`'s legacy older-hub fallback branch (for image records).
  - **Direct-send & `thread/start` wire hydration (`hydrateIntentPayload` / `hydrateAttachmentsForWire`):** Every wire-dispatch call outside `MutationDispatcher` MUST call the same async hydration + client-key-stripping boundary before `client.request`:
    1. Web direct-send fallback `dispatchMutationDirectly` (`cmd/evener-hub/frontend/src/stores/threads.ts:5571`, triggered in private browsing or on IndexedDB `QuotaExceededError`)
    2. iOS direct-send fallback `NativeMutationRuntime.#sendDirectly` (`mobile-native/src/nativeMutationRuntime.ts:894`)
    3. Web `thread/start` (`cmd/evener-hub/frontend/src/panes/spawn/startThread.ts:52` / `Spawn.tsx:2302`)
    4. iOS `thread/start` (`mobile-native/src/newSession.ts:446` `submit()`)
  - **Synchronous `recoverMutationComposition` (`composerRecovery.ts:73`):** Keep `recoverMutationComposition` strictly synchronous! Return attachment references/descriptors (carrying host `Blob` on web, `localUri` on iOS, or legacy inline `data` from pre-upgrade records) straight into composer state without eager base64 conversion, keeping synchronous web `useComposerActions.ts` effects and synchronous iOS SQLite `draftDocument.ts` transactions intact.
- **DOM-free pending display, cache safety, history merge tables, `FileReference`, and transcript cache validators:**
  - `state/mutation/pendingMessages.ts` (`inputContent`):
    - Stay strictly DOM-free! Accept an optional host callback `resolveAttachmentPreviewUrl?: (attachment: A) => string | undefined` in `PendingMessagesInput` (returning `localUri` on iOS, and on web a `presentationId`-cached `URL.createObjectURL(blob)` whose cache revokes object URLs when records leave outbox/optimistic/recovery).
    - **Replace the module-global `inputContentCache` WeakMap (`:164-193`)** with a per-`projectPendingMessages`-call local `Map` (or cache only pure inline-data inputs while resolving dehydrated attachments outside the global cache) so callers without a preview resolver or revoked object URLs never poison cached preview URLs.
    - Pass `familyRecord(baseFamily)?.attachments` into `inputContent`, and when daemon-supplied `pending?.input` (`EvenerThread.PendingMutations`, where `Data` is stripped and `InputItem` has no `size`) shadows local `familyInput(baseFamily)` at `:352, 404`, enrich daemon `file` (and dehydrated `image`) items from matching local `record.attachments` (by `marker` / index) so file byte sizes and preview URLs persist across daemon acknowledgement.
    - Record `fileCount` alongside `imageCount` on `ConsumedQueueEntry` (`pendingMessages.ts:137-148, 1008-1034`).
  - `state/mutation/pendingEntries.ts` (`queueEntryAt`) & `PendingMessage`: project `fileCount` from `QueueState.fileCounts` alongside `imageCount`.
  - `fileReferences.ts`: extend `FileReference.root` to `"artifacts" | "scratch" | "attached"` and add optional `forceFile?: boolean` (for >8 MiB attached images).
  - `model.ts`, `reducer.ts`, **and TypeScript history merge/omission tables**:
    - Add `ItemFile` (`{ name, mediaType?, size, sha?, path?, marker? }`) and `files?: ItemFile[]` on `ItemModel`.
    - Add `"files"` alongside `"images"` in `ITEM_OMISSION_TOLERANT_FIELDS` (`transcriptHistory.ts:132`), `itemNullishMergedFields` (`transcriptItems.ts:280`), and `mergePageItem` (`turnHistoryMerge.ts:451`: `files: newer.files ?? older.files`) so bounded-read elisions (`transcriptWindowBodylessItem`) never erase cached `item.files` and `itemIsIdentityOnly` stays accurate.
  - `transcriptValidators.ts` (`ITEM_MODEL_KEYS`, `validItem`, `validWireItem`, `validQueue`): allow `files` (`ItemFile[]` / `AttachedFile[]`) and `fileCounts` (`number[]`) so cached transcripts with file attachments never fail validation and get discarded on reload.

---

### 6. Web UI (`cmd/evener-hub/frontend/src`)

Both `Composer` (`panes/session/composer/Composer.tsx`) and `Spawn` (`panes/spawn/Spawn.tsx`) share the exact same attachment pipeline and tiles.

- **Attach controls, Dropzone, and Clipboard:**
  - Generalize `AttachImageControl.tsx` -> `AttachControl.tsx` (paperclip icon, tooltip `"Attach files"`).
  - Hidden `<input type="file" multiple>` has no `accept` restriction for general file picking.
  - On desktop and iOS Safari: one click opens the OS file/photo picker directly (iOS Safari natively shows Photo Library, Take Photo, and Choose Files when `accept` is omitted). On Android Chrome (`pickerLacksCamera()`): `Menu` offers `"Choose files"`, `"Choose images"`, and `"Take photo"`.
  - `Dropzone` passes all dropped `File` objects to `attachments.ingestFiles`.
  - Generalize `imageFilesFromClipboard` -> `filesFromClipboard`: extracts all `item.kind === "file"` items (pasted screenshots and copied files from Finder/Explorer), never calling `preventDefault()` so accompanying pasted text still lands in the editor.
- **Ingestion (`useAttachments.ts`):**
  - Synchronously validates count + byte caps, assigns the next monotonic marker, classifies candidate `kind: "image"` (raster image <= 25 MiB source) vs `kind: "file"`, splices `[image N]` or `[file N]` into `SkillEditor`, and renders a pending tile immediately.
  - Async settle: `kind: "image"` runs `reencodeToPng` (which rejects on `!ctx` or >16 Mpx) and computes `contentSha` + stores the resulting `Blob` (falling back to raw `kind: "file"` + updating `[image N]` -> `[file N]` if decode fails or encoded size > 8 MiB while raw size <= 20 MiB); `kind: "file"` computes `contentSha` and retains the raw `Blob`/`File` (converting to base64 only at wire dispatch via `hydratePayload` / `hydrateAttachmentsForWire`).
  - `hasPending` blocks submit until every staged attachment settles.
- **Tiles (`AttachmentTile.tsx`):**
  - Preserves the single outer DOM shell and trailing `IconButton` remove control invariant.
  - `kind === "image"`: existing thumbnail (from `URL.createObjectURL(blob)` or legacy `data:` URL, cleanly revoked on unmount), dimensions overlay, and `ZoomableMedia` + `Dialog` lightbox.
  - `kind === "file"`: compact file tile inside the same box displaying uppercase extension badge (e.g. `PDF`, `CSV`, `ZIP`), truncated filename, formatted byte size, and a subtle pending state while settling.
- **ProseMirror, IndexedDB Outbox, `originalWireAttachments`, Recovery Merge Caps, `promoteQueuedAsSteer`, Queued Edit Guards, and Capability Gating:**
  - `skillDocument.ts`: `stagedAnchor` and `stagedImage` marks store `{ marker, kind }` (defaulting to `"image"` on older persisted drafts); keep `adoptedAttachmentRanges` kind-qualified.
  - `sourceState.ts:909-920` (`activateRecovery`) and `useComposerActions.ts` (`submit`): enforce `<= 8` items, `<= 20 MiB` cumulative file bytes, and `<= 64 MiB` total bytes on recovery merges and before submit (refusing over-cap merges cleanly with a toast/notice while keeping the draft and recovery intact).
  - `mutationOutboxIndexedDB.ts`:
    - Bump `DATABASE_VERSION` cleanly (preserving cross-tab version-change handling) and store each attachment's binary `Blob` + `contentSha` once in `record.attachments` with dehydrated `payload` / `optimisticDisplay` / `originalWirePayload`.
    - **Freeze `originalWireAttachments?: MutationAttachment[]` beside `originalWirePayload`** inside `transferToRecovery` (`:1724, 1784`), leave `originalWireAttachments` immutable during `updateRecoveryInput` (`:1963-1991`), and have `retainedDisplaySource` (`:88-99`) return `attachments: recovery.originalWireAttachments ?? []` so editing/removing attachments in a delivery-uncertain recovery draft never destroys the original `Blob`s needed if the original in-flight RPC settles.
    - Maintain a `presentationId`-keyed preview object-URL cache revoked when records retire from outbox/optimistic/recovery. Hydrate base64 from `Blob` only inside `hydratePayload` / `hydrateIntentPayload` (including `dispatchMutationDirectly` at `stores/threads.ts:5571` and `startThread.ts:52`).
  - **Queued Edit guards (BOTH surfaces) & `promoteQueuedAsSteer` callers:**
    - Update `PendingRowStack.tsx:670-715`: guard Edit on `carriesAttachments = queueEntry.imageCount > 0 || queueEntry.fileCount > 0 || mergedRow.imageCount > 0 || mergedRow.fileCount > 0` (matching `usePendingMessageActions.ts:412`'s `row.imageCount === 0 && row.fileCount === 0`).
    - Update BOTH promote callers (`PendingRowStack.tsx:361, 695` `handlePromote` and `usePendingMessageActions.ts:156` `handleSteerNow`), `promoteQueuedAsSteer` (`stores/threads.ts:491, 9263-9295`), and `ConsumedQueueEntry` (`stores/threads.ts:8094`) to pass/preserve `fileCount`, `files` descriptors, and local `MutationAttachment[]` (`Blob` refs), emitting dehydrated image/file placeholders rather than slicing `;base64,` out of `image.src`.
  - `submitProtocol.ts`: add `"file-unsupported"` to `SelectionRefusal`, gating `kind === "file"` fail-closed on `capabilities?.fileInput === true` in `Composer` and on `initialize.features.fileInput === true && harnessesHostSettled === submittedSource && selectedHarness?.fileInput === true` in `Spawn`.
- **Transcript (`UserMessageItem.tsx`, `FileAttachmentList.tsx`, `openDoc.ts`, and `DocPane.tsx`):**
  - Render a compact `FileAttachmentList` chip strip inside `UserMessageView` (below text, beside `ImageGallery`) for `item.files`.
  - **Opening & restoring chips across local AND remote sessions (`[Author call]`):** Keep `EvenerThread.ScratchDir` local-only (preserving `TestThreadReadLeavesRemoteArtifactsDirUnset`).
    - In `cmd/evener-hub/frontend/src/panes/doc/openDoc.ts`: extend `DocParams` and `isRequestedDocument` with `root?: "artifacts" | "scratch" | "attached"`, `attachedTarget?: string`, and `forceFile?: boolean`. When `request.reference.root === "attached"`, validate that `request.reference.readTarget` is a normalized absolute path and keep `request.reference` directly **without calling `bindFilePath(path, cwd)`** (which rejects scratch paths outside `cwd`). Compute `kind: request.reference.forceFile ? "file" : isImagePath(reference.path) ? "image" : "file"`.
    - In `cmd/evener-hub/frontend/src/panes/doc/DocPane.tsx:166-219`: add `else if (params.root === "attached" && params.attachedTarget)` restoring `{ path: params.path, cwd: "", readTarget: params.attachedTarget, provenance: "absolute", root: "attached", ...(params.forceFile ? { forceFile: true } : {}) }`, and exclude `params.root === "attached"` from `targetRejected`'s `scratchTarget` check so workspace reload restores attached-file panes cleanly.
    - In `useDocumentRead.ts`: honor `reference.forceFile` (`file.size > 8 MiB`) so >8 MiB image chips route through `DocFileView` / `/doc/file` with the Download action instead of hitting `/doc/image`'s 8 MiB 404 cap.
  - In `DocPane.tsx`: add a `"Download"` `Button` on binary/truncated files (and header action on local sessions) pointing to `/doc/file?session=<id>&path=<path>&format=download`. (Remote sessions keep `DocPane`'s 512 KiB preview without claiming full download where `/doc/file` refuses remote downloads.)

---

### 7. iOS Native (`mobile-native`)

- **Document Picker Dependency:**
  - Add `expo-document-picker` (pinned to the Expo SDK 58 version matching `mobile-native/package.json`) and update `mobile-native/ios/Podfile.lock` so `make check-podfile-lock` passes.
  - Add `mobile-native/src/nativeFilePicker.ts` wrapping `DocumentPicker.getDocumentAsync({ multiple: true, copyToCacheDirectory: true })`.
- **File-Backed Local Storage & Cross-DB Reference-Counted Cleanup (No SQLite Text or Blob Columns for File Bytes):**
  - Store staged attachment bytes as real files under `${Paths.document}/draft-attachments/<id>` via `expo-file-system` (persistent Documents directory, avoiding OS-evictable Caches so offline outbox entries and drafts survive backgrounding).
  - SQLite (`evener-drafts.db`: `draftRepository.ts`, `creationDraftRepository.ts`; and `evener-mutations.db`: `mutationOutboxStorage.ts`) stores **only lightweight JSON metadata** (`id`, `kind`, `marker`, `name`, `mediaType`, `size`, `contentSha`, `localUri`) and dehydrated outbox `payload` / `optimisticDisplay` records — never multi-megabyte `TEXT` or `BLOB` columns.
  - Keep existing `draft_images` rows and pre-upgrade inline outbox records readable on upgrade so in-progress drafts survive app updates without data loss.
  - Read base64 bytes from `localUri` on demand only at wire dispatch (`hydratePayload` pre-`markAttempted`, `reconcileAcceptedCopiesNow`'s legacy older-hub image fallback, `NativeMutationRuntime.#sendDirectly` at `nativeMutationRuntime.ts:894`, and `newSession.ts:446` `submit()`).
  - **Safe two-DB cleanup & startup orphan sweep:** Never delete a file under `${Paths.document}/draft-attachments/` on draft clear or single-table outbox transitions without verifying it is unreferenced across **both** SQLite databases:
    1. `evener-drafts.db`: `drafts` (`images`, `unconfirmedImages`, and `parkedCompositions`) + `creation_drafts`.
    2. `evener-mutations.db`: all three mutation tables (`mutation_outbox`, `mutation_optimistic`, and `mutation_recovery`).
    Run the startup orphan sweep against the exact union of those six live reference sets across both DBs so live recovery, optimistic, parked, or unconfirmed attachments are never prematurely deleted.
- **Composer, New Session UI, Attachment-Aware Rejected Recovery, Merge/Submit Caps, Queue Edit Guards, and Slash Commands (`Composer.tsx`, `NewSessionForm.tsx`, `ImageAttachments.tsx`, `draftDocument.ts`, `MutationRecoveryPanel.tsx`, `ghosts.ts`, `screens.tsx`, `composerCommand.ts`):**
  - Add **"Files"** to the `+` ActionSheet in `Composer.tsx` (alongside "Photo library", "Camera", "Commands and skills") and as an attach option in `NewSessionForm.tsx`.
  - Generalize `ImageSelection` / `DraftImage` -> `AttachmentSelection` / `DraftAttachment` (`kind: "image" | "file"`, `marker`, `name`, `mediaType`, `size`, `contentSha`, `localUri`). Picking a raster image (up to `MAX_IMAGE_SOURCE_BYTES = 25 MiB`) via Files or Photo Library runs it through `nativeImagePicker.encode` (preserving 48MP HEIC/JPEG scaling to <= 8 MiB inline vision), falling back to raw `kind: "file"` when decode fails or post-encode bytes exceed 8 MiB and raw size is <= 20 MiB.
  - Enforce `<= 8` items, `<= 20 MiB` cumulative file bytes, and `<= 64 MiB` total bytes on recovery merges (`draftDocument.ts:377, 792`), `addImage`/`addAttachment` (`draftDocument.ts:417`, `newSession.ts:244`), and submit boundaries.
  - **Attachment-aware `"rejected"` recovery (`MutationRecoveryPanel.tsx:73-140`, `ghosts.ts:312-331`, `screens.tsx:3250-3259`, `draftDocument.ts`):** Generalize `isImageInputItem` -> `isAttachmentInputItem` (`"image" | "file"`). Enable `recordOffersRestore` for `"rejected"` attachment-bearing records (covering both server-rejected file/image turns and permanent `hydratePayload` failures where the user must be able to recover their prose + any surviving attachments instead of being stranded as Discard-only). Wire recovery `"edit"` in `screens.tsx:3254-3258` through an attachment-preserving `DraftDocument` restore/merge method (sharing `recoverMutationComposition` + `mergeComposerCompositions` with `appendEditedRecovery`, enforcing count/byte caps, and cleanly dropping/flagging missing local files while preserving prose and intact attachments).
  - Extend `ImageAttachments.tsx` to render file tiles (document SF Symbol icon, extension/name, formatted size, `[file N]` caption, `xmark` remove button) in the same horizontal strip as image thumbnails.
  - Gate `kind === "file"` fail-closed on `capabilities.fileInput === true` (retained by `extractCapabilities` in `conversation.ts`) in `Composer`, and in `NewSessionForm`'s `startGate.ts` require `initialize.features.fileInput === true` unconditionally (plus `reach === "connected" && hostRow?.fileInput === true` for remote hosts, holding quietly in `busy` while `hostRows === null` / `reach === "pending"`).
  - **Daemon-queue Edit guard (`ghosts.ts:287`, `screens.tsx:3335`):** Add explicit `imageCount === 0 && fileCount === 0` checks (via `queueEntryAt(queue, index)`) in BOTH `queueGhosts` (omitting `"edit"` from the action menu when attachments exist) and `queuedGhostAction` `"edit"` (refusing to cancel/overwrite when attachments exist).
  - **Builtin slash commands (`composerCommand.ts:114, 150`, `goalCommand.ts:6-7`):** Pass total attachment count (`images + files`) into `composerCommand` and `goalObjective` so attaching a file suppresses builtin slash commands rather than silently discarding the file.
- **Native Transcript & `Reader` Pipeline (`projectedRows.ts`, `screens.tsx`, `TranscriptFiles.tsx`, `useDocument.ts`, `hubDocument.ts`, `documentSource.ts`, `location.ts`, `documentMemory.ts`):**
  - Project `ItemModel.files` onto user and steering `MobileTimelineItem` rows.
  - Render clickable file chips below user message text (beside `TranscriptImages`).
  - Preserve `FileReference.root` (`"attached"`), optional empty `cwd` for `"attached"`, and `FileReference.forceFile` (`file.size > 8 MiB`) across the ENTIRE native Reader persistence and loading chain: `useDocument.ts` (`capturedReference` + `identity`) -> `hubDocument.ts` (`readHubDocument`) -> `documentSource.ts` (`loadDocument`, bypassing `documentKind(path) === "Image"` when `forceFile` is true so >8 MiB image chips open the binary/download view via `/doc/file?format=download` instead of 404ing on `/doc/image`) -> `location.ts:33-44` (`fileReference` app-relaunch restore) -> `documentMemory.ts:20, 158-196` (`DocumentKey.root` and `parseTrail` Board "Continue reading" trail).
- **iOS Share Extension (`ShareViewController.swift`, `sharePayload.ts`, `appGroupSharePort.ts`, `shareIntake.ts`, `placeShare.ts`, `ShareTargetSheet.tsx`, `openForm.ts`):**
  - Extend `ShareViewController.swift` (and its target activation rules) to accept shared files and images (`UTType.fileURL`, `UTType.image`, `UTType.pdf`, `UTType.data`) in addition to plain text and web URLs.
  - **Correct Apple UTI precedence, regular-file check, duplicate names, and ~120 MB jetsam limit:**
    - **NEVER match `UTType.data` ahead of `UTType.plainText` or `UTType.url`** (both conform to `UTType.data` in Apple's UTI graph). Check in this exact order:
      1. `UTType.fileURL` FIRST (matches Files/Mail/AirDrop files including `.txt`/`.csv`/`.json`/`.log`, while inline text and Safari web links do not conform to `UTType.fileURL`), followed by explicit non-text/non-URL media and document UTIs (`UTType.image`, `UTType.pdf`, `UTType.audiovisualContent`, `UTType.archive`, `UTType.spreadsheet`, `UTType.presentation`).
      2. `UTType.url` SECOND (inspect scheme: route `file://` URLs to the file copy path and `http(s)://` web URLs to inline text).
      3. `UTType.plainText` THIRD (inline draft prose).
      4. Generic `UTType.data` **ONLY LAST** (fallback for opaque binary providers that did not match `fileURL`, `url`, or `plainText`).
    - For file branches, use `provider.loadFileRepresentation(forTypeIdentifier:)`, check `URLResourceValues.isRegularFile == true` and `fileSize` against 20 MiB file / 8-item caps BEFORE copying, and stream directly to `<AppGroupContainer>/share-files/<shareId>/<idx>-<sanitizedFilename>` via `FileManager.copyItem` (index prefix prevents `NSFileWriteFileExistsError` on duplicate basenames). Record metadata in `share-<shareId>.json` (`files: [{ relPath, name, mediaType, size }]`).
  - Update `prunePendingShares`, `SharePort`, `appGroupSharePort.ts`, `completeShare`, and `shareIntake.advance` with binary file copy/move and recursive directory removal so completing, advancing, or pruning a share deletes **both** `share-<shareId>.json` and `share-files/<shareId>/`.
  - Relax `parseSharePayload` (`sharePayload.ts:48`) to accept payloads with non-empty `files` even when `text` is empty, make placement async in `placeShare.ts` / `ShareTargetSheet.tsx`, and render a file-name/count preview header in `ShareTargetSheet` when `item.text` is empty.
  - **`[Author call]` Transactional, re-entrancy-locked placement inside `ShareTargetSheet` (BOTH `openSession` and `startNew`):**
    1. Guard `ShareTargetSheet` with a single in-flight `placing` lock that disables all target rows while an async copy/commit runs (preventing double-tap or cross-target races).
    2. **Pre-checks BEFORE mutating any store state:**
       - For `startNew()`: ensure `storageLoaded` (calling `retryStorage()` once if unloaded), check `!storageError`, `!submitting`, and `!startMayRepeat()` (never silently clearing an unconfirmed creation's duplicate-start hold); check share-ID idempotency BEFORE checking count/byte caps.
       - For `openSession()`: check `!submitting && record.unconfirmed === null` on the target `DraftDocument` (so shares never mutate a draft mid-submit or under an unconfirmed send), and check count/byte caps.
       - On any pre-check failure, show an inline error in `ShareTargetSheet` and keep the App Group share intact.
    3. **Copy files BEFORE mutating store state:** Copy `share.files` into `${Paths.document}/draft-attachments/` under an unmount cancellation token; if cancelled or copying fails, immediately unlink the newly copied files without touching `creationStore` or `DraftDocument`.
    4. **Single transactional `placeShare(...)` commit with rollback:** Add an explicit `placeShare(...)` method on BOTH `NewSessionStore` (using `withoutSaving` + one `storage().write(hubId, nextDraft)` inside `try/catch`) and `DraftDocument` (using `persist(..., false)`, NOT `retainOnFailure: true`):
       - Build the candidate draft in memory (for `startNew()`, evaluating `wasEmpty = !cwd.trim() && !prompt.trim() && attachments.length === 0` first and folding `launchMemory(hubId).lastSetup()` into the candidate draft when `wasEmpty`, or setting `preferRecentProject = true` when `wasEmpty && !lastSetup`).
       - Write SQLite once inside a savepoint. Only if SQLite succeeds, commit in-memory Zustand/`DraftDocument` state, call `onPlaced(item)` (deleting `share-<id>.json` and `share-files/<id>/`), and navigate (`navigation.replace("NewSession", { hubId, hubName, ...(preferRecentProject ? { preferRecentProject: true } : {}) })` or `navigation.replace("Conversation", ...)`).
       - If SQLite throws, **roll back completely**: leave in-memory store state untouched, unlink the newly copied `${Paths.document}/draft-attachments/` files, show an inline error, and keep the App Group share intact for clean retry or target switching.

---

### 8. Iterative Delivery Slices

| Slice | Scope | Deliverable & Verification |
|---|---|---|
| **Slice 1: Backend, Protocol & Transport** | `appwire`, `agent`, `server`, `internal/apptranscript`, `internal/transcriptindex`, `internal/apphistory`, `cmd/evener-hub`, evergreen Go/protocol docs | `type: "file"` (20 MiB per file / 20 MiB cumulative files / 64 MiB combined total / 8 items), `AttachedFile`, `CloneThreadItem`, bounded paging (`app_item_page_fit.go`), `FileInput` capability (thread + `FeatureSet` + `HarnessDescriptor` + `HostRow` + `remote_hub_refs.go` + `gateSkillInputOnClient`), `evener/mutation/status` (per-host `ConcurrentRequest` + live + cold-daemon fallback), 256 KiB chunked Go WS writes via `conn.Writer` + shared-write SSH `StreamTransport` wrapper in `sshconn.Manager.attach` (non-`context` transport-loss errors), `EnsureSessionScratch` (direct named `OpenSessionScratch` without `unsandboxedScratchFailed` latch or disposable fallback, outside `s.clientMutations.mu`), `$EVENER_SCRATCH_DIR/uploads/` unified materialization (`os.CreateTemp` + `os.Link` promotion + `WithSessionScratch` in `fileToolsCanRead`), post-normalization canonical-hash admission journal + `InFlight` takeover safety + `drainAsSteer`/`promoteQueuedAsSteer` `Files` propagation + `agent/doctor/mutations.go` mirror structs + missing-file `TurnFailure` across `turn/start`, `turn/queue`, and `turn/steer`, `schema.Turn.Files`, `ThreadItem.Files`, `UserFacingTextForTurn` (all 4 callers), `QueueState.FileCounts`, `<system-notification>` manifest + system prompt update. Verified via Go unit/integration tests with scripted LLM provider across `off`, `read-only`, `workspace-write`, and `restricted` sandboxes, remote SSH forwarding & disconnect-isolation tests, crash-recovery / `InFlight` takeover / missing-file tests (`start`, `queue`, `steer`), chunked-WS tests, `agent/doctor` snapshot validation tests, and `/doc/file` scratch serving tests. |
| **Slice 2: Shared TS, Dehydrated Outbox & Web UI** | `appwire-client/typescript`, `cmd/evener-hub/frontend`, evergreen web/product docs | Unified limits/markers (`attachmentMarkerPattern`, kind-qualified ranges)/input/sync recovery in `@evener/appwire-client`, `contentSha`-based `sameJsonShape` + `sameRecoveryComposition`, dehydrated outbox + pre-`markAttempted` `hydratePayload` (preserving `wireDeliveryUncertain` provenance + fail-closed caps) + direct-send (`dispatchMutationDirectly`) & `startThread` wire hydration + `originalWireAttachments` freeze + `evener/mutation/status` reconnect check + hydrated legacy fallback, DOM-free `pendingMessages` (per-call cache, preview-URL callback, daemon `pending.input` local-attachment enrichment, `ConsumedQueueEntry.fileCount`) + `promoteQueuedAsSteer` & both promote callers updated, `FileReference` `root: "attached"` + `forceFile`, `ITEM_OMISSION_TOLERANT_FIELDS` / `itemNullishMergedFields` / `mergePageItem` + `transcriptValidators` (`ITEM_MODEL_KEYS`/`validWireItem`/`validQueue`), 60s upload RPC timeout, `encodePng.ts` null-context/16Mpx rejection, IndexedDB version bump + `Blob` hydration + object-URL lifecycle cache, web `AttachControl`, `Dropzone`, `clipboard`, `useAttachments`, `AttachmentTile`, `skillDocument`, recovery-merge & submit cap enforcement, fail-closed `Spawn` (controller `features.fileInput` + `evener/harnesses/list`) + `Composer` gating, `PendingRowStack` + `usePendingMessageActions` queued-file guards, `UserMessageItem`, `openDoc.ts` + `DocPane.tsx` `root: "attached"` open/reload + >8 MiB `forceFile` fallback + download affordance. Verified via vitest unit/integration tests, `npm run typecheck`, `make test-web`, `node scripts/ds-audit.mjs`, and browser guard checks. |
| **Slice 3: iOS Native & Share Extension** | `mobile-native` (`package.json`, `Podfile.lock`, `src/`, `targets/share/`) | `expo-document-picker`, file-backed `${Paths.document}/draft-attachments/` storage + two-DB ref-counted cleanup & orphan sweep + dehydrated native outbox + direct-send (`#sendDirectly`) & `newSession.ts` `submit()` wire hydration, `extractCapabilities` `fileInput`, fail-closed `NewSessionForm` (`startGate.ts` controller `features.fileInput` + `reach === "pending"` busy hold + `HostRow.fileInput`) + `Composer` file staging (preserving 25 MiB HEIC scaling) + recovery-merge & submit caps, attachment-aware `"rejected"` recovery (`MutationRecoveryPanel.tsx`/`ghosts.ts`/`screens.tsx`/`draftDocument.ts`), `ghosts.ts`/`screens.tsx` queued-edit guards + `composerCommand.ts` total-attachment guard, `TranscriptFiles` + full `Reader` pipeline (`useDocument`/`hubDocument`/`documentSource`/`location`/`documentMemory`) >8 MiB fallback + download wiring, iOS Share Extension streaming copy (`loadFileRepresentation`, `UTType.fileURL`/media BEFORE `url`/`plainText` BEFORE `UTType.data`, `isRegularFile`, `<idx>-` filenames) + file-only `parseSharePayload` + `share-files` cleanup + re-entrancy-locked transactional `ShareTargetSheet` (`openSession` & `startNew` `placeShare` with SQLite rollback and `lastSetup`/`preferRecentProject`). Verified via `make test-native`, `make check-podfile-lock`, Swift/TS unit tests, and iOS build qualification. |

---

### 9. Product Documentation Updates

Update in the same changes as the code (`AGENTS.md` evergreen doc contract):
- `docs/product/subsystems.md` (S02, S03, S05, S09, S10, S11, S13 rows for unified composer attachments, dehydrated outbox, `evener/mutation/status`, and `$EVENER_SCRATCH_DIR/uploads/`).
- `docs/product/session-input.md` (document file input normalization, admission-time scratch materialization, missing-file failure semantics, and model manifest format).
- `docs/appwire-protocol.md` (regenerated via `make generate`).

---

### 10. What's Left to the Builder

- Exact SVG glyph / extension badge styling inside `AttachmentTile` and `FileAttachmentList` (using existing `var(--token)` palette and `src/widgets/` primitives).
- Exact human-readable byte formatting helper (reusing `formatDocBytes` on web and an equivalent shared helper in `@evener/appwire-client`).
- Exact SQLite table schema details for file metadata (`draft_attachments` sibling table vs extending `draft_image_sets` JSON), provided multi-megabyte bytes live exclusively in `${Paths.document}/draft-attachments/` and older `draft_images` rows remain readable.
- Exact UI toast/error copy wording (following `docs/developing-evener/testing.md` "Copy Is Not a Test Oracle": tests assert behavior, not prose strings).
- Internal Go helper decomposition inside `agent/attachment_persist.go` and `agent/session_client_mutation*.go`, and keeping `agent/image_persist_test.go` assertions aligned with `$EVENER_SCRATCH_DIR/uploads/`.
