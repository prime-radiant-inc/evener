# Waiting as its own Live band

## Intent

A turn in flight and a rest that will wake itself are different states, and
both differ from a rest with nothing armed. The current UI groups waiting
rests inside Working on web and Swift, which hides that distinction. Make
Waiting a peer band between Working and Idle, so Idle means a session with
nothing that will ever wake it.

## Goals

- Web and Swift show four bands in this order: Needs you, Working, Waiting,
  Idle, omitting a band with no loaded rows as they do today.
- Working holds turns in flight: web keeps the hub's Live order, while Swift
  continues to float a may-be-stuck row to the top. Waiting holds ended turns
  with an armed wake source, newest turn end first. Idle holds the remaining
  rests, newest turn end first.
- On web, Waiting has its own fold, count, keyboard stop, and reveal target.
  Collapsing it, cycling through Live, and revealing a session in it behave
  exactly as they do for the existing bands. Swift adds no fold: Waiting is a
  standard Board section with its count, jump shortcut, and the existing
  previous/next-session cycling.
- Waiting rows keep the presentation they have now: the Waiting state word,
  its wake reason, and the existing working indicator for running delegates.
  Job-only and watch-only waits stay unmarked, and the band adds no alert
  behavior.

## Non-goals

- No hub, AppWire, attention-level, notification, or alert changes. The
  data already carries the state; this is presentation only.
- No React Native change. The shared three-band model stays as it is.
- No new Cadence state, widget, widget prop, or dot for waiting.
- No change to where needs-you rows, offline rows, archived rows, or Live
  paging overflow render.

## Constraints

- The shared TypeScript `Band`, `LiveBands`, and `liveBands` are consumed by
  React Native. Adding a fourth shared band would force RN behavior changes.
  Keep the shared model at three bands and split its classified Working rows
  in the web and Swift presentation layers instead.
- React Native is out of scope and must remain untouched. `make test-native`
  is still a gate, so the shared code it consumes must not change shape.
- Web and Swift agree on the waiting classification. Splitting must preserve
  each client's existing order inside Working rather than invent a new one:
  web keeps the hub's Live order, and Swift keeps its may-be-stuck-first
  order.

## Approaches

1. **Add a fourth band to the shared `Band`/`LiveBands` model.** One shared
   rule, but every RN constructor and consumer of `LiveBands` would need a
   waiting member, which either changes RN behavior or requires a
   compatibility shim. Rejected under the RN constraint.
2. **Split in the web and Swift presentation layers (chosen).** The shared
   model already classifies each row and places waiting rests at the end of
   Working. Web filters those rows into a local fourth band; Swift does the
   same with its own `BoardBand`. RN keeps the shared three-band model and
   needs no edits. The two implementations are small and mirror each other.
3. **Split only visually inside Working.** Cheaper, but Working's count and
   keyboard stop would still lump two states together. Rejected because the
   point is to make them peers.

## Design

Web: introduce a local `RailBand = Band | "waiting"` for rail nodes and a
`RAIL_BAND_ORDER` of Needs you, Working, Waiting, Idle. `railLiveBands`
partitions the shared model's Working rows into `working` (state `working`)
and `waiting` (state `waiting`), preserving the shared order. Every rail
consumer that currently iterates `LIVE_BAND_ORDER` iterates
`RAIL_BAND_ORDER` instead: folds, reveal, keyboard cycling, unread
classification, and node construction. The Waiting header uses the shared
`stateWord("waiting")`; the other headers keep their existing labels. The
waiting rows keep their current state and why line.

Swift: add `.waiting` to `BoardBand` between `.working` and `.idle`, and a
`waiting` array to `BoardBands` and its subscript. `BoardState.waiting`
maps to `.waiting`. The existing `bands` builder stops appending waiting
rests to `working` and sorts them into `waiting` by `newestEndedFirst`;
`working` keeps stuck rows first, then running turns. Row lookup,
conversation ordering, and session-event flattening include the new band in
the same order.

Both clients keep their current empty-band behavior: a band with no loaded
rows is not rendered.

## Verification

- Web: band membership and order, waiting-only fold, counts, keyboard
  cycling, reveal into Waiting, and the no-waiting three-band shape.
- Swift: the same band membership/order, row lookup, conversation ordering,
  and notification row flattening, plus the full EvenerKit suite.
- `make test-web`, `make test-native` (proves RN is untouched), the Swift
  EvenerKit suite, `make lint`, and the docs checks.

## Calls left to the builder

- Exact local type names and helper placement, as long as the shared
  three-band model stays untouched.
- Reuse existing band/row test fixtures rather than adding parallel
  harnesses.
- Keep the change inside the existing rail and Board components; do not add
  widgets or status vocabulary.