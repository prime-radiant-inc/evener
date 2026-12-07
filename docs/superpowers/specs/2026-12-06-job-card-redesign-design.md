# Job card redesign

A full design for making every surface that shows a job answer "what did I launch?" and "what is it doing now?" at a glance, with the full read reserved for the job log pane.

## Intent and the why

Jesse's 2026-12-06 complaints, pinned to code while reproducing the real job (`job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5`):

1. **Vertical scroll limit on the tool call**: `panes/transcript/transcript.module.css .joblogCommand` has `max-height: 40%` plus an inner `overflow-y: auto` on the CodeBlock's `<pre>`, so in a narrow pane a command dozens of lines long gets crammed into a small scroll box.
2. **Truncated title**: the job log pane's `PaneScaffold .title` composes `truncate` (one line + ellipsis); the title is the job's stated intent, so the full intent is never visible.
3. **Weird output**: the transcript's backgrounded `shell` tool call's expanded body renders `item.output` raw — the daemon bakes its own narration (`<system-reminder>` text) and the `[running in background as job_…]` receipt into `item.output` (`agent/session_tools_shell.go`), so the long job-id token wraps mid-token next to the agent's own words and a "13132 bytes" footer.
4. **Hover card**: EntityRef's JobCard shows the raw command string (mono, not pretty-printed), a byte count, and no live output. The bubble is non-interactive (`pointer-events: none`), so open/copy actions live on the trigger, never inside the bubble.

Also found while reproducing: the sidebar Jobs tab row loses its description (and the EntityRef link) after an activity refresh — the initial jobs read carries `description`, a later read does not. Investigated against current code and closed: the wire carries the description on every read (see the non-goals section above for the evidence); the observation matched the stale Nov-29 hub build, and the row's fallback chain owns any residual case.

Jesse's rulings (2026-12-06): no collapse of the card (content is always visible, never hidden behind a click); approve this design's pick (below); **no wire addition** — the frontend consumes existing wire routes and fields only.

## Goals

1. The stated intent is the job's identity everywhere; it wraps in full in every body (never one-line truncation); the one-line truncated dockview tab label stays (the tab label contract).
2. No nested scroll boxes: the command grows unbounded (wraps at pane width) and scrolls away with the output in one scroll surface (the job log pane reads like a terminal).
3. The hover card pretty-prints the command and shows a live output tail.
4. The transcript's job_start expanded body shows a live output tail (visible by default, not behind an expansion control), fetched from the existing wire, instead of the raw narration/ID dump.
5. The job's status/time reads at a glance: running → elapsed + quietness ("running 8m · quiet 12s"); settled → outcome + elapsed ("ran 14m · 3m ago" / "failed · exit 1 · ran 14m"). Exact "Started 11:59" lives in the tooltip.
6. The 39-char `job_…` token never appears in primary copy; the full ID is a Copy-ID affordance in the log pane's header plus tooltip metadata; the compact typed handle (e.g. `Job MVM479l0rYd5`, the 12-char suffix from `entityIds.ts`) or the command's first line is the fallback when intent is missing.

## Non-goals / anti-goals

