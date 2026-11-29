# Scrollback Virtualization and Transport Compression Implementation Plan (Spec 1)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Eliminate transcript scrollback jumps, add a gated 3-viewport upward lookahead with deeper item overscan, and enable WebSocket `permessage-deflate` plus SSH compression without changing AppWire history schemas or cache storage.

**Architecture:** Enable `CompressionNoContextTakeover` (512 B threshold) on AppWire WebSockets and `-o Compression=yes` on SSH remote-hub bridges. On the web frontend, flatten `TranscriptBody` from turn-level blocks to item-level rows keyed by immutable `stableEntryKey` (with an explicit per-mount stream-settlement handoff map), stabilize Mermaid and `ImageThumbnail` heights, harden `VirtualList` internal measurement and leaf-block partial-row backward compensation with zero new public props, and gate upward lookahead and `[data-turn-error]` error-pill clearing accurately.

**Tech Stack:** Go 1.24 (`github.com/coder/websocket` v1.8.14), React 19 + TypeScript 6.0.3 + `@tanstack/virtual-core@3.17.5`, Vitest, Biome, Playwright (`make test-web-browser`).

**Spec:** `docs/superpowers/specs/2026-11-27-scrollback-virtualization-and-compression-design.md`

## Global Constraints

- **Locked widget public props (`docs/developing-evener/design-system.md`):** Zero new public props on `VirtualList`, `ImageThumbnail`, or `MermaidDiagram`. All measurement, partial-row compensation, and media-dimension caching changes stay strictly internal to those widgets.
- **No raw HTML form elements outside `src/widgets`, no CSS reaching into widget DOM.**
- **Testing policy (`docs/developing-evener/testing.md`):** Never assert on human-readable copy/phrasing; assert behavior and DOM structure instead. Never write tests that test mocked behavior.
- **Formatting & gates (`AGENTS.md`):** Run `cd cmd/evener-hub/frontend && npx biome check --write <touched files>`, `npm run typecheck`, and targeted `npx vitest run <test files>` per task; avoid `noNonNullAssertion` and array-index keys. Run Biome from `cmd/evener-hub/frontend` and `make` targets from the repo root.
- **Zero AppWire history schema / sidecar / cache / iOS native changes** in Spec 1 (those belong to Spec 2).
- **Zero em-dashes in user-facing prose or comments where avoidable; keep comments invariant-focused (no PR numbers or history).**

## Review Focus

1. **Mermaid diagram growing or its loading placeholder shrinking above a visible paragraph inside one settled `AgentMessageItem`:** `VirtualList` must descend through `[data-message-body]` / `.stream` / `<Markdown>` / `<MarkdownSlice>` wrappers to the leaf block so the paragraph does not jump, while `ImageGallery` growth below prose inside `UserMessageItem` applies zero shift. (Pinned in Task 3 and Task 7.)
2. **Consecutive mixed resizes across layout commits and partial-only iOS momentum flushes:** `onChange -> recordReadingPoint()` must not corrupt `pendingCrossingAdjustmentRef`, and an iOS gesture with TanStack deferred delta `0` must still flush `deferredPartialAdjustmentRef` on settle without double-adjusting or overwriting a simultaneous TanStack flush. (Pinned in Task 3.)
3. **Stream-to-recorded settlement with one thought plus two replies in the same round sharing a Find term:** `StreamSettlementMap` must preserve the mounted DOM node, migrate `ThinkBlock` disclosure state, resolve captured stream anchors, and keep Find's `indexOfMatch` on the matching `itemType` instead of jumping from a reply to a thought. (Pinned in Task 4 and Task 5.)
4. **Expanded coalesced group prepends (`quietYieldGroup` / `toolRun` / `systemGroup` / `intentGroup`) and empty leading turn prepends:** Prepending into an expanded group or collapsing 3 live tools into a `toolRun` must anchor on the visible surviving inner member and migrate explicit disclosure; prepending above an empty `items: []` turn must still classify as prepend without inflating `pillCount`. (Pinned in Task 4, Task 5, and Task 6.)
5. **Find typing after an earlier scroll-up and hidden-page stalls at `scrollTop = 0`:** Scrolling up once, then typing a Find query whose match lands in the 3-viewport band via `jumpToRow` must retire `readerScrolledUpRef` and trigger zero older-page loads; flicking to `scrollTop = 0` when the next page is completely hidden by Chat verbosity must continue loading on cursor advance. (Pinned in Task 6.)

---

### Task 1: WebSocket `permessage-deflate` and SSH `-o Compression=yes`

**Files:**
- Modify: `internal/appserver/websocket.go:130-140`
- Modify: `appwire/ws_transport.go:60-70`
- Modify: `cmd/evener-hub/internal/sshconn/runner.go:252-265`
- Test: `internal/appserver/websocket_test.go`
- Test: `appwire/ws_transport_test.go`
- Test: `cmd/evener-hub/internal/sshconn/runner_test.go:56-98,123-147,177-195`

**Interfaces:**
- Consumes: `github.com/coder/websocket` v1.8.14 (`AcceptOptions`, `DialOptions`, `CompressionNoContextTakeover`).
- Produces: Compressed AppWire WebSocket accept/dial defaults (`CompressionMode: websocket.CompressionNoContextTakeover`, `CompressionThreshold: 512`) and SSH `sshBaseArgv` including `"-o", "Compression=yes"`.

- [ ] **Step 1: Write failing Go tests for WS compression negotiation and SSH `-o Compression=yes`**
  - In `internal/appserver/websocket_test.go`, add `TestServeWebSocketNegotiatesPerMessageDeflate` verifying:
    1. An HTTP upgrade requesting `Sec-WebSocket-Extensions: permessage-deflate` receives a response header containing `permessage-deflate` and `server_no_context_takeover` / `client_no_context_takeover`, and round-trips a >2 KiB JSON message cleanly.
    2. A peer dialing with `CompressionDisabled` (no `Sec-WebSocket-Extensions`) still connects and round-trips uncompressed frames cleanly.
  - In `appwire/ws_transport_test.go`, add `TestDialWebSocketWithHeadersOffersPerMessageDeflate` verifying the upgrade request sent by `DialWebSocketWithHeaders` includes `permessage-deflate` in `Sec-WebSocket-Extensions` and round-trips both `< 512` B and `> 2 KiB` messages against a compressed server.
  - In `cmd/evener-hub/internal/sshconn/runner_test.go`, update the four exact `channelArgv` expectations (`TestChannelArgv`, `TestChannelArgvDefaultsAndEmptyPath`, `TestChannelArgvCarriesConfigNotAddr`, and the key-path/identity argv case around lines 177-195) to expect `"-o", "Compression=yes"` in `sshBaseArgv` before `"--"`.

