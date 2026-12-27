# Web UI keybindings

The web hub uses a shared binding map, one registry per window,
and a window-level dispatcher. [Input & shortcuts](#shortcut-editor)
edits the connected hub's overrides. On desktop, the keyboard shortcuts
overlay (Cmd+/ or Ctrl+/ by default) lists the current bindings.

## Architecture

Seven pieces in the AppWire package (`appwire-client/typescript/`, shared
with the native app, imported as `@evener/appwire-client`) plus two in this
app's `src/keybindings/`, all React-free. The package has no runtime
dependencies, so it names neither tinykeys nor a store library: chord
parsing goes through an injected `KeybindingParser` port (tinykeys'
`parseKeybinding` shape), and the registry is a framework-free store
factory.

- **keybindingActions.ts** — `ACTIONS`, the canonical action ids.
- **keybindingChord.ts** — the chord AST (`Chord` = required modifiers +
  optional modifiers + key; `KeySequence` = a list of presses) and the
  `KeybindingParser` port. `parseChord(parse, input)` canonicalizes what the
  injected parser returns; with tinykeys' `parseKeybinding` as the parser,
  `$mod` resolves to `Meta` on Apple platforms and `Control` elsewhere at
  parse time. `serializeChord` round-trips an AST to a tinykeys string;
  `formatChord`/`formatSequence` render one for humans.
- **keybindingRegistry.ts** — `createKeybindingsRegistry(parse)` builds a
  framework-free store (`getState`/`setState`/`subscribe`, plus
  `getInitialState` so zustand's `useStore` binds to it unchanged) holding
  three things: the **action registry** (action id → its handlers, in
  registration order), the **bindings** (chord → action id, plus scope and
  policy flags), and the **scope stack**. The registry exposes the parser it
  was built with as `registry.parseKeybinding`, and every helper that takes
  a registry parses through it. This app's one instance is
  `keybindingsRegistry` in `src/keybindings/appRegistry.ts`, bound to
  tinykeys' `parseKeybinding`; tests build their own with
  `createKeybindingsRegistry(parseKeybinding)`.
- **dispatcher.ts** (`src/keybindings/`, the web's platform adapter) — the
  single window-level `keydown` listener. On every registry change it
  rebuilds a tinykeys `createKeybindingsHandler` over the active scope set:
  the scope stack top-down, then the `global` scope.
- **keybindingDefaults.ts** defines the built-in map. The installer
  `registerDefaultBindings` also registers each
  `$mod` chord's cross-platform Meta/Control twin (the pre-dispatcher
  listeners accepted `metaKey || ctrlKey` on every platform, so both work
  everywhere). `DEFAULT_BINDINGS` is also the canonical action universe:
  each entry carries the action's user-facing `title`, and both the
  Settings keybindings section and the cheatsheet overlay enumerate it
  live. One entry is CONDITIONAL: the `?` cheatsheet trigger
  (`CHARACTER_KEY_TRIGGER_BINDING_ID`), registered only while the
  character-key-triggers pref is on (see the cheatsheet section below).
  `registerDefaultBindingsForAction` and `defaultBindingChordsForAction`
  are the per-action variants the overrides layer uses to restore and to
  simulate restorations (the registry-less helpers take the parser as
  their first argument).
- **keybindingOverrides.ts** — `rebindAction(registry, actionId, chord | null)`
  replaces an action's current bindings (default + `#mod-twin` + any earlier
  `#override`) with a single `#override` binding that keeps the default's
  scope and policy flags, or unbinds it on `null`. No twin expansion for user
  chords. Every throwing path throws before mutating.
  `restoreDefaultBinding` re-registers the action's defaults.
- **keybindingValidation.ts** — `validateOverrideRules(rules, registry, platform?)`
  never throws: unknown actions, unparseable chords, reserved
  (browser/OS-claimed) chords, and conflicts each become a typed
  `ValidationWarning` and the rule is skipped.
- **keybindingDisplay.ts** — the shared read model for the two binding-list UIs
  (Settings → Input & shortcuts and the cheatsheet overlay):
  `ACTION_DISPLAY_ROWS` (one row per action, in default-map order) and
  `displayBindingsFor`, which picks an action's effective display bindings
  from the live registry (the override alone when one is applied, else
  every non-twin default entry). Both UIs read this module so no
  hand-maintained copy can go stale.
  The command palette's shortcut legend (`shell/palette/helpRows.tsx`) reads
  `displayBindingsFor` too for its app-global rows (palette, sidebar,
  composer focus, next needs-you, quote), so a rebound chord shows there and
  an unbound action drops out; its remaining rows are chords owned by the
  palette, composer and ask dock's own key handling.

The one wiring point that touches React and the app's stores is
`src/shell/installKeybindings.ts`: an idempotent per-window installer that
registers the default bindings, installs the character-key-trigger
reconcile (the `?` pref gating), and attaches the dispatcher with the real
predicates injected. AppShell calls it at mount; every component that
registers a chord action (RailHost, Settings, SelectionQuote,
CheatsheetOverlay, and every Session pane via its transcript-scroll hook)
calls it too, so those components' chords also work when they are mounted
without the shell — their unit tests render them standalone.

## Precedence

When a `keydown` arrives, in order:

1. **IME composition** (`event.isComposing` / `keyCode === 229`) is ignored,
   blanket.
2. **Scope resolution**: the scope stack, top-down, then `global`. The first
   (highest-precedence) binding for the chord claims it outright — a
   shadowed or policy-blocked binding never falls through to a
   lower-precedence twin, and a codeless synthetic event is matched against
   a code-synthesized view (`fireEvent`-style events carry no `code`, and
   tinykeys' `isKeyboardEvent` gate would otherwise drop them).
3. **Per-binding policy** on the matched binding, in this order:
   - `ignoreIfDefaultPrevented` (default **true**): a keydown another
     handler already claimed is ignored. This is how Settings' Escape
     coexists with a Dialog's own Escape-to-close (OverlayPanel
     preventDefaults; the binding then skips).
   - `allowInModal` (default **false**): an open modal suppresses the
     binding. The injected predicate is
     `paletteStore.getState().open || target.closest('[aria-modal="true"]')`
     — the palette is not an `[aria-modal]` element, so the store half is
     required. `palette.open`, `rail.toggle`, `selection.quote`, and the
     primary `cheatsheet.toggle` binding allow firing in a modal.
   - `allowInEditable` (default **false**): an editable event target
     (`input`/`textarea`/`select`/contenteditable) suppresses the binding.
     `rail.toggle` keeps this suppression so Ctrl+B keeps its emacs
     "cursor back" meaning in native text fields; the other Mod chords
     fire from editable targets, as they always have.

A binding whose action is not (yet) registered does not fire and does not
preventDefault. When an action has handlers, they run in registration order
until one accepts the event: a handler returns `false` to decline (the next
handler is tried) and `true`/`undefined` to accept (iteration stops and the
binding preventDefaults). An event every handler declines is not
preventDefault'd. Multi-instance components rely on this: one SelectionQuote
mounts per session pane, each registering `selection.quote`, and only the
instance holding a captured selection accepts — the multi-instance
equivalent of the per-component listeners the dispatcher replaced.
Phase 3's transcript scroll uses the same contract, keyed on the focused
pane instead of a captured selection (see below).

## Default binding map

Every entry of `DEFAULT_BINDINGS` (`appwire-client/typescript/keybindingDefaults.ts`), in map
order. Chords are rendered the way `KeyHint`/`formatChord` render them:
`$mod` reads as ⌘ on Apple platforms and Ctrl elsewhere, every other key
name is verbatim. "Policy" lists only the flags that differ from the
defaults (`allowInEditable: false`, `allowInModal: false`,
`ignoreIfDefaultPrevented: true`). The `?` row is the map's one
conditional entry: it is live only while the character-key-triggers pref
is on (see the cheatsheet section below).

| Chord | Action | Scope | Non-default policy | What it does |
|---|---|---|---|---|
| ⌘K / Ctrl+K | `palette.open` | global | `allowInEditable`, `allowInModal` | Open the command palette |
| ⌘B / Ctrl+B | `rail.toggle` | global | `allowInModal`, `ignoreIfDefaultPrevented: false` | Toggle the sidebar |
| ⌘I / Ctrl+I | `composer.focus` | global | `allowInEditable` | Focus the composer |
| ⌘J / Ctrl+J | `next-needs-you` | global | `allowInEditable` | Go to the next session needing you — one shell-wide needs-you controller reads the shared `needs_you` section, demands at most one page and owns cancellation |
| ⌘' / Ctrl+' | `selection.quote` | global | `allowInEditable`, `allowInModal` | Quote the selection into the composer |
| ⌘, / Ctrl+, | `settings` | global | `allowInEditable` | Open settings (the action id IS the palette's `settings` command id) |
| Alt+ArrowRight | `session.next` | global | — | Focus the next session pane |
| Alt+ArrowLeft | `session.previous` | global | — | Focus the previous session pane |
| Alt+Shift+ArrowRight | `session.liveNext` | global | — | Open the next live session |
| Alt+Shift+ArrowLeft | `session.livePrevious` | global | — | Open the previous live session |
| Alt+ArrowUp | `transcript.lineUp` | global | — | Scroll the focused pane's transcript up one line |
| Alt+ArrowDown | `transcript.lineDown` | global | — | Scroll the focused pane's transcript down one line |
| Alt+Shift+ArrowUp | `transcript.pageUp` | global | — | Scroll the focused pane's transcript up one page |
| Alt+Shift+ArrowDown | `transcript.pageDown` | global | — | Scroll the focused pane's transcript down one page |
| Alt+Home | `transcript.scrollTop` | global | — | Jump the focused pane's transcript to the top |
| Alt+End | `transcript.scrollBottom` | global | — | Jump the focused pane's transcript to the bottom |
| ⌘F / Ctrl+F | `transcript.find` | global | `allowInEditable` | Open Find in the focused conversation; every handler declines elsewhere, so the browser keeps its own find |
| Escape | `settings.close` | settings | `allowInEditable` | Close settings |
| ⌘/ / Ctrl+/ | `cheatsheet.toggle` | global | `allowInEditable`, `allowInModal` | Open/close the keyboard shortcuts overlay |
| ? | `cheatsheet.toggle` | global | conditional on the character-key-triggers pref | Open the keyboard shortcuts overlay |
| Escape | `cheatsheet.close` | cheatsheet | `allowInEditable` | Close the keyboard shortcuts overlay |

Modifier handling in the default map follows these rules.

- The palette, composer focus, and next-needs-you shortcuts reject extra
  Shift and Alt modifiers so that the browser keeps shortcuts such as
  Ctrl+Shift+J.
- Every `$mod` chord also registers its cross-platform Meta/Control twin,
  so e.g. Ctrl+K fires on macOS exactly like ⌘K. On top of that, the five
  legacy `$mod` chords carry `legacyEitherMod`: the other of Meta/Ctrl is
  an *optional* modifier on both the entry and its twin, so Meta+Ctrl+K
  fires too.
- Quote accepts Shift and rejects Alt to avoid AltGr. The sidebar
  shortcut rejects Shift and Alt. Settings, find, and the primary
  overlay shortcut accept only their specified modifier or its twin.
- `?` lists Shift as optional because tinykeys rejects an event carrying
  any modifier the binding does not name, and every common layout types
  `?` WITH Shift held — a bare `?` binding would never fire. Display
  drops optional modifiers, so the row still reads `?`.
- `settings.close`'s Escape lists every modifier optional (the legacy
  listener checked only `event.key === "Escape"`); `cheatsheet.close`'s
  Escape is the same.
- The ten Alt chords are strict single-family chords with no
  optional modifiers — Alt+ArrowUp and Alt+Shift+ArrowUp must stay
  distinct bindings (line vs page scroll), which forbids a `[Shift]` on
  the plain chord — and no `$mod` twin. All keep the default
  `allowInEditable: false`, so plain Alt+Arrow and Alt+Home/End keep
  their native word-move/selection/caret meaning inside inputs and the
  composer.

Use the [shortcut editor](#shortcut-editor) to change an action's
bindings. The second overlay trigger follows the browser preference
only when the action still uses its defaults.

## Phase 3: session-pane cycling

`session.next` / `session.previous` (Alt+ArrowRight / Alt+ArrowLeft) cycle
focus through the workspace's **session** panes — panes of
`type === "session"` only; transcript/doc/tasks panels are not cycling
targets. The semantics live in `src/shell/sessionCycle.ts`
(`cycleSessionPane`), against the store; AppShell's handlers are one line
each:

- Order is `workspaceStore.panes` order, wrapping at both ends.
- Fewer than two session panes open is a no-op (cycling one pane onto
  itself would be motion without movement).
- When the focused pane is not a session (settings, a doc, nothing
  focused), `next` lands on the FIRST session pane and `previous` on the
  LAST — the `nextNeedsYouRef` precedent for "current not in the list".
- The handlers always **claim** the chord (they never decline), even when
  cycling no-ops: Alt+ArrowLeft is the browser's Back shortcut, and
  declining it would navigate the SPA's history underneath a user with a
  single session open.
- Desktop only: AppShell registers nothing on mobile (RailHost's
  `rail.toggle` no-registration pattern), so the bindings are inert there.

## Live-session navigation

`session.liveNext` / `session.livePrevious` (Alt+Shift+ArrowRight /
Alt+Shift+ArrowLeft) **navigate** across the rail's live section — unlike
`session.next`/`previous`, which only move focus between already-open panes.
The selection semantics live in `src/shell/rail/liveSessionCycle.ts`
(`adjacentLiveSessionRef`); AppShell's handlers read the rail's Live order
(`liveBandRefs` in `src/shell/rail/liveBands.ts`) and navigate via
`openLiveSession` (`openSessionRoute` in `src/shell/routing.ts`, whereas ⌘J
navigates via `openAttentionSession` in `src/shell/attentionHistory.ts`):

- Order is the order the rail shows Live in — Needs you, then Working,
  then Idle, each in its band's order — wrapping at both ends.
- When the focused pane is not a live session (settings, a doc, a recent
  session, nothing focused), `next` lands on the FIRST live session and
  `previous` on the LAST — the `nextNeedsYouRef` precedent.
- Empty live list is a no-op; a single live session cycles onto itself,
  which the same-URL navigation no-ops.
- The live section paginates (limit 50). `next` at the last loaded row
  demand-loads the following page and continues into it (a page that
  carries only rows already shown continues to the next, and wraps once
  Live is exhausted); `previous` from
  an unloaded section, or wrapping at the first loaded row while pages
  remain, demand-loads through the remaining pages to the true tail.
- Both chords suppress in editable targets: Alt+Shift+ArrowLeft/Right are
  native word-selection chords in text fields.
- Desktop only, same as pane cycling.
- Tree-keyboard note: the desktop rail's Tree widget leaves the arrow keys
  alone when Alt is held (Alt alone or Alt+Shift — the live-session chord)
  plus Alt-held Home/End, so these and every other global Alt chord still
  fire while a rail row has focus — the same guard RailResizeHandle
  carries. Home/End release only on plain Alt, never with Shift stacked
  on: no global chord binds Alt+Shift+Home/End, so releasing them would
  only produce dead keys. Arrows holding any other modifier (Ctrl or Meta,
  alone or stacked on Alt) stay tree-owned: no global chord binds them, so
  releasing them would only produce dead keys, and
  on mobile — where the global chords
  are inert — the tree keeps every arrow tree-owned so Alt+ArrowLeft/Right
  never fall through to the browser's history navigation.

## Find in session

`transcript.find` (⌘F / Ctrl+F) opens Find in the conversation the keyboard is
in. Every mounted conversation registers a handler
(`src/panes/session/find/useFindInSession.ts`) and all but the focused one
decline, by the same focused-pane-and-ref rule the floating Next control
uses. A chord every handler declines is not `preventDefault`ed, so in any pane
that is not a conversation the browser's own find still opens. Desktop session headers and single-pane `/thread/{ref}` share links keep a
direct `Find in session` trigger; ordinary touch layouts route their
magnifying-glass trigger to the command palette, whose `In session` section
pages older unloaded history inline through the shared transcript paging owner
(`Search older messages`) and hands off selected matches or its `Find in
session` header action to the find bar for stepping. The handler also declines when the keydown comes from inside the find
bar: a second press there reaches the browser's find. The chord fires from
editable targets because the reader is usually in the composer.

Enter, Shift+Enter and Escape inside the bar are the field's own keys, like the
palette's: they act only while focus is in the bar and are not registry
bindings.

## Phase 3: transcript scroll

`transcript.lineUp/lineDown` (Alt+ArrowUp/Down) and
`transcript.pageUp/pageDown` (Alt+Shift+ArrowUp/Down) scroll the focused
session pane's transcript; `transcript.scrollTop`/`scrollBottom` (Alt+Home
/ Alt+End since Phase 4a) jump to the ends. The seam is
`src/panes/session/transcript/flow/useTranscriptScrollKeys.ts`, mounted
once per Session pane:

- **Per-pane multi-instance registration.** Every mounted Session pane
  registers its own handlers for all six `transcript.*` actions on the
  shared registry. Arbitration is the registry's multi-instance contract:
  a handler returns `false` (declines) unless
  `workspaceStore.focusedPaneId` is its own pane, so only the focused
  pane's transcript scrolls. Unmount disposes only that pane's handlers.
- **No new scroll math** — the mechanisms are the transcript flow stack's
  own. Line steps write the virtualizer scroll element's `scrollTop`
  directly by `TRANSCRIPT_LINE_SCROLL_PX` (40px), the same adjustment
  `useTranscriptScroll`'s anchor-restore paths use; page steps use
  `± 0.9 * clientHeight` (`TRANSCRIPT_PAGE_SCROLL_RATIO`). `scrollTop` is
  the virtualizer's `scrollToIndex(0, { align: "start" })`; `scrollBottom`
  is the hook's own `jumpToBottom` (error-anchor aware, pill clearing) —
  the exact action the NewContentPill click target runs.
- A pane whose VirtualList hasn't mounted (a dormant session renders
  EmptyTranscript — no scroll element) declines, so such a keydown is not
  preventDefault'd.
