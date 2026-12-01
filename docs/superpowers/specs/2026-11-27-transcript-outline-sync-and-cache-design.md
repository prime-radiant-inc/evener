# Transcript Outline-First Sync, `transcriptindex` v9, and Durable Local Cache Architecture (Spec 2)

Prerequisite spec: `docs/superpowers/specs/2026-11-27-scrollback-virtualization-and-compression-design.md` (Spec 1: Transport Compression + Item-Level Virtualization and Jump-Free Scroll Geometry).

## 1. Intent and Why

Spec 1 removes split-turn scroll jumps, stabilizes media heights, adds 3-viewport lookahead, and compresses WebSocket and SSH frames 5x to 10x. Three structural bottlenecks remain in long Evener sessions across desktop web and the iPhone `HubWebView` wrapper:

- **Hard 40-item full-body wire pages with no server filtering:** `appwire/paging.go` caps `TranscriptItemPageLimit = 40` raw items, and web requests `itemsView: "full"` with `itemLimit: 40` (`stores/threads.ts`). In Conversation or Intent verbosity, a 40-item page of tool calls downloads megabytes of hidden tool output, discards ~90% client-side in `projectThread`, and adds 0 to 2 visible rows.
- **IndexedDB continuity breaks across reloads and is exposed to WebKit eviction on iOS:** `stores/sessionEntryCache.ts` and `stores/transcriptRepository.ts` stamp page certificates with a per-page-load `PAGE_LIFETIME_NONCE`, stranding cached older pages past the initial promotion window on reload or reconnect. On iPhone (`HubWebView`), `WKWebView` IndexedDB lives in `WKWebsiteDataStore`, subject to WebKit cache-pressure eviction.
- **Main-thread serialization overhead:** Every cached batch runs `nacl.hash` SHA-512 over `JSON.stringify` (`offeredContentFingerprint`), byte-length loops, and IndexedDB transactions on the UI thread.

## 2. Goals, Non-Goals, and Anti-Goals

