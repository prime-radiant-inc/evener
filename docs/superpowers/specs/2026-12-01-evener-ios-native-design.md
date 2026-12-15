# Evener for iPhone, native: design

## Intent

The shipping iPhone app is a React Native shell around the hub's web UI in a
WKWebView. It reads as a website wearing native chrome. The earlier fully
React Native client felt jumbled. Neither feels like an iPhone app.

This is a new app, written in Swift and SwiftUI, that talks to the hub over
AppWire directly. No web views, no JavaScript runtime, no cross-platform
layer. It must be excellent on iPhone Duo in every pose, because that is the
phone it will be judged on.

The people using it are directing coding agents while away from their desk.
They need to see which sessions need them, resolve that quickly, read what an
agent did, and say something to an agent. Everything else is secondary.

## Goals

- Feel like an app Apple could have shipped: system navigation, toolbars,
  sheets, menus, SF Symbols, Liquid Glass, Dynamic Type, VoiceOver.
- Resolve an agent's blocker (a question or an approval) in one or two taps
  from a cold launch.
- Make long agent output comfortable to read on a phone.
- Work in every Duo pose with no pose-specific navigation state: cover, open,
  half-open like a book, half-open like a laptop, both rotations.
- Never lose the person's work: drafts, attachments, queued messages, and
  reading position survive folds, rotations, backgrounding, and relaunch.

## Non-goals for this version

- Lock-screen push and Live Activities. The hub has no push provider.
- Share extension. The shipping app has one; it moves over later.
- Voice ("Hey Evener").
- iPad and Mac layouts. The layout is size-driven so they mostly work, but
  they are untested and the target stays iPhone-only.
- Browser keybindings.
- iOS below 27.1.

## Anti-goals

- Anything rendered in a web view.
- Matching the web interface for its own sake. The phone app shares the
  product's vocabulary and the meaning of its status colors, and is otherwise
  free to be the best iPhone app it can be.
- Settings that exist because a decision was avoided.
- Reconnect buttons, pull-to-refresh, or any control that asks the person to
  do the app's recovery work.
- Layout decided by device model, idiom, screen size, or interface
  orientation.

## Approaches considered

1. **SwiftUI app speaking AppWire natively, wire types generated from the Go
   structs.** Chosen. One source of truth for the protocol, no hand-typed
   field names, and the UI is whatever SwiftUI and UIKit do best.
2. **SwiftUI shell with hand-written Codable types for the subset in use.**
   Faster to start, but every field name is a chance to invent something, and
   it drifts silently when the hub changes.
3. **Keep the web workspace and replace only the chrome in Swift.** This is
   the current app with a different shell language. It keeps the property
   that makes the app feel wrong.

## The experience

### Shape

Two levels and no tab bar.

- **Board**: every session on the hub, ordered by who needs you.
- **Conversation**: one session.

Everything else is a sheet over one of those, or a push inside the
conversation's own stack (a delegate's transcript, a job log, a diff).

The root is a `NavigationSplitView` with the Board as the sidebar and the
conversation as the detail. On a slab iPhone and on the Duo cover it
collapses to a stack. On the Duo inner display both columns show.

### Board

The Board is an inbox, not a file browser.

1. **Needs you**, as a deck of cards at the top. Each card states what the
   session is waiting for. A pending approval shows the tool and path with
   Allow and Deny on the card. A pending question shows the question and its
   options as buttons on the card. Tapping the body of a card opens the
   conversation at that point. Failed sessions lead the deck.
2. **Working**, as rows with a live pulse trace: a small tick strip showing
   the last seven minutes of activity, one tick a minute, which is what the
   hub reports. A moving trace means the agent is producing
   output. A flat one means it is quiet.
3. **Recent**: idle sessions, newest finished turn first, with an unread dot
   when there is a reply the person has not seen.
4. **Projects**: collapsed groups, each expanding to its sessions.

The title is the hub's name. Tapping it opens the hub menu: switch hub, add a
hub, hub details. Toolbar: New session (primary), Search, Settings. Rows
support swipe actions (archive, pin) and a context menu with a preview.

Idle rows carry no status text. State words appear only for working,
question, approval, warning, restart needed, and failed. Nothing moves unless
its data moved.

After the person resolves a card, the next one slides up. When the deck is
empty the Board says so in one quiet line.

### Conversation

