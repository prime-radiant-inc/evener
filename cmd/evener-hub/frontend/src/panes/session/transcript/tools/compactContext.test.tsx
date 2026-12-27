// @vitest-environment jsdom

// compact_context descriptor tests. Ground truth: agent/session_tools_compact.go
// (the tool's arguments and its printed sentences), housekeepingSteps.ts (the
// shared summary words web, native and run lines all use), the wire fixture
// call_compact_context in agent/testdata/toolwire/calls.json (the note-clearing
// call), and ToolRow.tsx's statedIntentOf (the row's own stated-intent rule:
// blank means absent). The spec of record is
// docs/superpowers/specs/2026-10-08-compact-context-renderer-design.md.

import { makeTranscriptDisplayConfig, type TurnModel } from "@evener/appwire-client";
import { toolWireItems, toolWireStep } from "@evener/appwire-client/testing/toolWireFixtures";
import { render, screen, within } from "@testing-library/react";
import { expect, test } from "vitest";
import { normalizeItemToOutline } from "../../../../stores/bodyHydrator";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import { ToolCallItem } from "../ToolCallItem";
import { toolRendererFor } from "../toolRenderers";
import "./compactContext";
import { renderToolBody, toolItem } from "./toolTestUtils";

// One labeled field of the body, by its section, or null when absent.
function section(key: string, root: ParentNode = document): Element | null {
  return root.querySelector(`[data-section="${key}"]`);
}

// The body's fields in DOM order: the spec numbers them (note, instructions,
// skills, intent), so they must appear in that order.
function sectionOrder(root: ParentNode = document): (string | undefined)[] {
  return [...root.querySelectorAll<HTMLElement>("[data-section]")].map((field) => field.dataset.section);
}

test("the descriptor keeps the shared step words and pins the fold icon without folding runs", () => {
  const d = toolRendererFor("compact_context");
  const call = toolItem({
    toolName: "compact_context",
    argumentsJSON: JSON.stringify({ note_to_self: "Next: run the race detector." }),
  });
  expect(d.summary(call)).toBe("Asked for a context compaction");
  expect(d.icon).toBe("fold");
  expect(d.fold).toBeUndefined();
});

test("a call that only clears its note keeps the shared cleared-note words", () => {
  const d = toolRendererFor("compact_context");
  expect(d.summary(toolWireStep("call_compact_context"))).toBe("Cleared its compaction note");
});

test("the body renders the fields in the spec's order, and the tool's output as plain text", () => {
  renderToolBody("compact_context", {
    argumentsJSON: JSON.stringify({
      note_to_self: "Session `local:034a`.\n\n## Next steps\n\n- run the race detector",
      compaction_instructions: "Preserve exact current state and next actions from note.",
      reload_skills: ["test-driven-development", "systematic-debugging"],
      intent: "Freeing context before the diagnosis run.",
    }),
    output:
      "Note pinned. A compaction will run at the seam, honoring your instructions; your note will be handed back to you right after.",
  });
  expect(section("note")).not.toBeNull();
  expect(section("instructions")).not.toBeNull();
  expect(section("skills")).not.toBeNull();
  expect(section("intent")).not.toBeNull();
  // The note is markdown, not literal text: a heading renders as a heading.
  expect(screen.getByRole("heading", { name: "Next steps" })).toBeTruthy();
  expect(screen.getByText("run the race detector")).toBeTruthy();
  expect(screen.getByText("Preserve exact current state and next actions from note.")).toBeTruthy();
  expect(screen.getByText("test-driven-development, systematic-debugging")).toBeTruthy();
  const outputLine = screen.getByText(
    "Note pinned. A compaction will run at the seam, honoring your instructions; your note will be handed back to you right after.",
  );
  expect(outputLine).toBeTruthy();
  // Plain text, not a code block: the spec's one field that must not render
  // as machine evidence (a CodeBlock would wrap it in pre).
  expect(outputLine.closest("pre, code")).toBeNull();
  // The spec's numbered order: note, then instructions, then skills, then intent.
  expect(sectionOrder()).toEqual(["note", "instructions", "skills", "intent"]);
});

test("an explicit empty reload_skills renders None, the tool's own semantics for an empty array", () => {
  renderToolBody("compact_context", {
    argumentsJSON: JSON.stringify({ note_to_self: "n", reload_skills: [] }),
  });
  expect(section("skills")).not.toBeNull();
  // An explicit none, never an empty cell.
  expect(section("skills")?.querySelector("[data-empty]")?.textContent ?? "").not.toBe("");
});