- [ ] **Step 2: Run Go tests to verify they fail before implementation**
  - Run: `go test ./internal/appserver -run TestServeWebSocketNegotiatesPerMessageDeflate && go test ./appwire -run TestDialWebSocketWithHeadersOffersPerMessageDeflate && go test ./cmd/evener-hub/internal/sshconn -run TestChannelArgv`
  - Expected: FAIL on all three targets (no compression header, no `Compression=yes` flag).

- [ ] **Step 3: Implement WS `permessage-deflate` and SSH `-o Compression=yes`**
  - In `internal/appserver/websocket.go:134`, pass `&websocket.AcceptOptions{CompressionMode: websocket.CompressionNoContextTakeover, CompressionThreshold: 512}` to `websocket.Accept(w, r, ...)`.
  - In `appwire/ws_transport.go:61`, set `CompressionMode: websocket.CompressionNoContextTakeover` and `CompressionThreshold: 512` on `&websocket.DialOptions{...}` in `DialWebSocketWithHeaders`.
  - In `cmd/evener-hub/internal/sshconn/runner.go:252-264`, add `"-o", "Compression=yes"` to `sshBaseArgv(o)` before any destination arguments.

- [ ] **Step 4: Run Go package suites with `-race` to verify pass**
  - Run: `go test -race ./internal/appserver/... ./appwire/... ./cmd/evener-hub/internal/sshconn/...`
  - Expected: PASS with 0 failures and clean test output.

- [ ] **Step 5: Commit**
  - Stage exact modified files and commit: `feat(transport): enable WebSocket permessage-deflate and SSH compression`.

---

### Task 2: Async Media Height Stabilization (`MermaidDiagram` & `ImageThumbnail`)

**Files:**
- Modify: `cmd/evener-hub/frontend/src/widgets/mermaid/renderState.ts`
- Modify: `cmd/evener-hub/frontend/src/widgets/mermaid/index.tsx`
- Modify: `cmd/evener-hub/frontend/src/widgets/mermaid/mermaid.module.css`
- Modify: `cmd/evener-hub/frontend/src/widgets/imagethumbnail/index.tsx`
- Test: `cmd/evener-hub/frontend/src/widgets/mermaid/mermaid.test.tsx` (or nearest existing mermaid test file)
- Test: `cmd/evener-hub/frontend/src/widgets/imagethumbnail/imagethumbnail.test.tsx`
- Test: `cmd/evener-hub/frontend/scripts/layoutguard/cases/read-file-image-600px/assert.mjs` (and its fixture harness if needed)

**Interfaces:**
- Consumes: Existing `MermaidDiagramProps` and `ImageThumbnailProps` (zero new public props).
- Produces:
  - In `widgets/mermaid/renderState.ts`: `noteMermaidSize(source: string, scheme: string, widthBucket: number, size: { height: number; aspectRatio?: number }): void`, `cachedMermaidSize(source: string, scheme: string, widthBucket: number): { height: number; aspectRatio?: number } | undefined`, plus reset hook in `resetMermaidRenderStateForTests()`.
  - Internal module-scoped bounded LRU (e.g., max 256 entries) in `widgets/imagethumbnail/index.tsx` caching `{ naturalWidth: number; naturalHeight: number; renderedWidth: number; renderedHeight: number }` keyed by `src`, plus test-only reset helper `resetImageThumbnailSizeCacheForTests()`.

- [ ] **Step 1: Write failing unit tests for Mermaid and `ImageThumbnail` height reservation**
  - For Mermaid: verify (a) initial uncached loading placeholder reserves ~180 px default min-height instead of collapsing to 0 px, (b) after a diagram finishes rendering and reports a measured height, unmounting and remounting the same `(source, scheme, widthBucket)` immediately reserves the cached height while loading, and (c) `resetMermaidRenderStateForTests()` clears cached sizes cleanly.
  - For `ImageThumbnail` (`imagethumbnail.test.tsx`): verify (a) when explicit `width`/`height` props are supplied, no cached override is applied (preserving existing fixed-box behavior), (b) when `width` and `height` are omitted (`ImageGallery size="large"` path), after an image's `onLoad` records `naturalWidth`/`naturalHeight` and `getBoundingClientRect()` dimensions, remounting that same `src` applies reserved inline dimensions while `!loaded` and clears the inline override once `onLoad` fires, and (c) if a mutable `/doc/image` URL reloads with new dimensions, the cache updates on `onLoad`.
  - Verify existing `read-file-image-600px` layoutguard stays compatible (and add a remount-before-decode assertion case if the harness supports cached remounts, or pin the exact sizing contract in Vitest + layoutguard).