- Mobile registers nothing; with no handler the bindings are inert there.

## Phase 3: AskDock keyboard contract

The AskDock ask-user answering surface
(`src/panes/session/composer/askDock/AskDock.tsx`) is fully
keyboard-operable. Its keys are **component-internal** `keydown` handlers,
not registry bindings, so they are not remappable via the Phase 2b
overrides store:

- Every rendered control is a native element: radios (single-option
  questions, arrows move+select inside the group), checkboxes
  (multi-option), the free-text and note inputs, and the footer's primary
  `<button>`. A multi-question batch's tab strip is ARIA tabs with a
  roving tabindex and automatic activation (Arrow keys move and select;
  Home/End jump the ends).
- **Mod+Enter anywhere in a batch** invokes the footer primary action
  (Send, or advance in the question walk). Bare Enter does the same only
  from the free-text answer input. Both are IME-guarded
  (`isComposing`).
- **Alt+PageDown / Alt+PageUp** jump focus between batches directly,
  wrapping at both ends, landing on the target batch's selected tab when
  it has a tab strip, else its first answer control. The chord is strict
  Alt-only (an extra modifier or an IME composition lets the key keep its
  other meaning); with fewer than two batches the event is left alone, not
  claimed. Alt+Arrow* was rejected for this because the transcript-scroll
  bindings own it, and bare PageUp/PageDown keep their native meaning (the
  dock is its own `overflow-y: auto` scroller).