### Goals
- **Impossible to outrun scrollback in normal reading:** Opening a session delivers up to 1,000 outline items per chunk (with midpoint prefetch for larger sessions) so scrolling to the start needs no waiting.
- **5x to 20x lower network traffic (compounding Spec 1's compression):** Separate lightweight pre-extracted outlines from heavy tool and reasoning bodies via `itemsView: "outline"`, and sync only deltas (`heldSnapshot`) on reconnect or phone wake-up.
- **Download immutable history once per device:** Key cached items by `(incarnation, transcriptKey, version)` so recorded content survives reloads, reconnects, and WebKit process terminations without coverage-certificate chains or tab-lifetime nonces.
- **Durable iOS local cache:** Back `TranscriptCachePort` inside `HubWebView` with native async `expo-sqlite` stored outside iCloud backup so iOS does not silently purge cached transcripts.
- **Delete brittle cache complexity:** Retire the ~6,000 lines of coverage-certificate chaining, `PAGE_LIFETIME_NONCE` authority tracking, and main-thread SHA-512 fingerprinting in `transcriptRepository.ts`, `sessionEntryCache.ts`, and `entryTranscriptRoutes.ts`.
- **Single protocol and relay seam:** Keep all history sync on AppWire (`itemsView: "outline"` on `evener/thread/history/read` and `turns/list`, plus stateless `evener/thread/history/items/fetch`) so `RelaySession`, `LocalDaemonSource`, `RemoteHubSource`, and `FakeClient` tests keep one unified subscription seam.

### Non-Goals
- No out-of-band HTTP history download endpoints.
- No interim patches to the retiring coverage-certificate cache; Slice 3 replaces it directly.
- No `SharedWorker`, Service Worker, or OPFS WASM SQLite on web.
- No new public props on locked widgets (`VirtualList`, `ImageThumbnail`) without Jesse's sign-off (`docs/developing-evener/design-system.md`).
- No separate React Native `FlatList` transcript cache for `mobile-native/App.android.tsx`.
- No server-side full-text search RPC in this wave.

### Anti-Goals
- Never weaken existing history authority or safety invariants: Clear epoch (`__clearEpoch`), per-ref deletion tombstones, `incarnation` replacement, `bootGeneration`/`epoch` ordering, linearizable `ReadAt(length)` cuts, `servingFacts` live vs saved-index fallback, or mutation outbox (`clientMutationId`) reconciliation.
- Never break compatibility with older daemons, older remote hubs, or `evener-appwire-v7` hubs (`docs/product/README.md#compatibility`).
- Never return `CodeMethodNotFound` for per-session unsupported outline features (which would trip socket-wide `this.historyUnsupported = true` in `AppwireClient`).
- Never block reading, touch responsiveness, or sending when local cache storage fails, stalls, or hits quota.
- Never bloat iOS iCloud backups with cached transcripts.
- Never re-fetch bodies for live turns already streamed to the device while connected.

## 3. Constraints

- **Builds on Spec 1:** Assumes compressed WS/SSH transport, item-level `TranscriptBodyRow` projection with `stableEntryKey`, and height estimation (using `item.bodyOmitted && item.bodyBytes ? item.bodyBytes : text.length` so oversized `bodyOmitted` messages estimate at full height instead of their 512-byte preview).
- **Version-skew compatibility:** Hub tolerates older daemons and remote hubs without sending `itemLimit > 40` or `itemsView: "outline"` to peers lacking `HistoryOutlineV1`. Web/iPhone gates outline RPCs, `items/fetch`, and raised legacy limits on `FeatureSet.HistoryOutlineV1` (clamping per-session legacy fallbacks to `itemLimit: 40`). Authoritative `.transcript.jsonl` files remain untouched; bumping `formatVersion` to `9` isolates v9 sidecars automatically via `DirFor`'s `projectionFor(formatVersion)` directory hash.
- **Locked widget library:** Loading indicators inside lazy-hydrating disclosures use existing house widgets (`Skeleton` or `Loader`) and design tokens.
- **iOS `HubWebView` constraints:** Plain HTTP tailnet/LAN origins are supported (`hubWebPolicy.ts`), where `crypto.randomUUID()` is absent, so all bridge IDs use `createSecureUUID()` (`stores/secureUUID.ts`). Bridge payloads chunk to `<= 256 KiB` per message. `expo-sqlite` defaults to iCloud-backed `<App>/Documents/SQLite`, so Slice 4 stores the database in an `NSURLIsExcludedFromBackupKey` directory under `Application Support` and runs multi-row operations through `openDatabaseAsync` behind a serialized queue.
- **Evergreen docs:** Update `docs/product/history-content.md` and `docs/product/subsystems.md` in the same PRs that change product contracts.
- **Rollout sizing:** 3 layered slices (Slices 2, 3, and 4) broken into focused PRs respecting Jesse's size budget (~200 to 400 prod LOC per PR where feasible; confirm any larger PR with Jesse before coding).

## 4. Approaches Considered

We evaluated four options with Jesse:

1. **Overhaul the existing stack (bigger pages + fixed coverage certs):** Still downloads megabytes of hidden tool outputs in compact verbosity and keeps ~6,000 lines of coverage-certificate code. Rejected.
2. **Outline-First over compressed AppWire WS + content-addressed local cache + pluggable iOS SQLite adapter (Chosen):** Splits lightweight pre-extracted outlines from heavy bodies over `itemsView: "outline"`, replaces coverage certs with `(incarnation, transcriptKey, version)` storage behind `TranscriptCachePort`, and layers a bounded `BodyHydrator` RAM LRU over outline-only recorded turns.
3. **`SharedWorker` + OPFS WASM SQLite:** Missing on iOS `WKWebView` and Android Chrome, fragile OPFS multi-tab locking, and higher iOS WebKit jetsam risk. Rejected.
4. **Out-of-band HTTP/2 segments + thin live WS:** Adds a second authenticated transport and remote-hub HTTP-over-AppWire wrapping without enough benefit once live frames persist locally. Rejected.

## 5. Architecture Overview

```mermaid
flowchart TD
  UI[Spec 1 Item-Level TranscriptBody and VirtualList] --> Store[Thread Store and Layered BodyHydrator LRU]
  Store --> Port[TranscriptCachePort]
  Port -->|Desktop and Mobile Web| IDB[IndexedDB Content-Addressed Store]
  Port -->|iPhone HubWebView Chunked Bridge| SQLite[Native Async expo-sqlite, Excluded From Backup]
  Store <-->|Spec 1 Compressed AppWire WS| Hub[Evener Hub Relay and RemoteHubSource]
  Hub <-->|Spec 1 Compressed Local WS or SSH| Source[Live Daemon or Saved Index]
  Source --> Index[transcriptindex v9, Format-Isolated Unbuffered Outline Stream]
```

Both desktop web and iPhone `HubWebView` run one shared stack on top of Spec 1: outline-first AppWire RPCs backed by `transcriptindex` v9's pre-extracted outline stream, a derived content-addressed local cache behind `TranscriptCachePort` (IndexedDB on web, async `expo-sqlite` inside `HubWebView`), and a bounded RAM `BodyHydrator` layered at projection time over outline-only `HistoryState.turns` and `model.turns`. Live `history/updated` frames continue arriving complete with Go-attached `OutlineMeta` and write into both memory and `TranscriptCachePort`, so watched content is never re-fetched.

---

## 6. Detailed Design by Slice

### Slice 2: Outline-First AppWire Protocol and Sidecar Index v9 (Go + `appwire-client`)

#### 6.1 Feature Negotiation and Unified AppWire Protocol
Add `HistoryOutlineV1 bool` (`json:"historyOutlineV1,omitempty"`) to `appwire.FeatureSet` (`appwire/types_session.go`) and a dedicated typed error discriminant `ErrorOutlineUnsupported` (never `CodeMethodNotFound`) in `appwire/errors.go`.

##### A. Outline Reads via `itemsView: "outline"` on Existing History Methods
Deliver outlines through `itemsView: "outline"` on `evener/thread/history/read` and `evener/thread/history/turns/list` (keeping response `Turn.ItemsView = "fragment"` so `ValidateTranscriptItemTurns` stays unchanged):

- **Validation and packing (`appwire/paging.go`, `app_item_page_fit.go`, `internal/appitempaging`):**
  - Request `itemsView: "outline"` is mutually exclusive with `ThreadContentParams` (`selection != 0`), `TurnWindow`, `FetchCursor`, `AnswerContinuation`, and `IsPendingAskPage`.
  - Add `NormalizeTranscriptItemLimitForView(limit int, itemsView string)` and thread `itemsView` through every request validator and limit-normalizing boundary (including `appitempaging.SelectCandidates` so internal candidate selection does not re-clamp back to 40): `outline` defaults to 1,000 (max 2,000, soft `1 MiB` uncompressed budget); `full`/`fragment` defaults to 40 and allows up to 200 when negotiated; Manager `TurnWindow` stays capped at 40.
  - Pre-budget outline windows against `1 MiB` inside `transcriptindex` using stored `record.Outline.Len`. In `packItemCandidates`, enrich the candidate slice once before searching (preventing repeated mutable image-file reads mid-search), apply stamp-stripping in memory, and use binary search over `selectedStart` (at most 11 steps for 2,000 items) instead of a linear scan.
- **`evener/thread/history/read` with `itemsView: "outline"`:**
  - Add optional `DeltaOnly bool` (`json:"deltaOnly,omitempty"`) and `ReplacedHeldHistory bool` (`json:"replacedHeldHistory,omitempty"`) to `ThreadReadResponse` / `ThreadHistoryReadResponse`, forwarded through `withReadHistoryIdentity` and registered in `WIRE_FIELD_KEYS.ThreadHistoryReadResponse`.
  - **Live-daemon and saved-index `HeldSnapshot` contract (`server/history_read.go` and `cmd/evener-hub/app_threadread.go`):**
    - When `heldSnapshot` matches `incarnation`, the update log covers `heldSnapshot.length`, `snapshot.PendingCommunicate` is false (no unpaired trailing `communicate` crash tail), and the outline delta fits within `itemLimit` and `1 MiB`: return `DeltaOnly: true`, `ReplacedHeldHistory: false`, `Thread.Turns: nil`, and `Changes` (which may be empty when already caught up).
    - Otherwise (incarnation mismatch, truncated update log, delta over budget, or trailing unpaired `PendingCommunicate`): return a fresh newest outline chunk in `Thread.Turns` with `ReplacedHeldHistory: true`, `DeltaOnly: false`, and `Changes: nil` in that same round trip.
    - **Saved-index fallback on live-read failure or `live-read-empty` (`session_tools.go`):** Apply the same fallback request copy to both branches (clearing `HeldSnapshot`, requesting `ItemsView = "full"` capped at 40, and clearing `DeltaOnly = false` and `ReplacedHeldHistory = false` after stamping fallback identity) so live-failure and empty-live fallbacks always return a bounded additive full-body window (and serve older fallback pages in `"full"` view while keeping ordinary archived reads on `"outline"`).
  - **Hub handling of `DeltaOnly: true` (`cmd/evener-hub/session_tools.go`):** Short-circuit `liveItemCandidatesEmpty` fallback, `wantPastTurns` (metadata-only merge, no O(N) disk scan), `ItemCandidatesFromRead`, and `packThreadReadItemCandidates` when `resp.DeltaOnly == true`. Run `enrichSourcedThreadImages` (including `stripRemoteImageRoutes` on remote sources) over `resp.Changes.Items`.
  - **Live `history/updated` frames:** Never mutate or strip `item.Raw` or `item.ArgumentsJSON` on the wire (keeping full bodies intact for `BodyHydrator`, `TranscriptCachePort.itemBodies`, and legacy/`mobile-native` subscribers). Have `transcriptindex.ChangedSince` attach Go-computed `OutlineMeta` (from `record.Outline`, falling back to `ExtractOutlineMeta`) and promoted `ExitCode`, and decode `outlineMeta`, `bodyOmitted`, `bodyBytes`, and `ephemeralFlush` in `wireItemToModel` (`appwire-client/typescript/transcriptItems.ts`).
  - **Client reducer handling (`appwire-client/typescript/transcriptHistory.ts` and `reducer.ts`):**
    - Always run stale-authority `"discard"` gates first (`requestGeneration`, `classifySignal === "ignore"`, `compareBootGeneration === "ignore"`, and `identity.epoch < held.epoch` only when `compareBootGeneration === "apply"` so healthy fresh restarts like `(boot=8, epoch=0)` apply cleanly) for both `deltaOnly` and `replacedHeldHistory`. Check `historyFallback(resp)` before forced replacement so saved-index fallbacks stay additive.
    - For admitted `resp.deltaOnly === true` with matching `incarnation` and `snapshot.length >= held.length`: convert to `"delta-merge"`, keep `held.turns` (dropping any prior `ephemeralFlush: true` rows), preserve `olderCursor`/`olderFrontier`, merge `resp.changes` (filtering items older than `oldestOutlinePosition` when `outlineComplete === false`), adopt the new authority/overlay, and clear `invalidatedAtGeneration`. On mismatch or `snapshot.length < held.length`, discard and re-read without `heldSnapshot`.
    - On live outline recovery (`DeltaOnly` or outline read exiting saved-index fallback), normalize retained fallback full-body rows back to outline granularity before storing `HistoryState.turns` / `model.turns`, seeding their full bodies into `BodyHydrator`'s bounded RAM LRU so visible disclosures stay readable without a flash.
    - **Durable mutation outbox reconciliation on `DeltaOnly: true`:** Extend `collectAuthoritativeMutationIds(resp)` to include `resp.changes?.items` and `resp.changes?.turns[].items`, and union held `clientMutationId`s from `published.history?.turns ?? published.turns` into `authoritativeIds` and `responseTranscriptIds` before calling `reconcileIdentities`, `restoreProvenAbsent`, and `reconcileAcceptedCopies`.
    - In `applyNotification` (`reducer.ts`), drop any prior `ephemeralFlush: true` rows when an admitted newer `history/updated` advances `snapshot.length > held.length`.
    - Force `"replace"` on admitted `resp.replacedHeldHistory === true` (when `!historyFallback(resp)`).
    - Scope equal-version full-body precedence in `mergeTranscriptItemVersioned` strictly to full-body views (legacy peers or active saved-index fallback), and ensure `mergeReplacedItem` never copies stripped body fields from a lower-version held item onto a higher-version `bodyOmitted: true` item.
- **`evener/thread/history/turns/list` with `itemsView: "outline"`:**
  - Preserve `params.ItemsView == "outline"` in `listItemTurns` (`cmd/evener-hub/app_rpc.go`).
  - Handle outline continuations statelessly in both `LocalDaemonSource` and `RemoteHubSource`: bypass `itemSnapshots`, 40-item hidden-prefix walks, and 1,024-candidate `itemPaging` buffers in `ItemCandidatesFromRead` and `ListItemCandidates` (before legacy snapshot/paging lookups), decoding cursor `(expectedIncarnation, before)` when present and verifying `response.Snapshot.Incarnation == expectedIncarnation` (returning `TranscriptItemCursorStale` on mismatch).

##### B. New Stateless Method: `evener/thread/history/items/fetch` (`ScopeBoth`)
- **Params:** `ref` / `threadId`, `incarnation` (required fence; mismatch returns `TranscriptItemCursorStale`), `positions` (1 to 64 `ThreadItemPosition`s).
- **Response:** `snapshot`, `bootGeneration`, `epoch`, `servingFacts`, `items` (full projected items enriched via `enrichSourcedThreadImages` / remote route rewriting, soft `2 MiB` uncompressed budget, single oversized item still returned), `remainingPositions`, `missingPositions`.
- **Dispatch:** Non-subscribing, stateless, registered in `concurrentDispatchMethod` (`internal/appserver/dispatch.go`) so slow WAN/SSH body fetches never head-of-line block `turn/start`, `turn/interrupt`, or approvals, and classified as `"read"` in `daemonRetirementAccessKinds`.

##### C. `RelaySession`, `LocalDaemonSource`, and `RemoteHubSource` Contracts
- **Up-front feature gating:** Check `client.Features().HistoryOutlineV1` before mutating `RelaySession` state (`s.readParams`, `lease.subscribedRefs`) or forwarding on non-subscribing `LocalDaemonSource` paths (`ReadThreadAtEntry`, `readThreadWindowPages`, `ListTurns`) and `RemoteHubSource` paths (`ReadThread`, `ReadItemCandidates`, `ListItemCandidates`, `ListTurns`, `FetchHistoryItems`). Return `ErrorOutlineUnsupported` (never `CodeMethodNotFound`) for `itemsView: "outline"`, and clamp non-outline `itemLimit <= 40` when the peer lacks `HistoryOutlineV1`.
- **Relay subscription demand and recovery invariants (`relay_session.go`):**
  - Track subscription demand by the daemon's canonical resolved delivery key (`rootRef` for the root thread and any bare instance ID serving it, else bare `threadID` for descendants), retaining each lease entry's wire selector for withdrawal and replaying the stable `rootRef` on root recovery.
  - Keep `recoveryReadPlanLocked()` strictly metadata-only (`IncludeTurns: false`, no `ItemsView`/`ItemLimit`/`HeldSnapshot`/`TurnWindow`), returning `nil` when no live target is demanded so `recoverCanonicalFeed()` exits cleanly.
  - Guard against closed-lease races (re-verify lease membership under `s.mu` after `ensureConnection` and `commandGate`) and post-capture errors: limit rollback and orphan withdrawal strictly to demand added by the failed read, preserving any demand the lease already held for that delivery key (rolling back newly added demand directly only on proven pre-capture rejections; on other post-capture failures or cancellation, remove only that newly added entry and queue idempotent `dropOrphanedSubscriptions` under `commandGate`).
- **`RemoteHubSource` invariants (`remote_hub_source.go`, `remote_hub_refs.go`):**
  - Preserve caller's `ThreadID` (including `""`) on ref-only candidate calls (`ListItemCandidates`, `ReadItemCandidates`).
  - Route versioned read/list calls through helpers using `client.ThreadRead` / `client.ThreadTurnsList` so `ServingFacts` propagate, legacy remote hubs downgrade cleanly, and `translateOut` rewrites refs, actors, and image URLs.
  - Translate `OutlineMeta.Delegate.TranscriptRef` and delta `Changes.Items` image URLs across all typed responses (including `ThreadHistoryItemsFetchResponse`) so remote delegate links and images stay in the remote `<host>:<child>` namespace.

#### 6.2 Pre-Extracted Outline Metadata Contract and Sidecar Index v9 (`internal/transcriptindex` + `internal/apptranscript`)
Per Jesse's ruling, `transcriptindex` v9 pre-extracts compact display metadata once at index build/extend time so collapsed rows render identically to full items with zero body fetches and zero per-request disk reads of source files.

Add optional fields to `appwire.ThreadItem`:
- `BodyOmitted bool` (`json:"bodyOmitted,omitempty"`)
- `BodyBytes int` (`json:"bodyBytes,omitempty"`)
- `EphemeralFlush bool` (`json:"ephemeralFlush,omitempty"`, stamped on synthetic trailing unpaired `communicate` items so they are never persisted to disk)
- `OutlineMeta *ThreadItemOutlineMeta` (`json:"outlineMeta,omitempty"`):
  - `SummaryTarget string` + `SummaryDetail string` (pre-extracted tool target such as path/url/pattern/clipped command and stats suffix such as line range, hit/entry/match count, `+N -M` diff stats, file list, byte count)
  - `TaskMutation *bool` + `TaskSummary string` (`task_list` suppression gate and folded summary)
  - `Delegate *OutlineDelegateMeta` (`delegateId`, `transcriptRef`, `status`, `reason`, `error`, `exhaustionBudget`, `exhaustionLimit`, `promptPreview`, `action`, `runningInBackground` for `delegate` / `delegate_send` rows, `SubagentCard`, and `open ⤢` links)
  - `FirstSubstantiveLine string` (UTF-8-safe 256-byte cap for `> 16 KiB` `agentMessage` quotes in `SubagentCard`, matching full-body quote cap)
  - `JobSummary string` + `WatchSummary string` + `WatchHasBody *bool` + `WatchRecords []OutlineWatchRecord` (`job_*` summaries and `EntityRef` watch hover cards)
  - `AskUser *OutlineAskUserMeta` (compact `{ questions: [{ header, question, optionLabels, optionDetails, multiSelect, why, ifUnanswered }] }`)
  - `BinaryPayloadKind string` (`"image"` or `"document"` for `read_file`)
  - `OutputImagePaths []string` (up to 8 image-extension paths extracted once from shell/patch output)
  - `ThoughtCharCount int` + `ThoughtPreview string` (exact token estimate and preview line for collapsed `ThinkBlock`)
  - `RoutineNotification *bool` + `NotificationHeaders []OutlineNotificationHeader` (oversized `steering` notifications)
  - `HasQuietYieldCommentary bool` + `EchoesTurnError bool` (`systemMessage` classifiers)

**Per-item stripping rules (single source of truth in Go `StripToOutline` in `internal/apptranscript`):**
- Keep all scalar identity, ordering, authorship, lifecycle, status, timing, error, `exitCode` (promoting legacy `[exit N]` tail exits before stripping), `eventKind`, `source`, `steeringKind`, `clientMutationId`, `conversationInputIds`, `observation`, and `outputImages` route fields intact.
- `userMessage` / `agentMessage`: keep `text` inline when `<= 16 KiB`; if larger, retain a `<= 512`-byte preview and set `bodyOmitted = true`, `bodyBytes = len(original)`.
- `steering`: keep `text` inline when `<= 16 KiB`; if larger, populate `outlineMeta.routineNotification` + `notificationHeaders` (or retain a `<= 512`-byte non-XML preview for plain prose) and set `bodyOmitted = true`, `bodyBytes`.
- `systemMessage`: keep `text` inline when `<= 2 KiB` and `raw` inline when `<= 2 KiB`. Above `2 KiB`, clear `text` for collapsible scaffolds (`system_prompt`, `compaction`, `notes-context`, `memory-context`) or retain a `<= 512`-byte preview for non-scaffolds (`warning`, `error`, `round_timings`, `approval_decision`, plain notice, auto-hydrated when visible), retain essential classifier subfields on `raw` (`{ memoryContext: { scope, state, truncated, content: "" } }` so `parseMemoryContext` in `memoryContext.ts:49-60` still recognizes the row, `{ warning: { code, title, hint } }`, and `compaction`/`pluginLoaded`/`approvalDecision`/`roundTimings` summaries), and set `bodyOmitted = true`, `bodyBytes`.
- `commandExecution`: keep `description` always; keep `argumentsJson` inline when `<= 2 KiB` (up to `<= 16 KiB` for `ask_user` so multi-question prompts work immediately in `AskDock`); keep `output` inline when `<= 512` bytes; keep `raw` inline when `<= 2 KiB`. Populate `outlineMeta` from the full item (`SummaryTarget` preserves the exact unclipped file path for single-file tools like `read_file`/`write_file`/`edit_file`, and `filePathArg` in `toolSummaries.ts:86-88` falls back to `outlineMeta.summaryTarget` on outlined rows so collapsed "Open beside" actions keep their path and working-directory check without body hydration; other tools carry display target and `SummaryDetail`); when stripping clears or truncates `argumentsJson`, `output`, or `raw`, clear the oversized field cleanly (no synthetic partial JSON re-serialization) and set `bodyOmitted = true` and `bodyBytes`. Complete inline calls keep `bodyOmitted = false`.
- `reasoning`: keep `text` inline when `<= 512` bytes; if larger, clear `text`, populate `outlineMeta.thoughtCharCount` and `thoughtPreview`, and set `bodyOmitted = true`, `bodyBytes = len(original)`.
- **Live client normalization without Go/TS duplication:** Because Go attaches `OutlineMeta` on live `history/updated` frames (leaving full payloads intact on the wire for `BodyHydrator` and `itemBodies`), the client normalizes live items for `HistoryState.turns` and `TranscriptCachePort.outlineItems` using the exact same thresholds, bounded previews, and `systemMessage.raw` classifier subfields (including `{ memoryContext: { scope, state, truncated, content: "" } }`) as `StripToOutline`, clearing oversized heavy payload fields while keeping Go's `outlineMeta` intact. Add cross-language parity fixtures verifying collapsed renderers, `filePathArg`, `parseMemoryContext`, and `EntityRef` watch hover cards match across full items, `StripToOutline(item)`, and client-normalized live items.

**Hub file-backed image enrichment (`cmd/evener-hub/output_images.go`):**
- Pre-filter by image extension (`.png`, `.jpg`, `.jpeg`, `.gif`, `.webp`, case-insensitive) before `os.ReadFile` on file tools.
- On outline egress, resolve file-backed `/doc/image` routes only for image-extension targets or `outlineMeta.outputImagePaths`.

**Sidecar v9 storage and linearizable cuts (`internal/transcriptindex`):**
- Bump `formatVersion` from `8` to `9`; `DirFor` (`internal/transcriptindex/dir.go:21-24`, hashing `projectionFor(formatVersion)` in `schema_identity.go:51-52`) already isolates v9 into its own `.index-<hash>` directory so v8 and v9 sidecars never clobber each other's `CURRENT` while older hubs still clean up v9 sidecars via the `.index-` prefix. Hold the superseded sidecar's nonblocking file lock continuously across its final age recheck and deletion during pruning.
- Add an append-only `outlines` file in each build directory and extend `itemRecord` with `Outline strRef` and `BodyBytes uint32`. Wire `outlines` into crash-durability paths identical to `strings`, but keep `outlines` **unbuffered on idle handles** (direct `ReadAt` backed by OS page cache) to avoid multi-GiB idle hub RAM.
- Preserve linearizable `ReadAt(length)` cuts across all three view paths: borrow the read-only `outlines` reader on current and surgical views (zeroing `record.Outline` and `record.BodyBytes` in `truncateItemContributors` so truncated items re-strip cleanly), and disable `outlines` writes on fallback private prefix replay.
- Include `prelude` (`Entry: 0`, stripped) and `pendingFlush` (tagged `EphemeralFlush: true`) in `Index.Outline` / `Index.OutlineSince`, and add `Index.CandidatesAt(positions)` for batched `items/fetch` under one read lock.

#### 6.3 Compatibility, Legacy Page Limit, and Degraded Peers
- Keep omitted-limit default at `40` on `itemsView: "full"` / `"fragment"`, raising accepted max from `40` to `200` (bounded by `1 MiB`) only when `HistoryOutlineV1` is negotiated; clamp per-session legacy fallbacks and per-hop forwards to `<= 40` on older peers.
- Exclude `ErrorOutlineUnsupported` from live-failure saved-index fallback (`allowsPastFallbackAfterLiveReadFailure` and `listThreadTurns`) so live older daemons fall back to live full paging (`itemLimit: 40`) rather than stale saved-index history.
- Keep `watchThread(ref, { includeTurns: true })` on full bodies during Slice 2 and switch it to `itemsView: "outline"` in Slice 3 alongside updating `SubagentCard` to read `outlineMeta.firstSubstantiveLine`.

---

### Slice 3: Content-Addressed Local Cache and Viewport Body Hydrator (Web + `@evener/appwire-client`)

#### 6.4 `TranscriptCachePort` Interface and Transactional Write Invariants
The server transcript remains authoritative; the local cache is derived storage that a fresh read can always refill. Define a storage-agnostic async port in `cmd/evener-hub/frontend/src/stores/transcriptCachePort.ts` (shared record types in `@evener/appwire-client`):

```ts
export type OutlineWriteMode = "replace" | "delta" | "prepend";

export interface CacheSourceAuthority {
  readonly bootGeneration: string;
  readonly epoch: number;
  readonly incarnation: string;
  readonly snapshotLength: number;
}

export interface CacheFence {
  readonly clearEpoch: number;
  readonly refGenerations: Readonly<Record<string, number>>; // per-ref deletion generations
}

export interface OutlineCacheWrite {
  readonly hubScope: string;
  readonly cacheKey: string;
  readonly mode: OutlineWriteMode;
  readonly fence: CacheFence;
  readonly sourceAuthority: CacheSourceAuthority;
  readonly baseSnapshotLength?: number;                 // required for "delta"
  readonly expectedOldestPosition?: ThreadItemPosition; // required for "prepend"
  readonly pageSnapshotLength?: number;                 // required for "prepend" (>= stored.snapshotLength)
  readonly meta: CachedSessionMeta;
  readonly items: readonly CachedOutlineItem[];
  readonly turns: readonly CachedTurnScalars[];
}

export interface TranscriptCachePort {
  readonly kind: "indexeddb" | "ios-sqlite" | "memory";
  readFence(hubScope: string, refs: readonly string[]): Promise<CacheFence>;
  getSessionByRef(hubScope: string, ref: string): Promise<{ fence: CacheFence; session?: CachedSessionOutline }>;
  getSession(hubScope: string, cacheKey: string): Promise<{ fence: CacheFence; session?: CachedSessionOutline }>;
  putOutline(write: OutlineCacheWrite): Promise<CacheWriteOutcome>;
  getBodies(hubScope: string, cacheKey: string, keys: readonly string[]): Promise<Map<string, CachedItemBody>>;
  putBodies(hubScope: string, cacheKey: string, bodies: readonly CachedItemBody[], fence: CacheFence, requestedRefs: readonly string[]): Promise<CacheWriteOutcome>;
  deleteSessionsByRefs(hubScope: string, refs: readonly string[]): Promise<void>;
  clear(hubScope: string): Promise<{ committed: boolean; epoch: number }>;
  count(hubScope: string): Promise<number | undefined>;
  subscribeWrites(listener: () => void): () => void;
  close(): void;
}
```

**Data model (two durable fences, zero coverage chains, zero `PAGE_LIFETIME_NONCE`, zero silent holes):**
- `cacheKey = JSON.stringify([hubScope, hostId, sessionId, incarnation])`.
- **Two durable fences (surviving deletion and LRU eviction):**
  1. **`__clearEpoch`:** Per-hub monotonic counter advanced atomically inside `clear(hubScope)` alongside deleting all rows for `hubScope`, notifying `subscribeWrites` listeners (`Settings` `sessionCacheRow.tsx`).
  2. **`refGenerations`:** Per-`(hubScope, ref)` monotonic counter incremented unconditionally by `deleteSessionsByRefs(hubScope, refs)` (even before a session's first write lands, never deleted by LRU eviction).
  - Every `putOutline` and `putBodies` verifies `clearEpoch` and `stored(ref) === (fence.refGenerations[ref] ?? 0)` for every `ref` in `requestedRefs` inside its transaction. In addition, `putBodies` verifies `sessionMeta.get(cacheKey)` still exists in the same transaction (refusing `"session-missing"` after incarnation replacement or LRU eviction so delayed body writes never create orphan rows; re-opening the same `incarnation` after LRU eviction works cleanly on the first try because `itemBodies` is content-addressed by `(incarnation, transcriptKey, version)`).
- **Stores:**
  - `sessionMeta`: `{ cacheKey, hubScope, hostId, sessionId, requestedRefs, resolvedIdentity, incarnation, bootGeneration, epoch, snapshotLength, outlineComplete, oldestOutlinePosition, cachedHeader, savedAt, accessedAt, outlineBytes, bodyBytes }`.
  - `outlineItems`: keyed by `[cacheKey, posEntry, posItem, posSub]` (secondary index `[cacheKey, transcriptKey]`). Never stores `ephemeralFlush: true` items. Always represents one contiguous suffix `[oldestOutlinePosition .. snapshotLength]` (or complete history when `outlineComplete === true`).
  - `turns`: keyed by `[cacheKey, turnId]`.
  - `itemBodies`: keyed by `[cacheKey, transcriptKey]` with `{ version, item, encodedBytes, accessedAt }` (equal version is a no-op, higher version updates in place).

**Atomic write rules inside `putOutline` (single IDB transaction / SQLite savepoint):**
- **Source-authority ordering across `(hubScope, hostId, sessionId)`:** Compare `write.sourceAuthority` against any stored `sessionMeta` for `(hubScope, hostId, sessionId)` using `compareBootGeneration` first: refuse `"ignore"` (older boot), and on `"apply"` (same boot) refuse strictly older `epoch` (even across incarnations) or equal `epoch` with strictly older `snapshotLength` on the same `incarnation` (returning `"source-authority"`). Accept `"replace"` (newer boot), higher `epoch`, newer `snapshotLength` on the same `incarnation`, or a different `incarnation` at equal `epoch` (such as a rewritten `"daemonless"` saved index).
- `mode: "replace"`: After authority check, delete pre-existing `outlineItems` and `turns` for `cacheKey`, prune any superseded incarnations sharing `(hubScope, hostId, sessionId)` (including their `itemBodies`), write the fresh chunk and `sessionMeta`, and **preserve `itemBodies`** belonging to the incoming `cacheKey`.
- `mode: "delta"`: Require matching stored `incarnation`, compatible authority (allowing a newer `bootGeneration` to reset `epoch`), and contiguous/overlapping length `write.baseSnapshotLength <= stored.snapshotLength <= write.sourceAuthority.snapshotLength` (refusing `baseSnapshotLength > stored.snapshotLength` as `"predecessor-gap"` to prevent silent holes while accepting concurrent multi-tab overlapping flushes). Skip `ephemeralFlush: true` rows and items older than `oldestOutlinePosition` when `outlineComplete === false`; version-merge `outlineItems`/`turns`; advance `snapshotLength` / `bootGeneration` / `epoch`.
- `mode: "prepend"`: Require matching `incarnation`, compatible authority, `(entry, item, sub)` value equality between `write.expectedOldestPosition` and `sessionMeta.oldestOutlinePosition` (`comparePositions === 0` in TS, column comparison in SQLite), and `write.pageSnapshotLength >= sessionMeta.snapshotLength` (preventing an older cut from caching stale `v1` tool rows). Never advance `sessionMeta.snapshotLength` from a prepend.

#### 6.5 Cache Lifecycle, Legacy-Peer Policy, Eviction, and Live Recording
- **Opening an `HistoryOutlineV1` session:**
  1. Read `getSessionByRef` from `TranscriptCachePort` (racing local read against network hydration with a 5 s stall backstop), capturing `fence` atomically with the read.
  2. Re-verify `fence` against live store/cache state before painting cached rows and before sending `heldSnapshot`; discard the cached open if Settings Clear or session deletion ran concurrently.
  3. Issue subscribed `evener/thread/history/read` (`itemsView: "outline"`) with `heldSnapshot: { incarnation, length: snapshotLength }`: empty `deltaOnly` confirms in ~300 bytes; non-empty `deltaOnly` calls `putOutline(mode: "delta", baseSnapshotLength: held.length)`; `replacedHeldHistory` calls `putOutline(mode: "replace")` while preserving same-incarnation `itemBodies` and re-applying matching resident bodies from `BodyHydrator` before publish.
  4. When `outlineComplete === false` (> 1,000 items), prefetch the next older outline chunk once the reader crosses the midpoint of the oldest loaded chunk, plus 1 idle background chunk prefetch.
- **Clear-from-Settings suppression:** Reuse `cacheLifetime.ts` (`suppressed`, `clearSuppressed`, `suppressionHoldsPreClearHolders`, `freshForegroundLifetime`) as the single write gate checked by every `TranscriptCachePort` write path (including background warm-up). Reading and `BodyHydrator` stay live while suppressed; persistence resumes only on a fresh foreground acquisition after pre-clear holders release.
- **Legacy peers and live-failure fallbacks (decided by Jesse):** Sessions on peers lacking `HistoryOutlineV1` run in memory only (`itemLimit: 40`). Live-failure saved-index fallbacks (`fallbackReason !== undefined`) stay ephemeral in memory without overwriting `sessionMeta`; ordinary archived saved-index sessions persist normally.
- **Live updates (`history/updated`) and bounded write admission:** Route complete live bodies synchronously into `BodyHydrator`'s RAM LRU, normalize the recorded fragment to outline granularity before the reducer stores it in `HistoryState.turns`, and queue debounced (~250 ms or on turn settle) outline and body writes through `EntryWriteAdmission` (`entryWriteAdmission.ts`). Bind each pending live batch to the active feed lifetime and its initial verified `baseSnapshotLength`; if a delta write is refused with `"predecessor-gap"`, suspend further live delta commits for that session (while continuing to publish live updates in memory) until reconciled by an authoritative `evener/thread/history/read` using the committed `sessionMeta` (`incarnation`, `snapshotLength`) as `heldSnapshot` (or omitting `heldSnapshot` for a replacement outline when no usable cache entry exists), resuming live delta commits once that repair commits. If `EntryWriteAdmission` refuses a body write or storage stalls/fails, keep publishing outlines synchronously, release body write pins immediately, and let `BodyHydrator` recover evicted bodies on demand via `items/fetch`.
- **Two-tier LRU eviction (bodies first, outlines last):**
  - Web IndexedDB cap: `min(256 MiB, 25% of navigator.storage.estimate().quota)` (default 256 MiB), 30-day TTL.
  - Eviction order: (1) expired sessions, (2) oldest-accessed `itemBodies` in non-active sessions, (3) oldest-accessed `itemBodies` in the active session (preserving active outlines on disk and visible/pinned RAM bodies), (4) whole non-active sessions LRU (preserving `refGenerations` tombstones). If an optional body write still cannot fit, skip it cleanly and keep reading live.
- **Retiring legacy cache code:** Remove coverage-certificate, `PAGE_LIFETIME_NONCE`, and `nacl.hash` fingerprinting code in `sessionEntryCache.ts`, `transcriptRepository.ts`, and `entryTranscriptRoutes.ts`. Bump IndexedDB schema from v4 to v5, dropping v4 stores on upgrade.

#### 6.6 Viewport and On-Demand Body Hydrator
Add a per-session `BodyHydrator` owned by `threads.ts`:
- **Hydration triggers for `bodyOmitted === true` items:**
  - Visible/near-visible (`[visibleStart - 20, visibleEnd + 20]`): oversized `userMessage`, `agentMessage`, `steering`, and non-scaffold `systemMessage` items without disclosure buttons.
  - On disclosure open (any verbosity): immediate high-priority hydration (checking `TranscriptCachePort.getBodies` first, then `items/fetch`).
  - Any currently expanded row in `[visibleStart - 15, visibleEnd + 15]` (driven by actual expansion state: `expandDetailsByDefault`, `thinkingOpenByDefault`, tool `autoExpand` including `delegate` cards, or `disclosureStore`). Let `rowFromDelegateItem` fall back to `item.outlineMeta?.delegate` so `SubagentCard` mounts and starts `watchThread` immediately.
  - Collapsed rows render from `outlineMeta` with zero body fetch.
- **Batching and cancellation:** Coalesce positions over 16 ms into batches of up to 64, max 2 concurrent `items/fetch` RPCs per session, prioritizing visible rows and dropping stale queued overscan items. Keep `remainingPositions` pending for the next bounded fetch; complete an attempt only on received bodies or `missingPositions`.
- **Layered projection and true RAM cap:**
  - For `HistoryOutlineV1` sessions, normalize recorded items to outline granularity before the reducer stores them in `HistoryState.turns` (so `model.history.turns` and `model.turns` stay outline-only). Legacy sessions and live-failure ephemeral fallback pages retain full bodies in memory (if live-read failure hits a session whose retained outline has `bodyOmitted` items, `BodyHydrator` can still fetch their bodies from the saved source under matching session/item identity).
  - `BodyHydrator` maintains a per-session RAM LRU (200 items or 16 MiB, plus pins for expanded visible disclosures, active Find target, and `EntryWriteAdmission`-bounded live writes) keyed by `(incarnation, transcriptKey, version)` and layers resident bodies at display/projection time without mutating `model.history.turns` or `model.turns`.
  - **Direct `model.turns` consumers kept hydration-aware:**
    1. `useEntityView` / `watchRows` (`foldWatchSummaries` and `watchFoldKey`): read and key on `outlineMeta.watchRecords` plus `version` so watch hover cards work for `> 2 KiB` `job_watch list` results.
    2. `askDockStore` / `liveAskQuestions` / `askShared`: keep `ask_user` args inline up to `16 KiB`, auto-hydrate any still-omitted pending `ask_user` call, recognize `bodyOmitted` pending calls in `retainedQuestions`, and gate `carriesWholeReply` / `answeredAskUserReply` on `!reply.bodyOmitted` so `> 16 KiB` answers are never truncated behind a 512-byte recap.
    3. `SubagentCard` quotes and `watchThread`: switch `watchThread(ref, { includeTurns: true })` to `itemsView: "outline"` on `HistoryOutlineV1` peers and read `outlineMeta.firstSubstantiveLine` in `deriveQuotes`.
    4. Command Palette "In session" search (`findInSessionMatches`): share the same hydration-aware local search input as Find (zero network on typing).
  - Expanded disclosures waiting on hydration show a house `Skeleton` / `Loader`.

#### 6.7 Find in Session Behavior (Two-Phase Search, Decided by Jesse)
- **Phase 1 (Immediate local scan, zero network on typing):** Typing scans only the loaded outline and resident/cached bodies (never firing `items/fetch` on keystrokes, including rows scrolled into view or opened by typing-driven landing). When Phase 1 finds 0 hits while unsearched outline chunks or unhydrated searchable `bodyOmitted` items remain, `FindBar` shows `status: "unsearched"`, `canStepOlder: true`, and `moreHistory: true`.
- **Phase 2 (Explicit step-older and step-newer sweep, out-of-band):** Under `FindStatus: "searching"`, check `TranscriptCachePort.getBodies` first, then `items/fetch`, scanning all unhydrated `bodyOmitted: true` items searchable under the active `TranscriptDisplayConfigV1`:
  - **Older step (`Enter` / up control / `step(-1)`):** Sweep unhydrated searchable items newest-to-oldest between the current selection and the next older known hit before landing on that hit; when no older local hits remain, drain remaining outline chunks (`outlineComplete === false`) and continue newest-to-oldest. Keep `canStepOlder` (`useFindInSession.ts:622`) `true` (while `!seeking`) whenever an older known hit, an older unsearched searchable `bodyOmitted` item, or an unloaded older outline chunk remains.
  - **Newer step (`Shift+Enter` / down control / `step(+1)`):** Sweep unhydrated searchable items oldest-to-newest through the loaded outline from the current selection to the next newer known hit (or through the newest loaded item). Keep `canStepNewer` (`useFindInSession.ts:623`) `true` (while `!seeking`) whenever a newer known hit or a newer unsearched searchable `bodyOmitted` item exists in the loaded outline ahead of the selection. Reserve fetching older outline chunks strictly for the older step.
  - Keep `remainingPositions` pending across split responses in scan order.
- **Transient scanning, deduplication, and landing:**
  - Scan fetched bodies transiently (persisting to `TranscriptCachePort` opportunistically without evicting the 200-item viewport RAM LRU; a refused disk write does not interrupt the scan), resolving `rowIndex` dynamically by entry key.
  - Deduplicate hits by `itemId`: when Phase 2 scans a `bodyOmitted` item's full body, replace any Phase 1 preview match for that `itemId` (updating disclosure metadata if it matches, or removing the preview match and advancing cleanly if it does not).
  - Suspend `SETTLE_WINDOW_MS` while pinning only the selected match's body into `BodyHydrator` (handing over the in-memory swept body so landing does not depend on disk persistence); closing Find or changing the query cancels pending Phase 2 fetches and unpins Find's target.

#### 6.8 Background Warm-Up (`backgroundTranscripts.ts`)
Update `backgroundTranscripts.ts` to hydrate Live sessions via `evener/thread/history/read` with `itemsView: "outline"` and `heldSnapshot` (low priority, max 2 concurrent background reads, outline-only). Respect `cacheLifetime.ts` clear suppression so warm-up never writes a suppressed session back to disk.

---

### Slice 4: Durable iOS SQLite `TranscriptCachePort` Adapter (`HubWebView` + `expo-sqlite`)

#### 6.9 Capability Detection, `docNonce` Fencing, and Chunked Bridge Protocol
1. **`mobile-native/src/hubWeb/HubWebView.tsx`:** Append `EvenerSQLiteCache/1` to `applicationNameForUserAgent`.
2. **`cmd/evener-hub/frontend/src/shell/iPhoneHost.ts`:** Add `hasIPhoneSQLiteCache()` checking `EvenerNative/1` + `EvenerSQLiteCache/1`; when true, `threads.ts` selects `IOSQLiteTranscriptCachePort`.
3. **Bridge protocol and `docNonce` lifecycle fencing:**
   - Generate request IDs and `docNonce` via `createSecureUUID()` (`stores/secureUUID.ts`) so plain-HTTP tailnet/LAN hubs work identically to HTTPS.
   - `IOSQLiteTranscriptCachePort` initializes its own `docNonce` lazily on first use (independent of `AppShell`'s `connectIPhoneHost` mount order) and rotates `docNonce` (rejecting in-flight promises) on `window` `pageshow` when `event.persisted` is true (bfcache restore).
   - Every envelope carries `docNonce`:
     - Web -> Native (`ReactNativeWebView.postMessage`): `{ type: "transcriptCacheReq", docNonce, id, op, payload }` (chunked via `transcriptCacheReqChunk` at `<= 256 KiB`).
     - Native -> Web (`web.current?.postMessage`): `{ type: "transcriptCacheRes", docNonce, id, ok, result | error, storageFailure? }` (chunked via `transcriptCacheChunk` at `<= 256 KiB`).
   - **Why `docNonce` + existing fences suffice:**
     - Native echoes `docNonce` on every reply/chunk, and Web drops any message whose `docNonce !== currentDocNonce` (blocking late `evaluateJavaScript` replies across reloads, bfcache, and process restarts).
     - Native keys partial inbound chunk buffers by `(docNonce, id)` (with a short TTL and cap) and drops them on `onContentProcessDidTerminate` or unmount, so chunks from two documents never mix.
     - Inbound writes already come from the same authenticated hub main frame (`RNCWebViewImpl.m` main-frame check + `hubPagePath(origin, nativeEvent.url)` + native `profile.id` binding) and are gated inside SQLite by `clearEpoch`, `refGenerations`, and `sourceAuthority`, so a late in-flight write from a reloading document is either still valid or refused atomically.
   - Web validates inbound messages with `iPhoneCommand(event)` (`event.source === null && event.origin === ""`).

#### 6.10 Native Async SQLite Store and iCloud Backup Exclusion (`mobile-native/src/hubWeb/hubTranscriptCache.ts`)
- **Backup-excluded directory:** Add one small native iOS method `transcriptCacheDirectory()` in the existing `mobile-native/patches/react-native-webview+14.0.1.patch` (`RNCWebViewModule.mm`, next to `clearWebsiteDataStore`) or a dedicated tiny Expo iOS module that creates `<App>/Library/Application Support/EvenerTranscriptCache`, sets `NSURLIsExcludedFromBackupKey = @YES`, and returns its path for `openDatabaseAsync("evener-transcript-cache.db", {}, dir)`.
- **Non-blocking async SQLite:** Open one process-lifetime `SQLiteDatabase` handle via `openDatabaseAsync` behind a serialized async queue so native header chrome and gestures stay responsive; unit tests run the same SQL over an async `node:sqlite` adapter.
- **SQLite schema (7 tables):**
  - `cache_state (hub_id TEXT NOT NULL, key TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY (hub_id, key))` (`clear_epoch`)
  - `ref_generations (hub_id TEXT NOT NULL, ref TEXT NOT NULL, generation INTEGER NOT NULL, PRIMARY KEY (hub_id, ref))`
  - `session_meta (hub_id TEXT NOT NULL, cache_key TEXT NOT NULL, host_id TEXT NOT NULL, session_id TEXT NOT NULL, incarnation TEXT NOT NULL, boot_generation TEXT NOT NULL, epoch INTEGER NOT NULL, snapshot_length INTEGER NOT NULL, outline_complete INTEGER NOT NULL, oldest_entry INTEGER, oldest_item INTEGER, oldest_sub INTEGER, meta_json TEXT NOT NULL, outline_bytes INTEGER NOT NULL, body_bytes INTEGER NOT NULL, saved_at INTEGER NOT NULL, accessed_at INTEGER NOT NULL, PRIMARY KEY (hub_id, cache_key))` + index on `(hub_id, host_id, session_id)`
  - `session_refs (hub_id TEXT NOT NULL, ref TEXT NOT NULL, cache_key TEXT NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY (hub_id, ref, cache_key))` + index on `(hub_id, cache_key)`
  - `outline_items (hub_id TEXT NOT NULL, cache_key TEXT NOT NULL, pos_entry INTEGER NOT NULL, pos_item INTEGER NOT NULL, pos_sub INTEGER NOT NULL, transcript_key TEXT NOT NULL, version INTEGER NOT NULL, body_omitted INTEGER NOT NULL, body_bytes INTEGER NOT NULL, item_json TEXT NOT NULL, PRIMARY KEY (hub_id, cache_key, pos_entry, pos_item, pos_sub))` + index on `(hub_id, cache_key, transcript_key)`
  - `turns (hub_id TEXT NOT NULL, cache_key TEXT NOT NULL, turn_id TEXT NOT NULL, version INTEGER NOT NULL, turn_json TEXT NOT NULL, PRIMARY KEY (hub_id, cache_key, turn_id))`
  - `item_bodies (hub_id TEXT NOT NULL, cache_key TEXT NOT NULL, transcript_key TEXT NOT NULL, version INTEGER NOT NULL, encoded_bytes INTEGER NOT NULL, accessed_at INTEGER NOT NULL, item_json TEXT NOT NULL, PRIMARY KEY (hub_id, cache_key, transcript_key))` + index on `(hub_id, accessed_at)`
- **Disk budget:** **512 MiB** aggregate default across hubs on iOS using the same two-tier LRU eviction order (expired sessions -> non-active `item_bodies` -> active `item_bodies` -> non-active whole sessions, preserving `ref_generations`).
- **Non-wedging hub deletion cleanup:**
  1. Record `hubId` in a tiny persisted `pendingDeletedHubIds` set before calling `profiles.remove(hubId)` (removing it from that set only once SQLite deletion finishes, or if `profiles.remove` throws before saving).
  2. In `clearHubWebData(hubId)`, run `web.clearWebsiteDataStore(hubId)` and SQLite deletion in `try/finally` with a 2 s timeout on the SQLite wait so a stalled DB operation never wedges `removeSavedHub`.
  3. On app launch, sweep any `hubId` still listed in `pendingDeletedHubIds` that is absent from the saved profile list (skipping the sweep if profile storage fails to load so healthy hubs are never wiped).
- **Fault handling:** Any SQLite storage failure or 5 s bridge timeout returns a non-fatal miss/refusal to web so the transcript remains readable live from the hub.

---

## 7. Decisions Made Here

### Decided by Jesse
1. **Pure AppWire:** Keep all history sync on AppWire (riding on Spec 1's transport compression); no out-of-band HTTP endpoints.
2. **Replace legacy cache directly:** Skip interim patches to the coverage-certificate cache and retire it in Slice 3.
3. **Pre-extract compact display metadata in `transcriptindex` v9:** Keep collapsed renderers and `EntityRef` watch hover cards faithful with zero body fetches.
4. **Uncached in memory for legacy peers:** Older daemons and remote hubs lacking `HistoryOutlineV1` fall back to in-memory legacy paging (`itemLimit: 40`), and live-failure saved-index fallbacks stay ephemeral in memory.
5. **Two-phase Find in Session:** Scan loaded outline and cached bodies immediately on typing (zero network on keystrokes), then sweep unhydrated bodies out-of-band on explicit `Enter` / `Shift+Enter` steps without evicting the viewport RAM LRU.
6. **Durable iOS SQLite cache behind `HubWebView`:** Back `TranscriptCachePort` with async `expo-sqlite` in an iCloud-backup-excluded `Application Support` directory over a chunked bridge.

### Key Engineering Calls
1. **Two durable cache fences (`clearEpoch` + `refGenerations`):** Checking `sessionMeta` existence inside `putBodies` plus `compareBootGeneration`/`(epoch, snapshotLength)` authority ordering prevents orphaned bodies, stale overwrites, and LRU cold-open deadlocks without extra per-incarnation or per-session CAS tables.
2. **Fall back to a fresh outline read on rare unpaired `PendingCommunicate` tails:** Skipping `DeltaOnly` when `PendingCommunicate` is true keeps `transcriptindex` update logs and `history/updated` frames simple; `EphemeralFlush: true` prevents disk persistence and clears on the next live update or outline read.
3. **Go as single source of truth for `OutlineMeta`:** Over-threshold tool `argumentsJson` clears cleanly while `OutlineMeta.SummaryTarget`/`SummaryDetail` carries collapsed display fields, avoiding duplicated partial-JSON builders across Go and TypeScript.
4. **`docNonce` + SQLite cache fences for `HubWebView`:** Echoing a per-document `docNonce` (rotated on `pageshow` bfcache restores) and keying chunk buffers by `(docNonce, id)` keeps Slice 4's native patch down to one `transcriptCacheDirectory()` helper for `NSURLIsExcludedFromBackupKey`.

## 8. What's Left to the Builder

- Exact file layout and module boundaries inside `internal/transcriptindex`, `internal/apptranscript`, `cmd/evener-hub`, `cmd/evener-hub/frontend/src/stores`, and `mobile-native/src/hubWeb`.
- Generated AppWire schema and TypeScript wiring (`make generate`, `appwire-client/typescript/types.gen.ts`).
- Choice between adding `transcriptCacheDirectory()` to `RNCWebViewModule.mm` in `mobile-native/patches/react-native-webview+14.0.1.patch` vs a tiny dedicated Expo iOS module.
- Exact PR decomposition per slice, confirming measured production line counts with Jesse before coding any PR over budget.
- **Verification matrix:**
  - **Go unit/race/fuzz tests:** `transcriptindex` v9 format-isolated `DirFor` mixed-version v8/v9 safety, lock-held pruning, unbuffered `outlines` memory bounds, all three `ReadAt(length)` cut paths, `prelude`/`pendingFlush` inclusion, `CandidatesAt`; cross-language collapsed-renderer and watch-hover-card parity across full items, `StripToOutline`, and client-normalized live items (including `commandExecution` `bodyOmitted` staying false for complete inline calls); `itemsView: "outline"` validation, view-aware limits (1,000/2,000 outline, 200 negotiated full, 40 legacy clamp), frozen-enrichment binary-search `packItemCandidates`, `DeltaOnly`/`ReplacedHeldHistory` (including skipping `DeltaOnly` on `PendingCommunicate` and `wantPastTurns == false`), stateless `LocalDaemonSource`/`RemoteHubSource` outline continuations past 1,024 items, `RelaySession` feature-gating/canonical-demand/recovery safety, `items/fetch` concurrent dispatch and `"read"` retirement admission, and `RemoteHubSource` `OutlineMeta.Delegate.TranscriptRef` + image URL translation.
  - **Web Vitest + Playwright (`make test-web`, `make test-web-browser`):** Boot-restart acceptance (`boot=8, epoch=0`) and stale-boot discard on `DeltaOnly` and `ReplacedHeldHistory`; live-failure fallback preservation and live outline recovery normalizing fallback rows back to outline granularity; `DeltaOnly` durable mutation outbox reconciliation; `TranscriptCachePort` 2-fence invariants (`clearEpoch`, `refGenerations` delete-before-write & LRU survival, `putBodies` `session-missing` refusal, LRU cold-open re-caching without deadlock, contiguous/overlapping delta acceptance vs `predecessor-gap` refusal, prepend `comparePositions` + `pageSnapshotLength` check, `cacheLifetime.ts` clear suppression, two-tier LRU eviction including active-session body eviction); `BodyHydrator` RAM LRU cap (evicted bodies absent from `model.history.turns` and `model.turns`), `EntryWriteAdmission` pin release on refusal/stall, direct `model.turns` consumers (`useEntityView`, `askDockStore`, `SubagentCard` `watchThread` outline quotes, Command Palette search, `Fork from here` on omitted prompts); two-phase Find (zero network on typing, `canStepOlder` and `canStepNewer` symmetry for unsearched omitted bodies, Phase 2 preview-hit replacement, transient scan without viewport LRU eviction, `SETTLE_WINDOW_MS` suspension).
  - **Native unit tests (`node:sqlite` async harness) + iOS simulator qualification:** Chunked bridge (`<= 256 KiB`) over HTTPS and plain-HTTP (`createSecureUUID`) hubs, `docNonce` + `pageshow` bfcache rotation and `(docNonce, id)` chunk isolation, `NSURLIsExcludedFromBackupKey` check, 7-table schema and 512 MiB two-tier LRU eviction, and non-wedging `removeSavedHub` (`pendingDeletedHubIds` + 2 s bounded wait + launch sweep skipping unreadable profile storage).
