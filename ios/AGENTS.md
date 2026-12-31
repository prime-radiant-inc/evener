# Evener for iPhone: agent instructions

The repository's root `AGENTS.md` applies here too. This file adds what is
specific to the native iOS app.

Read [the design](../docs/superpowers/specs/2026-12-01-evener-ios-native-design.md)
before changing anything under `ios/`. It says what the app is for, how it
should feel, and how it is put together. It is the app's original design:
where it differs from [the product docs](../docs/product/README.md) or the
app, they hold. Its ruling that the transcript has no detail-level setting
is one such place; the app keeps Transcript verbosity.

## Layout

```
ios/
  project.yml            XcodeGen spec. Evener.xcodeproj is generated; never commit it.
  Config/                xcconfig; Local.xcconfig is git-ignored
  App/                   @main, Info.plist, asset catalog. Keep it tiny.
  Packages/EvenerKit/    logic; builds and tests on macOS
    AppWireTypes         generated wire types (do not edit Generated/)
    AppWire              transport, JSON-RPC, connection lifecycle
    HubPairing           origins, pairing links, invitations, Keychain
    CTweetNaCl           TweetNaCl, which HubPairing uses to open the pairing envelope
    EvenerMarkdown       Markdown source to a block model
    EvenerCore           stores and reducers
      App/               the app model, hub and session scopes, routing
      Demo/              the demo hub: the real protocol, served in memory
  Packages/EvenerUI/     views; iOS only
    EvenerDesign         theme, type, marks, Markdown rendering
    EvenerUI
      Shell/             the root view, the split view, sheets, the
                         conversation's frame, the alert banner
      Board/ Transcript/ Composer/ Evidence/ Overview/ NewSession/
      Settings/ Pairing/ one directory per screen
  UITests/               UI tests, driven by accessibility identifier
  scripts/               build-app.sh, test-kit.sh, test-live.sh,
                         ui-test.sh, test-views.sh, capture-screen.sh,
                         capture-pairing-screens.sh, render-app-icon.swift
```

Dependencies point one way: `EvenerUI` → `EvenerDesign`, `EvenerCore` →
`AppWire`, `HubPairing` → `AppWireTypes`. Nothing in `EvenerKit` imports
SwiftUI or UIKit. Nothing in `EvenerDesign` knows about hubs or sessions.

## Commands

Run them from the repository root. Each prints errors and a verdict, and
writes the full log under `ios/build/logs/`.

```sh
ios/scripts/test-kit.sh                      # EvenerKit unit tests, on macOS
ios/scripts/test-kit.sh --filter AppWireTests
ios/scripts/test-live.sh                     # the tests that need a hub, against a disposable one
ios/scripts/test-views.sh                    # EvenerUI view unit tests, in "Evener Native Pro"
ios/scripts/test-views.sh --only LivenessWordsTests
ios/scripts/build-app.sh --launch            # build, install, launch in "Evener Native Pro"
ios/scripts/build-app.sh --simulator "Evener Native Duo" --launch -- -demo
ios/scripts/ui-test.sh --only ShellTests     # UI tests, in a simulator
ios/scripts/capture-screen.sh --out ios/build/screenshots/board.png -- -demo
```

A debug build opens on any screen of the demo hub with launch arguments
(`-demo`, `-session`, `-sheet`, `-push`, `-alert`, `-fresh`, `-reach`).
[README.md](README.md) lists them.

Two simulators exist for this work: `Evener Native Pro` (iPhone 18 Pro) and
`Evener Native Duo` (iPhone Duo, iOS 27.1). Use those. Leave every other
simulator alone; other sessions own them.

## The wire

- Field and method names come from `AppWireTypes`, which is generated from
  the Go structs. Never type a wire field name from memory. If a type you
  need is missing, fix the generator in `internal/appwireswift`.