- **Escape is a deliberate no-op** — the component installs no Escape
  handler at all. `docs/web-ui/parity/parity-m5-composer.md:120` documents
  the legacy behavior: the dock is the one canonical response surface and
  there is no alternate "collapse" state to escape to. AskDock.test.tsx
  pins the no-op.
- **Focus return after send**: when a send empties the dock, focus returns
  to the composer through `composerFocus.ts`'s `requestComposerFocus` seam
  (the request survives until the composer input row's hidden/inert lifts,
  which this send just caused). When batches remain, the composer input
  row is still hidden/inert, so focus moves to the first remaining batch's
  entry control instead. A failed send keeps focus in the intact dock; a
  stale outcome is a no-op.

## Phase 4a: cheatsheet overlay

`cheatsheet.toggle` opens a modal "Keyboard shortcuts" overlay
(`src/shell/cheatsheet/CheatsheetOverlay.tsx`) listing every action with
its EFFECTIVE chord, grouped Sessions / Transcript / Composer / General
(anything the grouping doesn't name — including a future action — lands
in General, so a new action can never silently vanish). Both the row list
and the chords are live reads (the package's `keybindingDisplay.ts` over the
registry), so hub-synced overrides and unbound actions render truthfully
— an action with no effective binding shows "Unbound".

