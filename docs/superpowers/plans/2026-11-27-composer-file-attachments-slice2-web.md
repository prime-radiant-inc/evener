# Composer File Attachments — Slice 2 (Shared TS Client, Dehydrated Outbox & Web UI) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Enable unified arbitrary file attachments (up to 20 MiB per file / 20 MiB cumulative files / 8 items / 64 MiB combined) across `@evener/appwire-client` and the web hub UI (`Composer` and `/new` `Spawn`), with dehydrated outbox persistence, ID-only reconnect reconciliation, inline `[image N]` / `[file N]` markers, fail-closed capability gating, and clickable transcript file chips that open in `DocPane` with download support.

**Architecture:** Extend `@evener/appwire-client` with unified attachment limits, kind-qualified markers (`[image N]` / `[file N]`), dehydrated input builders, `ItemModel.files` + history merge preservation, `FileReference` `root: "attached"` + `forceFile`, pre-`markAttempted` wire hydration + `evener/mutation/status` reconnect settlement in `MutationDispatcher`, and DOM-free pending-message projection with preview URL callbacks. On web (`cmd/evener-hub/frontend`), store attachment `Blob`s once in IndexedDB (`DATABASE_VERSION = 6`) with frozen `originalWireAttachments`, hydrate base64 only at wire dispatch (outbox, direct-send fallback, `startThread`), unify `AttachControl` / `ImagePickerInput` / `Dropzone` / `clipboard` / `useAttachments` / `AttachmentTile` / `skillDocument` across `Composer` and `Spawn`, and render delivered `item.files` in `UserMessageView` opening via `openDocBeside` / `DocPane` with local `/doc/file?format=download`.

**Tech Stack:** TypeScript 6.0.3, React, Zustand, ProseMirror (`skillDocument`), IndexedDB (`MutationOutboxIndexedDB`), Vitest, pinned Biome (`cmd/evener-hub/frontend/node_modules`).

**Spec:** `docs/superpowers/specs/2026-11-27-composer-file-attachments-design.md`

## Global Constraints