- [ ] **Step 2: Run targeted Vitest tests to verify failure**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run src/widgets/mermaid src/widgets/imagethumbnail`
  - Expected: New tests FAIL while existing tests pass.

- [ ] **Step 3: Implement Mermaid size caching and `ImageThumbnail` internal dimension reservation**
  - In `widgets/mermaid/renderState.ts`: add a bounded LRU `Map` (cap 256) keyed by `${scheme}\0${widthBucket}\0${keyOf(source)}` storing `{ height, aspectRatio }`, cleared by `resetMermaidRenderStateForTests()`.
  - In `widgets/mermaid/index.tsx` & `mermaid.module.css`: compute `widthBucket = Math.round(containerWidth / 32) * 32` (defaulting to a fallback bucket before first width measurement), reserve cached height (or `180px` default `minHeight` when uncached) on the loading placeholder `<div className={CLASS.svg} aria-busy="true" />`, and measure/record the rendered SVG container height into `noteMermaidSize` once rendered. Keep `MermaidDiagramProps` unchanged.
  - In `widgets/imagethumbnail/index.tsx`: maintain a bounded module-scoped LRU `Map<string, CachedImageDimensions>` (cap 256). Track local `loaded` state reset when `src` changes. When `width === undefined && height === undefined && !loaded && src`, look up cached `{ naturalWidth, naturalHeight, renderedWidth, renderedHeight }` and apply reserved inline box sizing (`width: renderedWidth > 0 ? Math.min(renderedWidth, naturalWidth) : naturalWidth`, `aspectRatio: "${naturalWidth} / ${naturalHeight}"`, keeping `maxWidth: "100%"` / CSS `max-height` caps intact so `width: auto; height: auto` never collapses to `0px x 0px`). On `<img>` `onLoad`, capture `currentTarget.naturalWidth`, `currentTarget.naturalHeight`, and `getBoundingClientRect()`, update the LRU (refreshing mutable `/doc/image` URLs), and mark `loaded = true` so the inline reservation clears cleanly. Do NOT touch `widgets/markdown/index.tsx`.

- [ ] **Step 4: Run Biome, typecheck, and targeted tests**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write src/widgets/mermaid src/widgets/imagethumbnail && npm run typecheck && npx vitest run src/widgets/mermaid src/widgets/imagethumbnail`
  - Expected: Biome clean, `tsc` exits 0, all widget tests PASS.

- [ ] **Step 5: Commit**
  - Stage exact modified files and commit: `feat(widgets): cache Mermaid and ImageThumbnail dimensions across remounts`.

---

### Task 3: `VirtualList` Internal Fixes (`DEFAULT_OVERSCAN`, `delta === 0`, Leaf-Block Partial-Row Compensation)

**Files:**
- Modify: `cmd/evener-hub/frontend/src/widgets/virtuallist/index.tsx`
- Test: `cmd/evener-hub/frontend/src/widgets/virtuallist/virtuallist.test.tsx`
- Test: `cmd/evener-hub/frontend/src/widgets/virtuallist/virtuallist.prepend.test.tsx`

**Interfaces:**
- Consumes: `@tanstack/virtual-core@3.17.5` (`Virtualizer`, public `instance.scrollOffset`, `measurementsCache`, `itemSizeCache`), existing `VirtualListProps` and `VirtualListHandle` (zero new public props).
- Produces:
  - Internal `DEFAULT_OVERSCAN = 14`.
  - Fixed `isMeasurementReady()` (checks `measuredHeightsRef` AND `item.size` within `1.5` px) and unconditional `measuredKeysRef` tracking inside `measureElement` (handling `delta === 0`, `dynamic`-only callers without `onLayout`, and smooth-scroll first measurements).
  - Internal leaf-block reading-anchor tracking + single-baseline partial-row backward compensation via adjustment-mode `scrollToFn`, additive `clampedScrollRef`, `observeElementOffset` self-write echo suppression, public `instance.scrollOffset` sync, passive iOS touch/momentum detection (`touchstart`/`touchend` + 150 ms grace + rubber-band bounds), and serialized iOS deferred flushing (including partial-only when TanStack deferred delta is 0).

- [ ] **Step 1: Write failing unit tests covering every hardened `VirtualList` invariant**
  - In `virtuallist.test.tsx` / `virtuallist.prepend.test.tsx`, add tests verifying:
    1. `isMeasurementReady()` returns `true` when measured DOM height exactly matches `estimateSize` (`delta === 0`) AND when heights differ within `1.5` px fractional rounding, for BOTH `onLayout`-supplied and `dynamic`-only (no `onLayout`) callers, and returns `false` when `measuredHeightsRef` matches DOM height while `item.size` is stale by `> 1.5` px.
    2. First-measurement vs re-measurement tracking via `measuredKeysRef` works for `delta === 0`, `dynamic`-only nonzero measurements, and measurements occurring during `scrollState.behavior === "smooth"`.
    3. Backward partial-row resize (`item.start < offset < item.end`, `_delta != 0`, not at end):
       - **Mermaid above visible paragraph inside `[data-message-body]` -> `<Markdown>` wrapper:** leaf paragraph shifts down `+120` px while wrapper top stays unchanged -> `VirtualList` compensates by `+120` px.
       - **`ImageGallery` below visible paragraph inside `UserMessageItem`:** row grows `+200` px while leaf paragraph top shifts `0` px -> `VirtualList` returns `false` (zero adjustment).
       - **Mixed above-and-below growth inside one row (`+30` px above leaf block, `+70` px below -> `_delta = +100`):** applies exactly `+30` px via adjustment-mode `scrollToFn` (never calling `virtualizer.scrollToOffset`, never setting `pendingProgrammaticScrollRef`, synchronously updating `instance.scrollOffset`, updating `clampedScrollRef` additively, suppressing subpixel readback echo so `scrollDirection` does not flip).
       - **Consecutive mixed resizes across separate layout commits (`+20` px then `+10` px):** total adjustment is `+30` px (no baseline overwrite or double-subtraction).
       - **iOS momentum deferral:** during active touch/momentum, both (a) partial-only resize (TanStack deferred delta `0`) and (b) above-viewport full resize `+30` combined with crossing-row partial resize `+10` (in both orders) defer until settle and apply the exact combined `+40` without writing during momentum or overwriting the prior flush.
       - **`readingPoint`-less callers:** keep existing `!backward || item.end <= offset` behavior unchanged.
       - **Shrinking (`_delta < 0`) with a leaf-block anchor:** a Mermaid loading placeholder (~180 px) that shrinks when a shorter diagram renders above a visible paragraph compensates by the negative displacement exactly like growth (`-120` px wrapper shrink with the paragraph `top` shifting `-120` px applies `-120` px), with zero adjustment when the paragraph `top` does not move and the same internal adjustment path for mixed above-and-below shrink.