**Header.** Scrolling toward earlier messages hides the session title and its
metadata. A short scroll toward newer messages brings them back. The toolbar
stays in reach: Session details, Find, and Session settings. On Duo the system
moves these controls into its vertical bar.

**Transcript.** Agent prose is set in New York (the system serif) at a
reading size with generous leading, full width, no bubble. The person's
delivered and pending messages are accent-filled or outlined bubbles at the
trailing edge of the reading column. Time markers, notes, notices, and tool
and agent rows keep the leading edge.

- Thinking folds to "Thought · 12s".
- A run of tool calls folds to one line per call: glyph, the agent's stated
  intent, target. Tapping one opens its evidence: the diff, the command and
  its output, the file, the search results.
- System notices are small captions. Warnings are amber chips.
- A failed turn ends in a cap with Retry.
- What a delegate, a job or a watch delivered is a row at the same edge, with
  no box: a title line (who reported and how it went) that opens the agent,
  the log or the watch, and a line or two of what it said. A report with
  concerns gets a few lines more. Any second destination is one button at
  the end of the title line.

There is no detail-level setting. Machinery is folded and opens in place.

The transcript opens at the live end, or at the first unseen finished reply
when "Open at unread" is on (the default). Scrolling up loads older turns
with no button. A pill appears when new content arrives below. Streaming text
shows a caret and nothing else animates.

**Above the composer**, in this order when present: the liveness line at the
live end, when the reader is outside Find and there is no pending decision
("Working · reading files", "Quiet for 40s", "Waiting on 2 agents"), queued
messages (Edit, Remove, Steer now), and the
question dock (one question at a time, options as buttons, multi-select where
allowed, "Something else…" for free text, then Send answers).

**Sandbox approvals.** Show the current request inline at the live end of the
transcript. Keep the full target, permission scope, Allow once and Deny
together. Hide the composer while any approval is pending and keep its draft.
The approval also takes the place of Stop and Needs you, so with no messages
waiting the card ends the screen: stopping the turn is Deny, then Stop. While
the hub is out of reach, or the hub reports the session's own host away,
Deny cannot be sent, so Stop stays under the card.
Reading with Find or in located history keeps Stop too, and so does a fold
across the conversation: the dock owns the half below it, so Stop costs the
transcript nothing there.

**Composer.** A glass capsule that grows with the text. At rest the draft sits
between Attach and the trailing action; when active, the draft takes the full
capsule width and Attach, the context/model/effort indicators, and the trailing
action share the bottom row. The "+" menu offers attachments and Paste;
typing `/` or `@` in the draft opens command or file completions. The trailing
action depends on the draft and session:

- Idle: Send.
- Working, empty draft: Stop, armed 500 ms after it appears.
- Working, with text: Send queues the message; a Steer button beside it
  changes the work underway.

The draft, including attachments, is saved per session as the person types.

**Needs you** floats over the content on the waiting or refused pill's
line above the composer: tapping goes to the next session that needs the
person, holding lists every session that does, and it is absent when
nothing does or while this conversation asks its own question or waits on
its own approval. Beside a
system vertical rail, as on the Duo cover and open poses, it lives in the
rail. It is the same triage loop as the Board, without going back.

### Session details

A full-height sheet shows a directory of seven destinations. A category menu
switches lists without scrolling. Opening a delegate or job from a list
pushes it inside the sheet. Back returns to that list and closing the sheet
returns to the underlying conversation, including its reading position and draft.

- **Agents**: tap a delegate to open its own conversation. Its dock uses the
  child's identity and capabilities. A retained delegate stays readable.
  Stop is available on a running delegate.
- **Jobs**: shell jobs open live logs.
- **Watches**: a watch opens its recipient, schedule,
  conditions and recent deliveries.
- **Tasks**: the checklist opens each task's prompt, dependencies and notes.
- **Links**: saved session URLs and working-file links.
- **Notes**: the person's editable note (1000 characters) and the agent's note.
- **About**: goal, context and token usage, cost, working directory, host,
  branch, model, sandbox, network and plugins where the hub has those facts.

### New session

A sheet. The prompt is first and largest. Under it: project (recent projects,
defaulting to the last one used), then model and effort, then access mode,
each a single row that opens a picker. Start needs a prompt and a project and
nothing else. Host appears only when the hub has more than one.