- **Exact attachment limits (shared constants):** `MAX_ATTACHMENTS = 8`, `MAX_IMAGE_BYTES = 8 * 1024 * 1024` (keep `MAX_ATTACHMENT_BYTES` alias), `MAX_IMAGE_SOURCE_BYTES = 25 * 1024 * 1024` (keep `MAX_SOURCE_BYTES` alias), `MAX_FILE_BYTES = 20 * 1024 * 1024`, `MAX_TOTAL_FILE_BYTES = 20 * 1024 * 1024`, `MAX_TOTAL_ATTACHMENT_BYTES = 64 * 1024 * 1024`.
- **Upload RPC timeout:** `ATTACHMENT_UPLOAD_TIMEOUT_MS = 60_000` (60s) applied automatically in `AppwireClient.request` for `thread/start`, `turn/start`, `turn/steer`, `turn/queue`, and `turn/drainAsSteer` carrying any `type: "file"` item or > 4 MiB total attachment payload (preserving `thread/start`'s longer 180s `START_REQUEST_TIMEOUT_MS` via `Math.max`).
- **Backward compatibility & version skew:**
  - `markerPattern()` MUST keep returning `/\[image (\d+)\]/g` (capture group 1 = digits); new code uses `attachmentMarkerPattern()` (`/\[(image|file) (\d+)\]/g`) and `attachmentMarkerRanges(text)`.
  - Legacy bare-integer `adoptedImageMarkers?: number[]` stays strictly scoped to `kind === "image"`; kind-qualified `AttachmentMarkerRange[]` (`adoptedImageRanges`) is the authority for `[image N]` and `[file N]` without conflating `[image 1]` and `[file 1]`.
  - Pre-upgrade IndexedDB outbox/recovery records with inline `item.data` inside `payload.input` remain readable, displayable, recoverable, and dispatchable without data loss.
  - `decodeInitializeResponse` (`client.ts`) lists `"fileInput"` and `"mutationStatusV1"` in `FEATURE_OPTIONAL_KEYS` so older hubs omitting them still pass handshake validation.
  - Fail-closed `/new` gating (`Spawn.tsx`): require `client.initializeResult?.features?.fileInput === true && harnessesHostSettled === submittedSource && selectedHarness?.fileInput === true` for both local and remote starts when staging any `kind: "file"` attachment.
- **Dehydrated outbox & zero leaks:**
  - Outbox `payload`, `optimisticDisplay`, and `originalWirePayload` store dehydrated attachment metadata (`data` omitted; `{ marker, attachmentRefId, contentSha, size }` inside `metadata`), while binary `Blob`s live once in `record.attachments` (and frozen `originalWireAttachments` during delivery-uncertain recovery).
  - `hydratePayload` runs BEFORE `markAttempted` in `MutationDispatcher.#drainTarget`, enforces `<= 8` / `<= 20 MiB` file / `<= 64 MiB` total fail-closed caps, populates `item.data`, and strips client-only keys (`attachmentRefId`, `contentSha`, `size`) so the wire `InputItem` carries only `metadata: { marker }`.
  - Direct-send (`dispatchMutationDirectly`) and `startThread` run the exact same hydration + client-key stripping before `client.request`.
  - `recoverMutationComposition` stays strictly synchronous.
  - `pendingMessages.ts` stays strictly DOM-free (no `URL.createObjectURL` inside `@evener/appwire-client`); preview URLs enter via `resolveAttachmentPreviewUrl` callback and use a per-call cache rather than the module-global `WeakMap`.
- **Web design system (`docs/developing-evener/design-system.md`):**
  - ZERO new widgets and ZERO new props on `src/widgets/*`. Compose strictly from existing barrel exports (`src/widgets/index.ts`).
  - ZERO new raw `<button>`, `<input>`, `<select>`, `<textarea>` outside `src/widgets/` (reuse the one existing hidden `<input>` in `ImagePickerInput.tsx`).
  - ZERO CSS class names matching `scripts/ds-audit.mjs`'s `WIDGET_CONCEPTS` (`chip|badge|pill|btn|button|card|empty|menu|tooltip|switch|toggle|skeleton|kbd|meter`) outside `src/widgets/`, and ZERO literal colors/spacing/radii/sizes outside `var(--token)` variables. `node scripts/ds-audit.mjs` counts must not increase.
  - `AttachmentTile.tsx` keeps ONE `<ImageThumbnail>` outer shell and trailing remove `<IconButton>` across pending, settled image, and file states (including image-to-file fallback) so keyboard focus never drops.
- **Testing & tooling (`AGENTS.md`, `docs/developing-evener/testing.md`):**
  - Never assert on copy/prose strings; assert on behavior, roles, data attributes, and structured payloads.
  - Run Biome ONLY from `cmd/evener-hub/frontend` (`npx biome check --write <paths>`), NEVER from repo root. Run `npm run typecheck` in `cmd/evener-hub/frontend` and `make test-api-package` from repo root.

## Review Focus

1. **Image-to-file fallback focus & marker rewrite:** A raster image > 8 MiB post-encode (or un-decodable / > 16 Mpx canvas) that starts staged as pending `[image 2]` and settles as `kind: "file"` up to 20 MiB must rewrite `[image 2]` -> `[file 2]` in editor state without corrupting adjacent prose, keep the same DOM tile/remove-button identity so keyboard focus stays intact, and reject cleanly if the fallback would push cumulative file bytes over 20 MiB. (Pinned by Task 5 `useAttachments.test.ts` + `AttachmentTile` test.)
2. **Permanent hydration failure provenance & non-deadlocking FIFO:** When a never-attempted outbox row fails hydration permanently (missing `Blob` or over-cap payload), it transitions to `"rejected"` recovery with `wireDeliveryUncertain: false`, preserves prose, and advances the FIFO to the next queued row; when an already-attempted or wire-inherited row fails hydration permanently, `wireDeliveryUncertain` stays `true` so `originalWirePayload`/`originalWireAttachments` remain frozen. (Pinned by Task 3 `dispatcher.test.ts` + Task 4 `mutationOutboxIndexedDB` tests.)
3. **Editing a delivery-uncertain recovery draft with attachments:** Removing or replacing an attachment in a delivery-uncertain recovery draft must leave `originalWireAttachments` immutable so `retainedDisplaySource` still resolves original `Blob`s if the earlier RPC settles, while replacing a file with different bytes under the same filename yields a different `contentSha` and mints a fresh `clientMutationId` (no `PayloadHash` mismatch loop). (Pinned by Task 4 `mutationOutboxIndexedDB` tests.)
4. **Daemon `PendingMutations` shadowing local attachment metadata:** When a daemon snapshot returns `PendingMutation.input` with `data` stripped and no `size`, `projectPendingMessages` must enrich those items from the local outbox/optimistic record's `attachments` by `marker`/index so preview URLs and file byte sizes do not vanish mid-flight, without poisoning a subsequent call that passes a different `resolveAttachmentPreviewUrl`. (Pinned by Task 3 `pendingMessages.test.ts`.)
5. **Workspace reload of remote attached-file & >8 MiB image `DocPane`s:** Reloading a `DocPane` with `params.root === "attached"` on a remote session (where `thread.scratchDir` is intentionally `undefined`) must restore `bindAttachedFilePath` without triggering `targetRejected`, and an attached > 8 MiB image (`forceFile: true`) must open through `readDocFile` / `DocFileView` instead of 404ing on `/doc/image`, showing a Download button only for `LOCAL_HOST`. (Pinned by Task 7 `openDoc.test.ts`, `DocPane.test.tsx`, `useDocumentRead.test.tsx`.)

---

### Task 1: Shared Attachment Limits, Markers, Composer Input, and Byte Formatting (`@evener/appwire-client`)

**Files:**
- Modify: `appwire-client/typescript/attachmentLimits.ts`, `appwire-client/typescript/attachmentLimits.test.ts`
- Modify: `appwire-client/typescript/textareaMarkers.ts`, `appwire-client/typescript/textareaMarkers.test.ts`
- Modify: `appwire-client/typescript/attachmentMarkers.ts`, `appwire-client/typescript/attachmentMarkers.test.ts`
- Modify: `appwire-client/typescript/composerInput.ts`, `appwire-client/typescript/composerInput.test.ts`
- Modify: `appwire-client/typescript/displayFormat.ts`, `appwire-client/typescript/displayFormat.test.ts`
- Modify: `appwire-client/typescript/index.ts`

**Interfaces:**
- Consumes: `InputItem` from `appwire-client/typescript/types.gen.ts` (already generated in Slice 1 with `type: "file"`, `metadata`, `AttachedFile`).
- Produces (re-exported from `@evener/appwire-client` root `index.ts`):
  - `attachmentLimits.ts`:
    - `export type AttachmentKind = "image" | "file";`
    - `export const MAX_ATTACHMENTS = 8;`
    - `export const MAX_IMAGE_BYTES = 8 * 1024 * 1024;` (and `export const MAX_ATTACHMENT_BYTES = MAX_IMAGE_BYTES;`)
    - `export const MAX_IMAGE_SOURCE_BYTES = 25 * 1024 * 1024;` (and `export const MAX_SOURCE_BYTES = MAX_IMAGE_SOURCE_BYTES;`)
    - `export const MAX_FILE_BYTES = 20 * 1024 * 1024;`
    - `export const MAX_TOTAL_FILE_BYTES = 20 * 1024 * 1024;`
    - `export const MAX_TOTAL_ATTACHMENT_BYTES = 64 * 1024 * 1024;`
    - `export type AttachmentRejection = "notImage" | "tooMany" | "tooLarge" | "totalFileTooLarge" | "totalTooLarge";`
    - `export interface AttachmentBudget { count: number; fileBytes: number; totalBytes: number; }`
    - `export function isRasterImageMediaType(mediaType: string, options?: { includeHeic?: boolean }): boolean`
    - `export function classifyAttachmentKind(file: { type: string; size: number }, options?: { includeHeic?: boolean }): AttachmentKind`
    - `export function checkAttachmentCaps(items: readonly { kind?: AttachmentKind; size: number }[]): AttachmentRejection | undefined`
    - `export function admissionRejection(file: { type: string; size?: number }, reservedCount: number, budget?: { fileBytes?: number; totalBytes?: number }, options?: { includeHeic?: boolean }): AttachmentRejection | undefined`
    - `export function sizeRejection(bytes: number, kind?: AttachmentKind): AttachmentRejection | undefined`
    - `export function rejectionReason(file: RejectableFile, reservedCount: number, budget?: { fileBytes?: number; totalBytes?: number }, options?: { includeHeic?: boolean }): string | undefined`
  - `textareaMarkers.ts`:
    - `export interface AttachmentMarkerRange { kind?: AttachmentKind; marker: number; start: number; end: number; }`
    - `export type ImageMarkerRange = AttachmentMarkerRange;`
    - `export function markerText(n: number, kind?: AttachmentKind): string`
    - `export function markerPattern(): RegExp` (UNCHANGED: `/\[image (\d+)\]/g`)
    - `export function attachmentMarkerPattern(): RegExp` (`/\[(image|file) (\d+)\]/g`)
    - `export function attachmentMarkerRanges(text: string): AttachmentMarkerRange[]`
    - `export function markerRemovalSplice(value: string, n: number, kind?: AttachmentKind): TextSplice | undefined`
    - `export function stripMarker(value: string, cursor: number | undefined, n: number, kind?: AttachmentKind): TextEditWithUnknownCursor`
    - `export function stripMarkerAt(value: string, cursor: number | undefined, range: AttachmentMarkerRange): TextEditWithUnknownCursor`
    - `export function validMarkerRanges(text: string, ranges: readonly AttachmentMarkerRange[] | undefined): AttachmentMarkerRange[]`
    - `export function reconcileMarkerRanges(...)` and `export function adoptedMarkerRanges(...)` (preserving kind; legacy `adopted: readonly number[]` matches ONLY `kind === "image"`).
  - `attachmentMarkers.ts`:
    - `export interface MarkerAttachment { marker: number; kind?: AttachmentKind; name?: string; }`
    - `export function translateAttachmentMarkers(text: string, attachments?: readonly MarkerAttachment[]): string`
  - `composerInput.ts`:
    - `export interface InputAttachment { marker: number; kind?: AttachmentKind; mediaType: string; data?: string; name?: string; size?: number; contentSha?: string; attachmentRefId?: string; }`
    - `export const CLIENT_ATTACHMENT_METADATA_KEYS = ["attachmentRefId", "contentSha", "size"] as const;`
    - `export function buildDehydratedInput(text: string, attachments?: readonly InputAttachment[], skillNames?: readonly string[], commandNames?: readonly string[], mentions?: readonly ComposerMention[]): InputItem[]`
    - `export function buildDehydratedComposerInput(text: string, attachments?: readonly InputAttachment[], skillNames?: readonly string[], commandNames?: readonly string[], mentions?: readonly ComposerMention[]): InputItem[]`
    - `export function stripClientAttachmentMetadata(input: readonly InputItem[]): InputItem[]`
    - `export function inputHasFileItems(input: readonly InputItem[] | undefined): boolean`
    - `export function estimatedInputAttachmentBytes(input: readonly InputItem[] | undefined): number`
  - `displayFormat.ts`:
    - `export function formatBytes(bytes: number): string` (e.g. `0 B`, `512 B`, `1.5 KiB`, `20 MiB`).

- [ ] **Step 1: Write failing tests for unified limits, kind-qualified markers, translation, dehydrated input, metadata stripping, and `formatBytes`**
  - In `attachmentLimits.test.ts`: test non-image acceptance (`application/pdf`, `text/csv`, `image/svg+xml`, `""`, 0-byte files), `isRasterImageMediaType` (with/without `includeHeic`), `classifyAttachmentKind` (raster `<= 25 MiB` -> `"image"`, raster `> 25 MiB` -> `"file"`, SVG -> `"file"`), `checkAttachmentCaps` (count `> 8`, per-file `> 20 MiB`, per-image `> 8 MiB`, cumulative file `> 20 MiB`, cumulative combined `> 64 MiB`, 8 × 8 MiB images allowed), and `admissionRejection` / `rejectionReason` with running budget.
  - In `textareaMarkers.test.ts`: test `markerText(1, "file") === "[file 1]"`, `markerPattern()` still matches ONLY `[image N]` with `match[1]` digits, `attachmentMarkerPattern()` + `attachmentMarkerRanges` parse mixed `[image 1]` and `[file 2]`, `stripMarker`/`stripMarkerAt`/`validMarkerRanges`/`reconcileMarkerRanges` distinguish `[image 1]` from `[file 1]`, and `adoptedMarkerRanges` scopes legacy bare `adopted: [1]` strictly to `[image 1]` while preserving explicit `{ kind: "file", marker: 1, ... }` ranges.
  - In `attachmentMarkers.test.ts`: test `translateAttachmentMarkers` translating mixed `[file 1]` and `[image 2]` to `(attached file 1: old.csv)` and `(attached image 2: chart.png)`, leaving mismatched kind (`[file 2]` when marker 2 is `"image"`) verbatim.
  - In `composerInput.test.ts`: test `buildInput`/`buildComposerInput` for mixed image+file items (setting `metadata: { marker: "N" }` on both), `buildDehydratedInput`/`buildDehydratedComposerInput` omitting `data` while writing `metadata: { marker, attachmentRefId, contentSha, size }`, and `stripClientAttachmentMetadata` removing client-only keys while preserving `marker` (and omitting empty `metadata`).
  - In `displayFormat.test.ts`: test `formatBytes` for 0, `< 1024`, KiB, MiB, GiB, negative/NaN clamping.

- [ ] **Step 2: Run targeted vitest tests to verify they fail**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run ../../../appwire-client/typescript/attachmentLimits.test.ts ../../../appwire-client/typescript/textareaMarkers.test.ts ../../../appwire-client/typescript/attachmentMarkers.test.ts ../../../appwire-client/typescript/composerInput.test.ts ../../../appwire-client/typescript/displayFormat.test.ts`
  - Expected: FAIL (missing new exports / image-only rejection).

- [ ] **Step 3: Implement Task 1 changes across the six files**
  - Keep existing image-only behavior backward compatible where existing tests assert `markerPattern()` or omitted `kind` (default `"image"`). Update any existing test in `attachmentLimits.test.ts` that asserted non-images are rejected (`"notImage"`), because unified attachments now accept non-images up to 20 MiB.
  - In `composerInput.ts`, ensure `buildInput` emits `type: "file"` with trimmed non-empty `name` fallback (`"file"`) and `metadata: { marker: String(attachment.marker) }`, and `buildDehydratedInput` omits `data` completely while placing stringified `marker`, `attachmentRefId`, `contentSha`, and `size` into `metadata`.
  - Re-export all new symbols from `appwire-client/typescript/index.ts`.

- [ ] **Step 4: Run tests, typecheck, Biome, and package build**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write ../../../appwire-client/typescript/attachmentLimits.ts ../../../appwire-client/typescript/attachmentLimits.test.ts ../../../appwire-client/typescript/textareaMarkers.ts ../../../appwire-client/typescript/textareaMarkers.test.ts ../../../appwire-client/typescript/attachmentMarkers.ts ../../../appwire-client/typescript/attachmentMarkers.test.ts ../../../appwire-client/typescript/composerInput.ts ../../../appwire-client/typescript/composerInput.test.ts ../../../appwire-client/typescript/displayFormat.ts ../../../appwire-client/typescript/displayFormat.test.ts ../../../appwire-client/typescript/index.ts && npx vitest run ../../../appwire-client/typescript/attachmentLimits.test.ts ../../../appwire-client/typescript/textareaMarkers.test.ts ../../../appwire-client/typescript/attachmentMarkers.test.ts ../../../appwire-client/typescript/composerInput.test.ts ../../../appwire-client/typescript/displayFormat.test.ts && npm run typecheck`
  - Expected: PASS (0 errors).

- [ ] **Step 5: Commit**
  - Commit only the Task 1 files with message `feat(appwire-client): generalize attachment limits, markers, input builders, and byte formatting`.

---

### Task 2: Shared Client Handshake/Timeouts, Model/History/Validators, `FileReference`, and Sync Recovery (`@evener/appwire-client`)

**Files:**
- Modify: `appwire-client/typescript/client.ts`, `appwire-client/typescript/client.test.ts`
- Modify: `appwire-client/typescript/model.ts`, `appwire-client/typescript/transcriptItems.ts`, `appwire-client/typescript/transcriptHistory.ts`, `appwire-client/typescript/turnHistoryMerge.ts`, `appwire-client/typescript/transcriptValidators.ts`, `appwire-client/typescript/index.ts`
- Modify: `appwire-client/typescript/fileReferences.ts`, `appwire-client/typescript/fileReferences.test.ts`
- Modify: `appwire-client/typescript/state/mutation/records.ts` (add optional `kind`, `size`, `contentSha` to `MutationAttachmentRef` so `composerRecovery.ts` consumes it cleanly)
- Modify: `appwire-client/typescript/composerRecovery.ts`, `appwire-client/typescript/composerRecovery.test.ts`
- Test: `appwire-client/typescript/currentTranscript.test.ts`, `appwire-client/typescript/transcriptHistory.test.ts`, `appwire-client/typescript/turnHistoryMerge.test.ts`

**Interfaces:**
- Consumes: Task 1 exports (`AttachmentKind`, `AttachmentMarkerRange`, `attachmentMarkerPattern`, `attachmentMarkerRanges`, `InputAttachment`, `inputHasFileItems`, `estimatedInputAttachmentBytes`, `MAX_FILE_BYTES`).
- Produces:
  - `client.ts`:
    - `export const ATTACHMENT_UPLOAD_TIMEOUT_MS = 60_000;`
    - `export const ATTACHMENT_UPLOAD_THRESHOLD_BYTES = 4 * 1024 * 1024;`
    - `export function attachmentUploadTimeoutMs(method: MethodName, params: unknown): number | undefined`
    - `FEATURE_OPTIONAL_KEYS` includes `"fileInput"` and `"mutationStatusV1"`.
  - `model.ts` / `index.ts`:
    - `export interface ItemFile { name: string; mediaType?: string; size: number; sha?: string; path?: string; marker?: number; }`
    - `ItemModel.files?: ItemFile[]`
  - `fileReferences.ts` (re-exported via `@evener/appwire-client/docContent`):
    - `FileReference.root?: "artifacts" | "scratch" | "attached"`
    - `FileReference.forceFile?: boolean`
    - `export function bindAttachedFilePath(path: string, name?: string, options?: { forceFile?: boolean }): FileReference | undefined`
  - `state/mutation/records.ts`:
    - `MutationAttachmentRef` gains optional `kind?: AttachmentKind`, `size?: number`, `contentSha?: string`.
  - `composerRecovery.ts`:
    - Synchronous `recoverMutationComposition<A extends MutationAttachmentRef = MutationAttachmentRef>(record: MutationRecord<A>): RecoveredComposition<InputAttachment>` (lifts both `type: "image"` and `type: "file"`, supporting both legacy inline `item.data` and dehydrated `record.attachments` references carrying `attachmentRefId`, `contentSha`, `size`, `kind`).
    - `mergeComposerCompositions` renumbers both `[image N]` and `[file N]` kind-safely and shifts kind-qualified `adoptedImageRanges`.
    - `nextComposerAttachmentMarker` exported as alias of updated `nextComposerImageMarker` (scanning `attachmentMarkerRanges` across both `[image N]` and `[file N]`).

- [ ] **Step 1: Write failing tests**
  - `client.test.ts`: verify `decodeInitializeResponse` accepts boolean `fileInput` / `mutationStatusV1`, rejects non-boolean values, and accepts older responses omitting both; verify `AppwireClient.request("turn/start", { input: [{ type: "file", ... }] })` uses 60s timeout (and >4 MiB image payload uses 60s, while `thread/start` keeps 180s and explicit `opts.timeoutMs` still wins).
  - `currentTranscript.test.ts` + `transcriptHistory.test.ts` + `turnHistoryMerge.test.ts`: verify `wireItemToModel` maps `item.files` onto `ItemModel.files`, `validItem` accepts cached `ItemModel` with `files`, and `mergeReplacedItem` / `mergePageItem` preserve `files` when a bounded replacement omits `files`.
  - `fileReferences.test.ts`: verify `bindAttachedFilePath("/tmp/evener-scratch-a/s1/uploads/big.png", "big.png", { forceFile: true })` returns `{ path: "big.png", cwd: "", readTarget: "/tmp/evener-scratch-a/s1/uploads/big.png", provenance: "absolute", root: "attached", forceFile: true }`, rejects relative or `..` paths, and `rebindFileReference` returns `root: "attached"` unchanged.
  - `composerRecovery.test.ts`: verify synchronous `recoverMutationComposition` lifts `type: "file"` + dehydrated `type: "image"` records from `record.attachments` alongside legacy inline `data` records; verify `mergeComposerCompositions` renumbers colliding `[file 1]` and `[image 1]` without cross-kind collision and shifts kind-qualified `adoptedImageRanges` while keeping bare `adoptedImageMarkers` image-only.

- [ ] **Step 2: Run targeted vitest tests to verify they fail**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run ../../../appwire-client/typescript/client.test.ts ../../../appwire-client/typescript/currentTranscript.test.ts ../../../appwire-client/typescript/fileReferences.test.ts ../../../appwire-client/typescript/composerRecovery.test.ts`
  - Expected: FAIL.

- [ ] **Step 3: Implement Task 2 changes**
  - Update `client.ts`: add `"fileInput"` and `"mutationStatusV1"` to `FEATURE_OPTIONAL_KEYS`; apply `Math.max(policyTimeout, uploadTimeout)` when `opts?.timeoutMs === undefined` for `thread/start`, `turn/start`, `turn/steer`, `turn/queue`, `turn/drainAsSteer` carrying any `type === "file"` or > 4 MiB total attachment bytes.
  - Update `model.ts`, `transcriptItems.ts` (`wireItemToModel` + `itemNullishMergedFields`), `transcriptHistory.ts` (`ITEM_OMISSION_TOLERANT_FIELDS`), `turnHistoryMerge.ts` (`mergePageItem`), `transcriptValidators.ts` (`ITEM_MODEL_KEYS` + `validItem`), and `index.ts`.
  - Update `fileReferences.ts` with `root: "attached"`, `forceFile?: boolean`, `bindAttachedFilePath`, and `rebindFileReference` guard.
  - Update `state/mutation/records.ts` (`MutationAttachmentRef`) and `composerRecovery.ts` (synchronous dual-kind + dehydrated recovery + kind-aware merge/renumbering).

- [ ] **Step 4: Run tests, Biome, and typecheck**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write ../../../appwire-client/typescript/client.ts ../../../appwire-client/typescript/client.test.ts ../../../appwire-client/typescript/model.ts ../../../appwire-client/typescript/transcriptItems.ts ../../../appwire-client/typescript/transcriptHistory.ts ../../../appwire-client/typescript/turnHistoryMerge.ts ../../../appwire-client/typescript/transcriptValidators.ts ../../../appwire-client/typescript/fileReferences.ts ../../../appwire-client/typescript/fileReferences.test.ts ../../../appwire-client/typescript/state/mutation/records.ts ../../../appwire-client/typescript/composerRecovery.ts ../../../appwire-client/typescript/composerRecovery.test.ts ../../../appwire-client/typescript/currentTranscript.test.ts ../../../appwire-client/typescript/index.ts && npx vitest run ../../../appwire-client/typescript/client.test.ts ../../../appwire-client/typescript/currentTranscript.test.ts ../../../appwire-client/typescript/fileReferences.test.ts ../../../appwire-client/typescript/composerRecovery.test.ts && npm run typecheck`
  - Expected: PASS.

- [ ] **Step 5: Commit**
  - Commit Task 2 files with message `feat(appwire-client): add upload timeouts, ItemModel.files, attached FileReference, and dual-kind recovery`.

---

### Task 3: Dehydrated Outbox Dispatcher, `evener/mutation/status` Reconnect Check, and DOM-Free Pending Messages (`@evener/appwire-client/state/mutation`)

**Files:**
- Modify: `appwire-client/typescript/state/mutation/dispatcher.ts`, `appwire-client/typescript/state/mutation/dispatcher.test.ts` (or locate existing dispatcher test)
- Modify: `appwire-client/typescript/state/mutation/pendingEntries.ts`, `appwire-client/typescript/state/mutation/pendingMessages.ts`, `appwire-client/typescript/state/mutation/index.ts`
- Test: `appwire-client/typescript/state/mutation/pendingEntries.test.ts`, `appwire-client/typescript/state/mutation/pendingMessages.test.ts`, `cmd/evener-hub/frontend/src/stores/mutationDispatcher.test.ts`

**Interfaces:**
- Consumes: `MutationAttachmentRef` (Task 2), `MutationStatusParams`/`MutationStatusResponse` (`types.gen.ts`), `inputHasFileItems` (`composerInput.ts`), `isMethodNotFound` (`errors.ts`).
- Produces (exported via `@evener/appwire-client/state/mutation`):
  - `export type HydrationErrorKind = "permanent" | "transient";`
  - `export class HydrationError extends Error { readonly kind: HydrationErrorKind; constructor(kind: HydrationErrorKind, message: string); }`
  - `MutationDispatcherOptions<A>`: adds optional `hydratePayload?: (record: MutationRecord<A>) => Promise<Record<string, unknown>>`.
  - `export interface PendingMessageFile { name: string; mediaType?: string; size?: number; marker?: number; }`
  - `PendingMessage<A>`: adds `files: PendingMessageFile[]; fileCount: number;`.
  - `PendingMessagesInput<A>`: adds `resolveAttachmentPreviewUrl?: (attachment: A) => string | undefined;`.
  - `ConsumedQueueEntry`: adds `fileCount?: number;` (default 0 for backward compat).
  - `PendingTurnEntry` & `queueEntryAt` result: add `fileCount: number;` (default 0 when `queue.fileCounts` absent).
  - `filePlaceholder(count: number): string` (`"[file]"` / `"[N files]"`), folded into `pendingEntryPreview` when text is empty.

- [ ] **Step 1: Write failing tests**
  - Dispatcher tests (`mutationDispatcher.test.ts` or package test):
    1. `hydratePayload` runs BEFORE `markAttempted`: on permanent `HydrationError` for a fresh never-attempted row (`attempted === false`, `effectiveWireId === clientMutationId`), `markAttempted` is NOT called, `transferToRecovery(id, "rejected", reason, { wireDeliveryUncertain: false })` IS called, and the FIFO advances to dispatch the next queued record!
    2. On permanent `HydrationError` for a previously attempted or wire-inherited row (`attempted !== false` or `effectiveWireId !== clientMutationId`), `transferToRecovery` receives `{ wireDeliveryUncertain: true }`.
    3. On transient `HydrationError`, `markAttempted` is NOT called and `#drainTarget` stops (`return false`) without transferring to recovery.
    4. `reconcileAcceptedCopiesNow` calls `evener/mutation/status` by ID (chunked <= 64 IDs, zero attachment bytes sent!) when `client.initializeResult?.features?.mutationStatusV1 === true`, settling receipts with `projectionState === "removed" | "reflected"`.
    5. When `mutationStatusV1` is absent or `evener/mutation/status` throws `CodeMethodNotFound`: skips `file`-bearing records cleanly, and hydrates `image` records via `hydratePayload(record)` before legacy payload replay.
  - Pending messages / entries tests (`pendingMessages.test.ts`, `pendingEntries.test.ts`):
    1. `queueEntryAt` reads `queue.fileCounts[index]` (default 0 when absent) and `pendingEntryPreview` renders `[file]` / `[2 files]` when text is empty and `fileCount > 0`.
    2. `projectPendingMessages` resolves dehydrated image previews via `resolveAttachmentPreviewUrl` WITHOUT touching DOM globals, and a second call without `resolveAttachmentPreviewUrl` (or with a rotated preview URL) is NEVER poisoned by a module-global cache (per-call `Map`).
    3. When daemon `PendingMutation.input` shadows local `familyInput` (carrying `type: "file"` without `size` or `type: "image"` without `data`), `projectPendingMessages` enriches `files[].size` and image preview URLs from the matching local `record.attachments` by `marker` / index.
    4. `ConsumedQueueEntry.fileCount` flows through carried consumed rows.

- [ ] **Step 2: Run targeted vitest tests to verify they fail**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run ../../../appwire-client/typescript/state/mutation/ src/stores/mutationDispatcher.test.ts`
  - Expected: FAIL.

- [ ] **Step 3: Implement Task 3 changes**
  - Update `dispatcher.ts`: add `HydrationError` + `hydratePayload` hook; call `hydratePayload` pre-`markAttempted` in `#drainTarget` and pass hydrated payload to `#attempt`; implement `evener/mutation/status` batching (<= 64 IDs) + `CodeMethodNotFound`/older-hub legacy fallback (skipping `file` records, hydrating `image` records).
  - Update `pendingEntries.ts` (`fileCounts`, `fileCount`, `filePlaceholder`) and `pendingMessages.ts` (per-call cache `Map`, `resolveAttachmentPreviewUrl`, `files`/`fileCount`, daemon `pending.input` local-attachment enrichment, `ConsumedQueueEntry.fileCount`).
  - Export new symbols from `state/mutation/index.ts`.

- [ ] **Step 4: Run tests, Biome, typecheck, and `make test-api-package`**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write ../../../appwire-client/typescript/state/mutation/ && npx vitest run ../../../appwire-client/typescript/state/mutation/ src/stores/mutationDispatcher.test.ts && npm run typecheck`
  - Run from repo root: `make test-api-package`
  - Expected: PASS (`qualified @evener/appwire-client@0.2.0`).

- [ ] **Step 5: Commit**
  - Commit Task 3 files with message `feat(appwire-client): add pre-attempt hydration, mutation/status reconnect check, and DOM-free file pending projection`.

---

### Task 4: Web IndexedDB Dehydrated Outbox, `originalWireAttachments`, Blob Hydration, Preview URL Cache, and `threads.ts` Wiring

**Files:**
- Create: `cmd/evener-hub/frontend/src/stores/attachmentHydration.ts`, `cmd/evener-hub/frontend/src/stores/attachmentHydration.test.ts`
- Modify: `cmd/evener-hub/frontend/src/stores/mutationOutbox.ts`
- Modify: `cmd/evener-hub/frontend/src/stores/mutationOutboxIndexedDB.ts`
- Modify: `cmd/evener-hub/frontend/src/stores/threads.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/queue/pendingTurnsStore.ts`
- Test: `cmd/evener-hub/frontend/src/stores/mutationOutboxIndexedDB.conformance.test.ts`, `cmd/evener-hub/frontend/src/stores/mutationOutboxIndexedDB.queuedMessages.test.ts`, `cmd/evener-hub/frontend/src/stores/threads.deliveryRecovery.test.ts`, `cmd/evener-hub/frontend/src/panes/session/composer/queue/pendingTurnsStore.test.ts`

**Interfaces:**
- Consumes: `HydrationError`, `buildDehydratedComposerInput`, `stripClientAttachmentMetadata`, `checkAttachmentCaps`, `MAX_FILE_BYTES`, `MAX_TOTAL_FILE_BYTES`, `MAX_TOTAL_ATTACHMENT_BYTES`, `MAX_ATTACHMENTS` (Tasks 1-3); `arrayBufferToBase64` (`encodeImage.ts`).
- Produces:
  - `stores/attachmentHydration.ts`:
    - `export interface WebInputAttachment extends InputAttachment { blob?: Blob; }`
    - `export async function computeBlobSha256(blob: Blob): Promise<string>`
    - `export async function hydrateMutationPayload(record: MutationRecord<MutationAttachment>): Promise<Record<string, unknown>>`
    - `export async function hydrateInputAttachmentsForWire(attachments: readonly WebInputAttachment[]): Promise<InputAttachment[]>`
    - `export class AttachmentPreviewUrlCache { resolve(attachment: MutationAttachment): string | undefined; retainOnly(livePresentationIds: ReadonlySet<string>): void; clear(): void; }`
  - `stores/mutationOutboxIndexedDB.ts`:
    - `DATABASE_VERSION = 6`
    - `VersionedMutationRecoveryRecord.originalWireAttachments?: MutationAttachment[]`
    - `retainedDisplaySource` returns `{ payload, attachments }` so original delivery-uncertain attachments remain intact after edits.
  - `stores/threads.ts`:
    - `PromoteDisplayInput` gains `files?: readonly PendingMessageFile[]` and `attachments?: readonly MutationAttachment[]`.
    - `composerMutationIntent` enforces `capabilities?.fileInput === true` for `kind === "file"`, persists dehydrated `payload`/`optimisticDisplay` with `record.attachments` carrying `{ presentationId, kind, marker, name, mediaType, size, contentSha, blob }`.
    - `MutationDispatcher` constructed with `hydratePayload: hydrateMutationPayload`.
    - `dispatchMutationDirectly` hydrates via `hydrateMutationPayload` before `client.request`.
    - `promoteQueuedAsSteer` preserves `files` and local `MutationAttachment[]` via dehydrated placeholders (no `;base64,` slicing from preview URLs).
  - `pendingTurnsStore.ts`:
    - Passes `resolveAttachmentPreviewUrl` backed by `AttachmentPreviewUrlCache` to `projectPendingMessages` and calls `retainOnly(...)` when snapshots update (and `clear()` in test reset hooks).

- [ ] **Step 1: Write failing tests**
  - `attachmentHydration.test.ts`:
    1. `hydrateMutationPayload` hydrates dehydrated `type: "file"` and `type: "image"` placeholders from `record.attachments` `Blob`s into base64 `data`, strips `attachmentRefId`/`contentSha`/`size`, and keeps `metadata: { marker }`.
    2. Legacy records carrying inline `data` pass through cleanly.
    3. Missing `Blob` / missing `attachmentRefId` / over-cap payloads (`> 8` items, `> 20 MiB` cumulative files, `> 64 MiB` combined) throw `HydrationError("permanent", ...)`.
    4. `AttachmentPreviewUrlCache` caches one object URL per `presentationId` and calls `URL.revokeObjectURL` for IDs omitted from `retainOnly`.
  - `mutationOutboxIndexedDB` tests:
    1. `sameJsonShape` ignores ephemeral `attachmentRefId` while detecting changed `contentSha` (same filename, different bytes -> NOT equal -> fresh `clientMutationId`, zero `PayloadHash` mismatch loop).
    2. `sameRecoveryComposition` compares `(kind, marker, name, mediaType, size, contentSha)` ignoring `presentationId`.
    3. `transferToRecovery` freezes `originalWireAttachments` alongside `originalWirePayload`; `updateRecoveryInput` replacing or removing attachments leaves `originalWireAttachments` untouched and `retainedDisplaySource` still returns them.
  - `threads.ts` + `pendingTurnsStore.test.ts`:
    1. Direct-send fallback (`dispatchMutationDirectly`) hydrates dehydrated file/image payloads and strips client metadata before `client.request`.
    2. `promoteQueuedAsSteer` preserves file attachments & local `Blob` refs without `;base64,` parsing.
    3. `pendingTurnsStore` resolves blob preview URLs and revokes them when the record leaves outbox/optimistic/recovery.

- [ ] **Step 2: Run targeted vitest tests to verify they fail**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run src/stores/attachmentHydration.test.ts src/stores/mutationOutboxIndexedDB.conformance.test.ts src/stores/mutationOutboxIndexedDB.queuedMessages.test.ts src/panes/session/composer/queue/pendingTurnsStore.test.ts`
  - Expected: FAIL.

- [ ] **Step 3: Implement Task 4 changes**
  - Implement `stores/attachmentHydration.ts`.
  - Update `stores/mutationOutboxIndexedDB.ts` (`DATABASE_VERSION = 6`, `originalWireAttachments`, `sameJsonShape`, `sameRecoveryComposition`, `retainedDisplaySource`).
  - Update `stores/threads.ts` (`durableAttachments`, `composerMutationIntent`, `MutationDispatcher` `hydratePayload`, `dispatchMutationDirectly`, `promoteQueuedAsSteer`, `consumeQueueRows`) and `pendingTurnsStore.ts` (`AttachmentPreviewUrlCache`).

- [ ] **Step 4: Run tests, Biome, and typecheck**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write src/stores/attachmentHydration.ts src/stores/attachmentHydration.test.ts src/stores/mutationOutbox.ts src/stores/mutationOutboxIndexedDB.ts src/stores/threads.ts src/panes/session/composer/queue/pendingTurnsStore.ts && npx vitest run src/stores/attachmentHydration.test.ts src/stores/mutationOutboxIndexedDB.conformance.test.ts src/stores/mutationOutboxIndexedDB.queuedMessages.test.ts src/stores/threads.deliveryRecovery.test.ts src/panes/session/composer/queue/pendingTurnsStore.test.ts && npm run typecheck`
  - Expected: PASS.

- [ ] **Step 5: Commit**
  - Commit Task 4 files with message `feat(web): add dehydrated IndexedDB outbox, blob hydration, preview cache, and threads wiring`.

---

### Task 5: Web Unified Composer Attachment Pipeline, Controls, Tiles, and ProseMirror Marks

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/attachments/imagePicker.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/attachments/ImagePickerInput.tsx`, `ImagePickerInput.test.tsx`
- Create/Modify: `cmd/evener-hub/frontend/src/panes/session/composer/attachments/AttachControl.tsx` (keep `AttachImageControl.tsx` as thin compatibility re-export or update all callers cleanly)
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/attachments/clipboard.ts`, `clipboard.test.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/attachments/useAttachments.ts`, `useAttachments.test.ts` (verify `encodeImage.ts`'s existing `!ctx` / `MAX_SOURCE_PIXELS` / `tooLarge` errors feed image-to-file fallback cleanly)
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/AttachmentTile.tsx`, `composer.module.css`
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/skillDocument.ts`, `skillDocument.test.ts`, `draft.ts`, `draft.test.ts`

**Interfaces:**
- Consumes: Task 1 limits/markers/`formatBytes`; `computeBlobSha256`, `WebInputAttachment` (Task 4).
- Produces:
  - `imagePicker.ts`: `export type PickerSource = "files" | "library" | "camera"; export function openFilePicker(input: HTMLInputElement | null, source: PickerSource): void` (`"files"` clears `accept` and `capture`; `"library"` sets `accept="image/*"` and clears `capture`; `"camera"` sets `accept="image/*"` and `capture="environment"`). Keep `openImagePicker` / `ImagePickerSource` aliases if referenced by existing tests.
  - `AttachControl.tsx`: paperclip icon, tooltip `"Attach files"`, label `"Attach files"`; on `pickerLacksCamera()`, `Menu` offers `"Choose files"`, `"Choose images"`, and `"Take photo"`.
  - `ImagePickerInput.tsx`: keeps ONE hidden `<input ref={inputRef} type="file" multiple hidden onChange={handleChange} />` (no hardcoded `accept="image/*"`).
  - `clipboard.ts`: `export function filesFromClipboard(clipboardData: DataTransfer | null): File[]` (all `item.kind === "file"` items, no `preventDefault()`).
  - `useAttachments.ts`:
    - `PendingAttachment`: `{ marker: number; kind: AttachmentKind; name: string; mediaType: string; size: number; width?: number; height?: number; blob?: Blob; data?: string; contentSha?: string; pending: boolean }`.
    - `toInputAttachments(): WebInputAttachment[]` (returns `blob` + `contentSha` + `size` + `kind`, plus `data` only if legacy inline).
    - Fallback from `kind: "image"` to `kind: "file"` on `encodeImage` failure (`decodeFailed | tooManyPixels | tooLarge`) when `file.size <= MAX_FILE_BYTES` and cumulative file bytes stay `<= MAX_TOTAL_FILE_BYTES`, rewriting `[image N]` -> `[file N]` cleanly in the editor!
  - `AttachmentTile.tsx`: renders both `kind === "image"` (object URL revoked on unmount or legacy `data:` URL + `MediaLightbox`) and `kind === "file"` (uppercase extension `.fileExt`, truncated `.fileName`, `formatBytes(item.size)` `.fileSize`) inside ONE `<ImageThumbnail frameClassName={CLASS.imageTile} frameTestId="attachment-tile" ... overlay={...removeSlot}>` shell.
  - `skillDocument.ts` & `draft.ts`: `stagedAnchor` and `stagedImage` ProseMirror marks carry `{ marker, kind }` (default `"image"`); `adoptedImageRanges` / `stagedImageRanges` preserve `kind`.

- [ ] **Step 1: Write failing tests**
  - `ImagePickerInput.test.tsx`: verify `<input type="file" multiple hidden>` has no default `accept` restriction and accepts PDF/CSV/PNG picks; verify `openFilePicker` toggles `accept` and `capture` for `"files"`, `"library"`, `"camera"`.
  - `clipboard.test.ts`: verify `filesFromClipboard` extracts pasted PDFs, CSVs, and images while leaving text items alone.
  - `encodeImage.test.ts`: confirm existing tests cover `!ctx` (`decodeFailed`), `MAX_SOURCE_PIXELS` (`tooManyPixels`), and `tooLarge` rejections (note: `encodeImage.ts` already scales canvas dimensions via `fitImageDimensions` <= 2048px long edge, staying well under Safari's 16 Mpx canvas cap).
  - `useAttachments.test.ts`:
    1. Staging a PDF/CSV/SVG/0-byte file inserts `[file 1]`, settles as `kind: "file"` with raw `Blob` + `contentSha` (no base64 eager encode).
    2. Staging mixed image + PDF uses one monotonic counter (`[image 1]`, `[file 2]`).
    3. Image-to-file fallback: raster image whose `encodeImage` rejects with `tooLarge` or `decodeFailed` while `file.size <= 20 MiB` settles as `kind: "file"` and rewrites `[image 1]` -> `[file 1]` without corrupting adjacent prose; if fallback would exceed cumulative 20 MiB file cap, removes tile + marker and surfaces error.
    4. Enforces count `<= 8`, per-file `<= 20 MiB`, cumulative file `<= 20 MiB`, cumulative total `<= 64 MiB` in one combined batch error.
    5. `removeItem(marker)` strips `[file N]` or `[image N]` by `(kind, marker)`.
  - `AttachmentTile` test (in `Composer.attachments.test.tsx` or new `AttachmentTile.test.tsx`): verify file tile renders inside `attachment-tile` with extension/name/size, image tile revokes its `URL.createObjectURL` on unmount, and keyboard focus on the remove button survives `pending image` -> `file` fallback transition!
  - `skillDocument.test.ts` & `draft.test.ts`: verify `[file 1]` and `[image 1]` in the same document serialize/deserialize with distinct `kind` attrs on `stagedAnchor` / `stagedImage` marks and round-trip through `writeComposerDraft`/`readComposerDraftSnapshot` without conflating `[image 1]` and `[file 1]`.

- [ ] **Step 2: Run targeted vitest tests to verify they fail**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/composer/attachments/ src/panes/session/composer/skillDocument.test.ts src/panes/session/composer/draft.test.ts`
  - Expected: FAIL.

- [ ] **Step 3: Implement Task 5 changes**
  - Strictly check CSS class names in `composer.module.css` against `ds-audit.mjs` `WIDGET_CONCEPTS` (use `.fileTileBody`, `.fileExt`, `.fileName`, `.fileSize`, `.filePending`, tokens `var(--...)` only) and verify zero new raw controls outside `src/widgets/`.
  - Keep `AttachImageControl.tsx` exporting `AttachControl` (or re-exporting `AttachImageControl` for backward compatibility if any test imports it directly).

- [ ] **Step 4: Run tests, Biome, typecheck, and `ds-audit.mjs`**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write src/panes/session/composer/ && npx vitest run src/panes/session/composer/attachments/ src/panes/session/composer/skillDocument.test.ts src/panes/session/composer/draft.test.ts src/styles/token-contract.test.ts && npm run typecheck && node scripts/ds-audit.mjs --files bypass`
  - Expected: PASS, and `ds-audit.mjs` shows zero new raw controls, zero new concept classes, and zero new undefined tokens.

- [ ] **Step 5: Commit**
  - Commit Task 5 files with message `feat(web): unify composer attachment pipeline, picker, tiles, and kind-qualified ProseMirror marks`.

---

### Task 6: Web Composer & Spawn (`/new`) Integration, Recovery Caps, Queued-File Guards, and Fail-Closed Gating

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/submitProtocol.ts`, `submitProtocol.test.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/controlTooltips.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/recovery/recoveryDraft.ts`, `recovery/recoveryDraft.test.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/sourceState.ts`, `sourceState.test.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/useComposerActions.ts`, `useComposerActions.test.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/Composer.tsx`, `Composer.attachments.test.tsx`, `Composer.submit.test.tsx`, `Composer.recovery.test.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/spawn/startThread.ts`, `startThread.test.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx`, `Spawn.submit.test.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/messages/PendingRowStack.tsx`, `PendingRowStack.test.tsx`

**Interfaces:**
- Consumes: Task 1-5 (`checkAttachmentCaps`, `AttachControl`, `filesFromClipboard`, `hydrateInputAttachmentsForWire`, `PendingMessage.files`/`fileCount`, `PromoteDisplayInput.files`/`attachments`).
- Produces:
  - `submitProtocol.ts`: `SelectionRefusal = "skill-unsupported" | "command-unsupported" | "file-unsupported"`, `SelectionCapabilities = { skillInput?: boolean; commandInput?: boolean; fileInput?: boolean } | undefined`, `DraftSelections` gains `hasFiles?: boolean`.
  - `Spawn.tsx`: fail-closed file gate `canStartWithFiles = client.initializeResult?.features?.fileInput === true && harnessesHostSettled === submittedSource && selectedHarness?.fileInput === true`.
  - `startThread.ts`: hydrates `WebInputAttachment` `Blob`s via `hydrateInputAttachmentsForWire` before `buildComposerInput` + `client.request("thread/start", ...)`, and uses `contentSha` (falling back to `data`) in `spawnRequestFingerprint`.
  - `PendingRowStack.tsx`: guards Edit on `carriesAttachments = queueEntry.imageCount > 0 || queueEntry.fileCount > 0 || mergedRow.imageCount > 0 || mergedRow.fileCount > 0`, passes `mergedRow.files` and local `MutationAttachment[]` through `handlePromote` -> `threadsStore.promoteQueuedAsSteer`, and passes `files` into `pendingItem(...)`.

- [ ] **Step 1: Write failing tests**
  - `submitProtocol.test.ts` & `useComposerActions.test.tsx`:
    1. `selectionRefusal` returns `"file-unsupported"` when `hasFiles === true` and `capabilities?.fileInput !== true` (including `undefined` for older daemons); allows images when `fileInput` is absent.
    2. `unbackedImageMarkersIn` (and repair) detects both unbacked `[image N]` and unbacked `[file N]` markers without conflating `[image 1]` and `[file 1]`.
    3. `useComposerActions.submit` enforces `checkAttachmentCaps` and refuses file sends on sessions lacking `fileInput` while preserving staged files.
  - `sourceState.test.ts` & `recovery/recoveryDraft.test.ts`:
    1. `recoveryComposerDraft` lifts both `image` and `file` attachments (with `Blob` refs) synchronously without base64 decode.
    2. `activateRecovery` refuses a merge whose combined attachments would exceed `8` items, `20 MiB` cumulative file bytes, or `64 MiB` total bytes, surfacing a notice while keeping both the current draft and the recovery record intact.
  - `Spawn.submit.test.tsx` & `startThread.test.ts`:
    1. `Spawn` attaches a file via picker/drop/paste, hydrates its `Blob` in `startThread`, and sends `type: "file"` with `metadata: { marker: "1" }` on `thread/start`.
    2. Fail-closed `/new` gating: blocks file Start with an `InlineNotice` (preserving staged files) when controller `initializeResult.features.fileInput` is absent/false, OR when `evener/harnesses/list` has not settled for the selected host, OR when `selectedHarness.fileInput` is absent/false (older remote hub or non-Evener harness). Allows file Start when all three are true.
    3. `spawnRequestFingerprint` produces distinct fingerprints for two same-named files with different `contentSha`s and identical fingerprints for identical `contentSha`s.
  - `PendingRowStack.test.tsx`:
    1. Queued message carrying a file (`queueEntry.fileCount > 0` or `mergedRow.fileCount > 0`) disables "Edit message" (matching `imageCount > 0`).
    2. "Steer now" (`handlePromote`) passes `mergedRow.files` and local `MutationAttachment[]` to `threadsStore.promoteQueuedAsSteer`.

- [ ] **Step 2: Run targeted vitest tests to verify they fail**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/composer/submitProtocol.test.ts src/panes/session/composer/recovery/recoveryDraft.test.ts src/panes/session/composer/sourceState.test.ts src/panes/session/composer/useComposerActions.test.tsx src/panes/spawn/startThread.test.ts src/panes/spawn/Spawn.submit.test.tsx src/panes/session/transcript/messages/PendingRowStack.test.tsx`
  - Expected: FAIL.

- [ ] **Step 3: Implement Task 6 changes**
  - Wire `AttachControl`, `filesFromClipboard`, `ImagePickerInput`, `"file-unsupported"` gating, recovery-merge cap checks, and submit cap checks in `Composer` and `Spawn`.
  - Update `startThread.ts` for async `Blob` hydration and `contentSha` fingerprinting.
  - Update `PendingRowStack.tsx` for `fileCount` edit guards, `files`/`attachments` promotion, and pending `files` rendering (passing `files` onto `pendingItem` for Task 7's `UserMessageView`).

- [ ] **Step 4: Run tests, Biome, and typecheck**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write src/panes/session/composer/ src/panes/spawn/ src/panes/session/transcript/messages/PendingRowStack.tsx && npx vitest run src/panes/session/composer/submitProtocol.test.ts src/panes/session/composer/recovery/recoveryDraft.test.ts src/panes/session/composer/sourceState.test.ts src/panes/session/composer/useComposerActions.test.tsx src/panes/session/composer/Composer.attachments.test.tsx src/panes/session/composer/Composer.submit.test.tsx src/panes/session/composer/Composer.recovery.test.tsx src/panes/spawn/startThread.test.ts src/panes/spawn/Spawn.submit.test.tsx src/panes/session/transcript/messages/PendingRowStack.test.tsx && npm run typecheck`
  - Expected: PASS.

- [ ] **Step 5: Commit**
  - Commit Task 6 files with message `feat(web): integrate file attachments across Composer, Spawn fail-closed gate, recovery caps, and queue guards`.

---

### Task 7: Web Transcript File Chips, `openDoc.ts` / `DocPane.tsx` Attached-File Opening & Download, and Evergreen Product Docs

**Files:**
- Create: `cmd/evener-hub/frontend/src/panes/session/transcript/flow/FileAttachmentList.tsx`, `FileAttachmentList.module.css`, `FileAttachmentList.test.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/messages/UserMessageItem.tsx`, `UserMessageItem.test.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/doc/openDoc.ts`, `openDoc.test.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/doc/DocPane.tsx`, `DocPane.test.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/doc/useDocumentRead.ts`, `useDocumentRead.test.tsx`
- Modify (if any Slice 2 details need updating): `docs/product/subsystems.md`

**Interfaces:**
- Consumes: `ItemFile`, `formatBytes`, `MAX_IMAGE_BYTES`, `hostIdOf`, `LOCAL_HOST` (`@evener/appwire-client`); `bindAttachedFilePath`, `docDownloadURL`, `FileReference` (`@evener/appwire-client/docContent`); `Button`, `Chip` (`src/widgets`).
- Produces:
  - `FileAttachmentList.tsx`: renders `item.files` using `Button` (when `file.path` is present and session/sourcePaneId context exists -> calls `openDocBeside` with `bindAttachedFilePath(file.path, file.name, { forceFile: file.size > MAX_IMAGE_BYTES })`) or `Chip` (for provisional/pathless pending items). Zero raw `<button>`, zero `WIDGET_CONCEPTS` class names, tokens only!
  - `openDoc.ts`: `DocParams` adds `root?: "artifacts" | "scratch" | "attached"`, `attachedTarget?: string`, `forceFile?: boolean`; `isRequestedDocument` compares `attachedTarget` and `forceFile`; `openDocBeside` validates `root === "attached"` via `bindAttachedFilePath` WITHOUT calling `bindFilePath(path, cwd)` and computes `kind: request.reference.forceFile ? "file" : isImagePath(reference.path) ? "image" : "file"`.
  - `DocPane.tsx`: restores `params.root === "attached" && params.attachedTarget` via `bindAttachedFilePath(...)`; excludes `params.root === "attached"` from `targetRejected`'s `scratchTarget` check so remote sessions (where `thread.scratchDir` is unset) restore cleanly; renders `"Download"` `Button` (`docDownloadURL`) on binary/truncated views AND in header actions when `hostIdOf(params.session) === LOCAL_HOST` (hidden on remote sessions).
  - `useDocumentRead.ts`: skips image-tag route when `captured.reference.forceFile === true`, routing > 8 MiB attached images through `readDocFile` / `DocFileView` instead of `/doc/image`.

- [ ] **Step 1: Write failing tests**
  - `FileAttachmentList.test.tsx` & `UserMessageItem.test.tsx`:
    1. Renders clickable file controls for `item.files` with name and formatted size; clicking a file with `path` calls `openDocBeside` with `root: "attached"`, `readTarget: file.path`, and `forceFile: true` when `file.size > 8 MiB` (`false`/omitted when `<= 8 MiB`).
    2. Renders non-interactive `Chip`s when `file.path` is absent (e.g. pending row).
    3. `UserMessageView` renders `FileAttachmentList` alongside `ImageGallery` for both `userMessage` and user `steering` items.
  - `openDoc.test.ts`:
    1. `openDocBeside` opens `root: "attached"` with `cwd: ""` (without rejecting outside `cwd`), stores `attachedTarget` and `forceFile` on `DocParams`, sets `kind: "file"` when `forceFile: true` even for `.png`, and deduplicates panes by `(session, path, kind, root, attachedTarget, forceFile)`.
  - `useDocumentRead.test.tsx`:
    1. `reference.forceFile === true` on a `.png` calls `readDocFile` (NOT `new Image()` / `/doc/image`).
  - `DocPane.test.tsx`:
    1. Workspace reload with `params.root === "attached"` and `params.attachedTarget` on a remote session (`thread.scratchDir === undefined`) restores the document cleanly without showing `targetRejected`.
    2. Local session binary or truncated file renders a Download `Button` targeting `docDownloadURL` (`/doc/file?format=download&session=...&path=...`); remote session omits Download (keeps 512 KiB preview).

- [ ] **Step 2: Run targeted vitest tests to verify they fail**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/transcript/flow/FileAttachmentList.test.tsx src/panes/session/transcript/messages/UserMessageItem.test.tsx src/panes/doc/openDoc.test.ts src/panes/doc/DocPane.test.tsx src/panes/doc/useDocumentRead.test.tsx`
  - Expected: FAIL.

- [ ] **Step 3: Implement Task 7 changes**
  - Create `FileAttachmentList.tsx` + `FileAttachmentList.module.css` (zero `WIDGET_CONCEPTS` class names, `var(--token)` only, `Button` / `Chip` from `widgets`).
  - Wire `FileAttachmentList` in `UserMessageView` (`UserMessageItem.tsx`) using `useTranscriptRenderContext()` for `sessionRef` / `thread?.ref` / `sourcePaneId`.
  - Update `openDoc.ts`, `DocPane.tsx`, and `useDocumentRead.ts`.
  - Verify `docs/product/subsystems.md` accurately reflects Slice 2's web composer, outbox, and `DocPane` attached-file support.

- [ ] **Step 4: Run tests, Biome, typecheck, `ds-audit.mjs`, token-contract, and `make test-api-package`**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write src/panes/session/transcript/flow/FileAttachmentList.tsx src/panes/session/transcript/flow/FileAttachmentList.module.css src/panes/session/transcript/flow/FileAttachmentList.test.tsx src/panes/session/transcript/messages/UserMessageItem.tsx src/panes/session/transcript/messages/UserMessageItem.test.tsx src/panes/doc/ && npx vitest run src/panes/session/transcript/flow/FileAttachmentList.test.tsx src/panes/session/transcript/messages/UserMessageItem.test.tsx src/panes/doc/ src/styles/token-contract.test.ts src/dev/WidgetGallery.test.tsx && npm run typecheck && npm run lint && node scripts/ds-audit.mjs --files bypass`
  - Run from repo root: `make test-api-package && make docs-check`
  - Expected: PASS, zero `ds-audit.mjs` regressions.

- [ ] **Step 5: Commit**
  - Commit Task 7 files with message `feat(web): render transcript file chips and open/download attached files in DocPane`.
