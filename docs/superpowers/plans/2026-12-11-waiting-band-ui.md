# Waiting Band UI Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Show Waiting as its own Live band between Working and Idle on the web and in Swift, while React Native keeps the shared three-band model unchanged.

**Architecture:** The shared TypeScript client already classifies each row and places waiting rests at the end of Working. Web and Swift each split those classified rows into a local fourth band. No hub, AppWire, notification, or shared wire-model change. RN keeps consuming the shared three-band model.

**Tech Stack:** TypeScript, React, Vitest, SwiftUI/Swift, EvenerKit tests, Playwright-free rail tests.

**Spec:** `docs/superpowers/specs/2026-12-11-waiting-band-design.md`

## Global Constraints

- React Native is out of scope and must not be edited. `make test-native` is a gate proving the shared model still works there.
- No hub, AppWire, notification, alert, or shared `Band`/`LiveBands` shape change.
- No new Cadence state, widget, widget prop, status dot, or human-copy assertion.
- Waiting keeps its current state word, why line, and indicators: rows waiting on running delegates keep the working indicator; job-only and watch-only waits stay unmarked. The band adds no alert behavior.
- Empty bands are omitted exactly as they are today.
- TDD: failing test first, then implementation. Deterministic tests only.
- Commit each task with the session's required provenance trailer.

## Review Focus

- A row moving Working → Waiting → Working must change bands once and keep its fold/focus/unread state; the band must not duplicate or drop the row.
- A waiting-only Live population must still render the Waiting band and its count, and Live must not read as empty.
- Waiting must not become an alert, a badge, or a needs-you stop: only Needs you drives those surfaces.
- Swift conversation refresh, row lookup, and session-event flattening must all see the new band, or rows become unreachable on the phone.
- Older hubs keep their existing wire behavior. Web and Swift classify waiting from `wake_pending` when present and from the old-hub `running_job_count`, `armed_watch_count`, and running-subagent fields otherwise; React Native keeps its three-band presentation.

---

### Task 1: Web Waiting band

**Files:**
- Modify: `cmd/evener-hub/frontend/src/shell/rail/railNodes.ts` — add `RailBand` and use it on `BandRailNode`/`cachedBandNode`.
- Modify: `cmd/evener-hub/frontend/src/shell/rail/liveBands.ts` — add `RAIL_BAND_ORDER`, split shared Working rows into Working and Waiting, and update every band iteration.
- Modify: `cmd/evener-hub/frontend/src/shell/rail/Rail.tsx` — iterate `RAIL_BAND_ORDER` for the Live band set.
- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx` — render the Waiting band header from `stateWord("waiting")`.
- Modify: `cmd/evener-hub/frontend/src/shell/rail/liveBands.test.ts`, `Rail.liveBands.test.tsx`, `RailRow.test.tsx`, `railNodes.test.ts` as needed.

**Interfaces:**
- Consumes: shared `Band`, `LIVE_BAND_ORDER`, and `liveBands` from `@evener/appwire-client/state/navigation`; `BoardState`, `ClassifiedRow`.
- Produces: `RailBand = Band | "waiting"`; `RAIL_BAND_ORDER: readonly RailBand[]`; `RailLiveBands<Row> = Record<RailBand, RailLiveRow<Row>[]>`; `railLiveBands`, `liveBandRefs`, `liveCycleRefs`, `liveBandFoldOf`, `holdLiveBands`, `liveBandNodes` all operate on `RailBand`.

- [ ] **Step 1: Write the failing band test**

In `liveBands.test.ts`, add:

```ts
test("waiting rests form their own band between working and idle", () => {
  const bands = railLiveBands(
    [
      row("local:turn", { state: "active" }),
      row("local:watch", { state: "idle", wake_pending: true }),
      row("local:dead", { state: "idle" }),
    ],
    [],
  );
  expect(RAIL_BAND_ORDER).toEqual(["needsYou", "working", "waiting", "idle"]);
  expect(bands.working.map((row) => row.session.ref)).toEqual(["local:turn"]);
  expect(bands.waiting.map((row) => row.session.ref)).toEqual(["local:watch"]);
  expect(bands.idle.map((row) => row.session.ref)).toEqual(["local:dead"]);
});
```

- [ ] **Step 2: Run the test and confirm it fails**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/shell/rail/liveBands.test.ts`
Expected: FAIL because `RAIL_BAND_ORDER` and the `waiting` band do not exist.

