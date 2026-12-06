# Composer file-mention pills implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Picking a file from the composer's `@` completion menu inserts an indivisible pill chip, serializing to exactly the text `spliceFileMention` produces today.

**Architecture:** A third ProseMirror atom kind (`file`) reusing the skill/command chip machinery. Identity rides `ComposerMention` as kind `"file"` with the full label (`@path` or `@"path with spaces"`) as `name`; the wire's input assembly filters `"file"` out (the server only validates skill/command mention kinds, `appwire/input.go`).

**Tech Stack:** TypeScript, React, ProseMirror, Vitest (jsdom), `@evener/appwire-client` shared package.

**Spec:** `docs/superpowers/specs/2026-12-06-composer-file-pills-design.md`

## Global Constraints

- Serialized draft text and every wire request stay byte-identical to today's `spliceFileMention` output (`@path` plus the same trailing-space rule).
- No mention with kind `"file"` may reach any wire request; the server rejects unknown mention kinds.
- Typed or pasted `@path` prose never becomes a pill; pills exist only where a mention entry records them.
- No new widget, CSS class, or token: file chips reuse the existing `.skill` chip class in `skilleditor.module.css`.
- Tests never assert human-readable copy; locate chips by `data-testid="composer-file-chip"` and assert behavior/state.
- Every production symbol keeps a production caller; no test-only seams.

## Review Focus

1. **Submit with a pill in the draft** — request `mentions` carry no `"file"` entry, text unchanged. Pinned in Task 2 (builder filter) and Task 6 (composer submit test).
2. **Typing directly against a pill's end** (`x` after `@docs/a.md`) — a space separates, so the wire text still names the picked path. Pinned in Task 4 (integrity test).
3. **Typing `x@` immediately before a pill** — space separates; the mention still parses. Pinned in Task 4.
4. **Directory picks** — drill-down keep-open behavior unchanged. Pinned in Task 5.
5. **Reload with a pill in the draft** — the pill restores from persisted mention identity. Pinned in Task 6.

---

### Task 1: fileMention helpers

**Files:**
- Modify: `appwire-client/typescript/fileMention.ts`
- Test: `appwire-client/typescript/fileMention.test.ts`

**Interfaces:**
- Produces: `formatFileMention(path: string): string` — the exact `formatted` string `spliceFileMention` builds today; `completeFileMentionAt(text: string, offset: number, label: string): boolean` — whether `label` at `offset` still reads as one whole mention.

- [ ] **Step 1: Write failing tests** in `fileMention.test.ts`:

```ts
test("formatFileMention quotes and escapes only when needed", () => {
  expect(formatFileMention("docs/a.md")).toBe("@docs/a.md");
  expect(formatFileMention("my file.txt")).toBe('@"my file.txt"');
  expect(formatFileMention("a\\b.txt")).toBe('@"a\\\\b.txt"');
  expect(formatFileMention('say "hi".txt')).toBe('@"say \\"hi\\".txt"');
  expect(formatFileMention("@weird.md")).toBe('@"@weird.md"');
});

test("completeFileMentionAt accepts only whole unquoted mentions", () => {
  expect(completeFileMentionAt("see @docs/a.md now", 4, "@docs/a.md")).toBe(true);
  expect(completeFileMentionAt("@docs/a.md", 0, "@docs/a.md")).toBe(true);
  expect(completeFileMentionAt("@docs/a.md.", 0, "@docs/a.md")).toBe(true);   // sentence punctuation
  expect(completeFileMentionAt("@docs/a.md,", 0, "@docs/a.md")).toBe(true);
  expect(completeFileMentionAt("@docs/a.md)", 0, "@docs/a.md")).toBe(true);   // trailing-punct strip
  expect(completeFileMentionAt("@docs/a.mdx", 0, "@docs/a.md")).toBe(false);  // typed x joined
  expect(completeFileMentionAt("x@docs/a.md", 1, "@docs/a.md")).toBe(false);  // boundary broken
  expect(completeFileMentionAt("(@docs/a.md)", 1, "@docs/a.md")).toBe(true); // ( is a valid boundary
});

test("completeFileMentionAt accepts whole quoted mentions regardless of suffix", () => {
  expect(completeFileMentionAt('see @"my file.txt" ok', 4, '@"my file.txt"')).toBe(true);
  expect(completeFileMentionAt('x@"my file.txt"', 1, '@"my file.txt"')).toBe(false);
  expect(completeFileMentionAt('@"my file.txt"x', 0, '@"my file.txt"')).toBe(true); // close quote bounds it
});
```