### Pairing and hubs

First run offers three ways in: scan the code the hub shows under Settings,
Clients, "Pair a phone"; paste a pairing link; or type an address and token. An invitation
code shows the comparison code and waits for approval on the computer. A
direct link connects immediately. Credentials live in the Keychain, one item
per hub.

### Alerts

While the app is open and another session starts needing the person, a
banner drops in with the session's name and why. Tapping it opens that
session. A haptic accompanies it unless turned off.

### Settings

The sheet contains on-device reading and alert preferences, paired hubs,
About, and Manage hub. Manage hub opens native forms for host inventory,
provider connections and credentials, marketplaces and plugins, MCP servers,
AGENTS.md, and launch defaults. The selected host owns each change.

Appearance sets the color scheme, text size, code size and spacing for the
whole app on this device. System follows iOS. Transcript verbosity in Settings
controls the amount of tool activity and reasoning in every conversation.

## iPhone Duo

Measured in the simulator on iOS 27.1:

| Pose | Window | What the system does |
|---|---|---|
| Cover | 466×678 | 84 pt vertical bar on the trailing edge holds status and toolbar items. Split view collapses to one column. |
| Open | 951×669 | Same vertical bar. Split view shows both columns. |
| Half-open, book | 951×669 | A 40 pt division at the fold becomes active. Split view and arrangement views keep each column on its own side. |
| Open, rotated | 669×951 | No vertical bar; standard horizontal bars. |
| Half-open, laptop | 669×951 | The division runs horizontally across the middle. Scrolling content does not avoid it by default. |

Rules that follow:

- Use `NavigationSplitView`, `.toolbar`, sheets, and menus. They already do
  the right thing in every pose. Give every toolbar item a title and a
  symbol, because text-only items cannot move to the vertical bar.
- Never read screen size, device model, idiom, or orientation. Decide layout
  from size classes and the container's own size.
- Never store a safe area inset or assume the two sides match. Place bars
  with `safeAreaBar` or `safeAreaInset`.
- Where our own layout must clear the fold, read
  `GeometryProxy.reservedRegions(kind: .division)`. Hinge angle updates are
  for flourishes only, never layout.
- **Laptop pose**: when an active division crosses the conversation
  horizontally, the transcript ends above the fold and the composer and docks
  sit below it. Reading on the upright half, typing on the flat half.
- Selection, drafts, and scroll position live in models that outlast any
  view, so folding and rotating change nothing but geometry.

## Visual language

- **Color.** Use the shared product palette in
  `appwire-client/typescript/palette.ts`. Cool paper and ink carry the page,
  and indigo identifies primary actions, selection, and links. Delivered
  messages have a fixed indigo fill with white text in both appearances.
  Amber calls for a person, green marks an active agent, and red marks a
  failure or destructive action. Pair each state with words or a distinct
  shape. Increase Contrast strengthens ink, marks, and control boundaries.
- **Type.** New York, the system serif, for agent prose and for large titles,
  which gives the Board an editorial front-page character. SF for controls
  and labels. SF Mono for code, paths, and output. Text size is relative to
  iOS Dynamic Type. Code follows text size unless adjusted separately.
  Neither shrinks below the user's iOS accessibility size. Compact or
  Comfortable spacing applies to reading and browsing in every Duo posture.
- **Status marks.** Amber dot for needs you, red diamond for failed, turning
  green ring for working. Idle has no mark.
- **Materials.** Liquid Glass for the composer, floating controls, and
  system bars. Content surfaces are flat. No boxes inside boxes.
- **Motion.** The working ring, the pulse trace, and the streaming caret are
  the only continuous motion. Transitions are the system's.
- **Haptics.** A light tap when a card resolves, a firmer one when a session
  starts needing the person, nothing else.
- **Mark.** The equals sign: two level bars.

## Architecture

```
ios/
  project.yml                 XcodeGen spec; the .xcodeproj is generated
  App/                        @main, scene, assets
  Packages/
    EvenerKit/                platform-neutral; `swift test` on macOS
      AppWireTypes            generated Codable types and typed method catalog
      AppWire                 transport, JSON-RPC, connection lifecycle
      HubPairing              origins, pairing links, invitations, Keychain
      EvenerMarkdown          Markdown to a block model
      EvenerCore              stores and reducers
    EvenerUI/                 iOS only; built with xcodebuild
      EvenerDesign            theme, type, marks, Markdown rendering
      EvenerUI                Board, Conversation, sheets, pairing
internal/appwireswift/        Go generator for AppWireTypes
```