- [ ] **Step 3: Implement the local band**

In `railNodes.ts`, add:

```ts
export type RailBand = Band | "waiting";
```

Use it for `BandRailNode.band` and `cachedBandNode`.

In `liveBands.ts`, add `RAIL_BAND_ORDER`, change `RailLiveBands` to `Record<RailBand, RailLiveRow<Row>[]>`, and project each shared `ClassifiedRow` into a `RailLiveRow` before partitioning Working. The shared rows carry `row`; the rail rows expose that same session as `session`. Preserve state and unread, then keep the fallback that lands any unbanded live row in Idle:

```ts
const queued = new Map(needsYou.map((row) => [row.ref, row]));
const current = live.map((row) => queued.get(row.ref) ?? row);
const shared = liveBands<Row>(current, needsYou, isSeen);
const toRailRow = ({ row, state, unseen }: ClassifiedRow<Row>): RailLiveRow<Row> => ({
  session: row,
  state,
  unseen,
});
const bands: RailLiveBands<Row> = {
  needsYou: shared.needsYou.map(toRailRow),
  working: shared.working.filter((row) => row.state !== "waiting").map(toRailRow),
  waiting: shared.working.filter((row) => row.state === "waiting").map(toRailRow),
  idle: shared.idle.map(toRailRow),
};
const placed = new Set(RAIL_BAND_ORDER.flatMap((band) => bands[band].map((row) => row.session.ref)));
for (const row of current) if (!placed.has(row.ref)) bands.idle.push({ session: row, state: "shutDown" });
return bands;
```

Use `RAIL_BAND_ORDER` in `railLiveBands`, `holdLiveBands`, `liveBandRefs`, `liveCycleRefs`, `liveBandFoldOf`, and `liveBandNodes`. In `RailRow.tsx`, map the `waiting` band label through `stateWord("waiting")`; every other band keeps the existing `STATE_LABELS` mapping. In `Rail.tsx`, use `RAIL_BAND_ORDER` for the Live non-empty check.

- [ ] **Step 4: Add the rail-level behavior tests and run them**

In `Rail.liveBands.test.tsx`, use the harness's `bandNames()`, `rowsOf()`, and `bandCount()` helpers (there is no `bandsOf` helper or `nodes` variable in this suite). The existing `fleet()` fixture includes Needs-you rows, so `bandNames()` must show all four bands: `["needsYou", "working", "waiting", "idle"]`. Then assert:

- with a fixture that has no Needs-you rows, `bandNames()` equals `["working", "waiting", "idle"]`;
- `rowsOf("waiting")` contains the waiting session and `rowsOf("idle")` the dead row;
- `bandCount("waiting")` equals `"1"`;
- a Live population with no waiting rows renders no waiting band, while a waiting-only Live population renders Waiting and its count.

In `liveBands.test.ts`, also assert `liveBandRefs(bands)` orders refs working, waiting, idle, and `holdLiveBands` keeps a waiting row in its band across a refresh that changes its facts.

Run: `cd cmd/evener-hub/frontend && npx vitest run src/shell/rail/ src/shell/sessionStatus.test.ts`
Expected: PASS.

- [ ] **Step 5: Typecheck, lint, and commit**

Run: `cd cmd/evener-hub/frontend && npm run typecheck && npx biome check <touched web/TS files>`
Expected: both pass.

```bash
git add cmd/evener-hub/frontend/src/shell/rail docs/superpowers/plans/2026-12-11-waiting-band-ui.md
git commit -m "web: give waiting rests their own rail band"
```

### Task 2: Swift Waiting band

