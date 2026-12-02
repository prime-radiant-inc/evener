// @vitest-environment jsdom

// notes_agent_set descriptor tests. Ground truth: agent/session_tools_notes.go
// (the executor returns State{"agentNote": stored} and prints
// "Agent note recorded."), housekeepingSteps.ts (the shared step words web,
// native and run lines all use), and ToolRow.tsx's statedIntentOf (the row's
// own stated-intent rule: blank means absent). The spec of record is
// docs/superpowers/specs/2026-11-29-whiteboard-update-renderer-design.md.

import {
  type ItemModel,
  makeTranscriptDisplayConfig,
  TOOL_BODY_MAX_CHARS,
  type TurnModel,
  toolStepSummary,
} from "@evener/appwire-client";
import { toolWireStep } from "@evener/appwire-client/testing/toolWireFixtures";
import { render, screen, within } from "@testing-library/react";
import { expect, test } from "vitest";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import { ToolCallItem } from "../ToolCallItem";
import { toolRendererFor } from "../toolRenderers";
import "./notesTools";

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "commandExecution", text: "", ...overrides };
}

function renderBody(overrides: Partial<ItemModel>) {
  const Body = toolRendererFor("notes_agent_set").body!;
  return render(<Body item={item({ toolName: "notes_agent_set", ...overrides })} live={false} />);
}

test("keeps the shared step words and pins the pencil without folding runs", () => {
  const d = toolRendererFor("notes_agent_set");
  const call = item({
    toolName: "notes_agent_set",
    argumentsJSON: JSON.stringify({ note: "Drain first." }),
  });
  // No descriptor override: the row says what the phone says.
  expect(d.summary(call)).toBe(toolStepSummary(call));
  expect(d.icon).toBe("edit");
  expect(d.fold).toBeUndefined();
});

test("renders the stored whiteboard with its line breaks, not the argument JSON or confirmation", () => {
  const note = "Fixing the importer for the reporting team.\nNow: checking the exporter.\nNext: report back.";
  renderBody({
    argumentsJSON: JSON.stringify({ note: "older argument copy\nNow: elsewhere." }),
    output: "Agent note recorded.",
    raw: { agentNote: note },
  });
  expect(screen.getByTestId("whiteboard-note").textContent).toBe(note);
  expect(document.body.textContent).not.toContain("older argument copy");
  expect(document.body.textContent).not.toContain("Agent note recorded.");
});

test("keeps the registry's repetition nudge after the routine confirmation", () => {
  const note = "Mission.\nNow: working.";
  const nudge =
    "You have now made this same call and received the identical result 2 times in a row. Repeating it will not change the answer.";
  const item = {
    toolName: "notes_agent_set",
    argumentsJSON: JSON.stringify({ note }),
    output: `Agent note recorded.\n\n${nudge}`,
    raw: { agentNote: note },
  };

  renderBody(item);
  expect(screen.getByTestId("whiteboard-note").textContent).toBe(note);
  expect(document.body.textContent).toContain(nudge);
  expect(document.body.textContent).not.toContain("Agent note recorded.");

  // The painted diagnostic is what the body searches, so Find counts it.
  const searchable = toolRendererFor("notes_agent_set").bodyTexts?.({
    id: "item_1",
    turnId: "turn_1",
    type: "commandExecution",
    text: "",
    ...item,
  } as ItemModel);
  expect(searchable).toContain(nudge);
});

test("falls back to the note argument while the stored note is absent", () => {
  const note = "Mission.\nNow: working.\nNext: done.";
  renderBody({ argumentsJSON: JSON.stringify({ note }) });
  expect(screen.getByTestId("whiteboard-note").textContent).toBe(note);
});

test("an unrelated raw state does not hide the argument note", () => {
  const note = "Mission.\nNow: working.";
  renderBody({ argumentsJSON: JSON.stringify({ note }), raw: { something: true } });
  expect(screen.getByTestId("whiteboard-note").textContent).toBe(note);

  // A differently-shaped state (the note nested, not top-level) is no state at all.
  renderBody({ argumentsJSON: JSON.stringify({ note }), raw: { state: { agentNote: "nested" } } });
  expect(screen.getAllByTestId("whiteboard-note").at(-1)?.textContent).toBe(note);
});

test("a result-only item renders the stored note without the call's arguments", () => {
  const note = "Mission.\nNow: the call item is on an earlier page.";
  renderBody({ raw: { agentNote: note } });
  expect(screen.getByTestId("whiteboard-note").textContent).toBe(note);
});

test("a whitespace-only note is the clearing value, as the server normalizes it", () => {
  const d = toolRendererFor("notes_agent_set");
  const blank = item({
    toolName: "notes_agent_set",
    argumentsJSON: JSON.stringify({ note: "   " }),
    raw: { agentNote: "" },
  });
  expect(d.hasBody!(blank)).toBe(false);
});

