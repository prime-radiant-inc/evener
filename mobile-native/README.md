# Evener for Android

This directory contains the Expo-based Android development client.

The shipping iPhone app is the [native Swift client](../ios/README.md).
For its TestFlight build and signing instructions, see the
[iPhone distribution guide](../docs/design/mobile/ios-build-distribution.md).

## Board on iPhone Duo

The cover shows one pane at a time. The inner display keeps the Board beside
the conversation when both fit. Folding or rotating keeps the conversation and
draft open. The edge rail places session actions beside the reader, while Attach
and Send stay with the composer. See [Duo layouts](../docs/design/mobile/iphone-duo.md).

## Checks

```sh
npm ci
cd ..
make test-native
```

The type check resolves shared headless sources against this app's installed
dependencies, matching Metro's dependency ownership. AppWire package aliases
live in both `tsconfig.json` and `tsconfig.check.json`: `tsx` scripts read the
main configuration, while `npm run check` selects the latter explicitly. The
check configuration also supplies type-check-only aliases, including React's
declarations. Metro's runtime package resolution lives in `metro.config.js`.
`npm run check:scripts` checks the script import graph without opening a hub
connection. The Android bundle gate checks the runtime resolver.

The optional read-only production smoke check loads a credential file without
logging its contents and uses the real AppWire client and conversation service:

```sh
npx tsx scripts/check-hub.mts http://127.0.0.1:9180 /path/to/auth-token
```

No script in the default tests calls a real hub or LLM provider.

One runtime rule the green suite cannot catch: a `useAnimatedStyle` (or any
other react-native-worklets worklet) body runs on the UI runtime, so it cannot
call an ordinary app function. The vitest testkit executes the updater as
plain JavaScript on the JS thread, so a worklet that calls app code
typechecks and passes every test, then crashes the screen on device. Hoist
any such call to the component body and capture its result in the closure;
the worklet may then only read numbers and animated values.

## Native development client

The following native screen and SQLite contracts apply to the Android client.

### Queued-message recovery

Transcript ghosts and the Queue sheet offer local Edit and Remove for safely
unattempted messages, including offline and Stop-held work. Edit preserves the
current composition and its images and selections. Reopened screens recover
interrupted edits without sending them automatically. Draft and mutation SQLite
stores coordinate exact source IDs and durable resend receipts; ordinary
delivery uncertainty and accepted daemon queues keep separate controls.

The screen's small existing-Storage identity cache enables local controls after
offline recreation, not Send or transport ownership. Older native image records
preserve prose and bytes but cannot recover unstored image-reference associations.
See [message recovery and ownership](../docs/product/message-recovery.md) for the
cache boundary, failure recovery, checks and deferred C05/C06 work.

### Memory-refresh transcript updates

Automatic index observations appear as standalone **Refreshed my memory** rows
from the Tools level up; Chat and Intent show the actions view instead. Where
they appear, rows start folded at every detail level, including Full, with System
events either on or off. General expansion defaults do not open them. Tapping
shows scope, state, truncation and formatted content through the native Markdown
renderer. Unavailable and revoked states stay visible while folded. A separate
**Source** disclosure exposes the complete original text, including content the
formatted view omits; malformed observations open as that text directly and do
not block later valid observations.

Explicit open and closed choices for the refresh and Source are independent.
Both survive remounts and detail-level changes, scoped by hub, session and item;
folding the refresh preserves its Source choice. Live and reloaded history use
this same presentation. Web and native share payload validation. Memory tools
and model context retain their separate owners. See the [memory guide](../docs/product/memory.md).

### Shared-notes transcript updates

Internal snapshots fold under **Shared notes updated**. Chat hides them even
with System events enabled; other levels follow that setting. Activity and Full
keep snapshots folded until tapped. Expansion shows the complete literal text
and is remembered per hub, session and item. Saved human-note rows remain visible
at every level. See the [shared-notes guide](../docs/web-ui/shared-notes.md).

The dated 8 September execution checkpoint remains in the development archive. Its simulator and controller results identify earlier artifacts; use the current acceptance index for the joined checkpoint journey.

### Live transcript updates

A `history/updated` frame carries only the items and turns that changed. The
[conversation store](src/conversation/state/conversation.ts) keeps every held
item a frame omits, also when the frame's turn says `itemsView: "full"`, so a
long running answer keeps its earlier rows.

### Older-history recovery

A session opens at the **latest** (live end), never at a saved reading position
(`openingTarget` in `src/readerPosition.ts`). The one exception is the
unread-reply jump — opening at the start of a reply that finished since the
reader last reached the end — which lives behind the "Open at unread replies"
setting (Display page, default on). The position store still records
`turnsSeen` for that jump to read; do not reintroduce a saved-position opening
default.