- [ ] **Step 2: Run to verify failure** — `cd appwire-client/typescript && npx vitest run fileMention.test.ts` (exports missing).
- [ ] **Step 3: Implement.** Extract the `formatted` computation from
  `spliceFileMention` (lines building `needsQuotes`/`formatted`) into
  `formatFileMention`; `spliceFileMention` calls it. Implement
  `completeFileMentionAt` as a LOCAL span check that reuses the token parser's
  own rules — `VALID_AT_BOUNDARY_RE` for the character before the `@`, and the
  parser's forward-scan stop and trailing-punctuation strip applied from the
  label's end, carrying the label's own open-bracket depth exactly as the
  parser's forward extension does. Never delegate to `parseFileMentionToken`'s
  whole-text scan: an earlier abandoned `@"` query would swallow the check and
  drive a runaway integrity separator on every edit.
- [ ] **Step 4: Run tests to verify pass** (same command).
- [ ] **Step 5: Commit** — `feat(appwire-client): extract file-mention formatting and whole-mention check`

### Task 2: ComposerMention kind "file", reconcile, wire filter

**Files:**
- Modify: `appwire-client/typescript/composerInput.ts`
- Test: `appwire-client/typescript/composerInput.test.ts`

**Interfaces:**
- Consumes: `completeFileMentionAt` (Task 1).
- Produces: `ComposerMention.kind: "skill" | "command" | "file"`; for `"file"`, `name` is the full label including `@` and any quotes, and the serialized label length is `name.length` (skill/command stay `name.length + 1`).

- [ ] **Step 1: Write failing tests**:

```ts
test("reconcile shifts and drops file mentions by whole-mention rule", () => {
  const m = { kind: "file" as const, name: "@docs/a.md", offset: 0 };
  expect(reconcileComposerMentions("@docs/a.md", "pre @docs/a.md", [m])).toEqual([{ ...m, offset: 4 }]);
  expect(reconcileComposerMentions("@docs/a.md", "@docs/a.md!", [m])).toEqual([m]); // suffix ! bounds it
  expect(reconcileComposerMentions("@docs/a.md", "x@docs/a.md", [m])).toEqual([]);  // boundary broken
  expect(reconcileComposerMentions("@docs/a.md", "@docs/a.md", [])).toEqual([]);
});

test("input assembly never carries file mentions to the wire", () => {
  const text = "see @docs/a.md /same";
  const mentions: ComposerMention[] = [
    { kind: "file", name: "@docs/a.md", offset: 4 },
    { kind: "skill", name: "same", offset: 17 },
  ];
  const input = buildComposerInput(text, [], ["same"], [], mentions);
  expect(input[0]?.mentions).toEqual([{ kind: "skill", name: "same", offset: 17 }]);
  expect(input[0]?.text).toBe(text);
});
```

- [ ] **Step 2: Run to verify failure.**
- [ ] **Step 3: Implement.** Widen the `kind` union. Add a `mentionLabelLength(mention)` helper (`kind === "file" ? name.length : name.length + 1`) and use it in `reconcileComposerMentions`; dispatch `hasCompleteComposerReference` per kind (file: `completeFileMentionAt`; else `completeSkillReferenceAt`). Filter `kind !== "file"` inside `assembleInput` so all four builders (build/dehydrated/composer variants) emit clean wire mentions. No new wire type: `InputMention` already carries `kind` as a free string.
- [ ] **Step 4: Run tests** (`npx vitest run composerInput.test.ts`), plus `publicExports.test.ts` if it pins the mention type.
- [ ] **Step 5: Commit** — `feat(appwire-client): carry file-mention editing identity off the wire`