- [ ] **Step 2: Run targeted Vitest tests to verify failures**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run src/widgets/virtuallist`
  - Expected: New tests FAIL; existing tests pass.

- [ ] **Step 3: Implement the internal `VirtualList` fixes in `widgets/virtuallist/index.tsx`**
  - Update `DEFAULT_OVERSCAN` from `6` to `14`.
  - Always attach the `measureElement` wrapper whenever `dynamic` is `true`. Inside `measureElement`, read `key` from `instance.options.getItemKey(index)` (when index valid), record prior measurement state into a `prevMeasuredKeySnapshotRef` if needed for the current resize tick, record DOM height in `measuredHeightsRef`, and add `key` to `measuredKeysRef` unconditionally.
  - Update `isMeasurementReady()` to check `observed !== undefined && Math.abs(observed - rectHeight) <= 1.5 && Math.abs(rectHeight - item.size) <= 1.5` (preserving empty-row `0 === 0 === 0` case).
  - Implement internal `findVisibleLeafBlock(rowElement, viewportTop)` descending through `[data-message-body]`, `.stream`, `<Markdown>` root `<div>`, and `<MarkdownSlice>` wrappers to the first visible leaf block (`p, pre, blockquote, li, h1, h2, h3, h4, h5, h6, table, hr, [data-mermaid-diagram]`, or direct non-wrapper child like `ImageGallery`) with `rect.bottom > viewportTop`. Store `{ row, element, blockTop }` alongside `readingPointRef` inside `recordReadingPoint()`.
  - Implement single-baseline lifecycle: suppress `recordReadingPoint()` inside `onChange` while `pendingCrossingCommitRef` / `clampedScrollRef` is pending; refresh in post-commit `useLayoutEffect` after `clampedScrollRef` flushes and reset `pendingCrossingAdjustmentRef = 0`.
  - Implement adjustment-mode partial compensation (`scrollToFn(offset, { adjustments: roundedDelta, behavior: undefined }, instance)`), additive `clampedScrollRef`, `observeElementOffset` self-write echo reconciliation, public `instance.scrollOffset` sync, passive iOS touch/momentum tracking (`touchstart`/`touchend` + 150 ms grace + `0 <= cur <= max` rubber-band guard), separate `deferredPartialAdjustmentRef` flushed on settle (both partial-only and additive post-TanStack), and reset on programmatic scroll (`options.adjustments === undefined`).

- [ ] **Step 4: Run Biome, typecheck, and `virtuallist` tests**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write src/widgets/virtuallist/index.tsx src/widgets/virtuallist/virtuallist.test.tsx src/widgets/virtuallist/virtuallist.prepend.test.tsx && npm run typecheck && npx vitest run src/widgets/virtuallist`
  - Expected: Clean Biome, 0 TS errors, all `virtuallist` tests PASS.

- [ ] **Step 5: Commit**
  - Stage exact modified files and commit: `fix(virtuallist): harden delta-zero readiness, overscan, and leaf-block backward growth`.

---

### Task 4: `stableEntryKey`, `StreamSettlementMap`, Item-Level `transcriptRowsForProjection`, and `SeenDivider` `data-turn-id`

**Files:**
- Create: `cmd/evener-hub/frontend/src/panes/session/transcript/stableEntryKey.ts`
- Create: `cmd/evener-hub/frontend/src/panes/session/transcript/transcriptRows.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/flow/SeenDivider.tsx`
- Test: `cmd/evener-hub/frontend/src/panes/session/transcript/stableEntryKey.test.ts`
- Test: `cmd/evener-hub/frontend/src/panes/session/transcript/transcriptRows.test.ts`

**Interfaces:**
- Consumes: `TranscriptProjection`, `ProjectedTurn`, `ProjectedEntry`, `foldTurnEntries` (`toolRuns.ts`), `shouldGroup` (`messages/systemGrouping.ts`), `toolRendererFor` (`tools/`), `intentGroupId`, `quietYieldGroupId`.
- Produces:
  - `stableEntryKey.ts`:
    - `stableEntryKey(entry: ProjectedEntry): string` (`entry.kind === "intent" ? entry.id : (entry.item.transcriptKey ?? entry.id)`, never `round:<id>:<type>`).
    - `createStreamSettlementMap(): StreamSettlementMap` with `reconcile(entries: readonly ProjectedEntry[]): { migratedDisclosures: ReadonlyArray<{ from: string; to: string }> }`, `reactKeyFor(entry: ProjectedEntry): string`, `resolveAnchorId(id: string): string`, `reset(): void`.
    - `parseStreamItemType(streamId: string): string | undefined` (extracts `<type>` from `stream:<round>/<attempt>:<type>`).
  - `transcriptRows.ts`:
    - Discriminated `TranscriptBodyRow` union: `"item" | "toolRun" | "systemGroup" | "intentGroup" | "quietYieldGroup" | "turnFooter" | "seenDivider"`.
    - `transcriptRowsForProjection(projection: TranscriptProjection, showSeenDividerTurnId?: string): readonly TranscriptBodyRow[]`.
    - `transcriptAnchorEntriesForRows(rows: readonly TranscriptBodyRow[]): readonly TranscriptAnchorEntry[]`.
    - `transcriptEligibleDisclosureIdsForRows(rows: readonly TranscriptBodyRow[], projection: TranscriptProjection): readonly string[]`.
    - `transcriptSourceTurnRowIndexesForRows(rows: readonly TranscriptBodyRow[]): ReadonlyMap<string, number>` (maps each `turnId` to its LAST row: `turnFooter` if present, else last row of that turn).
    - `transcriptFirstRowIndexForTurn(rows: readonly TranscriptBodyRow[], turnId: string): number` and `transcriptSeenDividerRowIndex(rows: readonly TranscriptBodyRow[], turnId: string | undefined): number`.
  - `SeenDivider({ turnId?: string })`: stamps `data-turn-id={turnId}` directly on `[data-seen-divider]`.