- Generated types keep their Go names, except where Swift, Foundation or
  SwiftUI already uses the name: those gain a `Wire` prefix (`WireThread`,
  `WireTask`), or `AppWire` where `Wire` would collide with a hand-written
  type (`AppWireNotification`). Call methods through the typed handles:
  `connection.call(.threadRead, params)`.
- Open enum members are named after their wire values, except the value
  `none`, whose member is `noneValue` (`RetryDisposition.noneValue`). Held in
  an Optional, a member named `none` would lose to `Optional.none`, so
  `x == .none` would silently compare against nil.
- [docs/appwire-protocol.md](../docs/appwire-protocol.md) is the catalog.
  `appwire-client/typescript/` is the reference client: port its behavior and
  reuse its recorded fixtures instead of reinventing either.
- The app must work with any hub at the protocol floor or newer. Decode
  leniently, gate features on `FeatureSet` and `ThreadCapabilities`, and
  treat unknown enum values as unknown, not as errors.
- Never send an `Origin` header. Authenticate with `Authorization: Bearer`.

## Swift

- Swift 6 language mode with complete concurrency checking. No
  `@unchecked Sendable` and no `nonisolated(unsafe)` without a comment that
  states the invariant making it safe.
- State lives in `@Observable` main-actor models in `EvenerCore`. Views read
  models and call methods on them. Views hold only view state.
- Pass dependencies through initializers. No singletons and no global
  mutable state.
- Never make the person do recovery. Reconnecting, rereading, and retrying a
  failed read are the app's job.
- Persist what the person typed before sending it.

## Screens and their models

- `AppModel` (`EvenerCore/App`) is the root: the saved hubs, the router,
  the settings, and a `HubScope` for the hub in use. `EvenerRootView` puts
  it in the environment; a view reads it with `@Environment(AppModel.self)`.
- A screen's entry point takes the scoped model it shows: `HubScope` for
  the Board and New session, `SessionScope` for everything about one
  session. Keep those entry points as they are; the shell calls them.
- A `SessionScope` is shared by every view of a session. Never build a
  session's stores yourself. The selected session's scope is
  `hub.conversation`; for any other session, `SessionScopeReader` (or
  `hub.open(_:)`) hands one over and gives it back when the view goes.
- Navigation is `app.router`: `open(_:)` a session, `present(_:)` a sheet,
  `push(_:)` inside the conversation. Views hold no navigation state.
- The shell owns the conversation's frame. The transcript fills what it is
  given and the dock takes the height it needs; neither looks for the fold.
- A screen edits only the files in its own directory.

## Layout and iPhone Duo

These rules are what make the app correct in every Duo pose. Breaking one is
a bug even if the screen in front of you looks fine.

- Never read `UIScreen.main`, `UIDevice` model or idiom, interface
  orientation, or a device name. Decide layout from size classes and the
  container's own size.
- Never store a safe area inset, compute one from a size, or assume leading
  equals trailing. On Duo one side carries an 84 pt bar and the other
  carries nothing.
- Put bar content in `.toolbar`, `safeAreaBar(edge:)`, or
  `safeAreaInset(edge:)`. Never position a bar in a `ZStack` or overlay with
  its own padding.
- Every toolbar item is a `Label` with a title and a symbol. Text-only items
  cannot move into the system's vertical bar.
- `ignoresSafeArea` always names its edges, and only on backgrounds.
- To clear the fold in a custom layout, read
  `GeometryProxy.reservedRegions(kind: .division)`. Never use hinge updates
  for layout.
- No `ArrangementView` inside the `NavigationSplitView`.
- Selection, drafts, and scroll position live in models, so a fold or a
  rotation changes only geometry.

Check every screen you touch in `Evener Native Pro` and in `Evener Native
Duo` closed, open, and rotated. The simulator tool can set the Duo's posture.

## Look

- Read [the design system guide](design/README.md) before adding or
  changing UI. The boards in `design/boards/` say how the app looks (the
  product docs under `docs/product/` and the app say what it does), and
  the guide maps them to `EvenerDesign`. Board 31,
  `design/boards/Harbor.dc.html` (dark copy `HarborDark.dc.html`), is the
  current visual contract for the phone Board and a conversation; where an
  earlier board conflicts with it, board 31 wins.