### Task 3: skillDocument file atom

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/skillDocument.ts`
- Test: `cmd/evener-hub/frontend/src/panes/session/composer/skillDocument.test.ts`

**Interfaces:**
- Consumes: `completeFileMentionAt`, `ComposerMention` kind `"file"`.
- Produces: `skillSchema.nodes.file` (attrs `{ name }`, the full label); `atomLabel(node): string` and `atomLabelLength(node): number` (exported for SkillEditor); parse creates file atoms only for recorded mentions whose label is complete; serialize emits them back.

- [ ] **Step 1: Write failing tests**:

```ts
test("parse creates a file atom only for a recorded complete mention", () => {
  const doc = parseSkillDocument({ text: "see @docs/a.md ok", skillNames: [], mentions: [{ kind: "file", name: "@docs/a.md", offset: 4 }] });
  expect(doc.firstChild?.nodeAt(1)?.type.name).toBe("file");
  const prose = parseSkillDocument({ text: "see @docs/a.md ok", skillNames: [] });
  expect(prose.textContent).toBe("see @docs/a.md ok"); // no atom: typed prose
  const broken = parseSkillDocument({ text: "x@docs/a.md", skillNames: [], mentions: [{ kind: "file", name: "@docs/a.md", offset: 1 }] });
  expect(broken.textContent).toBe("x@docs/a.md"); // boundary broken: no atom
});

test("serialize round-trips file atoms into text and mentions", () => {
  const value = serializeSkillDocument(parseSkillDocument({ text: "a @docs/a.md b", skillNames: [], mentions: [{ kind: "file", name: "@docs/a.md", offset: 2 }] }));
  expect(value.text).toBe("a @docs/a.md b");
  expect(value.mentions).toEqual([{ kind: "file", name: "@docs/a.md", offset: 2 }]);
});

test("maskSkillAtoms blanks file atom labels", () => {
  const value = { text: "@docs/a.md end", skillNames: [], mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 0 }] };
  expect(maskSkillAtoms(value)).toBe(" ".repeat(11) + " end");
});

test("patchSelectionText keeps a file mention across an edit before it and drops a collided label", () => {
  const value = { text: "@docs/a.md rest", skillNames: [] as string[], mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 0 }] };
  const shifted = patchSelectionText(value, "pre @docs/a.md rest");
  expect(shifted.mentions).toEqual([{ kind: "file", name: "@docs/a.md", offset: 4 }]);
  const dropped = patchSelectionText(value, "@docs/a.mdx rest");
  expect(dropped.mentions ?? []).toEqual([]);
});
```

- [ ] **Step 2: Run to verify failure** — `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/composer/skillDocument.test.ts`.
- [ ] **Step 3: Implement.** Add the `file` node (toDOM/leafText return `attrs.name`). Introduce `atomLabel`/`atomLabelLength` and replace every `name.length + 1` and `/`+name reconstruction in `parseSkillDocument`, `serializeSkillDocument`, `documentMentions`, `skillAtomMentions`, `maskSkillAtoms`, `textOffsetToDocumentPosition`, `documentPositionToTextOffset`. In `parseSkillDocument`, index file mention entries by offset and check them at each loop position (a `/` label and an `@` label never collide at one offset); require `text.startsWith(name, offset)` and `completeFileMentionAt`. `serializeSkillDocument` emits `{kind: "file", name, offset}` and includes file atoms in the `needsMentions` condition. `extractMentionsInRange` skips kind `"file"` (queue restore cannot carry them; the text already carries the inclusion).
- [ ] **Step 4: Run the file, then the full composer unit neighborhood** (`npx vitest run src/panes/session/composer/skillDocument.test.ts src/panes/session/composer/draft.test.ts src/panes/session/composer/sourceState.test.ts`) and fix only regressions your change caused.
- [ ] **Step 5: Commit** — `feat(web): parse and serialize file-mention atoms in the skill document`

### Task 4: SkillEditor file chip, insertFile, integrity

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/SkillEditor.tsx`
- Test: `cmd/evener-hub/frontend/src/panes/session/composer/SkillEditor.test.tsx`