**Files:**
- Modify: `ios/Packages/EvenerKit/Sources/EvenerCore/Board/Attention.swift` — add `.waiting` to `BoardBand`; map `BoardState.waiting` to it.
- Modify: `ios/Packages/EvenerKit/Sources/EvenerCore/Board/BoardRow.swift` — add `waiting` to `BoardBands` and its subscript; stop appending waiting rests to `working`; place them in `waiting` sorted by `newestEndedFirst`.
- Modify: `ios/Packages/EvenerKit/Sources/EvenerCore/App/ConversationRefresher.swift` — include waiting in `ordered` and `row(_:in:)` between working and idle.
- Modify: `ios/Packages/EvenerKit/Sources/EvenerCore/App/HubScope.swift` — include waiting in row lookup.
- Modify: `ios/Packages/EvenerKit/Sources/EvenerCore/Notifications/SessionEvents.swift` — flatten waiting rows between working and idle.
- Modify: `ios/Packages/EvenerUI/Sources/EvenerUI/Board/BoardSections.swift`, `.../Board/BoardView.swift`, `.../Board/BoardIndex.swift`, `.../Board/BoardSearchResults.swift`, and `.../Shell/AppShell.swift` — generalize the base Working section into a Waiting-capable band renderer, mount Waiting's section, add its jump/count, include it in search results, and include it in session cycling.
- Modify: `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Board/AttentionTests.swift` and `.../Board/BoardRowTests.swift` (or the existing band tests); add Waiting jump coverage to `ios/UITests/BoardTests.swift`.

**Interfaces:**
- Consumes: `BoardState.waiting`, the existing `BoardBands` type, `BoardClassifier.bands`, and `BoardClassifier`'s private `newestEndedFirst` comparator.
- Produces: `BoardBand.waiting`; `BoardBands.waiting`; `BoardState.waiting.band == .waiting`; `BoardClassifier.bands(...)` splits waiting rows out of working.

- [ ] **Step 1: Write the failing tests**

In `AttentionTests.swift`, update the band test to assert:

```swift
#expect(BoardBand.allCases == [.needsYou, .working, .waiting, .idle])
#expect(BoardState.waiting.band == .waiting)
```

In the existing band-building tests, assert a live set containing an active row, an idle row with `wake_pending`, and a plain idle row produces:

- `bands.working.map(\.ref) == [active]`
- `bands.waiting.map(\.ref) == [wake]`
- `bands.idle.map(\.ref) == [dead]`
- `ConversationRefresher.ordered(bands)` and `row(_:in:)` include the waiting row in order. Mark the test `@MainActor` and keep `@testable import EvenerCore`: the refresher methods are internal static methods. `BoardClassifier.newestEndedFirst` is private, so verify its ordering through `BoardClassifier().bands(...)` rather than calling it directly.

- [ ] **Step 2: Run the tests and confirm they fail**

Run: `ios/scripts/test-kit.sh --filter AttentionTests`
Expected: FAIL because `.waiting` and `BoardBands.waiting` do not exist.

- [ ] **Step 3: Implement the Swift band**

Add `.waiting` to `BoardBand`, map `BoardState.waiting.band` to it, and add the `BoardBands.waiting` property and subscript case. In `BoardClassifier.bands`, add the new `.waiting` switch arm so the switch is exhaustive, and remove the `item.state == .waiting` branch from `.working`:

```swift
case .working:
    if isStuck(summary) {
        stuck.append(item)
    } else {
        bands.working.append(item)
    }
case .waiting:
    waiting.append(item)
```

Then replace:

```swift
bands.working = stuck + bands.working + waiting.sorted(by: Self.newestEndedFirst)
```

with:

```swift
bands.working = stuck + bands.working
bands.waiting = waiting.sorted(by: Self.newestEndedFirst)
```

Update `ConversationRefresher.ordered`, `ConversationRefresher.row(_:in:)`, `HubScope` row lookup, and `SessionEvents` flattening to include `bands.waiting` between `working` and `idle`. Add `.waiting` to the refresher's live eligibility filter, while preserving its existing subscription priority: `ordered` includes all four bands; non-waiting live rows (Needs you and Working) take subscription places first, then Waiting rows; idle/Recent rows stay excluded.