[`useOlderHistory`](src/session/useOlderHistory.ts) shares browse and Find demand
through [`HistoryPaging`](../appwire-client/typescript/historyPaging.ts). Transient
failures and unresolved reads use capped backoff without an attempt limit.
[`historyMemory`](src/session/historyMemory.ts) retains pending intent per hub and
session while a route is disposed; it holds no closed screen's store or service.
Reopening the same binding resumes demand against the committed reader, including
the query and saved match boundary needed to continue an older search. Find stays
incomplete until a match or authoritative history end, with accurate permanent
failure explanations.

When several readers have left pending intent for the same session, committed
reopening selects the latest detached intent and retires its detached predecessors.
Readers that remain mounted keep their own demand and Find state.

Closing Find and jumping live cancel only their corresponding consumer. Hub
removal and confirmed new bindings retire old demand; settled or cancelled
unobserved sessions are reclaimed. Existing conversation stores and reader-position
restoration still own loaded rows, merging and reading anchors. This intent memory
lasts for the app lifetime and adds no disk persistence.

### On-device workspace capabilities

Assistant filename actions and document chips share the file-reference grammar.
Authored HTML tags are literal text, so they do not suppress otherwise eligible
filenames, including across paragraphs and table cells. Actual Markdown link
destinations, opaque labels, fenced/indented code and Mermaid keep native Markdown
rules even inside HTML-shaped blocks; inline-code filenames remain eligible.
Web may instead display that block's Markdown syntax as literal text.
Prose filenames use once-resolved Markdown entities: `docs/a&amp;b.md` opens
`docs/a&b.md`, including in HTML-shaped prose. Backticked filenames stay literal,
while explicit Markdown destinations keep their once-decoded entity/URI meaning
and opaque labels. Prose and code never percent-decode filenames. Generated prose
labels preserve that resolved meaning in the installed native parser.
Recognition preserves the original response and binds actions to the owning
conversation's current cwd, without reading files. Automated adapter/parser checks
do not establish installed-device rendering or touch behavior.

- The recent-session roster is bounded and has server-side search. Project
  navigation has paged catalogs, archived views, favorites and archive actions.
  Complete organization/pinning and management acceptance remain open.
- Conversations render native Markdown and expandable tool/activity details,
  images and a gallery. While a turn runs, the status line above the composer
  shows its most recent nonblank tool-call intent; until one arrives, it keeps
  the existing progress and status fallbacks. Image selection and durable draft
  attachments exist. Rich-content, authenticated-image and accessibility
  qualification remain open.
- New session opens on the selected hub with recent project directories,
  harnesses, searchable models and compatible reasoning effort. Defaults defer
  to hub configuration. Opening text is preserved exactly; uncertain creation
  is never automatically repeated. Check the session list before trying again.
- Backgrounding closes the socket; returning reconnects and reloads the open
  conversation. Pending text with uncertain delivery is shown separately for
  manual recovery, never automatically resent.
- Conversation and creation drafts persist in SQLite, scoped by hub and session
  as applicable, including images and uncertain-delivery state. Saved navigation
  and reader-position restoration are implemented. Current-artifact restoration
  remains an acceptance gate; dedicated accessibility and iPad work are paused.
- Native screens cover questions/approvals, queue operations, goals/tasks/activity,
  provider instances and sign-in, plugins/marketplaces, hub information and launch
  configuration/trust. These advertised operations are wired in source and await
  current-artifact workflow qualification. Full parity, upgrade/recovery and
  failure/lifecycle acceptance are unfinished; see the [acceptance ledger](../docs/design/mobile/acceptance.md).
- Agents and Jobs are separate lists, reached from the session menu; the top
  bar's Agents chip opens the first. Agents lists only subagents, Jobs only
  shell jobs, and each shows its own authoritative counts and strip. Each
  separates current work from one quiet history — Done for Agents, Completed
  for Jobs — which starts closed and reveals every terminal outcome, including
  failures, with neutral rows and truthful reasons. Active descendants retain
  navigation and stop controls. Search narrows loaded
  rows while chips keep authoritative counts, including unknown counts. The
  binding carries loaded membership into its replacement shared store after
  reconnect, so its existing paging owner restores later rows without a phone
  retry loop. Visible end demand survives same-height closed-history pages;
  changed rows/geometry, scrolling away and focus gate further demand, while
  errors retain the shared backoff. Tests execute the installed native edge
  latch with real paging and rendering. They cover identity and view intent; device geometry,
  keyboard and VoiceOver remain separate qualification.