**Interfaces:**
- Consumes: `atomLabel`/`atomLabelLength` (Task 3), `completeFileMentionAt`, `VALID_AT_BOUNDARY` rule via `parseFileMentionToken` (Task 1).
- Produces: `SkillEditorHandle.insertFile(start: number, end: number, label: string): boolean` — same contract as `insertSkill` (false during IME composition).

- [ ] **Step 1: Write failing tests** (follow the existing harness in `SkillEditor.test.tsx`):

```tsx
test("insertFile renders an indivisible chip and serializes to the label text", async () => {
  // mount editor, insertFile(0, 0, "@docs/a.md") via ref
  // expect element [data-testid="composer-file-chip"] with textContent "@docs/a.md"
  // expect onChange value.text === "@docs/a.md " and mentions contain {kind:"file",name:"@docs/a.md",offset:0}
});
test("typing against a file chip separates with a space", async () => {
  // insert, place caret at end, type "x" -> serialized "@docs/a.md x"
});
test("typing x@ immediately before a file chip separates with a space", async () => {
  // serialized "x @docs/a.md"
});
test("Backspace removes a file chip whole and undo restores it", async () => {
  // value.text "" then "@docs/a.md " again with kind "file" mention
});
test("a restored value renders its recorded file mention as a chip and typed prose as prose", async () => {
  // restoreEpoch path with mentions [{kind:"file",...}] vs same text without mentions
});
```

- [ ] **Step 2: Run to verify failure.**
- [ ] **Step 3: Implement.** Generalize `skillAtomOffsets` to carry `kind`; the integrity plugin finds broken atoms per kind (file: `completeFileMentionAt(text, offset, name)`; else `completeSkillReferenceAt`), and the prefix-side block test for file atoms is "previous char exists and is not a valid `@` boundary" (mirror `VALID_AT_BOUNDARY_RE` from `fileMention.ts`; export it or test the char class locally). `insertFile` mirrors `insertAtom`, deciding its insert-time separator with the splice's own trailing-space rule (`PUNCTUATION_OR_SPACE_HEAD_RE` on the suffix head, so the serialized text stays byte-identical to `spliceFileMention`'s output for quoted and unquoted labels alike); `completeFileMentionAt` keeps owning the integrity checks. `createAtomView` handles kind `"file"`: `data-file-name`, `data-testid="composer-file-chip"`, textContent/aria-label/title = the label, reusing `styles.skill`. Extend the `updateDetails` DOM sweep to `[data-skill-name], [data-command-name], [data-file-name]` (file details = the label). `atomInteriorAt` uses `atomLabelLength`.
- [ ] **Step 4: Run SkillEditor tests, then `Composer.slash.test.tsx` (integrity plugin is shared).**
- [ ] **Step 5: Commit** — `feat(web): render file mentions as indivisible composer chips`

### Task 5: file completion commits pills

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/useFileCompletion.ts`
- Test: `cmd/evener-hub/frontend/src/panes/session/composer/Composer.fileMention.test.tsx`

**Interfaces:**
- Consumes: `insertFile` (Task 4), `formatFileMention` (Task 1).

- [ ] **Step 1: Write/extend failing tests**:

```tsx
test("committing a file item inserts a pill and closes the menu", async () => {
  // type "@docs", menu shows item {kind:"file", path:"docs/a.md"}, Tab
  // expect [data-testid="composer-file-chip"], no [data-testid="composer-file-menu"]
  // expect editor text "see @docs/a.md " (trailing space)
});
test("committing before punctuation adds no trailing space", async () => {
  // draft "see @docs, ok" -> committed text "see @docs/a.md, ok"
});
test("committing a directory keeps the plain-text drill-down", async () => {
  // item {kind:"dir", path:"docs"} -> no chip, text "see @docs/", menu stays open
});
test("the sent request carries no file mention and unchanged text", async () => {
  // submit; fake client's turn/start params: input[0].text has the label, mentions has no file entry
});
```

- [ ] **Step 2: Run to verify failure.**
- [ ] **Step 3: Implement.** In `commit`: when `item.kind === "file"`, compute `label = formatFileMention(item.path)`, call `editor.insertFile(currentToken.start, replaceEnd, label)` inside the existing `committingRef` guard; return without dismissing when it returns false; on success sync `lastObservedDraftRef`, clear the token, focus. The dir path is unchanged (`spliceFileMention` + `replaceTextRange` + keep-open). The trailing space for files now comes from `insertFile`'s separator rule (equivalent to `spliceFileMention`'s).
- [ ] **Step 4: Run `Composer.fileMention.test.tsx`; reconcile any existing expectations that asserted plain-text file commits** — update them to the pill contract (they assert behavior, not copy).
- [ ] **Step 5: Commit** — `feat(web): commit file completions as pills`

### Task 6: draft persistence and composer restore

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/draft.ts` (mention kind validation)
- Test: `cmd/evener-hub/frontend/src/panes/session/composer/Composer.attachments.test.tsx` (existing draft-restore harness) or `draft.test.ts`