**Wire types.** `internal/appwireswift` reflects the Go structs in `appwire/`
and `hubapi/` the way `internal/appwirets` does for TypeScript, and emits
Swift. Decoding is lenient in the way Go's is: a missing or null field takes
its zero value, unknown keys are ignored, and string enums accept values the
client has never seen. Encoding omits zero values where the Go tag says
`omitempty`, because several hub methods reject unknown or blank fields. The
generator also emits a typed method catalog so a call site cannot pair a
method with the wrong params or result.

**Connection.** `HubConnection` is an actor over a `WireTransport` protocol.
The production transport is `URLSessionWebSocketTask` with a bearer token and
no `Origin` header. A scripted transport serves tests and previews. The
connection runs the `initialize` handshake, correlates requests, exposes
notifications as an async stream, pings after silence, and reconnects with
jittered backoff. Backgrounding closes the socket; foregrounding reconnects
and rereads. The person never sees a reconnect control.

**Stores.** `@Observable`, main-actor models in `EvenerCore`:

- `HubSession`: one per connected hub. Owns the connection and the stores.
- `BoardStore`: navigation reads, invalidations, the attention summary, and
  the three bands.
- `NeedsYouStore`: the pending question or approval for each session in the
  Needs you band, so the Board can show and resolve it. A card renders at
  once from the navigation row, which carries the question and the approval's
  tool and target. Its buttons enable when a read of that session's thread
  supplies the identifiers an answer or a decision needs.
- `ThreadStore`: one per open conversation. History windows, live overlays,
  status, queue, and the fences (boot generation, epoch, snapshot, request
  generation) ported from `appwire-client/typescript`.
- `ComposerStore`: the draft, attachments, send, queue, steer, and stop.
  Every mutation is written to a durable outbox before it is sent and keeps
  one identifier for life. A send whose outcome is unknown is never sent
  again under a new identifier; it is settled by rereading the thread. Stop
  holds this phone's unsent messages and raises a barrier in the same step,
  so a message pressed before Stop but written after it is held too. A send
  already in flight is not recalled; it may land, and the interrupt goes out
  behind it.

The stores are ports of the two existing clients: the shared TypeScript
package for thread sync, projection, and mutations, and the React Native
client's Board reader for navigation. They are tested against the same
recorded fixtures. A new conversation loads a full-body window. Previously
opened conversations share a 100 MB cache. The reader resumes a validated
snapshot, applies recorded changes, and requests missing bodies by position.
Mutation reconciliation and replacement history can require a fresh full read.

**Markdown.** `swift-markdown` parses to an AST. `EvenerMarkdown` turns that
into a small block model, on any thread, cached per item. `EvenerDesign`
renders blocks as native SwiftUI: paragraphs, headings, lists, quotes, code
blocks that scroll sideways, tables, and diffs with add and delete tints.

**Dependencies.** `swift-markdown` from Apple. TweetNaCl, vendored as a C
target, for the invitation envelope (NaCl box), which CryptoKit cannot open.

## Testing

- Unit tests in `EvenerKit` with Swift Testing, run by `swift test` on macOS:
  decoding the repository's recorded wire fixtures, request correlation, the
  transcript reducer against the TypeScript fixtures, pairing vectors
  produced by the Go implementation, answer composition, attention
  classification, Markdown blocks.
- One opt-in live suite against a disposable hub with the scripted provider:
  handshake, navigation read, start a session, stream a reply.
- UI is verified by running the app in simulators and looking: slab iPhone,
  and Duo in each pose. No test asserts on copy.

## Identity

- Release uses the existing TestFlight identity `com.primeradiant.evener.native`.
  Debug uses `com.primeradiant.evener.ios` for side-by-side development.
- Display name Evener. Minimum iOS 27.1. iPhone only.
- The project sets each configuration's bundle identifiers. Developers can
  set their signing team in the git-ignored local xcconfig.

## Left to the builder

Row metrics, spacing, exact symbols, animation curves, the app icon artwork,
and the copy, guided by the rules above and by
`mobile-native/DESIGN.md`, which remains the best written description of the
intended native Board and Session behavior.
