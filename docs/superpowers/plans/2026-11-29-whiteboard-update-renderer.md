# Whiteboard Update Renderer Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Give `notes_agent_set` a web transcript body that shows the session whiteboard as readable prose instead of a raw JSON dump.

**Architecture:** One tool-renderer descriptor in the existing registry. The row keeps the shared `toolStepSummary` words and the pencil icon; only the expanded body is new. The body reads the canonical stored note (`item.raw.agentNote`) first, falls back to the call's `note` argument, and renders it with the Notes panel's pre-wrap prose recipe. Cleared notes render no body.

**Tech Stack:** React + TypeScript, Vitest/jsdom, CSS modules and design tokens.

**Spec:** `docs/superpowers/specs/2026-11-29-whiteboard-update-renderer-design.md`

## Global Constraints

- Web only: `cmd/evener-hub/frontend/src`. No Go or native changes.
- Widgets from the barrel (`../../../widgets`); tokens only; no raw controls.
- Reuse `ToolIconKind "edit"`; no new widget or widget prop.
- Never assert on phrasing: assert data, structure, and behavior. The note strings in tests are data.
- `white-space: pre-wrap` like `panes/session/chrome/notespanel.module.css`'s `.prose`.
- Biome must pass on touched files; `tsc` must pass; `make test-web` is the canonical gate.

## Review Focus

1. A live call before its result arrives (`raw` absent) must show the note from `argumentsJSON`, not an empty body.
2. The stored `raw.agentNote` must win over a differing `note` argument.
3. A cleared note (empty string) must offer no body disclosure at all.
4. Malformed or non-object `argumentsJSON` must keep the raw text visible.
5. A note longer than `TOOL_BODY_MAX_CHARS` must be clipped, not dumped whole.

---

### Task 1: `notes_agent_set` body renderer

**Files:**
- Create: `cmd/evener-hub/frontend/src/panes/session/transcript/tools/notesTools.tsx`
- Create: `cmd/evener-hub/frontend/src/panes/session/transcript/tools/notestools.module.css`
- Create: `cmd/evener-hub/frontend/src/panes/session/transcript/tools/notesTools.test.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/tools/index.ts`
- Modify: `docs/web-ui/shared-notes.md`

**Interfaces:**
- Consumes: `ToolRenderProps` (`item`, `live`), `registerToolRenderer`, `parseArgs`/`str`/`isPlainObject`/`prettyJSON`/`clip`, `hasNoteText`, `TOOL_BODY_MAX_CHARS`, `MCPToolArguments`, `WriteFileBody`, the shared `Field`/`intentTextOf`/`leftoverArgs`/`rawArgsText`/`weakMemo` helpers in `toolFields.tsx`, `CodeBlock`, `Markdown`.
- Produces: a registered descriptor with `match: "notes_agent_set"`, `icon: "edit"`, `body`, `hasBody`, `bodyTexts`. No `summary` (inherits the shared words).

- [ ] **Step 1: Write the failing tests**

```tsx
// notesTools.test.tsx
test("keeps the shared step words and pins the pencil icon without folding runs", () => {
  const d = toolRendererFor("notes_agent_set");
  const call = item({ toolName: "notes_agent_set", argumentsJSON: JSON.stringify({ note: "Drain first." }) });
  expect(d.summary(call)).toBe(toolStepSummary(call)); // no override
  expect(d.icon).toBe("edit");
  expect(d.fold).toBeUndefined();
});

// The descriptor's body is rendered through one helper, the same shape the
// committed file uses.
function renderBody(overrides: Partial<ItemModel>) {
  const Body = toolRendererFor("notes_agent_set").body!;
  return render(<Body item={item({ toolName: "notes_agent_set", ...overrides })} live={false} />);
}

test("renders the canonical stored note with its line breaks and no JSON or confirmation", () => {
  const note = "Fixing the importer.\nNow: checking the exporter.\nNext: report back.";
  renderBody({ argumentsJSON: JSON.stringify({ note: "old argument text" }), output: "Agent note recorded.", raw: { agentNote: note } });
  expect(screen.getByTestId("whiteboard-note").textContent).toBe(note);
  expect(document.body.textContent).not.toContain("old argument text");
  expect(document.body.textContent).not.toContain("Agent note recorded.");
});

test("falls back to the note argument when no stored note exists", () => {
  const note = "Mission.\nNow: working.\nNext: done.";
  renderBody({ argumentsJSON: JSON.stringify({ note }) });
  expect(screen.getByTestId("whiteboard-note").textContent).toBe(note);
});

test("a cleared note has no body, including the recorded clearing call", () => {
  const d = toolRendererFor("notes_agent_set");
  const cleared = item({ toolName: "notes_agent_set", argumentsJSON: JSON.stringify({ note: "" }), output: "Agent note recorded.", raw: { agentNote: "" } });
  expect(d.hasBody!(cleared)).toBe(false);
  const Body = d.body!;
  const { container } = render(<Body item={cleared} live={false} />);
  expect(container.textContent).toBe("");
  const wired = toolWireStep("call_notes_agent_set");
  expect(d.hasBody!(wired)).toBe(false);
});

test("malformed arguments keep their raw text visible", () => {
  const rawText = '{"note": "unterminated';
  renderBody({ argumentsJSON: rawText });
  expect(screen.getByText(rawText)).toBeTruthy();
});

test("an intent equal to the row's stated intent renders only on the row; otherwise the body shows it", () => {
  const same = item({ toolName: "notes_agent_set", description: "Update the whiteboard.", argumentsJSON: JSON.stringify({ note: "N", intent: "Update the whiteboard." }) });
  const { container: a } = render(<Body item={same} live={false} />);
  expect(a.textContent).not.toContain("Update the whiteboard.");

  const different = item({ toolName: "notes_agent_set", description: "Row words.", argumentsJSON: JSON.stringify({ note: "N", intent: "Different reasons." }) });
  render(<Body item={different} live={false} />);
  expect(screen.getByText("Different reasons.")).toBeTruthy();
});
```