Triggers:

- **⌘/ (Ctrl+/ elsewhere)** — the primary trigger, an ordinary default-map
  binding for `cheatsheet.toggle`. `allowInEditable` (not a printable
  character) and `allowInModal`, so the same chord also toggles the
  overlay CLOSED while it is open.
- **?** opens the overlay outside editable fields and modals.
  **Character-key shortcuts** in **Input & shortcuts** enables this
  built-in trigger by default. `prefsStore.characterKeyTriggers` lives
  in browser storage. Custom single-key bindings can still fire with the
  switch off. An applied override for `cheatsheet.toggle` replaces both
  defaults, even if the switch remains on.
- [The controller](../../cmd/evener-hub/frontend/src/shell/cheatsheet/cheatsheetController.ts)
  tracks the preference and overrides. A toggle revalidates the raw
  rules against the map that will take effect. Turning on `?` can displace
  a conflicting override and produce a warning. Turning it off can make a
  skipped rule valid. If another registered binding still claims the key,
  the controller skips registration and reports `character-key-conflict`.
- **Close**: Escape (the OverlayPanel's own handler claims it first
  whenever focus is inside the dialog; the scope-gated `cheatsheet.close`
  binding is the window-level backstop) or ⌘/ again.

AppShell mounts the overlay only in the desktop layout. The dispatcher
keeps the conditional trigger in sync on mobile too, so Settings can
compare bindings even where the overlay action has no handler.

