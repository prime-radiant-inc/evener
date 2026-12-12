# Offscreen history recovery on browser ready and reconnect

Browser ready, reconnect, and discovery refresh tracked sessions with canonical
history reads. Offscreen refs use the existing two-slot `transcriptResidency`
network scheduler; a ref held by an open pane reads immediately. Watched reads
stay independent and immediate because they have separate selection and
publication rules.

## Contract

- Scheduling is separate from hydration intent. `paced` routes a read through
  the scheduler; `intent` stays the authority and publication signal.
- A paced foreground read still reconciles and arms mutation dispatch after it
  publishes, so a queued send leaves in the same order as before.
- Every background-intent read remains paced, including targeted reads and
  retries that do not come from the recovery fan-out.
- Discovery opts offscreen targets into pacing; a visible target stays
  immediate. Explicit retry and uncertain-send authority reads stay immediate.
- A queued background task promoted to foreground runs with its current intent,
  so its publication and authority are foreground.
- The scheduler's existing foreground ordering and `networkHydrations` cap do
  the pacing. No new queue, timer, wire field, or hub behavior.

## Alternatives

Changing intent to background would pace reads but lose send authority and
reconciliation. Skipping display-only pins would lose their shared
subscription and display. Pacing watched reads would join distinct canonical
and watched reads for the same ref, so that remains a separate follow-up.
