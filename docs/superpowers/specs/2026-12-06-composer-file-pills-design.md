# Composer file-mention pills — design

## Intent

Picking a slash command in the session composer inserts an indivisible pill; the
user asked for `@`-menu file picks to behave the same way. Today a file pick
splices plain text (`@docs/foo.md `) into the draft. After this change a file
pick inserts an atomic chip that serializes back to exactly the same text, so
the submitted message is byte-identical to today.

## Why

Visual and editing parity: a chosen file is one object like a chosen command.
The pill cannot be split by the caret, Backspace removes it whole, and undo
restores it. Plain prose `@paths` stay prose, exactly like typed `/names`.

## Goals

- File picks from the completion menu become atomic pills (same styling as
  skill/command chips).
- Serialization is unchanged: the draft text and every wire request carry the
  mention text exactly as `spliceFileMention` produces it today.
- Pill identity survives reloads (structured drafts), ordinary edits, undo, and
  remounts, reusing the skill/command mention machinery.
- Directory picks keep the current drill-down behavior (plain text plus a
  still-open menu); they are navigation, not inclusions.

## Non-goals

- No server change: the wire's `mentions` metadata keeps accepting only
  skill/command kinds (`appwire/input.go` validates and rejects anything else).
- No transcript rendering change: submitted mentions keep rendering as text.
- No mobile-native change: the native composer has no `@` file completion.

## Constraints

- File mention identity must never reach a wire request. The single choke point
  is input assembly (`assembleInput`/`translateAndAssembleInput` in
  `appwire-client/typescript/composerInput.ts`): filter kind `"file"` out there.
- Consequence, accepted: a message queued on the server or preserved in a
  dehydrated recovery record restores into the composer as plain text (the
  mention still functions; only the pill is lost). Server queue state cannot
  carry file mentions without a wire change.
- A pill exists only where its identity is recorded: typed or pasted `@path`
  prose never becomes a pill (same invariant as skill chips).

## Approaches considered

1. **Atom node (chosen).** A third ProseMirror atom kind, reusing the
   skill/command machinery: identity in `ComposerMention` as kind `"file"`,
   serialized label `@path` (or `@"path with spaces"`). Real pill behavior;
   the existing parse/serialize/mask/reconcile/undo plumbing generalizes from
   two kinds to three.
2. **Mark over the mention text (rejected).** A `stagedImage`-style mark styled
   as a pill. Much less code, but the caret enters the "pill" and Backspace
   eats it character by character; it is a highlight, not a pill.

## Design

- `appwire-client/typescript/fileMention.ts`: extract `formatFileMention(path)`
  from `spliceFileMention`; add `completeFileMentionAt(text, offset, label)` that
  answers whether the label still reads as one whole mention, judged LOCALLY on
  the mention's own span with the token parser's own boundary and forward-scan
  rules (delegating to the parser's whole-text scan would let an earlier
  abandoned `@"` query swallow the check and drive a runaway separator).
- `ComposerMention.kind` gains `"file"`; `name` carries the full label including
  `@` and any quotes. `reconcileComposerMentions` dispatches per kind for label
  length and completeness. Input assembly filters `"file"` before anything
  leaves the browser.
- `skillDocument.ts`: new `file` schema node; every atom helper moves from
  `name.length + 1` to a shared label helper; parse creates file atoms only for
  recorded mentions whose label is complete; serialize emits them back.
- `SkillEditor.tsx`: file chip node view (reusing the existing chip class and
  `data-testid="composer-file-chip"`); `insertFile` handle; the integrity plugin
  separates typed runs that would join a pill's label (`@docs/a.md` + `x` typed
  against it gains a space, mirroring the `/skill-1` rule).
- `useFileCompletion.ts`: committing a `kind === "file"` item inserts the atom;
  dirs keep `replaceTextRange` + keep-open.
- Draft validation accepts kind `"file"` so reloads restore pills.

## Left to the builder

Chip accessibility labels, exact separator interaction with punctuation-bounded
suffixes, and test placement follow the existing skill/command patterns.