## Phase 4a: hold-modifier hints

Holding the primary modifier ALONE — ⌘ on Apple platforms, Ctrl elsewhere
— for ~400ms fades hint chips in over the bound affordances
(`src/shell/holdhints/`): the palette trigger, the rail toggle, the
session tabs (one chip carrying both cycling chords), and the composer.
Each chip shows the action's effective chord from the live registry (the
same `keybindingDisplay.ts` read the overlay and Settings make), so overrides show
truthfully and an unbound action renders no chip. Chips anchor to the real
elements at show time via their data attributes — never
absolutely-positioned guesses — so an affordance that is not mounted (the
rail's toggle exists in exactly one of its two states) renders no chip.

Release hides the chips, and so does every other cleanup path: window
blur, `visibilitychange`, any keydown that is not the tracked modifier (on
macOS a chord's keyup may never arrive, so the keydown itself is the
hide), and a 10s hard-timeout backstop. A stuck visible state must be
impossible. The listeners are observers only — they never preventDefault
or stopPropagation, so the dispatcher and every other keydown consumer see
exactly the events they would see without this module. Under
`prefers-reduced-motion` the chips appear instantly (no fade).
Desktop-only by AppShell's mount gate: a touch viewport installs no
listeners and renders no chips.

## Registering an action and a binding

```ts
import { ACTIONS } from "@evener/appwire-client";
import { keybindingsRegistry } from "../keybindings/appRegistry";
import { installKeybindings } from "./installKeybindings";

// In a component effect; the disposer runs on unmount.
useEffect(() => {
  installKeybindings();
  return keybindingsRegistry.getState().registerAction(ACTIONS.myAction, (event) => {
    // ...
  });
}, []);
```

A new chord is a `registerBinding` call (or, for a built-in, a new entry in
`DEFAULT_BINDINGS`):

```ts
keybindingsRegistry.getState().registerBinding({
  id: "my-feature.my-chord",      // unique; duplicates throw
  actionId: ACTIONS.myAction,
  chord: "$mod+Shift+P",          // tinykeys syntax; [Alt] = optional modifier
  scope: "my-pane",               // optional; defaults to "global"
});
```

Registering the same chord twice in the SAME scope throws; the same chord in
a DIFFERENT scope is allowed and shadowed deterministically by scope-stack
order. A pane that owns a scope pushes it while open and pops it on unmount
(`pushScope` returns an idempotent disposer) — Settings.tsx is the template:
it pushes `SETTINGS_SCOPE` and registers `settings.close` in one effect.

## Testing conventions

- Module tests (the package's `keybinding*.test.ts` and this app's
  `src/keybindings/*.test.ts`) use a private
  `createKeybindingsRegistry(parseKeybinding)` and, on the app side, attach
  a dispatcher to `window` directly. jsdom resolves `$mod` to `Control` on every host, so module
  tests press Mod chords with `ctrlKey`.
- App-level tests press chords the way the existing suites do
  (`user.keyboard("{Meta>}k{/Meta}")`, `fireEvent.keyDown(...)`) — the
  Meta/Control twin registration makes those exercise the same path
  production does. Include `code` or don't; both match.
- Migration/behavior tests for the shell chords live in
  `src/shell/keybindingsMigration.test.tsx`. Assert observable effects (the
  palette opened, `requestComposerFocus` was called, the pane closed), not
  dispatcher internals.
- Determinism: no timers, no network, no localStorage in the module itself.
  A component's action registration/scope push must be undone by its effect
  cleanup so the next test in the file starts clean.

## Persistence (Phase 2b)

Overrides are stored **on the hub**, not in the browser. There is no
localStorage layer: an unsupported or unreachable hub means built-in
defaults only, never a local fallback copy. Live-registry posture follows
the same claim: when support resolves to **unsupported** (the feature set
is known and does not advertise keybindings) any applied overrides are
un-applied through the same atomic unwind the reconcile uses, because the
settings section tells the user the built-in defaults are in effect — and
the hub payload state (`loaded`/`revision`/`overrides`/`rawOverrides`) is
discarded with them, so a supported reconnect accepts the returning hub's
revision whatever it is (a restored backup can be LOWER than the old hub's)
and edits compose from the new payload. Late `changed` notifications and
in-flight PATCH responses landing during an unsupported window are dropped,
not applied. A supported hub that is merely **unreachable** (transient
disconnect) keeps its overrides firing — the rows show them read-only
until the hub returns.

### Server side

`cmd/evener-hub/internal/hubcore/keybindings_store.go` keeps one snapshot
`{version, revision, config}` at `<HubStateRoot>/keybindings/state.json`,
written temp-file + rename + fsync. Three appwire methods
(`appwire/keybindings.go`, handlers in `cmd/evener-hub/app_rpc_keybindings.go`):

- `evener/settings/keybindings/get` → the canonical payload.
- `evener/settings/keybindings/patch` — optimistic concurrency: params are
  `{expectedRevision, config}`; a stale `expectedRevision` is rejected with
  appwire `CodeConflict` (-32013) whose `data` carries
  `evenerErrorInfo: "conflict"` and `current`, the server's present payload.
  A no-op patch returns current without touching disk.
- `evener/settings/keybindings/changed` — broadcast to all clients, only
  when the revision actually changed.

The feature is advertised as `features.keybindingsSettings`; an older hub
simply omits it.

### Payload contract

```json
{ "version": 1, "revision": 3, "rules": [ { "action": "palette.open", "chord": "Control+P" } ] }
```

`rules` is the whole override set, not a delta: `chord` (a tinykeys string)
rebinds the action, `chord: null` unbinds it, and an action absent from
`rules` is on its defaults. Revision 0 with empty rules is the shipped
default.

### Validation split

- **Server — structure only.** It does not know the frontend action
  registry, so it enforces the shape: strict decode (unknown fields and
  trailing JSON rejected), `version == 1`, required per-rule `action`/`chord`
  keys, non-empty/non-whitespace action and chord strings, revision
  optimism. A state file that fails the raw-shape re-check on load falls
  back to shipped defaults and the store goes read-only (patches are
  rejected) until the file is fixed.
- **Frontend — semantics** (`appwire-client/typescript/keybindingValidation.ts`): action ids
  against the default map, chord parseability, the survey's platform-split
  never-use list (chords the browser will never deliver to the page), and
  conflicts against a simulation of the FINAL effective map the payload
  would produce. The simulation includes the implied default-restoration of
  every currently-overridden action the payload drops, iterated to a
  fixpoint; when a rule's chord collides with a restoration, **the restore
  wins** — the rule is skipped with a `conflict` warning and its action
  falls back to its own defaults, so every action stays bound. A chord freed
  earlier in the same payload (rebind-away or unbind) can be claimed by a
  later rule. The restored set mirrors the character-key pref: while the
  pref is off the live registry has no `?` binding, so the simulated restore
  does not claim one either — resetting `cheatsheet.toggle` cannot
  phantom-conflict with a user chord that overlaps `?`.

### Apply flow

`src/stores/keybindings.ts` owns sync. Applied state lives in the registry,
not the store; the store carries `hubSupport`, `revision`, the validated
`overrides`, `warnings`, `hubError`, and `conflict`.

- **Startup**: once the connection is ready and the feature is advertised,
  `get` → structural re-check of the wire payload (`fromWireOverrides`:
  version 1, safe-integer revision ≥ 0, well-formed rules) → semantic
  validation → reconcile.
- **Changed**: the same payload path; revisions older than the store's are
  ignored.
- **Reconcile** is a delta: only actions whose effective chord changed are
  rebound, two-phase (strip every changed action's bindings, then
  re-establish each via `rebindAction` or `restoreDefaultBinding`) so a
  payload moving a chord between actions never trips a transient conflict.
  Untouched actions keep their exact binding objects — in-flight dispatcher
  state is never torn down. The mutation is atomic: a throw rolls the
  registry back to a pre-reconcile snapshot, and the store's `revision`
  advances only after a successful apply, so a failed payload stays
  retryable (a later `changed` with the same revision is not eaten by the
  stale guard).
- **Patch** (the editor's write path): sends `expectedRevision` +
  `{version: 1, rules}`; on success the canonical response is applied; on a
  conflict rejection the store refreshes to `data.current`, sets `conflict`
  and `hubError`, and rethrows. The store rejects a patch while any refresh
  is in flight (`hubLoading`): the in-flight payload can land at any
  revision, and a concurrent PATCH's `expectedRevision` would race it.
  Writes also **serialize at the store**: `patchOverrides` calls chain onto
  a pending-write queue, so at most one PATCH is in flight and each write
  runs only after the previous one settles. Callers pass a composition
  THUNK (`() => replacementRules(...)`) so the whole-payload rule set is
  composed at execution time against the raw set the previous write left
  behind — composing at call time would race the queued-ahead write with a
  stale `expectedRevision` and a payload missing its confirmed change (a
  self-inflicted conflict). A failed write settles the queue entry without
  blocking the next one. Each write is also fenced to the ready generation
  it was CREATED under: the client and epoch are captured at call time, and
  a queued write whose generation ended while it waited (client replaced,
  generation bumped) rejects with the same unavailable-class error before
  any wire request — compose-at-execution is right within one generation,
  but an edit made against one hub's displayed state must not land on the
  next hub's config.

### Failure posture

Nothing here can crash startup on persisted data. Malformed payloads,
validation failures, unreachable hubs, and reconcile throws all degrade to
warnings or a surfaced `hubError` with the last good (or default) bindings
in place; the `changed`-notification path catches so a reconcile failure
never escapes the client's notification dispatch.

### Shortcut editor

[Input & shortcuts](../../cmd/evener-hub/frontend/src/panes/settings/sections/keybindings.tsx)
keeps **Character-key shortcuts**, connection errors, and retry controls
visible above **Customize shortcuts**. The editor filters action labels
and IDs without regard to case. Each row reads the live bindings from
`keybindingDisplay.ts`. **Customized** compares the effective set with
the defaults for this browser's `?` preference. **Reset** depends on
whether a raw rule exists, even if validation skipped it.

The editor enables writes when the hub supports synced shortcuts,
the current client has applied a confirmed payload, no refresh is in
progress, and no hub error remains. Until then, keep showing the status
and bindings in effect. After a failed rollback the last overrides can
remain active even on an unsupported hub.

1. **Capture one press.** Select the chord or **Unbound**. The box
   displays held modifiers and records the first other key. Later
   presses cannot replace it. Enter saves and Escape cancels when
   pressed alone. With a modifier either can become part of the chord.
   To restore a default Escape binding, use **Reset**. Ignore input
   method composition and keep captured presses out of the dispatcher.
2. **Check for conflicts.** A proposed chord can be a single letter.
   Turning off **Character-key shortcuts** affects only the built-in
   `?` trigger. The store validates the proposed set before writing.
   A conflict in the same scope, a reserved chord, or a parse error
   leaves the box open with an error. Cancel and capture again to
   change the proposal.
3. **Save the whole set.** Each queued edit starts with the latest raw
   rules when the write runs. Replace just this action's rules and send
   the full set with `expectedRevision`. **Unbind** writes `chord: null`.
   **Reset** drops the rule. Preserve other actions' rules, including
   those this client skipped. Changing or unbinding `cheatsheet.toggle`
   replaces both default triggers. Its conditional `?` entry appears as
   a read-only note while registered.
4. **Recover before resubmitting.** Folding, filtering, a failed save,
   and recovery on the same client can preserve a captured proposal.
   A lost reply can hide a successful write. When available, **Retry**
   reloads the hub's bindings. The box still shows the proposal. After
   the reload, note the proposal, focus the box, and press Escape to
   reveal the effective binding. Recapture and save only if needed.
   Replacing the client discards the capture.

An outside click normally cancels capture when the click completes.
Search, fold, and retry controls count as part of the editor. A press
can move focus before the click. Holding the row in place through release
keeps the intended target under the pointer. Canceling a capture leaves
an outstanding write in flight. A generation check prevents an old result
from closing a new capture. Loss of write access invalidates that result
even when the proposal survives.


## Deliberately not here yet

- `Binding.when` is still stored verbatim and never evaluated; scope-stack
  membership is the only gating the dispatcher applies.
- Multi-press (sequence) chords — the default map is single-press
  throughout and the editor's capture records one press, by design.
