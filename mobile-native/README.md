# Evener hosted mobile client

The shipping iPhone app is the [native Swift client](../ios/README.md).
For its TestFlight build and signing instructions, see the
[iPhone distribution guide](../docs/design/mobile/ios-build-distribution.md).
This directory documents the Expo client used by earlier iPhone builds and
contains the shared TestFlight distribution tooling.

## Hosted iPhone workspace

The delivery scope is full iPhone functionality. iPad and dedicated accessibility
work are paused; preserve their requirements and historical evidence. The
[active checklist](../docs/design/mobile/ios-v1-remaining.md) governs current work
and supersedes broader device and accessibility gates below.

The iPhone app requires iOS 17 or later and opens the selected hub’s mobile
web workspace. The hub supplies the interface, so updating it updates the phone’s
Board, conversations, and composer. Each saved hub has a persistent WebKit
profile. Removing that hub clears its website data, including credentials and
drafts. Android and iPad delivery are deferred.

In a conversation, the iPhone can draw the hub’s header with native controls.
Sessions opens the drawer. When the hub has a destination to return to, Back
takes its place. As you scroll down, the title and collapsed Notes summary
tuck away and the transcript passes beneath the controls. Scrolling up brings
them back. Find keeps the header above its search field. Overview opens the
current conversation’s panel. The controls use Liquid Glass on iOS 26 and
later and an opaque surface on earlier systems or with Reduce Transparency.
When reopening a conversation on a Duo side rail, Find and Overview are
available during loading. An early tap opens the action when that conversation is ready.
The New session button in the Board and Sessions drawer uses the same native
material. Tapping it opens the hub's launcher with the current workspace context.
The hub owns the transcript, composer, and reading position. Reopening the
workspace restores the selected settings host or a launcher's directory, prompt,
and host from the phone's saved location.

The same design extends through pairing, hub settings, and the hosted
workspace. Native controls use the system material. The hub draws the matching
surfaces around its composer, Find, Sessions drawer, Overview, sheets, and
menus. In a conversation, Glass-HQ renders the live transcript through the
composer and its open menus. The paired hub serves the renderer and its worker.
The controls use their CSS material while the renderer starts or if it is
unavailable. The shell sends material changes to the open page, so changing Reduce
Transparency takes effect while a draft is open. Messages, code, documents,
and long lists retain solid reading surfaces.

Open the Sessions drawer and choose **Hubs** to add, switch, edit, or remove
a saved connection. **Settings** opens the hub’s workspace settings. When the
workspace cannot load, the phone retries and offers the same saved Hubs list.
A saved conversation reopens in its hub. The iPhone uses that hub’s WebKit
profile for drafts and pending sends.

The iOS share extension accepts text and links. Choose a conversation to add
the item to its web draft, or choose New session to use it in the launch prompt.
The extension keeps its copy until the draft is saved or the new session starts.
In an existing conversation the shared text appears after the draft saves.
If storage is full, you can keep typing or sending and retry the share later.
If the selected hub needs an update to receive the share, the app tells you
when you choose the destination. The shared item stays on the phone.

The web composer uses the system keyboard, including iOS Dictation when enabled,
and the image picker. **Open in…** in the document viewer opens the system share
sheet for local documents and supported remote images. Other remote documents
keep their web preview and copy actions. Native foreground alerts respect
the active conversation, editor, and reader. In the iPhone app, **Settings →
Notifications** controls failure alerts, questions and approvals, holding alerts
while reading or typing, and haptics. These preferences follow this phone across
saved hubs. Tapping an alert opens its destination in the hub workspace. Opening
a grouped Needs You alert requires a hub that supports that destination. The
app prompts for a hub update when needed. Provider sign-in, offline host, and
plugin notices open the corresponding Settings section on the hub that issued
the notice. Select the named item there. Alerts use the app’s existing
foreground connection. Lock-screen push would require a push provider.
The separate [spoken manager mode](../docs/product/voice.md) is excluded
from the shipping app.