- One optional response field on the existing `evener/jobs/output` route (Jesse's 2026-12-06 approval, superseding the earlier no-wire-addition ruling): the daemon's `jobs_panel.go` populates an optional `job?: JobActivityJob` field on the existing `JobOutputPage` wire shape from the record the output read already resolves owner-authoritatively (`jobRecordForProjection(rec, ownerRef)` — the same projection `evener/jobs/get` uses; the owner-claim contradiction and launch-field withholding rules apply: Type/Command/Task/Description/Intent withheld when contradictory; StartedAt/OutputPath kept as run facts; OutputBytes not kept from a contradictory record). No new wire ROUTES; the tail fetches come from the existing `evener/jobs/output` RPC (the retained JobLogReader is per pane lifetime; the hover card and transcript row do a direct fetch instead).
- No daemon-side changes: the daemon's system-reminder baking into `item.output` stays as-is; the frontend simply stops rendering `item.output` for job_start and fetches the tail instead.
- The hover bubble stays non-interactive.
- No Windows work (supported platforms: Linux and Darwin only).
- Task_list's folded posture and delegate cards' auto-expand postures stay as-is (each keeps its own posture per subagentModule.tsx's own doc comment).
- No collapse of content anywhere on the job surfaces (Jesse's ruling).

## Constraints

- `PaneScaffold .title` is the dockview tab label contract: keep the single-line truncated label for the tab; wrap the full intent in the pane body below it.
- No new widget or widget prop without asking Jesse first.
- Every production symbol needs a production caller.
- CSS tweaks get no automated width tests; visual review against the running app or the dev gallery is the sanctioned check.
- Biome runs from `cmd/evener-hub/frontend` for web files; never from the repo root (the root resolves an unrelated biome@0.3.3 that checks nothing).
- The sidebar row's description loss on refresh: investigated and closed — the wire does not drop it. Two consecutive live reads of a running job return the same description (pinned by `TestSessionActivityJobsDescriptionSurvivesRefresh`, agent/session_activity_background_test.go); the projection falls back Description→Command→Task (`projectActivityJob`, agent/jobs_activity.go:1856), so a shell job always carries one, and the truncation clips rather than empties. The reported loss matches the stale Nov-29 hub build (which also rendered the EntityRef link the current row never had). The row's fallback chain (intent → command first line → compact handle) owns any residual case.

## Approaches

NEON and Astra both reported (2026-12-06, full reports in the session transcript); they agree on: intent as identity, no nested scroll boxes, full-wrap intent in the log pane's body below the one-line tab label, pretty-printed command in the hover card, stripping the raw ID/reminders from the transcript's job_start body, and a clean status/time strip. The remaining choice is how the log pane's command shares vertical space with the output:

- **A — "Window onto the log" (Astra's pick; chosen)**: the command + full intent are the scroll-away preamble of the same scroll surface as the virtualized output (exactly like a terminal; "Jump to latest" returns to the tail). The command stays fully visible, no click, no inner scrollbar.
- **B — "Collapsible command drawer + live tail" (NEON's pick; dropped)**: the command lives in a Disclosure drawer defaulting to collapsed once output arrives. Dropped: Jesse's "no collapse" ruling — hiding the command behind a click contradicts reading the log pane, where the command is part of what you opened the pane to read.
- **C — "Output | Command tabs" (NEON's option 3; dropped)**: the log pane body splits into Output|Command tabs, each getting 100% pane height in narrow panes. Dropped: can't see command and output simultaneously, and loses the "what's happening now" answer everywhere except the pane.

Jesse approved the pick: **A with NEON's live-tail previews and status strip folded in**.

## The how (decided parts)

### Sidebar Jobs row (`shell/activitybar/activityRows.tsx` JobRow)

- Status-toned job icon (existing `jobTone`).
- 2-line clamp wrapped intent; fallbacks: compact handle (`Job MVM479l0rYd5`) or the command's first line.
- Live status/time strip: `running 8m · quiet 12s` (elapsed derived client-side from `startedAt`; quietness from `lastOutputAt` when >1m) — the fields come from the output read's `job` metadata (JobActivityJob projection) or the entity-view row fallback.
- No raw command, no EntityRef ID link.
- Click opens/focuses the log pane (existing `onSelect`).
- [named call: investigate the description loss on refresh; if the wire genuinely drops it, fall back to the compact handle or the command's first line]

### Hover card (`panes/session/transcript/EntityRef.tsx` JobCard, `entityref.module.css`)

- Full-wrapping intent (existing `CardRows` wrap:true), status/time chip.
- Pretty-printed command via the existing `ShellCommandBlock`, line-bounded (~8 lines, no inner scrollbar — reuse the existing `--codeblock-*` host seams).
- Live output tail: up to ~3 lines / ~512 bytes, lazily fetched via the existing `evener/jobs/output` RPC for BOTH running and settled jobs (Jesse's 2026-12-06 answer: "live" means "latest"; the majority of hover interactions are settled jobs) — a direct bounded fetch, not the retained JobLogReader; the byte count + open-log affordance on the trigger (`EntityRef`'s `OpenButton` / clickable `EntityLink`) only when a tail isn't available (fetch failure/pruned output); the open-log affordance stays even when a tail renders (my call: the tail is a preview, not the full read).
- The tail + status/settlement metadata come from the same output read's `job` field (JobActivityJob projection), falling back to the entity-view row when the read doesn't succeed.

### Transcript backgrounded `shell` job row (`panes/session/transcript/ToolRow.tsx` / `ToolCallItem.tsx`)

- Intent line + "Started at 11:59" chip + live status/elapsed.
- The receipt's job id must be parsed from the baked footer in `item.output` (the existing parser in `appwire-client/typescript/toolEvidence.ts` detects "running in background as" but doesn't extract the id; a small extraction helper is in scope).
- The row's disclosure chevron stays (Jesse's 2026-12-06 answer 1b; the existing ToolRow contract keeps the transcript dense); the live tail is auto-visible once the row's disclosure opens — no auto-expand of the row body.
- Expanded body: full pretty-printed command (unbounded, wraps at pane width) + live tail (up to ~3 lines, lazily fetched via the existing `evener/jobs/output` RPC, updating in place, freezing at settlement) + "Open log" affordance (the affordance stays even when a tail renders: the tail is a preview, not the full read).
- Stops rendering `item.output`'s raw narration/ID dump for backgrounded shell rows (the frontend fetches the tail instead; the status/settlement metadata rides the output read's `job` field, falling back to the entity-view row when the read doesn't succeed).
- Settled: status reads "Completed in 12m" / "Command failed after 8m · exit 1".

### Job log pane (`panes/transcript/JobLog.tsx`, `transcript.module.css`)

- The dockview tab keeps the one-line truncated label (PaneScaffold title contract).
- Pane body top band: full-wrapping intent + status/time strip + Refresh / Copy-ID / Jump-to-latest on a metadata line.
- The command becomes the scroll-away preamble of the same scroll surface as the virtualized output: remove the `max-height: 40%` cap + inner scrollbar from `.joblogCommand`, move the command div inside the joblog's scroll host (before the VirtualList), let it grow unbounded and wrap at pane width.
- The output follows only while at the end ("Following" behavior — existing `anchorToEnd`).
- "Jump to latest" control returns to the tail.

### Status/time strip

Running → alive-ink status + elapsed (`running 14m`) + quietness/freshness from `lastOutputAt` when >1m ("quiet 3m", else "active 8s ago"); settled → neutral ink on exit 0 ("ran 14m · 3m ago"); danger ink + "exit N" on failure ("failed · exit 1 · ran 14m"). Exact "Started 11:59" lives in the tooltip.

## What's left to the builder

- The exact line-clamp counts for the sidebar intent (2) and the hover-card command excerpt (~8): visual review against the dev gallery.
- The live tail fetch's exact bound (lines vs bytes) and settle-freeze behavior.
- The description-loss investigation's outcome: whether the wire's refreshed jobs read genuinely drops `description` and the row's fallback then owns it, or the frontend preserves it.
- The exact status-word tokens: reuse `jobStatusDisplay` / `DELEGATE_STATUS` vocab rather than inventing new words.
- Where "Jump to latest" mounts (header metadata line vs the output area's own control).
- The compact typed handle's exact shape (`entityIds.ts` is the existing compact-handle source per `inline-entity-link-labels.md`).