test("a cleared whiteboard renders no body", () => {
  const d = toolRendererFor("notes_agent_set");
  const cleared = item({
    toolName: "notes_agent_set",
    argumentsJSON: JSON.stringify({ note: "" }),
    output: "Agent note recorded.",
    raw: { agentNote: "" },
  });
  expect(d.hasBody!(cleared)).toBe(false);
  const Body = d.body!;
  const { container } = render(<Body item={cleared} live={false} />);
  expect(container.textContent).toBe("");

  // The recorded clearing call (agent/testdata/toolwire/calls.json) is the
  // same shape the daemon sends: raw state carries the normalized empty note.
  const wired = toolWireStep("call_notes_agent_set");
  expect(d.hasBody!(wired)).toBe(false);
  expect(render(<Body item={wired} live={false} />).container.textContent).toBe("");

  // Clearing the note leaves a body only when another argument block paints.
  const clearWithIntent = item({
    toolName: "notes_agent_set",
    argumentsJSON: JSON.stringify({ note: "", intent: "Fresh start." }),
    raw: { agentNote: "" },
  });
  expect(d.hasBody!(clearWithIntent)).toBe(true);
  const clearedView = render(<Body item={clearWithIntent} live={false} />);
  expect(within(clearedView.container).getByText("Fresh start.")).toBeTruthy();
  expect(within(clearedView.container).queryByTestId("whiteboard-note")).toBeNull();
});

// A call that failed after its arguments took the note: the note it left is
// unknown and its result says nothing. The body paints the call's own
// arguments - the note it asked to store - and the phone's step evidence
// paints the same text from the same decision, so neither surface hides it
// and neither shows more than the other.
test("a failed call paints the arguments it asked to store, as the phone does", () => {
  const note = "Drain first.";
  const argumentsJSON = JSON.stringify({ note });
  const d = toolRendererFor("notes_agent_set");
  const failed = item({
    toolName: "notes_agent_set",
    argumentsJSON,
    error: "invalid arguments: additional properties not allowed",
  });
  expect(d.hasBody!(failed)).toBe(true);
  const { container } = renderBody({
    argumentsJSON,
    error: "invalid arguments: additional properties not allowed",
  });
  // Not a whiteboard note: the call stored nothing, so the note is unknown.
  expect(within(container).queryByTestId("whiteboard-note")).toBeNull();
  expect(container.textContent).toContain(note);
});

test("malformed arguments keep their raw text visible", () => {
  const rawText = '{"note":"unterminated';
  renderBody({ argumentsJSON: rawText });
  expect(screen.getByText(rawText)).toBeTruthy();
});

test("a wrong-typed note lands in the leftover argument block instead of vanishing", () => {
  renderBody({ argumentsJSON: JSON.stringify({ note: 42 }) });
  expect(screen.getByText(/"note": 42/)).toBeTruthy();
});

test("an intent equal to the row's stated intent is not repeated in the body", () => {
  const statedIntent = "Updating the whiteboard.";
  const { container } = renderBody({
    description: statedIntent,
    argumentsJSON: JSON.stringify({ note: "Mission.", intent: statedIntent }),
  });
  expect(within(container).queryByText(statedIntent)).toBeNull();
});

test("an intent that differs from the row's stated intent renders in the body", () => {
  renderBody({
    description: "Row words.",
    argumentsJSON: JSON.stringify({ note: "Mission.", intent: "Different reasons." }),
  });
  expect(screen.getByText("Different reasons.")).toBeTruthy();
});

test("an intent on a row with no stated intent renders in the body", () => {
  renderBody({ argumentsJSON: JSON.stringify({ note: "Mission.", intent: "Only in the body." }) });
  expect(screen.getByText("Only in the body.")).toBeTruthy();
});

test("clips a note longer than the shared body budget", () => {
  const note = "x".repeat(TOOL_BODY_MAX_CHARS + 10);
  renderBody({ argumentsJSON: JSON.stringify({ note }) });
  expect(screen.getByTestId("whiteboard-note").textContent).toBe(`${"x".repeat(TOOL_BODY_MAX_CHARS)}…`);
});

test("renders through the real tool row: shared summary and the whiteboard body", () => {
  const turn: TurnModel = { id: "turn_1", status: "inProgress", items: [] };
  const note = "PR #1 merged.\nNow: waiting on #2.\nNext: report.";
  const call = item({
    id: "item_wb",
    toolName: "notes_agent_set",
    argumentsJSON: JSON.stringify({ note }),
    output: "Agent note recorded.",
    raw: { agentNote: note },
  });
  render(
    <TranscriptRenderProvider
      config={makeTranscriptDisplayConfig({ kind: "preset", level: "full" })}
      surface="readOnly"
      disclosureScope="test:wb"
    >
      <ToolCallItem item={call} turn={turn} live={false} />
    </TranscriptRenderProvider>,
  );
  const row = screen.getByTestId("tool-call-item");
  expect(row.getAttribute("data-tool-name")).toBe("notes_agent_set");
  expect(within(row).getByTestId("tool-row-summary").textContent).toBe(toolStepSummary(call));
  const body = within(row).getByTestId("tool-call-body");
  expect(within(body).getByTestId("whiteboard-note").textContent).toBe(note);
});
