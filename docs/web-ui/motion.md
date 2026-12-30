# Motion

Use these recipes to implement [Harbor motion](design-system.md#motion-and-easing).
Take timing from [tokens.css](../../cmd/evener-hub/frontend/src/styles/tokens.css)
and reuse [motion.module.css](../../cmd/evener-hub/frontend/src/styles/motion.module.css).
Review both normal and reduced motion in the running app.

## Philosophy

Motion in Evener explains something. It never decorates.

Evener is a tool people leave running while agents work. Most of the time the screen should
be still, so that when something does move the eye can trust it. Every animation has to earn
its place by doing one of four jobs:

1. **Acknowledge.** The control heard you: a hover tint, a press that gives under the finger.
2. **Orient.** A surface shows where it came from and where it went: a drawer arrives from
   the edge it lives on and leaves the same way.
3. **Connect.** One object stays one object across a change: the selected thumb travels to
   its new option instead of vanishing and reappearing.
4. **Signal.** The agent's state really changed: a session crosses into needing you, or it
   is working right now.

If an animation does none of these, it does not ship.

Six principles follow from that.

- **Nothing moves on its own.** Motion answers the user's action or a real change of state.
  Data arriving (a new transcript row, a job finishing, a count changing) never animates
  geometry; the attention colors carry that news. The only continuous animations are the
  three named under [Continuous motion](#continuous-motion).
- **Fast, and never in the way.** No animation is longer than the spatial budget. Nothing
  waits for an animation to finish before accepting input, and every animation can be
  interrupted by the next action.
- **What arrives with motion leaves with motion.** An overlay that fades in fades out. The
  exit is quicker and plainer than the entrance: no overshoot, about two thirds of the
  time. The user has already decided to move on.
- **One vocabulary.** There are six recipes. Every animated thing uses one of them, with the
  recipe's tokens. Two things that behave the same way move the same way.
- **Cheap properties.** Animate `transform`, `opacity` and color. Layout properties
  (`height`, `width`, `top`, `margin`, `padding`) are animated only by the geometry
  surfaces listed under [Spatial](#5-spatial).
- **Reduced motion is honored everywhere.** Under `prefers-reduced-motion: reduce` every
  transform, fade and scroll animation becomes an instant change to the end state. Harbor also applies hover and focus colors immediately.

Use a small press response and let floating surfaces settle directly at their final size. The pointer target and reading position stay fixed while new work arrives.

## Tokens

| Token | Value | Use |
|---|---|---|
| `--motion-duration-press` | 90ms | A held control giving under the pointer |
| `--motion-duration-exit` | 80ms | A floating layer leaving |
| `--motion-duration-overlay` | 120ms | A floating layer arriving; a revealed body fading in |
| `--motion-duration-hover` | 120ms | Hover, focus and selection responses; small moves |
| `--motion-duration-spatial-exit` | 180ms | An edge-attached surface leaving |
| `--motion-duration-attention` | 200ms | A state crossing into needs-you |
| `--motion-duration-spatial` | 240ms | An edge-attached surface arriving; user-initiated geometry |
| `--motion-duration-activity` | 800ms | One turn of the working ring |
| `--motion-easing-standard` | `ease-out` | Everything, unless a row below says otherwise |
| `--motion-easing-pop` | `cubic-bezier(0.2, 0, 0, 1)` | A floating layer's entrance only |
| `--motion-easing-exit` | `ease-in` | Every exit |
| `--motion-scale-from` | 0.985 | The scale a floating layer grows from and shrinks to |
| `--press-scale-control` | 0.98 | How far a pressed button gives |
| `--press-scale-row` | 0.995 | How far a pressed row gives |
| `--motion-easing-activity` | `steps(8)` | Working ring |
| `--motion-duration-loader` | 1400ms | Loader cycle |
| `--motion-delay-loader` | 90ms | Loader diagonal phase |
| `--motion-easing-loader` | `ease-in-out` | Loader pulse |
| `--motion-duration-caret` | 1000ms | Streaming cursor |
| `--motion-easing-caret` | `step-end` | Cursor blink |

Read timing and easing from the tokens in CSS and TypeScript. The JavaScript bridge accepts milliseconds and seconds, including zero after minification.

## The six recipes

### 1. Respond

A control's color answers hover, focus, selection and disabled state.

- Properties: `color`, `background-color`, `border-color`, `box-shadow`, and `opacity` for
  an affordance that is revealed on hover (row actions, a copy button, a resize handle).
- `--motion-duration-hover`, `--motion-easing-standard`, both directions.
- Transitions name their properties. `transition: all` is never used.
- Under reduced motion the hover duration resolves to zero. Show the focus outline immediately in either mode.

### 2. Press

A held control scales down a touch and springs back on release.

- `transform: scale(...)` only, `--motion-duration-press`, `--motion-easing-standard`.
- `--press-scale-control` for buttons, icon buttons, menu triggers and status-bar counters.
  `--press-scale-row` for wide rows: list rows, tree rows, palette rows, tiles.
- `transform` sits in the control's one base `transition` list. Only the `:active` scale
  goes inside `@media (prefers-reduced-motion: no-preference)`.
- Never on a disabled or refused control, and never on a row while a control nested inside
  it is the thing being pressed.

### 3. Float

A layer that floats above the page near what opened it: Dialog, ConfirmDialog, the command
palette, Popover, Menu, HoverCard, the selection-quote bubble, Tooltip, Toast, hold hints.

- Enter: opacity 0 to 1 and scale `--motion-scale-from` to 1, `--motion-duration-overlay`,
  `--motion-easing-pop`.
- Exit: opacity 1 to 0 and scale 1 to `--motion-scale-from`, `--motion-duration-exit`,
  `--motion-easing-exit`.
- Small text-only layers (Tooltip, hold hints) fade without the scale, on the same
  durations, with `--motion-easing-standard` in and `--motion-easing-exit` out.
- A scrim fades with its layer: opacity only, the layer's own durations.
- The transform origin is the side the layer is anchored to, so it grows out of its
  trigger. Popover, Menu and HoverCard set it with their placement, because a flipped
  placement changes the side.
- A Menu on a phone is a bottom sheet in spirit and fades without the scale: it keeps the
  Float recipe and sets `--motion-float-from: 1`.

### 4. Slide

A surface attached to an edge of the screen: overlay sheets (Sheet left, right, and
bottom; the mobile Sessions drawer; the phone Overview overlay), docked shell edge panes
(the desktop left Sessions rail, the desktop right Overview sidebar, and the tablet
persistent Sessions board column), and a phone's pane-to-pane navigation.

- Enter: translate in from the edge the surface lives on, `--motion-duration-spatial`,
  `--motion-easing-standard`.
- Exit: translate back out to the same edge, `--motion-duration-spatial-exit`,
  `--motion-easing-exit`.
- The distance is the surface's own size (`-100%` on the left edge, `+100%` on the right
  edge, `100%` on the bottom edge), never a pixel constant.
- Docked shell edge panes: the desktop left Sessions rail, the desktop right Overview
  sidebar, and the tablet persistent Sessions board column follow Slide symmetrically
  through `src/motion` (`ReducedMotionPresence`, `spatialTransition()`,
  `spatialExitTransition()`). The shell container clips the overhang (`overflow-x: clip`),
  each transition is interruptible at any point with its reveal control immediately
  interactive, the leaving pane is `inert` and ignores pointer events while exiting, and
  `prefers-reduced-motion: reduce` collapses both enter and exit to an instant swap.
- Phone navigation: going deeper, the new pane slides in from the right over the old one.
  Going back, the top pane slides out to the right and reveals the pane beneath. Going back
  is a pane change the top bar's Back caused. Going deeper is any other change the user
  made from inside the shown pane to a pane past the landing screen. Everything else
  replaces the pane without sliding: the first pane, a choice made in the Sessions drawer
  or the Overview, browser history (a phone's own back gesture already animates), an
  attention entry being restored, the shown pane closing under the user, and a deep link
  still resolving. A settings section is not a pane change and does not slide.
- The leaving pane is its last frame, not a live pane: the stack unmounts it as it always
  did, so its subscriptions and title end at once and no session is read twice, and keeps
  the detached frame on screen, inert and transparent to the pointer, with its scroll
  positions, only while the slide runs. The arriving pane is live and takes input at once.
- A sheet's scrim follows recipe 3's scrim rule on the sheet's durations.

### 5. Spatial

User-initiated geometry: something the user resized, folded or opened changes shape in
place. These are the only places a layout property is animated.

- The composer animates its height when folding. It opens immediately so the first
  line and caret stay visible above the controls.
- The inline Goal editor in Overview → About unfolding and folding its action bar (height, keeping the goal text itself stationary at zero shift while its field border responds on `--motion-duration-hover` and its action row reveals via `bodyReveal`).
- A docked desktop sidebar slides by its outer margin so the workspace follows its edge. Overlay drawers use translation and leave the workspace in place.
- A zoom column opening, or narrowing into its spine (width).
- `--motion-duration-spatial`, `--motion-easing-standard`, both directions.
- Spatial motion runs through the `src/motion` wrapper, which reads the tokens. Components
  import the wrapper, never the library.
- Never triggered by data. If the change was not the user's own action it is instant.

### 6. Move

One small object travels to a new place and stays itself.

- The SegmentedControl thumb sliding to the chosen option; the Switch thumb crossing its
  track; a chevron turning to point at what it opened.
- `transform` only, `--motion-duration-hover`, `--motion-easing-standard`, both directions.
- Gated by reduced motion: the object is simply in its new place.

## Reveals

Opening a disclosure, a tool row or a folded run shows a body that was not there.

- The body fades in: opacity only, `--motion-duration-overlay`, `--motion-easing-standard`.
- Closing is instant. The body's space closes at once, and a fade over a collapsing box
  would lag the layout it belongs to. The chevron (recipe 6) carries the close.
- The body never slides and its height is never animated: its size belongs to the content.

## When shell and pane transitions animate

- **Animates (Slide, recipe 4):** User-initiated hide and show of edge-attached surfaces:
  overlay sheets (`Sheet`, the mobile Sessions drawer, the phone Overview overlay) and
  docked shell edge panes (the desktop left Sessions rail, the desktop right Overview
  sidebar, and the tablet persistent Sessions board column), plus directional phone
  pane-to-pane navigation. Symmetric shell edges follow the same rule, so one edge never
  slides while the opposite edge snaps.
- **Changes immediately:**
  - `prefers-reduced-motion: reduce`: every slide, fade, transform, and spatial geometry
    change snaps to its end state without interpolation.
  - Initial mount, hydration, route or layout restoration, breakpoint crossings,
    reconnects, and incoming data or status updates (`initial={false}`): geometry never
    animates without a direct user hide/show action.
  - Non-edge content swaps: switching Overview or dock tabs, selecting a session or
    settings section, opening or closing dockview panes, and non-directional phone pane
    replacements.

## Signals

- **Attention onset.** A status color changing as a session crosses into needs-you
  (StatusDot, Cadence, a just-picked wash): color only, `--motion-duration-attention`,
  `--motion-easing-standard`.
- **Arrivals that ask for the user.** The ask dock, a toast, a banner: these are layers and
  follow recipe 3. Rows arriving in the transcript, pending-message stack or lists do not
  animate.

## Continuous motion

Three animations may loop, and only these:

| Animation | Where | Meaning |
|---|---|---|
| The working ring | `StatusDot` in its `working` state | The agent is working right now. Session and delegate rings share eight steps per turn on the document clock, so they repaint together. Each stops when its agent stops working. |
| The pulsing grid | `Loader`, including the transcript's content-free "Thinking…" row | A wait the user is watching. |
| The streaming caret | The end of text that is still streaming | More text is coming. |

Each stops rendering its motion under reduced motion and shows a static equivalent. Their
keyframes are defined once each. Idle pulses, shimmer on live data and anything that
invents progress stay banned.

## Scrolling

- Scrolling caused by data (new rows, restoring a position, following the stream) is
  instant.
- Scrolling the user asked for across a short distance, such as revealing the selected
  session in the rail, may be smooth, and is instant under reduced motion.
- Jumps across a long transcript (jump to bottom, next needs-you) are instant: a smooth
  scroll over thousands of rows is a delay, not an explanation.

## How it is built

- **Recipes are composed, not copied.** `src/styles/motion.module.css` defines each
  recipe's keyframes and classes once: `float`, `fade`, `slideLeft`, `slideRight`,
  `slideBottom`, `scrimSlide` (a sheet's scrim) and `bodyReveal`. A widget `composes:` the
  recipe and adds nothing but its own transform origin, or `--motion-float-from` where a
  layer drops Float's scale. Every recipe animation sits inside the recipe's own
  `prefers-reduced-motion: no-preference` gate, so a consumer cannot forget it.
- **Exits need presence.** A layer stays mounted while it leaves. A motion-library surface
  that leaves renders through `ReducedMotionPresence` in `src/motion`: `AnimatePresence`
  with `initial={false}` while motion runs, and a direct same-commit swap for a surface
  that mounted under reduce, since `AnimatePresence` removes a leaving child from a render
  after the closing commit. A widget or CSS-recipe layer uses `usePresence` in
  `src/widgets/internal`, which keeps a closing layer in the document, has it
  write `data-motion="closing"` (and `"open"` while open) on each recipe element, and
  removes it when its exit animations finish. A recipe plays its entrance by default and
  its exit under `data-motion="closing"`. When no exit animation is running, as under
  reduced motion, the layer is removed in the same commit, before paint, and a timeout
  bounded by the exit token removes it if the animation's end never arrives (given the
  animation's remaining time once more when a heavy commit held the main thread before
  its first frame). Reopening
  during the exit cancels the removal. A closing layer is `inert`, ignores the pointer,
  drops its dialog role and `aria-modal`, and has already returned focus, exactly as an
  unmount would; focus recovery (`useFocusRehome`, `tabbable`) treats an inert subtree as
  gone. Anything else that asks whether an element is showing, in app code or in a browser
  guard, treats it the same way: an element under `[inert]` keeps its box until its layer's
  exit ends, so a nonzero size alone does not mean it is there. Everything that answers the user (dismissal, focus, `aria-expanded`)
  keys off the open state, never off the layer still being mounted. A layer its caller
  mounts and unmounts outright, such as the directory picker, has no exit and so no
  entrance either. `afterMotion`, beside it, is that wait on its own; the phone stack
  uses it to keep a leaving pane's last frame only as long as its slide.
- **Reduced motion.** Each stylesheet that declares a transform or opacity animation gates
  it. Verify both settings in the running interface before shipping.
- **TypeScript.** Code that needs a duration reads it from the token through `src/motion`:
  `spatialTransition()` and `spatialExitTransition()` (a surface's way in and out) for the
  motion library, `motionDurationMs()` (in `src/motion/tokens.ts`, which does not load the
  library) for a timeout.
  `useReducedMotion` from that wrapper is the one way to ask about the preference in code;
  the overlays need not ask, because their recipes declare no animation under reduce.
- **Third-party chrome.** Dockview ships its own transitions for sashes and drop targets.
  They are outside these recipes and are left as the library sets them.

## Checklist for a change

1. Which of the four jobs does this motion do? If none, remove it.
2. Which recipe is it? Use that recipe's tokens and compose its class.
3. Does it leave the way it arrived?
4. Does it animate only transform, opacity or color? If it animates layout, is it one of
   the three spatial surfaces?
5. What happens under reduced motion?
6. Could it ever run without the user acting or the agent's state changing? Then it is
   idle motion.