test("an absent or null reload_skills renders no skills block", () => {
  const nulled = renderToolBody("compact_context", {
    argumentsJSON: JSON.stringify({ note_to_self: "n", reload_skills: null }),
  });
  expect(section("skills", nulled.container)).toBeNull();
  const absent = renderToolBody("compact_context", {
    argumentsJSON: JSON.stringify({ note_to_self: "n" }),
  });
  expect(section("skills", absent.container)).toBeNull();
});

test.each([
  {
    name: "matching the stated intent is suppressed at label and value level",
    argumentsJSON: JSON.stringify({ intent: "Freeing context at the evidence-intake boundary.", note_to_self: "n" }),
    description: "Freeing context at the evidence-intake boundary.",
    intentSection: false,
    visibleText: "Freeing context at the evidence-intake boundary.",
    textVisible: false,
  },
  {
    name: "with no stated intent renders under an Intent label",
    argumentsJSON: JSON.stringify({ intent: "Freeing context before the diagnosis run." }),
    description: undefined,
    intentSection: true,
    visibleText: "Freeing context before the diagnosis run.",
    textVisible: true,
  },
  {
    name: "differing from the stated intent renders under an Intent label",
    argumentsJSON: JSON.stringify({ intent: "Freeing context before the diagnosis run." }),
    description: "Some other stated reason.",
    intentSection: true,
    visibleText: "Freeing context before the diagnosis run.",
    textVisible: true,
  },
  {
    name: "with a whitespace-only description counts as no stated intent",
    argumentsJSON: JSON.stringify({ intent: "Freeing context before the diagnosis run." }),
    description: "   ",
    intentSection: true,
    visibleText: "Freeing context before the diagnosis run.",
    textVisible: true,
  },
  {
    name: "whose trimmed value matches the stated intent is suppressed despite surrounding whitespace",
    argumentsJSON: JSON.stringify({ intent: "  Freeing context at the boundary.  " }),
    description: "Freeing context at the boundary.",
    intentSection: false,
    visibleText: "Freeing context at the boundary.",
    textVisible: false,
  },
])("compact context intent: $name", ({ argumentsJSON, description, intentSection, visibleText, textVisible }) => {
  const { container } = renderToolBody("compact_context", { argumentsJSON, description });
  expect(section("intent", container) !== null).toBe(intentSection);
  expect(within(container).queryByText(visibleText) !== null).toBe(textVisible);
});

test("malformed or non-object argumentsJSON renders the raw text the generic body would show, and keeps the row expandable", () => {
  const d = toolRendererFor("compact_context");
  const malformed = renderToolBody("compact_context", {
    argumentsJSON: "{not json",
  });
  const malformedArgs = within(malformed.container).getByLabelText("Tool call arguments");
  expect(malformedArgs.textContent).toContain("{not json");
  expect(d.hasBody?.(toolItem({ argumentsJSON: "{not json" }))).toBe(true);
  const nonObject = renderToolBody("compact_context", {
    argumentsJSON: '"just text"',
  });
  expect(within(nonObject.container).getByLabelText("Tool call arguments").textContent).toContain('"just text"');
  expect(d.hasBody?.(toolItem({ argumentsJSON: '"just text"' }))).toBe(true);
});

test.each([
  {
    name: "an unexpected argument renders in the additional-arguments block, not dropped",
    argumentsJSON: JSON.stringify({ note_to_self: "n", mystery: "x" }),
    noteSection: true,
    tokens: ["mystery"],
  },
  {
    name: "null-valued arguments land in the additional-arguments block too, not dropped",
    argumentsJSON: JSON.stringify({ compaction_instructions: "keep", note_to_self: null, mystery: null }),
    noteSection: false,
    tokens: ["note_to_self", "mystery"],
  },
  {
    name: "a known key with a wrong-typed value lands in the additional-arguments block instead of vanishing",
    argumentsJSON: JSON.stringify({ note_to_self: 42, compaction_instructions: "keep" }),
    noteSection: false,
    tokens: ["42"],
  },
  {
    name: "an argument key named __proto__ survives into the additional-arguments block",
    // JSON.parse makes __proto__ an own enumerable property; assigning
    // it into a plain object would invoke the prototype setter instead
    // and silently drop the argument the generic dump shows. The literal
    // string, not an object literal: {__proto__: ...} in source is the
    // prototype-setter syntax, not an own property.
    argumentsJSON: '{"note_to_self":"n","__proto__":{"payload":"kept"}}',
    noteSection: true,
    tokens: ["__proto__", "kept"],
  },
])("compact context additional arguments: $name", ({ argumentsJSON, noteSection, tokens }) => {
  const { container } = renderToolBody("compact_context", { argumentsJSON });
  expect(section("note", container) !== null).toBe(noteSection);
  const extra = within(container).getByLabelText("Additional arguments");
  for (const token of tokens) expect(extra.textContent).toContain(token);
});