Wire EvenerUI explicitly; non-exhaustive switches and tuple lists will not all produce compiler errors:

- `BoardSections.swift`: generalize the base `BoardWorkingSection` into `BoardBandSection(hub:destination:rows:)`, preserving its section name/title, count, order, row list, padding, and empty behavior.
- `BoardView.swift`: include `bands.waiting.isEmpty` in `hasLive` alongside the other three bands, so `BoardInvitation` appears only when Needs you, Working, Waiting, and Idle are all empty; pass `bands.waiting.count` to `BoardIndex`; mount `BoardBandSection(hub:destination:rows:)` for `.working` and `.waiting` with their `.id(BoardDestination...)` anchors; and keep `BoardRecentSection` after Waiting with `.id(BoardDestination.recent)`.
- `BoardIndex.swift`: add `.waiting` to `BoardDestination`, the section/count inputs, the section list between Working and Recent, and the compact jump menu. `\(destination.title)` supplies each label and `board.jump.\(destination.rawValue)` the accessibility identifier.
- `BoardSearchResults.swift`: include `bands.waiting` in `boardRows` so a found Waiting session carries its Board metadata.
- `AppShell.swift`: include `bands.waiting` in `orderedLiveRefs` so previous/next session cycling reaches Waiting rows.

- [ ] **Step 4: Run the tests and confirm they pass**

Run: `ios/scripts/test-kit.sh --filter AttentionTests`
Expected: PASS.

- [ ] **Step 5: Run the full EvenerKit suite and commit**

Run: `ios/scripts/test-kit.sh`
Expected: all tests pass, zero recorded issues. EvenerUI is not compiled by this script; run `swiftc -parse` on changed EvenerUI files and grep every `BoardBand` switch for `.waiting`, or perform a real EvenerUI build if the environment allows it. Run the UI coverage with `ios/scripts/ui-test.sh --only BoardTests/testWaitingShortcutOpensAWakableSession`.

```bash
git add ios
git commit -m "ios: give waiting rests their own Board band"
```

### Task 3: Evergreen docs and lane verification

**Files:**
- Modify: `appwire-client/typescript/README.md`, `docs/product/attention-navigation.md`, `docs/product/session-activity.md`, `docs/product/subsystems.md` where they describe the Live bands.

- [ ] **Step 1: Update the docs**

Describe the shipped behavior: the shared classifier still bands Waiting with Working for its three-band consumers, while the web rail and Swift Board split those rows into a fourth band between Working and Idle. Replace any statement that web/Swift put waiting inside Working or Idle. Keep present tense and avoid rollout narrative.

- [ ] **Step 2: Run the docs checks**

Run: `node docs-site/scripts/check.mjs`
Expected: validates pages and assets, exit 0.

- [ ] **Step 3: Run the affected client gates**

Run: `make test-web` and `make test-native` from the repo root, one at a time.
Expected: both pass. `make test-native` proves RN is unchanged.

- [ ] **Step 4: Commit**

```bash
git add appwire-client/typescript/README.md docs/product/attention-navigation.md docs/product/session-activity.md docs/product/subsystems.md
git commit -m "docs: describe the waiting Live band"
```

### Task 4: Final verification

- [ ] **Step 1: Run repository gates**

Run from the repo root, one at a time: `make lint`, `make test-web`, `make test-native`, `ios/scripts/test-kit.sh`. Also run `node docs-site/scripts/check.mjs`.

Expected: all pass. `make lint` needs the pinned pytest on PATH and gitleaks installed; `ios/scripts/test-kit.sh` covers EvenerKit only, not EvenerUI.

- [ ] **Step 2: Review the diff for scope**

Confirm no changes under `mobile-native/`, no changes to the shared `Band`/`LiveBands` shape, no hub/AppWire/notification changes, and no generated-file drift.