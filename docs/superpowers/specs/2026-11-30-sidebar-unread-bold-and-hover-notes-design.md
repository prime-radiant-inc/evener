# Sidebar unread bold titles and hover-card whiteboard notes — design

Date: 2026-11-30. Approved by Jesse in conversation. Scope answers: bold covers
every session row (Live bands and Projects/Pinned sections), and the phone needs
no separate work because the iPhone app now renders the hub web UI for ~all
surfaces (#7921); the legacy native Board keeps its dot until the Duo split
migrates to the web workspace.

## Intent

Two changes to the hub web sidebar:

1. A session with unread content renders a semibold title instead of the accent
   (blue) dot. The dot and its placements (desktop right slot, flat/mobile
   metadata line) are removed.
2. The session hover card (`SessionContextCard`) shows the session's whiteboard
   notes: the human's note and the agent's note.

## Why

The dot is a small hue-only mark that competes with the status signal dots for
meaning. A semibold title says "new replies here" through the row's own text,
keeps the one-line rhythm scannable, and needs no reserved space beside the
timestamps. The whiteboard notes are the session's own capsule of where things
stand; surfacing them in the hover card answers "what was this session doing"
without opening it.

## Goals

- One unread rule everywhere a session row renders: the shared
  `rowClassifier` (`@evener/appwire-client/state/navigation`), the same rule
  the Live bands and the phone Board already use.
- The unread fact stays in the row's accessible name: the dot's
  `role="img" aria-label="Unread"` goes away, so a visually-hidden "Unread"
  rides along inside the title.
- Notes render as prose with line breaks kept, from the thread model the card
  already hydrates, gated by the same shared-notes read capability the Notes
  panel uses.

## Non-goals

- No new wire surface, no hub work: `evener/thread/metadata/read` already
  carries `humanNote` and `agentNote`, and `useHoverThreadModel` already
  fetches it once per card open.
- No change to how unread is computed (the read-progress store and hub flags
  stay as they are).
- No fold-level unread rollups on web.
- No native work: no notes on the Board (no hover), and the Board's own dot is
  untouched until the Duo split migrates.
- Archived sessions never read as unread (the shared rule suppresses them,
  #4164/#4199), and a not-started row carries no unread signal at all.

## Approaches considered

- Notes source: reuse the card's `useHoverThreadModel` (chosen) vs a new
  `evener/notes/read` RPC (rejected: a new wire surface, relay, and parity
  tests for data the card already holds) vs putting notes on the navigation
  session rows (rejected: notes on every row would bloat every navigation
  refresh).
- Bold mechanism: a `data-unread` attribute plus a CSS token weight (chosen,
  matching how rows already key state) vs a `<strong>` element (rejected:
  state belongs on the row, not in semantics).
- Section-row coverage: Rail provides one unread classifier through a React
  context that rows consult (chosen; `RailFlatContext` is the established
  pattern) vs threading an `isSeen` callback through `projectNodes`,
  `activeTierChildren`, `activeSessionNodes`, and `sessionNodes` (rejected:
  wide signature churn across cached builders for the same result).

## Decisions

- Semibold = `font-weight: var(--font-weight-semibold)` on the title button
  (`RailRow.module.css` `.unreadTitle`), applied in every rail layout
  (Compact, Three lines, flat/mobile); the stacked layout's inner label span
  inherits it. Flat rows and phone-width rails already render every title
  semibold, so there an unread title steps one rung up to
  `var(--font-weight-bold)` — the weight delta, not the absolute rung, is
  the signal.
- The row is unread when its node carries the Live bands' stamp
  (`node.unseen === true`) or the provided classifier says so; the existing
  `notStarted` gate stays.
- Card notes: a "Notes" group with the rows "Your note" and "Agent note"
  (the Notes panel's vocabulary), values in the shared `.proseLines` pre-wrap
  recipe, clamped to two lines, suppressed on tight viewports, each row
  omitted when its note is blank, and the whole group omitted when both are.
- Evergreen docs updated in the same change: `docs/web-ui/design-system.md`
  (the unread dot paragraph) and the layoutguard `rail-live-band-rows`
  harness that reproduces the row markup.