- A token a board names (a colour role, spacing step, radius or text style)
  lives in `EvenerDesign` from the change that lands the board, ahead of
  its first caller. This is the one exception to the
  root rule that every production symbol needs a production caller.
- Colors come from `EvenerDesign`. No color literals in feature code.
  Blue `#375FAD` in light and `#A6BDFF` in dark is the brand role: primary
  actions (with a readable on-color), links, selection and focus, labeled
  attention, and working activity. Attention always carries a word, count
  or label and is separate from warnings, which stay amber (`#9C4908` light,
  `#F68F3C` dark). Red marks failure or a destructive action; green is only
  successful or completed work and diff additions. A selected row is wash.
  Pair every status color with a shape or words.
- SF for prose, asides, titles, rows and controls; SF Mono for code,
  commands, paths and literal values. New York serif in earlier boards is
  superseded. Use text styles that inherit the device's Evener text size.
  Code, file contents, and output use the code size. Both respect the
  person's iOS accessibility size as a minimum, up to the app's largest,
  `ReadingPreferences.largestSize`. Keep fixed point sizes inside
  `EvenerDesign`.
- Keep the current contract in view: sent messages sit on a wash at the
  reading edge with normal ink and blue links; Steps is the one disclosure
  for collapsed work and decisions stay inline outside it, with Skip for
  now only when another waiting session is a destination; the native
  composer uses the paper-plane Send, wheel Steer and red octagon Stop
  without a tinted fill; the Board uses its filter strip, three-line rows
  and chosen live order. Keep safe areas, Dynamic Type and system controls.
- SF Symbols for icons. System controls, sheets, and menus before custom
  ones.
- Only three things move continuously: the working ring, the pulse trace,
  and the streaming caret. All three stop under Reduce Motion.
- Every control has an accessibility label. Tap targets are at least 44 pt.
- Sentence case. Say exactly what happened. Idle things carry no status
  text.

## Tests

- Swift Testing (`import Testing`), in `EvenerKit` and, for view logic that
  can be tested without drawing, in `EvenerViewTests`
  (`Packages/EvenerUI/Tests`). The views package is iOS only, so the app's
  `Evener` scheme carries those tests and `ios/scripts/test-views.sh` runs
  them through it in a simulator, as Swift CI does. It is
  `ios/scripts/ui-test.sh --target EvenerViewTests`: one runner serves every
  test target of the scheme, on the pins in `ios/Package.resolved`.
- Test behavior through the scripted transport and the recorded fixtures.
  Never assert on copy.
- Default tests need no network and no hub. A test that needs a hub is
  skipped unless `EVENER_LIVE_TESTS=1`; `ios/scripts/test-live.sh` gives
  it a disposable one.
- A test that reads a file outside its package names it in
  `ios/ci-lanes.json`, which decides what Swift CI runs for a change.
- Test the app model and the stores through the demo hub, never through
  mocks of our own stores.
- UI is verified by running the app and looking at it. Take screenshots.
  Where a look is not enough, the UI tests below check it.
- UI tests (`ios/UITests`, XCTest, run by `ios/scripts/ui-test.sh`) drive
  the app where a look is not enough. Subclass `EvenerUITestCase`, launch
  with the debug arguments, and find elements by accessibility identifier,
  never by what they say.
- Give every element a test could need an identifier: a dotted path, area
  first, in lower camel case (`board.row.<ref>`, `dock.send`,
  `sheet.settings.done`). A container that tests look inside gets
  `.accessibilityElement(children: .contain)` before its identifier.
  [README.md](README.md) lists the identifiers in use.

## Shared files

`Package.swift` (both packages), `project.yml`, and `Config/Base.xcconfig`
are shared by everyone working here. Change them only when your task needs
it, and say so in your report.