- [ ] **Step 1: Write failing unit tests for `stableEntryKey`, `StreamSettlementMap`, and item-level `transcriptRowsForProjection`**
  - In `stableEntryKey.test.ts`:
    1. Recorded items with `roundId` and `transcriptKey` return `transcriptKey` (prepending an older reply in the same round does NOT change the second reply's `stableEntryKey`).
    2. `StreamSettlementMap.reconcile`: when an active `stream:r1/0:agentMessage` settles into recorded replies `[rep1, rep2]` (and a `reasoning` item in `r1`), `reactKeyFor(rep1)` stays `"stream:r1/0:agentMessage"`, `resolveAnchorId("stream:r1/0:agentMessage")` returns `stableEntryKey(rep1)`, `migratedDisclosures` emits `{ from: "stream:r1/0:reasoning", to: stableEntryKey(thought) }` when a streaming thought settles, call-bearing `communicate` previews are excluded, historical prepends NEVER bind stream aliases, and `reset()` clears all mappings.
  - In `transcriptRows.test.ts`:
    1. Flattens multi-item turns into `"item"`, `"toolRun"`, `"systemGroup"` (3+ consecutive joinable `systemMessage`s, row key `system-group:${stableEntryKey(first)}`, disclosure key `stableEntryKey(first)`), `"turnFooter"`, and `"seenDivider"` rows.
    2. Passes the original projected entries to `foldTurnEntries` first, then omits suppressed standalone entries (`task_list view`) and empty replies/thoughts when emitting virtual rows, and computes `toolCardPositions` (`"only" | "first" | "middle" | "last"`) across the emitted rows: verify that in a settled turn with two file reads, a successful `task_list view` (`fold: "never"`), and a third file read, the three reads stay individual emitted tool rows (not collapsed into a 3-call `toolRun`) while the silent `task_list view` emits zero virtual rows and leaves card adjacency intact.
    3. Emits `seenDivider` immediately before the first non-user row of `showSeenDividerTurnId`, after the last user row / before `turnFooter` when non-user entries are hidden, and **splits** cross-turn `intentGroup` / `quietYieldGroup` at `showSeenDividerTurnId` (even when `showSeenDividerTurnId` is a hidden empty turn between two quiet turns).
    4. `transcriptSourceTurnRowIndexesForRows` maps each turn to its last row (`turnFooter` when present); `transcriptEligibleDisclosureIdsForRows` uses `stableEntryKey` for thoughts/tools/`systemGroup` leaders and `run:${entries[0].id}` for `toolRun` rows (never stale `round:` keys).

- [ ] **Step 2: Run targeted Vitest tests to verify failure**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/transcript/stableEntryKey.test.ts src/panes/session/transcript/transcriptRows.test.ts`
  - Expected: FAIL (modules do not exist yet).

- [ ] **Step 3: Implement `stableEntryKey.ts`, `transcriptRows.ts`, and `SeenDivider.tsx`**
  - Implement `stableEntryKey.ts` with `stableEntryKey`, `parseStreamItemType`, and `createStreamSettlementMap` (strictly matching actively mounted stream overlays by `(roundId, type)` ordinal, excluding call-bearing items, returning disclosure migration pairs on bind).
  - Implement `transcriptRows.ts` extracting row-flattening logic cleanly from `TranscriptBody.tsx`: pass the original projected entries to `foldTurnEntries` first (preserving `fold: "never"` run boundaries such as successful `task_list view`), then omit suppressed standalone entries and empty replies/thoughts while emitting virtual rows and folding `systemGroup` (3+ joinable `systemMessage`s), compute `toolCardPositions` over the emitted rows so silent calls occupy zero space without breaking card adjacency, emit `turnFooter` only when a turn renders `TurnFailureEndCap` or `TurnSeparator`, split cross-turn `intentGroup` / `quietYieldGroup` at `showSeenDividerTurnId`, emit `seenDivider` with `turnId`, and key `quietYieldGroup` by `quietYieldGroupId(stableEntryKey(firstEntry))`.
  - Update `SeenDivider.tsx` to accept optional `turnId?: string` and set `data-turn-id={turnId}` on `[data-seen-divider]`.

- [ ] **Step 4: Run Biome, typecheck, and unit tests**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write src/panes/session/transcript/stableEntryKey.ts src/panes/session/transcript/stableEntryKey.test.ts src/panes/session/transcript/transcriptRows.ts src/panes/session/transcript/transcriptRows.test.ts src/panes/session/transcript/flow/SeenDivider.tsx && npm run typecheck && npx vitest run src/panes/session/transcript/stableEntryKey.test.ts src/panes/session/transcript/transcriptRows.test.ts`
  - Expected: Clean Biome, 0 TS errors, all tests PASS.

- [ ] **Step 5: Commit**
  - Stage exact files and commit: `feat(transcript): add immutable stableEntryKey, stream settlement map, and item-level row projection`.

---

### Task 5: Height Estimator, Measured-Height LRU, and `TranscriptBody` / `ConversationBody` / `TurnBlock` / `viewAnchor` / `findHits` Integration

**Files:**
- Create: `cmd/evener-hub/frontend/src/panes/session/transcript/rowHeightEstimator.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/TranscriptBody.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/TurnBlock.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/ConversationBody.tsx:450-495`
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/flow/viewAnchor.ts:50-130`
- Modify: `cmd/evener-hub/frontend/src/panes/session/find/findHits.ts:104-128,315-435`
- Test: `cmd/evener-hub/frontend/src/panes/session/transcript/rowHeightEstimator.test.ts`
- Test: `cmd/evener-hub/frontend/src/panes/session/transcript/TranscriptBody.test.tsx`
- Test: `cmd/evener-hub/frontend/src/panes/session/transcript/TranscriptBody.measuredZero.test.tsx`
- Test: `cmd/evener-hub/frontend/src/panes/session/transcript/TurnBlock.test.tsx`
- Test: `cmd/evener-hub/frontend/src/panes/session/find/findHits.test.ts`
- Test: `cmd/evener-hub/frontend/src/panes/session/transcript/flow/viewAnchor.test.ts`

**Interfaces:**
- Consumes: Task 4's `stableEntryKey`, `createStreamSettlementMap`, `parseStreamItemType`, `TranscriptBodyRow`, `transcriptRowsForProjection`, `transcriptAnchorEntriesForRows`, `transcriptEligibleDisclosureIdsForRows`, `transcriptSourceTurnRowIndexesForRows`, `transcriptSeenDividerRowIndex`, `SeenDivider`.
- Produces:
  - `rowHeightEstimator.ts`: `estimateTranscriptRowHeight(row: TranscriptBodyRow, context: RowHeightEstimateContext): number` (with helper `estimatedMessageCharLength(item)` ready for Spec 2's `bodyOmitted`/`bodyBytes` extension) and `createRowHeightCache(maxEntries?: number)` keyed by `(sessionKey, rowKey, widthBucket, configFingerprint, disclosureSignature)`.
  - Item-level `TranscriptBody` shared across `VirtualList` and `surface="preview"`, with `ConversationBody` hoisting `useSeenDivider` above `transcriptRowsForProjection`, `VirtualList` `itemSizeCache` invalidation on `widthBucket`/`configFingerprint` change (preserving `viewAnchor`), coalesced-group prepend disclosure migration (`toolRun`/`systemGroup`/`intentGroup`/`quietYieldGroup`) + surviving inner-member anchor restoration across prepends & live regrouping, updated `unseenReplyLandingOffset`, and `itemType`-filtered `findHits.indexOfMatch`.

- [ ] **Step 1: Write failing unit tests for height estimator, item-level `TranscriptBody`, `viewAnchor`, and `findHits`**
  - In `rowHeightEstimator.test.ts`: test compact collapsed heights (~36-52 px), message estimates scaled by text length/newlines/code fences/tables clamped to `[48, 2400]` px, `turnFooter`/`seenDivider` (~28-44 px), and LRU key isolation across `sessionKey` (preventing identical prelude `transcriptKey` collision across sessions) and `disclosureSignature`.
  - In `findHits.test.ts`: test `indexOfMatch` with one `reasoning` item and two `agentMessage` replies in the same round sharing the same search term: settling a streamed reply stays on the reply (never jumps to the thought), and item-level `systemGroup` rows share the group's `rowIndex`.
  - In `viewAnchor.test.ts`: test `unseenReplyLandingOffset` with `[data-seen-divider data-turn-id="t1"]` and separate item rows carrying `data-turn-id="t1"` (lands at prompt top when `<= 40%` viewport height, else at divider) and `positionForAnchor` resolving a pre-settle `streamId` through `StreamSettlementMap`.
  - In `TranscriptBody.test.tsx` / `TurnBlock.test.tsx`: test (a) item-level rows render with matching `toolCardPositions` and shared `surface="preview"` parity, (b) prepending an older reply in the same round preserves the second reply's key/anchor, (c) stream-to-recorded settlement preserves DOM node identity (`TurnBlock.test.tsx:1187-1215`) AND keeps an expanded streaming `ThinkBlock` open, (d) closing a recorded thought or `systemGroup` under `stableEntryKey`, leaving Full, and re-entering Full resets disclosure cleanly, (e) prepending into an expanded `toolRun`/`systemGroup`/`intentGroup`/`quietYieldGroup` migrates disclosure state and anchors on the visible surviving inner member, and (f) widening the viewport / changing `configFingerprint` invalidates TanStack's stale cached sizes for offscreen rows while keeping the reader's anchor.

- [ ] **Step 2: Run targeted Vitest tests to verify failures**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/transcript/rowHeightEstimator.test.ts src/panes/session/find/findHits.test.ts src/panes/session/transcript/flow/viewAnchor.test.ts src/panes/session/transcript/TranscriptBody.test.tsx src/panes/session/transcript/TranscriptBody.measuredZero.test.tsx src/panes/session/transcript/TurnBlock.test.tsx`
  - Expected: New tests FAIL.

- [ ] **Step 3: Implement height estimator and wire item-level rendering across `TranscriptBody`, `TurnBlock`, `ConversationBody`, `viewAnchor`, and `findHits`**
  - Implement `rowHeightEstimator.ts` (LRU keyed by `${sessionKey}\0${rowKey}\0${widthBucket}\0${configFingerprint}\0${disclosureSignature}`).
  - Update `ConversationBody.tsx:452-485`: hoist `const seenBoundary = useSeenDivider(ref, model)` and `openingTurnId` above `renderRows`, pass `showSeenDividerTurnId` into `transcriptRowsForProjection(projection, showSeenDividerTurnId)`, and target `openAtRow` at `transcriptSeenDividerRowIndex(renderRows, openingTurnId)` (falling back to `transcriptFirstRowIndexForTurn` only when no `seenDivider` row exists).
  - Refactor `TranscriptBody.tsx` and `TurnBlock.tsx`: render item-level `TranscriptBodyRow`s through one shared row renderer for both live `VirtualList` and `surface="preview"` (keeping `TurnBlock` exported for standalone callers/tests if needed, sharing the item/toolRun/systemGroup/turnFooter renderers), wire `StreamSettlementMap` into `getItemKey`, `disclosureStore` migration, `viewAnchor` resolution, and `eligibleDisclosureIds`, migrate disclosure keys on coalesced-group prepends (`toolRun`, `systemGroup` using `stableEntryKey(leader)`, `intentGroup`, `quietYieldGroup`) with surviving inner-member anchor capture on regrouping/prepends, and invalidate TanStack's cached row sizes on `widthBucket`/`configFingerprint` change while preserving `viewAnchor`.
  - Update `viewAnchor.ts`: update `unseenReplyLandingOffset(port)` to locate the turn's first row via `[data-turn-id="<turnId>"]` (reading `divider.dataset.turnId ?? divider.closest("[data-turn-id]")?.dataset.turnId`), and resolve pre-settle stream anchor IDs via the settlement map.
  - Update `findHits.ts`: iterate item-level `TranscriptBodyRow[]` (including `systemGroup`), key hits by `stableEntryKey`, and filter `indexOfMatch`'s `roundId` fallback by `itemType` (`parseStreamItemType(chosen.itemId)` vs `hit.itemType`).

- [ ] **Step 4: Run Biome, typecheck, and targeted Vitest suites**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write src/panes/session/transcript src/panes/session/ConversationBody.tsx src/panes/session/find && npm run typecheck && npx vitest run src/panes/session/transcript src/panes/session/find`
  - Expected: Clean Biome, 0 TS errors, all transcript & find unit tests PASS.

- [ ] **Step 5: Commit**
  - Stage exact modified files and commit: `feat(transcript): flatten TranscriptBody to item-level virtual rows with content-aware height estimation`.

---

### Task 6: Gated 3-Viewport Upward Lookahead, Scoped `readerScrolledUpRef`, `[data-turn-error]` Error Pill, and Prepend Detection

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/flow/scrollMetrics.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/flow/useTranscriptScroll.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/flow/useReaderGestures.ts` (treating genuine upward wheel/touch input at `scrollTop <= 0` as older-page demand when not claimed by a scrollable inner descendant)
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/flow/useTranscriptScrollKeys.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/flow/LoadOlderRow.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/find/useFindInSession.ts` (routing mounted-match landing through scroll-owner programmatic positioning)
- Modify: `cmd/evener-hub/frontend/src/panes/session/ConversationBody.tsx` (wiring `LoadOlderRow` lookahead continuation prop and `useFindInSession` programmatic positioning helper)
- Test: `cmd/evener-hub/frontend/src/panes/session/transcript/flow/scrollMetrics.test.ts`
- Test: `cmd/evener-hub/frontend/src/panes/session/transcript/flow/useTranscriptScroll.test.ts`
- Test: `cmd/evener-hub/frontend/src/panes/session/transcript/flow/LoadOlderRow.test.tsx`
- Test: `cmd/evener-hub/frontend/src/panes/session/find/useFindInSession.test.tsx`

**Interfaces:**
- Consumes: Task 5's item-level `TranscriptBody` rows, `sourceTurnRowIndexes`, and `TurnFailureEndCap` `[data-turn-error]`.
- Produces:
  - In `scrollMetrics.ts`: `lookaheadThresholdPx(clientHeight: number): number` (`Math.max(1500, clientHeight * 3)`) and `isWithinLookahead(metrics: ScrollMetrics): boolean`.
  - In `useTranscriptScroll.ts`, `useReaderGestures.ts`, and `useFindInSession.ts`: explicit `readerScrolledUpRef` latch (gated `resumeOpening()`, `ACTIONS.transcriptScrollTop`, top-boundary upward gesture at `scrollTop <= 0` rearming older-page demand even when offset cannot decrease, reset on `ref`/remount/`jumpToBottom` and programmatic Find landing for both unmounted `jumpToRow` and mounted offset positioning without marking reader input, hidden-page cursor-advance continuation), decoupled `errorAnchorIndex` clearing via `[data-turn-error]` viewport intersection (with bare-handle jsdom fallback), and `firstItemKey` across all `model.turns` + `firstTurnId` prepend detection.

- [ ] **Step 1: Write failing tests for lookahead gating, latch retirement, hidden-page continuation, `[data-turn-error]` error pill, and empty-leading-turn prepends**
  - In `scrollMetrics.test.ts`: test `lookaheadThresholdPx` (`Math.max(1500, clientHeight * 3)`) and `isWithinLookahead`.
  - In `useTranscriptScroll.test.ts`:
    1. Overflowing 600 px transcript opening at bottom of 500 px viewport (`scrollTop = 100`) triggers ZERO `loadOlder` calls during `resumeOpening()` while `readerScrolledUpRef` is `false`.
    2. Reader who scrolled up during a pending local opening (`openingPending === true`) STILL triggers `loadOlder` when `resumeOpening()` runs (`useTranscriptScroll.test.ts:3635-3671` preserved).
    3. `ACTIONS.transcriptScrollTop` sets `readerScrolledUpRef = true` and triggers `loadOlder`; switching `ref` or calling `jumpToBottom()` resets `readerScrolledUpRef = false`.
    4. Genuine upward scroll triggers `loadOlder` inside the 3-viewport band (`Math.max(1500, clientHeight * 3)`), AND when an older page advances the cursor with zero visible height while `readerScrolledUpRef === true` at `scrollTop = 0`, authorized lookahead re-triggers cleanly.
    5. Clicking the red error pill preserves `errorAnchorIndex` until `[data-turn-error]` actually intersects the viewport; reaching bottom while the failed turn is higher up clears `pillCount` without clearing `errorAnchorIndex`; an error row inside overscan (14 items) but outside the viewport does NOT clear `errorAnchorIndex`; unmounted error row above viewport sets `pillArrowDirection: "up"`; bare jsdom fake handle (no `[data-index]` nodes) preserves existing range tests.
    6. Mid-turn split prepend AND whole-turn prepend above an empty `turns[0]` (`items: []`) both classify as `isPrepend`, do not inflate `pillCount`, and do not yank a following reader.
  - In `useFindInSession.test.tsx`: verify that after scrolling upward to just outside the lookahead band, typing a Find query whose match lands inside the lookahead band triggers ZERO `loadOlder` calls for BOTH (a) an unmounted match landing via `jumpToRow` and (b) a match already mounted in overscan (including landing at `scrollTop = 0`), while the next genuine upward wheel gesture at `scrollTop = 0` immediately rearms older-page demand and requests an older page.

- [ ] **Step 2: Run targeted Vitest tests to verify failures**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/transcript/flow/scrollMetrics.test.ts src/panes/session/transcript/flow/useTranscriptScroll.test.ts src/panes/session/transcript/flow/LoadOlderRow.test.tsx src/panes/session/find/useFindInSession.test.tsx`
  - Expected: New tests FAIL.

- [ ] **Step 3: Implement lookahead gating, `[data-turn-error]` intersection, and prepend detection**
  - Add `lookaheadThresholdPx` and `isWithinLookahead` to `scrollMetrics.ts`.
  - In `useTranscriptScroll.ts`, `useReaderGestures.ts`, `useTranscriptScrollKeys.ts`, `ConversationBody.tsx`, and `useFindInSession.ts`:
    - Maintain `readerScrolledUpRef` (starts `false`, flips `true` on genuine reader upward movement, `ACTIONS.transcriptScrollTop`, or a genuine upward reader gesture at the top boundary `scrollTop <= 0`, and resets `false` on `ref` change, `hasContentRemounted`, `jumpToBottom`, and programmatic positioning commands).
    - In `useReaderGestures.ts:266-291` (and matching top-boundary touch/keyboard upward input), when a genuine upward gesture reaches the port at `scrollTop <= 0` and is not claimed by a scrollable inner descendant, invoke a scroll-owner top-boundary upward-demand callback that sets `readerScrolledUpRef.current = true` and requests an older page (subject to opening-hold, active-reader, loading, and error guards) even though the offset cannot decrease below `0`.
    - Route BOTH Find landing paths in `useFindInSession.ts:402-415` (unmounted `jumpToRow` AND mounted-match landing, replacing direct `port.scrollTop = target` + `markGesture(true, before)`) through `useTranscriptScroll`'s programmatic positioning logic (for example `jumpToRow` and a sibling `jumpToOffset` helper). Clear `readerScrolledUpRef` and paging intent before moving the viewport so typing a Find query never marks a programmatic landing as upward reader input, while keeping paging active for the next genuine upward reader gesture.
    - Gate `resumeOpening()` near-top/lookahead check on `readerScrolledUpRef.current` (keeping `shouldAutoLoadOlder(port)` automatic for genuine underfill).
    - Gate both `isNearTop` and `isWithinLookahead` in `handleScroll` on `readerScrolledUpRef.current`.
    - In `LoadOlderRow.tsx` (or `useTranscriptScroll.ts`), re-check authorized lookahead on settled cursor advance (`pageKey` change) when `readerScrolledUpRef.current === true` and `scrollTop` is still inside the lookahead band (respecting `readerActive`, `openingPending`, `loading`, and `error === null`).
    - Decouple `clearNewContentPill` from `clearErrorAnchor`; check `[data-turn-error]` (falling back to `[data-index="${anchor}"]`) viewport intersection (`rect.bottom > portRect.top && rect.top < portRect.bottom`) on scroll/layout; derive `pillArrowDirection` from mounted DOM rect or `anchor < range.startIndex` when unmounted, keeping bare fake-handle fallback when no `[data-index]` nodes exist.
    - Compute `firstItemKey` across all `model.turns` (first non-empty item's `transcriptKey ?? id`), trigger `isPrepend` when `firstItemKey` or `firstTurnId` changes from a defined previous value, count items preceding `prevFirstItemKey` (or `prevFirstTurnId`), include `firstItemKey` in effect deps, and reset on `ref`/remount.

- [ ] **Step 4: Run Biome, typecheck, and targeted Vitest suites**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write src/panes/session/transcript/flow src/panes/session/ConversationBody.tsx src/panes/session/find && npm run typecheck && npx vitest run src/panes/session/transcript/flow src/panes/session/find`
  - Expected: Clean Biome, 0 TS errors, all flow & find tests PASS.

- [ ] **Step 5: Commit**
  - Stage exact modified files and commit: `feat(transcript): add gated 3-viewport lookahead, viewport error-pill intersection, and split-turn prepend detection`.

---

### Task 7: Browser Guard & Integration Test Migrations + Full Spec 1 Verification Gate

**Files:**
- Modify: `cmd/evener-hub/frontend/src/dev/transcriptscrollguard-entry.tsx`
- Modify: `cmd/evener-hub/frontend/src/dev/overflowharness-entry.tsx`
- Modify: `cmd/evener-hub/frontend/scripts/cascadeguard/run.mjs:2276`
- Modify: `cmd/evener-hub/frontend/scripts/overflowguard/composer.mjs:596,640,654,674`
- Modify: `cmd/evener-hub/frontend/scripts/skillguard/run.mjs:1738,1887,1951`
- Modify: `cmd/evener-hub/frontend/scripts/transcriptscrollguard/run.mjs`
- Modify: `cmd/evener-hub/frontend/src/panes/session/Session.states.test.tsx:937-960`
- Modify: `cmd/evener-hub/frontend/src/panes/session/Session.openAtUnread.test.tsx`
- Modify: `cmd/evener-hub/frontend/src/shell/AppShell.openAtUnread.test.tsx`

**Interfaces:**
- Consumes: Tasks 1–6 (item-level `[data-testid="transcript-row"]`, `[data-turn-id]`, `[data-seen-divider]`, `[data-turn-error]`).
- Produces: Migrated browser guards and integration tests with zero weakened assertions, plus Playwright scroll-guard regression cases for split-turn prepends, Mermaid-above-paragraph growth, and `ImageGallery`-below-prose growth.

- [ ] **Step 1: Run existing frontend tests and browser guards to list every whole-turn selector failure**
  - Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/Session.states.test.tsx src/panes/session/Session.openAtUnread.test.tsx src/shell/AppShell.openAtUnread.test.tsx`
  - Inspect exact failing selectors in `cascadeguard`, `overflowguard`, `skillguard`, `transcriptscrollguard-entry.tsx`, and `overflowharness-entry.tsx`.

- [ ] **Step 2: Migrate selectors to semantic item/turn markers without weakening any assertion**
  - Migrate `[data-testid="turn-block"]`, `divider.closest("[data-turn-id]")`, and turn-indexed `[data-row-id]` in all named test files and guard scripts to `[data-turn-id]` / `[data-testid="transcript-row"]` / semantic item markers, preserving the exact behavioral assertions (turn grouping counts, range selection, unread prompt landing, overflow clearance, and skill visibility).
  - Add Playwright scroll-guard cases in `dev/transcriptscrollguard-entry.tsx` and `scripts/transcriptscrollguard/run.mjs` covering: (a) split-turn prepend zero jump, (b) Mermaid diagram growing above a visible paragraph inside one `AgentMessageItem` (exact upward compensation, zero visible jump), and (c) `ImageGallery` growing below visible text inside `UserMessageItem` (zero over-compensation).

- [ ] **Step 3: Run Biome autofix on all touched `src/` files**
  - Run: `cd cmd/evener-hub/frontend && npx biome check --write src/dev src/panes/session src/shell`
  - Note: Do not run explicit-path Biome over out-of-scope `scripts/layoutguard` HTML files (`AGENTS.md`).

- [ ] **Step 4: Run the full Spec 1 verification gates from the repo root (sequentially, never in parallel)**
  1. Go tests: `go test -race ./internal/appserver/... ./appwire/... ./cmd/evener-hub/internal/sshconn/...`
  2. Web unit + typecheck + Biome gate: `make test-web`
  3. Real Chromium browser guard gate: `make test-web-browser`
  - Expected: All three exit 0 with 0 failures. `make test-web-browser` runs Chromium and gates the code merge; real iOS `WKWebView` momentum-deferral qualification (verifying an active flick continues uninterrupted and the correction lands once after momentum settles for both `partial-only` resizes and mixed/full flush orders in either order) is a separate simulator/device qualification track (tracked in issue #7979) rather than a blocking requirement of this Linux Chromium gate, and should be noted as such in the final report.

- [ ] **Step 5: Commit**
  - Stage exact modified files and commit: `test(web): migrate browser guards and add item-level scrollback Playwright checks`.