- Board, project/location and pinned session rows show only running delegates
  in their subagent chips. Settled failures have no visual or spoken count.
  The session header keeps neutral Agents access with the authoritative total,
  or “count unknown” when only a delegate roster is available. A session's own
  errors, current questions and approvals retain their attention and priority;
  offline and stale-input rules remain unchanged.
- Historical production roster reads were slow. Representative-data measurement
  and normal deployment verification remain open; tiny fixtures do not establish
  production responsiveness.

Run the native gate against the exact candidate being qualified and record its
result with that revision. Passing automated tests, type checking and the Metro
bundle establishes source and resolver coverage; installed-app journeys require
separate evidence. See the current acceptance index for the required artifact,
recovery and distribution checks.

## Safe playground

For interactive creation and send/stop checks without touching production sessions:

```sh
npm exec -- tsx scripts/demo-hub.mts
```

Add a second hub named Playground at `http://10.0.2.2:9196` in the Android emulator,
with no token. The playground supports recent projects, harness/model selection,
and independent new sessions. Sessions with an opening prompt reply with explicitly
labeled demonstration text and remain active until Stop. This is a scripted WebSocket boundary, not
an Evener daemon or a model run. Its integration tests exercise the real shared
client, services, stores, and notification handling.

Typed activity pages retain at most 128 continuation snapshots in the playground.
An evicted continuation reports a stale cursor, so the shared activity store
refreshes only that collection and retains useful rows while it loads. Malformed
cursors and requests for a different session, scope or resource remain invalid.

With `EVENER_DEMO_FLEET`, the same hub answers the Board's pulse read
(`evener/activity/read`, S5): one entry per live top-level session with its
per-minute counts, running-subagent tally, quiet time and latest tool intent, so
the demo Board draws real meters, subagent tallies and Quiet/May-be-stuck labels.

## Build and run on Android

Run `npm run android` from this directory with the Android SDK and an emulator
or connected device available. Use `http://10.0.2.2:9180` to reach a hub on
the emulator host.

For a local Release build on an ARM64 Android emulator, generate the project
with `npx expo prebuild --platform android` and then run:

```sh
./android/gradlew -p android :app:assembleRelease --no-daemon --max-workers=2 -PreactNativeArchitectures=arm64-v8a
adb install -r android/app/build/outputs/apk/release/app-release.apk
```

The Android package is `com.primeradiant.evener.mobile`; Java reserves the word
`native`, so it cannot be a package segment. This local Release APK uses the
generated development signing configuration and is not a store release.

A real isolated test hub needs current provider configuration (`schema = 2`,
`[providers.fake]`, `base = "openai-compatible"`). Put `launch.toml` in its
XDG config directory alongside `providers.toml`, not its state directory.
Use `test/e2e/fakellm/cmd` at the provider boundary. Keep the inherited `HOME`
and an isolated `XDG_CONFIG_HOME`/`XDG_STATE_HOME` for test configuration and
state; do not connect these tests to production sessions.

Connect native clients directly to an authenticated test hub. Do not introduce
WebSocket forwarding or fault-injection proxies: they trigger security review
pauses in this workflow. Exercise transport faults in deterministic client tests;
native connection checks should use the real hub connection.

The historical early-slice real-hub check exposed follow-up usability gaps:
internal prompt-loading
notices dominate the initial transcript, and session-creation failures do not
yet show the specific hub rejection. These checks establish basic creation and
connectivity, not full conversation usability or complete workflow coverage.
See the [current status](../docs/design/mobile/status.md) for SDK evidence and
current qualification boundaries. The latest real SDK shutdown journey received
`thread/closed` from backend `3284d6ac5`; older failures remain historical `d2d5eedf9`
evidence.

## Adding a Hub

In the Hub Web UI, open **Settings → Mobile app → Pair a device** and create an
invitation. **Scan pairing code** in the native app reads its QR and displays a
fingerprint in eight groups of four hexadecimal digits. Compare every group
with the claim shown in the Web UI and approve it there. The app then opens its
existing name/review step; **Connect** commits
the Hub to secure storage. Scanning a second code cannot replace a pending
invitation. Cancellation immediately invalidates the pending invitation and
aborts its request, before navigation finishes. Backgrounding or navigating to
another screen pauses polling even when Add Hub remains mounted. Late responses
cannot select or save a Hub. Returning to Add Hub in the foreground resumes with
the same key.
Network failures retry; an expired or rejected invitation requires a new scan.
The phone uses the operating system's Tailscale connection when the Hub is on a
tailnet. No microphone access is needed for pairing.

Direct credential QR codes, pairing links and manual entry remain available.
The shared [device pairing protocol](../docs/device-pairing.md) specifies the
invitation and encrypted approval; the Hub is the approval authority, while the
native Hub store remains the authority for saved connections.