test("a whitespace-only note renders its block: the tool pins it rather than clearing it", () => {
  renderToolBody("compact_context", {
    argumentsJSON: JSON.stringify({ note_to_self: "   " }),
  });
  expect(section("note")).not.toBeNull();
});

test("a note passes through at the 8,000-char boundary and clips with the shared marker above it", () => {
  const atBudget = "x".repeat(8_000);
  renderToolBody("compact_context", { argumentsJSON: JSON.stringify({ note_to_self: atBudget }) });
  expect(screen.getByText(atBudget)).toBeTruthy();

  const overBudget = "y".repeat(8_001);
  renderToolBody("compact_context", { argumentsJSON: JSON.stringify({ note_to_self: overBudget }) });
  expect(screen.getByText(`${"y".repeat(8_000)}…`)).toBeTruthy();
});

test("hasBody is false exactly when the body would render nothing", () => {
  const d = toolRendererFor("compact_context");
  // A live note-clearing call: no fields, no leftovers, no output yet.
  expect(d.hasBody?.(toolItem({ argumentsJSON: JSON.stringify({ note_to_self: "" }) }))).toBe(false);
  // Argless and blank: nothing at all.
  expect(d.hasBody?.(toolItem({}))).toBe(false);
  // A note block, an output sentence, and leftovers each earn the body.
  expect(d.hasBody?.(toolItem({ argumentsJSON: JSON.stringify({ note_to_self: "n" }) }))).toBe(true);
  expect(
    d.hasBody?.(
      toolItem({
        argumentsJSON: JSON.stringify({ note_to_self: "" }),
        output: "Note cleared. No compaction requested.",
      }),
    ),
  ).toBe(true);
  expect(d.hasBody?.(toolItem({ argumentsJSON: JSON.stringify({ note_to_self: "", mystery: "x" }) }))).toBe(true);
  const settled = toolWireStep("call_compact_context");
  const request = toolWireItems().find((entry) => entry.callId === settled.callId && entry.argumentsJson);
  if (!request) throw new Error("missing recorded compaction request");
  const pending = toolItem({
    toolName: request.toolName,
    status: request.status,
    argumentsJSON: request.argumentsJson,
  });
  expect(d.hasBody?.(normalizeItemToOutline(settled, "on-demand"))).toBe(true);
  expect(d.hasBody?.(normalizeItemToOutline(pending, "on-demand"))).toBe(false);
});

test("a live call renders the request fields before any output exists", () => {
  const { container } = renderToolBody(
    "compact_context",
    { argumentsJSON: JSON.stringify({ note_to_self: "Keep the delegate id dlg_123." }) },
    { live: true },
  );
  expect(section("note")).not.toBeNull();
  expect(screen.getByText("Keep the delegate id dlg_123.")).toBeTruthy();
  expect(within(container).queryByText(/Note pinned/)).toBeNull();
});

test("the note-clearing fixture's body shows the tool's own sentence and no note block", () => {
  renderToolBody("compact_context", toolWireStep("call_compact_context"));
  expect(screen.getByText("Note cleared. No compaction requested.")).toBeTruthy();
  expect(section("note")).toBeNull();
});

test("renders through the real tool row: summary, stated intent, and the labeled body", () => {
  const turn: TurnModel = { id: "turn_1", status: "inProgress", items: [] };
  const statedIntent = "Freeing context between tasks.";
  const call = toolItem({
    id: "item_cc",
    toolName: "compact_context",
    argumentsJSON: JSON.stringify({
      intent: statedIntent,
      note_to_self: "Ship the renderer.",
      compaction_instructions: "Keep the spec's field order.",
    }),
    description: statedIntent,
    output:
      "Note pinned. A compaction will run at the seam, honoring your instructions; your note will be handed back to you right after.",
  });
  render(
    <TranscriptRenderProvider
      config={makeTranscriptDisplayConfig({ kind: "preset", level: "full" })}
      surface="readOnly"
      disclosureScope="test:cc"
    >
      <ToolCallItem item={call} turn={turn} live={false} />
    </TranscriptRenderProvider>,
  );
  const row = screen.getByTestId("tool-call-item");
  expect(row.getAttribute("data-tool-name")).toBe("compact_context");
  expect(within(row).getByTestId("tool-row-summary").textContent).toBe("Asked for a context compaction");
  // The stated intent rides the row's own intent line; the body must not
  // render it again under an Intent label.
  expect(within(row).getByTestId("tool-row-intent").textContent).toBe(statedIntent);
  const body = within(row).getByTestId("tool-call-body");
  expect(section("intent", body)).toBeNull();
  expect(section("note", body)).not.toBeNull();
  expect(within(body).getByText("Ship the renderer.")).toBeTruthy();
  expect(section("instructions", body)).not.toBeNull();
});