- [ ] **Step 1: Write failing test** — a structured draft written with a kind `"file"` mention restores as a chip after unmount/remount (mirror the existing `/same` restore test at `Composer.attachments.test.tsx:399-452`), and the submitted payload's mentions stay clean.
- [ ] **Step 2: Run to verify failure.**
- [ ] **Step 3: Implement.** `isStoredComposerDraft` accepts `kind === "file"` in the mentions validator. Trace `sourceState.ts` and `submitProtocol.ts` for any kind-based filtering that would drop or leak file mentions; adjust only what the test proves broken.
- [ ] **Step 4: Run draft + composer tests.**
- [ ] **Step 5: Commit** — `feat(web): persist file-mention chip identity in composer drafts`

### Task 7: queue and pending rows

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/session/composer/queueRowInsert.ts` and/or `queue/pendingTurnsStore.ts` (only if the trace in Step 1 shows file mentions reaching a queue mutation)
- Test: extend the existing queue tests in `Composer.queuedMessages.test.tsx`

- [ ] **Step 1: Trace and write a failing test** — composing a queue entry whose text contains a file pill must not put a kind `"file"` mention into the `turn/queue` params (server rejects unknown kinds); the queue restore renders the mention as plain text. If Task 3's `extractMentionsInRange` skip already guarantees this, the test pins it end-to-end.
- [ ] **Step 2: Run to verify failure or (if it passes) keep it as the pin.**
- [ ] **Step 3: Implement the minimal filter if the trace found a leak.**
- [ ] **Step 4: Run `Composer.queuedMessages.test.tsx` and `queue/pendingTurnsStore.test.ts`.**
- [ ] **Step 5: Commit** — `fix(web): keep file-mention identity out of queue mutations`

### Task 8: product docs

**Files:**
- Modify: `docs/web-ui/parity/contracts-composer-queue-pending.md` (section "Atomic skill and command selections")
- Modify: `docs/product/subsystems.md` (S02 row, composer sentence)

- [ ] **Step 1:** Add present-tense contract lines: file picks create distinct indivisible file atoms; identity is editing-only (drafts persist it; wire input and queue state never carry it, so queue/recovery restore renders the mention as text); typed/pasted `@path` prose stays prose; dir picks keep drill-down.
- [ ] **Step 2:** Extend the S02 composer sentence ("The launcher and session composer share the atomic skill/command editor...") minimally to name file-mention atoms as editing-only identity.
- [ ] **Step 3: Commit** — `docs: file-mention pills in the composer contracts`

### Task 9: gates and review

- [ ] **Step 1:** `cd cmd/evener-hub/frontend && npx biome check --write <touched files>` then `npm run typecheck` then `npm run lint`.
- [ ] **Step 2:** Targeted vitest: composer directory suite. Then `make test-web` from the repo root (full unit/typecheck/Biome gate).
- [ ] **Step 3:** `make lint` once from the repo root.
- [ ] **Step 4:** Run `/simplify-code` over the change, then the review workflow (`par`), then open the PR per `docs/developing-evener/pr-shepherding.md` and enqueue via `scripts/ops/merge-enqueue.sh`.
