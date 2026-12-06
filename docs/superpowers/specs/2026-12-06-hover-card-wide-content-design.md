# Hover Card Wide-Content Readability

## Intent and why

Hover cards for jobs (and the rail's session card) are too narrow to read
when their content is long: the shared bubble caps at 320px
(`widgets/hovercard/hovercard.module.css`), and the entity card and the
compact session stack cap at 296px inside it. A long shell command or a
long task/description wraps into a tall, skinny column that is hard to
read. Jesse ruled the cards "way too narrow" and approved widening the
shared cap (2026-12-06).

## Goals

- Let every hover card grow with its content up to a 560px bubble
  (`width: max-content` already sizes short cards small, so only
  content-heavy cards change).
- Raise the two inner content caps from 296px to 536px (560px minus the
  bubble's 2 × 12px `--space-3` padding) so the entity card
  (`entityref.module.css` `.card`) and the rail session card
  (`sessionaboutparts.module.css` `.stack.compact`) actually use the new
  room.
- Keep the phone/tight-viewport gutter math unchanged: the cap stays
  inside `min(…, calc(100vw - var(--home-safe-left, 0px) -
  var(--home-safe-right, 0px) - var(--space-4)))`.

## Non-goals

- No height cap or scrolling on the bubble: clamped sections (goal, notes,
  current task, status intent) already bound the session card, and a job
  card's full command/task is the point of the card.
- No per-caller `wide` opt-in prop: every hover card shares the one cap.
- No changes to the tooltip (own 240px `.bubble` class) or the popover
  (viewport-wide `.panel`).

## Anti-goals

- Widening the tooltip's one-line label.
- Pinning the new width in an automated test: per
  `docs/developing-evener/web-testing.md`, CSS tweaks get visual review
  against the running app or the dev gallery, not brittle assertions (and
  jsdom evaluates no cascade).

## Constraints

- Supersedes the 320px constraint in
  `docs/superpowers/specs/2026-11-28-session-hover-card-about-design.md`
  and its "don't change EntityRef hover cards" non-goal; Jesse's
  2026-12-06 ruling wins.
- The bubble cap and the two inner caps must move together: bubble 560px,
  inner 536px (560 − 24), so no inner cap silently re-clamps the content.

## Approaches

1. **Raise the shared cap (selected):** 320px → 560px on the bubble's
   `max-width`, 296px → 536px on `.card` and `.stack.compact`. Short
   cards stay small (`max-content`); the Command row's mono value column
   (~428px, inside the 96px label column) reads at ~55 mono characters
   per line. Jesse picked this.
2. **`wide` opt-in prop on HoverCard:** per-caller decision for the same
   outcome; more code, no added control.
3. **JS-measured label width:** overkill; `max-content` plus the cap
   already sizes to content.

## Decided values

- `widgets/hovercard/hovercard.module.css` `.bubble`:
  `max-width: min(560px, calc(100vw - var(--home-safe-left, 0px) -
  var(--home-safe-right, 0px) - var(--space-4)))`
- `panes/session/transcript/entityref.module.css` `.card`:
  `max-width: 536px`
- `panes/session/chrome/sessionaboutparts.module.css` `.stack.compact`:
  `max-width: 536px`

## Left to the builder

- Visual review evidence: computed `max-width` of the bubble and the
  entity card against the dev gallery (or a locally served frontend), plus
  a populated hover-card screenshot for Jesse.