Shell-job output uses the shared lossless byte-page decoder for the existing
latest-output screen. Its focused two-second rereads preserve prior successful
output through transport failures. The displayed start and byte count come from
the raw page; the server retention floor is a separate fact. This view requires
the current AppWire protocol and adds no native history-paging UI. See the
[job output contract](../docs/product/session-activity.md#job-output-pages).
Its fixtures use the six raw-page fields: `offsetBytes`, `bytesReturned`,
`totalBytes`, `retainedStartBytes`, `encoding` and `data`.

The [current status](../docs/design/mobile/status.md), [remaining work](../docs/design/mobile/ios-v1-remaining.md) and [acceptance index](../docs/design/mobile/acceptance.md) distinguish implementation from current-artifact qualification. The full development plan and dated evidence remain on branch `live-concepts-plan2-integrate` at checkpoint `04ae937af`.

Run `make test-native` from the repository root after installing native dependencies.
It bundles the real iOS entry point through Metro, then runs the app
tests, native TypeScript checks, script import checks and Biome. The
[testing guide](../docs/developing-evener/testing.md#the-native-gate-bundles-the-app)
explains why the bundle is required alongside tests and type checking. The
[build guide](../docs/design/mobile/ios-build-distribution.md) covers locked iOS
project generation and distribution prerequisites.

## Board on iPhone Duo

The cover shows one pane at a time. The inner display keeps the Board beside
the conversation when both fit. Folding or rotating keeps the conversation and
draft open. The edge rail places session actions beside the reader, while Attach
and Send stay with the composer. See [Duo layouts](../docs/design/mobile/iphone-duo.md).

## Run on simulators

Install dependencies with `npm ci`. Start Metro with:

```sh
NODE_OPTIONS=--dns-result-order=ipv4first npm start -- --localhost --port 8087
```

The initial slice used Expo Go; the current app requires standalone development
or Release builds for its native dependencies and qualification. Current-source iOS simulator
qualification is recorded separately in the acceptance index. Android tooling and the Android commands below are
retained for deferred work; Android qualification does not block iOS v1. Android
tooling must be on PATH, or set `ANDROID_HOME` to your SDK directory. On this Mac
it is `/opt/homebrew/share/android-commandlinetools`. The DNS option keeps
localhost on IPv4 for the simulator and adb reverse.

Add a hub with its name, HTTP(S) origin, and bearer token. For a hub on this Mac,
iOS uses `http://127.0.0.1:9180`, Android Emulator uses `http://10.0.2.2:9180`.
Physical phones need a reachable LAN/VPN address. Credentials are separate
SecureStore items; hub IDs are stored in a secure index. Never put tokens in
source, a URL, environment variables exposed by Expo, or screenshots.

For standalone development builds, use `npm run ios`. The historical Android
command is `npm run android` when deferred Android work resumes.
`npx expo prebuild` generates the native directories from app.config.js. Both native
platform configurations permit user-entered HTTP hubs; HTTPS should be used
where transport encryption is needed. Native generated projects are ignored.
Expo SDK 58 configuration reference: https://docs.expo.dev/versions/v58.0.0/.

The iOS build uses Expo's scene lifecycle, required when building with the iOS 27
SDK. SDK 58 ships an AppDelegate that provides the React factory and a
SceneDelegate that inherits `ExpoAppSceneDelegate`. The scene owns window startup;
Expo's `SceneEventForwarder` forwards URLs, user activities and lifecycle events.
Do not set the retired `ios.enableSceneSupport` option or hand-edit generated
Swift or the scene manifest. See the [versioned build-properties reference](https://docs.expo.dev/versions/v58.0.0/sdk/build-properties/).
`npm test` exercises the real plugin against the installed Expo template and
checks startup and forwarding ownership. An actual simulator Release launch remains
necessary to verify native startup; Metro export alone cannot catch UIKit traps.

## Checks

```sh
npm test
npm run check
npx expo export --platform ios
```

The type check resolves shared headless sources against this app's installed
dependencies, matching Metro's dependency ownership. AppWire package aliases
live in both `tsconfig.json` and `tsconfig.check.json`: `tsx` scripts read the
main configuration, while `npm run check` selects the latter explicitly. The
check configuration also supplies type-check-only aliases, including React's
declarations. Metro's runtime package resolution lives in `metro.config.js`.
`npm run check:scripts` checks the script import graph without opening a hub
connection; the iOS bundle gate checks the runtime resolver.

The Android export remains available for deferred platform work with
`npx expo export --platform android`.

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

The following native screen and SQLite contracts apply to the development
client. The shipping iPhone uses the [hub workspace](../docs/web-ui/README.md)
and its [browser draft and recovery controls](../docs/product/message-recovery.md#iphone-workspace).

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
The JavaScript tests and iOS Metro bundle check do not establish installed-iPhone
touch behavior or narrow-layout wrapping; those require a current-source device
or simulator smoke check.

### Shared-notes transcript updates

Internal snapshots fold under **Shared notes updated**. Chat hides them even
with System events enabled; other levels follow that setting. Activity and Full
keep snapshots folded until tapped. Expansion shows the complete literal text
and is remembered per hub, session and item. Saved human-note rows remain visible
at every level. See the [shared-notes guide](../docs/web-ui/shared-notes.md).

The dated 8 September execution checkpoint remains in the development archive. Its simulator and controller results identify earlier artifacts; use the current acceptance index for the joined checkpoint journey.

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
- iOS uses one UIKit scene. Expo owns window startup, scene link delivery and
  lifecycle forwarding. UIKit's application notifications drive React Native
  AppState and the existing connection recovery. See the
  [native startup contract](../docs/design/mobile/ios-build-distribution.md#ios-scene-startup).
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
- Opt-in voice offers manager selection, Arm/Disarm, Talk and Stop through the
  [native voice owner](modules/evener-voice/README.md). The native service owns
  microphone and playback independently of foreground chat sockets. Local
  openWakeWord activation defaults to the custom **Hey Evener.** model at **0.99**,
  with persisted **Test wake word** trials for qualification. Offline synthetic,
  speaker-disjoint results are 598/600 positives and zero false accepts over
  2.09 h negatives, not physical qualification. Acoustic accuracy, microphone, audible barge-in, locked listening
  and battery remain physical-device qualification gates. See the
  [voice contract](../docs/product/voice.md).

Run the native gate against the exact candidate being qualified and record its
result with that revision. Passing automated tests, type checking and the Metro
bundle establishes source and resolver coverage; installed-app journeys require
separate evidence. See the current acceptance index for the required artifact,
recovery and distribution checks.

Earlier simulator screenshots and reader-restoration receipts, including source
`7944778e0`, remain historical evidence in the preserved development branch.
They do not qualify this checkpoint. iPad, dedicated accessibility and Android
qualification are deferred beyond the current iPhone scope.

## Safe playground

For interactive creation and send/stop checks without touching production sessions:

```sh
npm exec -- tsx scripts/demo-hub.mts
```

Add a second hub named Playground at port9196 (iOS127.0.0.1, Android10.0.2.2),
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

## Standalone simulator builds

For a reproducible, non-publishing build, use a fresh checkout on macOS with
Xcode 26.6, Node 22.13.1, Ruby 3.3.6, Bundler 2.7.2, the locked gems and installed
npm dependencies:

```sh
bash scripts/native/ios/build-simulator.sh --output /absolute/new/qualification-output
```

Run this command from the repository root. It generates with the non-secret
fixture team `EVENERCI01`, checks repeat generation and CocoaPods lock equality,
then builds Release and inspects the signed host and embedded share extension.
It then proves the red side of the installed-app journeys — naming them against
the as-generated project must fail — registers the generated-only
`EvenerQualificationUITests` target, and compiles the test products against the
same DerivedData. It discovers and deletes only its own iPhone simulator.
Output must not exist; diagnostics include source revision, npm/pod digests,
tool identities, the pod candidate/diff, `DerivedData` and the `du -sh` sizes a
caching change will need. A changed lock fails and requires review, never an
automatic source update. When CocoaPods refuses the committed lock because its
local development pods changed, the runner re-resolves every local development
pod the lock declares to produce the reviewable candidate and diff; registry
pods reachable only through them may move, so the diff is reviewed before the
candidate is applied. Linux refuses before generation.

To run the installed-app journeys against that build, in a second step:

```sh
bash scripts/native/ios/run-ui-journeys.sh \
  --products /absolute/new/qualification-output/DerivedData \
  --output /absolute/new/journey-output
```

The journeys create and delete their own simulator. A private loopback provider
scripts the model boundary, the app saves real hub credentials, renders the
fixture response natively, keeps an unsent draft across a cold launch, answers
the share scheme and survives gestures in a sheet. The journeys' connection
data is fixture-only — a throwaway loopback hub that dies with the run — and
its private per-run state, including the mode-0600 test-run configuration and
the hub's state, never reaches uploaded artifacts. XCTest's own activity record
of the real onboarding typing does appear, truncated, in the uploaded test log
and result bundle: recording that flow is the journey's purpose.

The separate `iOS qualification` workflow runs the build in one job and these
journeys in another that restores the build's uploaded products, with a third
job that builds the journeys' runtime binaries beside the build and uploads
them for the journeys job to verify and use; a head whose runner predates that
handoff still builds its own pair inside the journeys job. It runs on native
pull requests and main pushes that touch the same paths, without release
credentials, so its green path always includes the installed-app journeys. The
build job restores a DerivedData cache every run and saves it on main pushes
only. Physical-device checks remain separate
requirements. Neither a build nor its diagnostic artifact authorizes
TestFlight publication or qualifies a physical-device update.

Follow the [locked dependency procedure](../docs/design/mobile/ios-build-distribution.md) to prebuild iOS and install pods.
Also rerun `pod install` after `npm ci`: CocoaPods restores generated vendored
sources inside native dependencies, including Expo SQLite's prefixed headers.
Build the Evener workspace and scheme in Release for an iOS Simulator using
normal simulator signing. Do not set `CODE_SIGNING_ALLOWED=NO`: that removes
the application entitlement required by SecureStore, so saving hub credentials
fails with Keychain error -34018. No paid provisioning profile is needed for
the simulator.

For deferred Android work on an ARM64 Android emulator:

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
