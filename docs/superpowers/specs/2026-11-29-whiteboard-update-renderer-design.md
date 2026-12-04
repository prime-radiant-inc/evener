# Whiteboard update renderer (web) — design

Date: 2026-11-29. Lane: `whiteboard-update-renderer` (worktree), base
`108f53bed8`. Source: Jesse's request, 2026-11-29, with a screenshot of a
`notes_agent_set` call rendering as a raw JSON dump.

## Problem

A `notes_agent_set` call has no dedicated web renderer. Its row already reads
well — the shared housekeeping words ("Updated its note" / "Cleared its
note"), the same words the phone and run lines use — but the expanded body is
the generic fallback: a pretty-printed JSON block of `argumentsJSON` (the
injected `intent` plus the note, with every newline escaped) and the tool's
"Agent note recorded." output. The whiteboard is the session's status capsule
for a manager checking in; in the transcript it is buried in JSON.

The tool's result carries `raw.agentNote` — the server-normalized stored note
(`agent/session_tools_notes.go` returns `State{"agentNote": stored}`), the same
value the Notes panel shows. That is the whiteboard, not the argument text.

## Scope

One new tool-renderer descriptor in the web frontend:

- New file
  `cmd/evener-hub/frontend/src/panes/session/transcript/tools/notesTools.tsx`,
  registered from `tools/index.ts` (the side-effect barrel).
- `match: "notes_agent_set"`.
- **Summary unchanged**: omit `summary` and inherit the default descriptor's
  `toolStepSummary`, so web, native and run lines keep saying the same words
  (ground truth `appwire-client/typescript/housekeepingSteps.ts`).
- **Icon**: `edit` (the pencil), reusing the existing kind. No new
  `ToolIconKind`, so the widget API stays locked. DECIDED (Jesse, 2026-11-29):
  reuse the pencil rather than add a sticky-note glyph.
- **fold**: unset — a whiteboard update is a high-signal step and keeps
  breaking tool runs exactly as today.
- **Body**:
  1. The note, as plain prose with `white-space: pre-wrap`, clipped at the
     shared 8000-char body budget (`TOOL_BODY_MAX_CHARS`). Not Markdown: the
     whiteboard is literal text with meaningful line breaks, and the Notes
     panel shows it literally (`notespanel.module.css`'s `.prose`). The
     canonical source is `item.raw.agentNote` when it is a string; otherwise
     the `note` argument (a live call before its result, or a transcript from
     a daemon that predates the state).
  2. `intent` — the shared work-tool argument the registry injects into every
     registered tool and the session promotes into the call event's
     `Description`. The row already leads with that field, so the body renders
     it under an "Intent" label only when it differs from the row's stated
     intent or the row has none. Never duplicated, never dropped.
  3. Any other argument keys — one mono `CodeBlock` of the leftover JSON, so a
     recorded transcript's unexpected or wrong-typed field is never silently
     dropped. Arguments that decode to no fields at all (malformed JSON, or
     not an object) render their raw text instead, and so do a call's
     arguments when its note is unknown and nothing else renders (a failed
     call's `note`, which the failure kept from being the note it left).
  4. `item.output`, as plain text: the tool's confirmation only when the note
     is not known from either source (a rendered note already is the update,
     and a cleared note is already its own summary line). When the note is
     known, the registry's repetition nudge - appended after a blank line to
     a repeated call's result - still renders, so the reader sees the
     diagnostic the body would otherwise swallow.
- **Empty note**: the tool's clearing request. The row says "Cleared its
  note"; the body renders nothing (the descriptor's `hasBody` returns false),
  so the row offers no disclosure that opens to nothing - unless another
  argument block paints (a differing intent, unknown keys, or undecodable
  text). A failed call still expands through `ToolCallItem`'s generic
  failed-row path.
- Styling: `notestools.module.css` composes the shared `proseLines` recipe in
  `styles/text.module.css` (the Notes panel's read-only agent note composes the
  same class), and the Intent block uses the shared `Field` in `toolFields.tsx`
  (the compact-context label idiom).
- Find in session: the body's painted text is searchable through the
  descriptor's `bodyTexts` hook (the note, a differing intent, and the argument
  blocks), so the visible whiteboard is not invisible to Find. Those texts are
  painted whole; once the body is open, `ToolCallItem` skips its Find excerpt
  for them so Find lands on the note rather than on a duplicate copy above it.
  Bodies without `bodyTexts` keep the excerpt, since they may fold or clamp
  what they mount.

## Non-goals

- No shared-client changes: the wording already lives in
  `housekeepingSteps.ts` and both clients consume it.
- No native app changes: the phone's step line already reads the shared words.
- No descriptors for `notes_read`, `urls_add`, `urls_remove`, `update_goal`,
  `communicate`, `model_list` or `doctor_evener`; they stay on the default
  renderer.
- No human whiteboard steer change: `SteeringItem` already labels that row.
- No run-grouping, disclosure-default, or card-grammar change.

## Behavior, recovery and preservation

Read-only rendering; no mutation, no recovery surface, no user work at risk.
`argumentsJSON` arrives at call start, so a live call renders the note from
its arguments, then re-renders canonically when `raw.agentNote` settles.
Malformed arguments fall back to their raw text. Failures keep the generic
failed-row treatment (`ToolCallItem`'s error text and `data-attention`).

## Test plan

`tools/notesTools.test.tsx`, following `compactContext.test.tsx`'s conventions
(descriptor lookup through `toolRendererFor`, inline `ItemModel`s, and the
recorded `call_notes_agent_set` wire fixtures):

1. The descriptor does not override the shared step words and pins the pencil
   icon with an unset fold.
2. The body renders the canonical `raw.agentNote`, line breaks intact, with no
   JSON and no tool confirmation text.
3. `raw.agentNote` wins over a differing `note` argument; with no raw, the
   argument renders.
4. A cleared note renders no body (`hasBody` false, body null).
5. Malformed arguments render a code block carrying their raw text.
6. An `intent` equal to the row's description renders once (the row only);
   with no description or a different description it renders in the body.
7. One `ToolCallItem` integration case proves the real row opens to the note.
8. A Find test searches a phrase spanning two lines of the stored note and
   lands on the note itself in the mounted row (the descriptor's `bodyTexts`),
   with no duplicate excerpt above it.
9. A repeated update's output (the confirmation plus the registry's nudge after
   a blank line) paints the nudge in the body and in `bodyTexts`, and hides the
   confirmation.

Gates: Biome on touched files, `npm run typecheck`, targeted vitest, then
`make test-web` from the repo root. No Go changes.

## Documentation

- This design doc is the spec of record.
- `docs/web-ui/shared-notes.md` describes the body's content under
  "Transcript updates": the saved note, the other argument blocks, and the
  cleared-row behavior.
- The subsystem map's shared-notes paragraph is unchanged: the projector owns
  the same snapshots; this is a tool-row body.

## Acceptance criteria

- Expanding an agent whiteboard update shows the saved note as readable prose
  with its line structure; no JSON dump and no "Agent note recorded.".
- A cleared note stays a one-line row; a body appears only when another
  argument block (a differing intent, unknown keys, undecodable text) renders.
- Find in session finds the words the expanded body paints, including the
  saved note, and lands on the note itself rather than a duplicate excerpt.
- The row's summary wording is unchanged from today (shared words), so native
  parity is preserved.
- All existing tests still pass; `make test-web` green.