Also one `ToolCallItem`-level case: a `notes_agent_set` item opens to the note through the real row (summary line present, body testid present after toggling).

- [ ] **Step 2: Run the tests to verify they fail**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/transcript/tools/notesTools.test.tsx`
Expected: FAIL — cannot resolve `./notesTools`, and `toolRendererFor("notes_agent_set")` returns the default descriptor.

- [ ] **Step 3: Implement the descriptor**

`notesTools.tsx`:
- `computeParts(item)` returns `{ noteText, intentText, leftovers, rawArgs, output, hasBody }`; `hasBody` is the same decision the body renders from.
- Note source: `raw.agentNote` when `raw` is a plain object and `agentNote` is a string (`isPlainObject` + `str`); else `str(args, "note")` when it is a string. A known-but-empty note means no note text and suppresses output, judged with the Notes panel's `hasNoteText`.
- `intentText`, the leftover reducer, the raw-args fallback and the per-item memo come from the shared `toolFields.tsx` helpers, as `compactContext.tsx` uses them.
- `NotesAgentSetBody` renders: `MCPToolArguments`, the `Intent` block (`Field`, `Markdown`, clipped), the note as `<p data-testid="whiteboard-note" className={CLASS.note}>{clip(noteText, TOOL_BODY_MAX_CHARS)}</p>`, leftover JSON `CodeBlock`, and the output through `WriteFileBody` when the parts allow it.
- Register with `match: "notes_agent_set"`, `icon: "edit"`, `body`, `hasBody`, and `bodyTexts` (the painted note, differing intent and argument blocks, so Find lands on them).

`notestools.module.css`: `.note` composes the shared `prose` recipe in `styles/text.module.css` (the Notes panel's read-only agent note composes the same class).

`tools/index.ts`: add `import "./notesTools";`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/transcript/tools/notesTools.test.tsx`
Expected: PASS.

- [ ] **Step 5: Add the evergreen sentence**

In `docs/web-ui/shared-notes.md`, under "Transcript updates", state that an agent's `notes_agent_set` row opens to the saved whiteboard as written, not the call's JSON or confirmation.

- [ ] **Step 6: Run the local gates**

Run: `cd cmd/evener-hub/frontend && npx biome check --write src/panes/session/transcript/tools/notesTools.tsx src/panes/session/transcript/tools/notesTools.test.tsx src/panes/session/transcript/tools/notestools.module.css src/panes/session/transcript/tools/index.ts`
Run: `cd cmd/evener-hub/frontend && npm run typecheck`
Run: `cd /home/jesse/.local/state/evener/projects/home-jesse-git-prime-radiant-inc-evener-88XN49DJLY/worktrees/home-jesse-git-prime-radiant-inc-evener-88XN49DJLY/whiteboard-update-renderer && make test-web`
Expected: all green.

- [ ] **Step 7: Commit**

```bash
git add cmd/evener-hub/frontend/src/panes/session/transcript/tools/notesTools.tsx \
  cmd/evener-hub/frontend/src/panes/session/transcript/tools/notestools.module.css \
  cmd/evener-hub/frontend/src/panes/session/transcript/tools/notesTools.test.tsx \
  cmd/evener-hub/frontend/src/panes/session/transcript/tools/index.ts \
  docs/web-ui/shared-notes.md \
  docs/superpowers/specs/2026-11-29-whiteboard-update-renderer-design.md \
  docs/superpowers/plans/2026-11-29-whiteboard-update-renderer.md
git commit -m "feat(web): render agent whiteboard updates as prose"
```
