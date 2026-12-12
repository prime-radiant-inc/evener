import {
  findNeedle,
  type ItemModel,
  TOOL_BODY_MAX_CHARS,
  toolStepProgress,
  toolStepSummary,
} from "@evener/appwire-client";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import { resetFindRevealForTests, revealForFind } from "../../find/findReveal";
import { toolCallTexts } from "../../find/toolCallHits";
import { toolRendererFor } from "../toolRenderers";
import "./runCodeTool";

afterEach(() => {
  cleanup();
  resetFindRevealForTests();
});

const SOURCE_SENTINEL = "const sourceSentinel = await tools.grep('settle');";
const OUTPUT_SENTINEL = "output-sentinel-42";

const CODE_CALL = {
  code_call: {
    outer_call_id: "call_code_1",
    result_ordinal: 0,
    cell_id: "cell_01",
    status: "completed",
    duration_ms: 1400,
    phases: [{ phase: "verify", timestamp_ms: 1700000000500 }],
    tool_calls: [
      { tool: "read_file", intent: "Reading config", ok: true, duration_ms: 12 },
      { tool: "grep", intent: "Finding the settle call", ok: true, duration_ms: 9 },
      { tool: "shell", ok: false, duration_ms: 8 },
      { tool: "read_file", ok: true, duration_ms: 4 },
      { tool: "grep", ok: true, duration_ms: 3 },
      { tool: "read_file", ok: true, duration_ms: 2 },
      { tool: "grep", ok: true, duration_ms: 1 },
      { tool: "shell", ok: true, duration_ms: 6 },
      { tool: "read_file", ok: true, duration_ms: 5 },
      { tool: "grep", ok: true, duration_ms: 7 },
    ],
    llm_calls: [
      { actual_route: "openai/gpt-mini", status: "ok", total_tokens: 195, duration_ms: 25 },
      { intent: "Checking the patch", status: "error", duration_ms: 30 },
    ],
    agent_calls: [{ delegate_id: "dlg_1", agent_type: "reviewer", status: "completed", duration_ms: 900 }],
  },
};

test("summarizes a run_code step with its stated intent and decoded counts", () => {
  const d = toolRendererFor("run_code");
  expect(
    d.summary({
      id: "item_1",
      turnId: "turn_1",
      type: "commandExecution",
      text: "",
      toolName: "run_code",
      description: "Inspect the settle path",
      raw: CODE_CALL,
    }),
  ).toBe("Ran code: Inspect the settle path · 10 tools (1 failed), 2 sub-LM calls (1 failed), 1 agent");
});

test("reads a running code step's phase from the shared progress form and a settled step's from the summary form", () => {
  const summary = toolRendererFor("run_code").summary;
  const item: ItemModel = {
    id: "item_1",
    turnId: "turn_1",
    type: "commandExecution",
    text: "",
    toolName: "run_code",
    description: "Inspect the settle path",
    raw: CODE_CALL,
    status: "inProgress",
  };
  expect(summary(item)).toBe(toolStepProgress(item));
  expect(summary({ ...item, status: "completed" })).toBe(toolStepSummary(item));
});

test("draws the source behind its own disclosure and the counts above it", () => {
  const Body = toolRendererFor("run_code").body!;
  render(
    <Body
      item={{
        id: "item_1",
        turnId: "turn_1",
        type: "commandExecution",
        text: "",
        toolName: "run_code",
        argumentsJSON: JSON.stringify({ code: SOURCE_SENTINEL }),
        output: OUTPUT_SENTINEL,
        raw: CODE_CALL,
      }}
      live={false}
    />,
  );

  const meta = screen.getByTestId("run-code-meta");
  // Counts and duration are two segments, separated by the shared meta rule.
  expect(meta.querySelectorAll("[data-separator]")).toHaveLength(1);

  // The source waits behind its disclosure; opening it paints the source.
  expect(screen.queryByText(SOURCE_SENTINEL)).toBeNull();
  const source = screen.getByTestId("run-code-source");
  fireEvent.click(source.querySelector("summary")!);
  expect(screen.getByText(SOURCE_SENTINEL)).toBeTruthy();
});

test("collapses nested activity past eight calls and reveals the rest on request", () => {
  const Body = toolRendererFor("run_code").body!;
  render(
    <Body
      item={{
        id: "item_1",
        turnId: "turn_1",
        type: "commandExecution",
        text: "",
        toolName: "run_code",
        output: OUTPUT_SENTINEL,
        raw: CODE_CALL,
      }}
      live={false}
    />,
  );

  expect(screen.getAllByTestId("run-code-call")).toHaveLength(8);
  expect(screen.getAllByTestId("run-code-call")[2]!.getAttribute("data-status")).toBe("failed");
  const more = screen.getByTestId("run-code-more");
  fireEvent.click(more.querySelector("summary")!);
  expect(screen.getAllByTestId("run-code-call")).toHaveLength(13);
});

test("bounds the settled output preview to its last TOOL_BODY_MAX_CHARS", () => {
  const Body = toolRendererFor("run_code").body!;
  const output = `HEAD-${"x".repeat(TOOL_BODY_MAX_CHARS)}-MIDDLE-SENTINEL-${"y".repeat(TOOL_BODY_MAX_CHARS)}-TAIL-SENTINEL`;
  render(
    <Body
      item={{
        id: "item_1",
        turnId: "turn_1",
        type: "commandExecution",
        text: "",
        toolName: "run_code",
        output,
        raw: CODE_CALL,
      }}
      live={false}
    />,
  );
  const clipped = screen.getByTestId("run-code-output").textContent ?? "";
  expect(clipped).toContain("TAIL-SENTINEL");
  expect(clipped).not.toContain("HEAD-");
  expect(clipped).not.toContain("MIDDLE-SENTINEL");
});

test("shows the newest output while live and the settled tail, with the full text copyable", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
  const Body = toolRendererFor("run_code").body!;
  const output = `HEAD-${"x".repeat(TOOL_BODY_MAX_CHARS)}-TAIL-SENTINEL`;
  const item: ItemModel = {
    id: "item_1",
    turnId: "turn_1",
    type: "commandExecution",
    text: "",
    toolName: "run_code",
    output,
    raw: CODE_CALL,
  };
  const { rerender } = render(<Body item={item} live />);
  const liveText = screen.getByTestId("run-code-output").textContent ?? "";
  expect(liveText).toContain("TAIL-SENTINEL");
  expect(liveText).not.toContain("HEAD-");

  rerender(<Body item={item} live={false} />);
  const settledText = screen.getByTestId("run-code-output").textContent ?? "";
  // The runner appends the cell's return value after streamed logs, so the
  // settled preview keeps the tail too.
  expect(settledText).toContain("TAIL-SENTINEL");
  expect(settledText).not.toContain("HEAD-");

  fireEvent.click(screen.getByLabelText("Copy output"));
  await waitFor(() => expect(writeText).toHaveBeenCalledWith(output));
});

test("mounts every line of a bounded settled output instead of folding the first hundred", () => {
  const Body = toolRendererFor("run_code").body!;
  const lines = Array.from({ length: 150 }, (_, index) => `LINE-${String(index).padStart(3, "0")}`);
  const output = lines.join("\n");
  expect(output.length).toBeLessThan(TOOL_BODY_MAX_CHARS);
  render(
    <Body
      item={{
        id: "item_1",
        turnId: "turn_1",
        type: "commandExecution",
        text: "",
        toolName: "run_code",
        output,
      }}
      live={false}
    />,
  );
  const text = screen.getByTestId("run-code-output").textContent ?? "";
  expect(text).toContain("LINE-000");
  expect(text).toContain("LINE-149");
});

test("renders source and output for a run_code item from before code-call evidence", () => {
  const Body = toolRendererFor("run_code").body!;
  render(
    <Body
      item={{
        id: "item_1",
        turnId: "turn_1",
        type: "commandExecution",
        text: "",
        toolName: "run_code",
        argumentsJSON: JSON.stringify({ code: SOURCE_SENTINEL }),
        output: OUTPUT_SENTINEL,
      }}
      live={false}
    />,
  );
  // No evidence means no counts row at all, not a row of empty counts.
  expect(screen.queryByTestId("run-code-meta")).toBeNull();
  const source = screen.getByTestId("run-code-source");
  fireEvent.click(source.querySelector("summary")!);
  expect(screen.getByText(SOURCE_SENTINEL)).toBeTruthy();
  expect(screen.getByText(OUTPUT_SENTINEL)).toBeTruthy();
});

test("offers a body for an outlined run_code row whose body still must be fetched", () => {
  const hasBody = toolRendererFor("run_code").hasBody;
  expect(
    hasBody?.({
      id: "item_outline",
      turnId: "turn_1",
      type: "commandExecution",
      text: "",
      toolName: "run_code",
      bodyOmitted: true,
    }),
  ).toBe(true);
  // A fully loaded row with no source, evidence or output has nothing to open.
  expect(
    hasBody?.({
      id: "item_empty",
      turnId: "turn_1",
      type: "commandExecution",
      text: "",
      toolName: "run_code",
    }),
  ).toBe(false);
});

test("offers its source, output and nested activity to session Find", () => {
  const item: ItemModel = {
    id: "item_1",
    turnId: "turn_1",
    type: "commandExecution",
    text: "",
    toolName: "run_code",
    status: "completed",
    argumentsJSON: JSON.stringify({ code: SOURCE_SENTINEL }),
    output: OUTPUT_SENTINEL,
    raw: CODE_CALL,
  };
  const texts = toolCallTexts(item);
  expect(texts).not.toBeNull();
  // The source waits behind a closed disclosure; Find still lands on it.
  expect(texts!.body).toContain(SOURCE_SENTINEL);
  expect(texts!.body).toContain(OUTPUT_SENTINEL);
  // Nested rows fold past the eighth but stay searchable.
  expect(texts!.body).toContain("Finding the settle call");
  expect(texts!.body).toContain("Checking the patch");
});

test("searches the whole retained source and output while mounting only their previews", () => {
  const sourceHead = "sourceHeadVisible";
  const sourceTail = "sourceTailBeyondPreview";
  const outputHead = "outputHeadBeyondPreview";
  const outputTail = "outputTailVisible";
  const item: ItemModel = {
    id: "item_long",
    turnId: "turn_1",
    type: "commandExecution",
    text: "",
    toolName: "run_code",
    status: "completed",
    argumentsJSON: JSON.stringify({ code: `${sourceHead}\n${"s".repeat(TOOL_BODY_MAX_CHARS)}\n${sourceTail}` }),
    output: `${outputHead}\n${"o".repeat(TOOL_BODY_MAX_CHARS)}\n${outputTail}`,
  };
  const texts = toolCallTexts(item);
  expect(texts).not.toBeNull();
  const searchable = texts!.body.join("\n");
  expect(searchable).toContain(sourceHead);
  expect(searchable).toContain(sourceTail);
  expect(searchable).toContain(outputHead);
  expect(searchable).toContain(outputTail);
  // The mounted subset matches the rendered clips: the source head and the
  // output tail. A hit beyond them keeps the excerpt path.
  const mounted = (texts!.visibleBody ?? []).join("\n");
  expect(mounted).toContain(sourceHead);
  expect(mounted).toContain(outputTail);
  expect(mounted).not.toContain(sourceTail);
  expect(mounted).not.toContain(outputHead);
});

test("Find opens the closed source disclosure on the words it counts", () => {
  const Body = toolRendererFor("run_code").body!;
  const item: ItemModel = {
    id: "item_reveal_source",
    turnId: "turn_1",
    type: "commandExecution",
    text: "",
    toolName: "run_code",
    argumentsJSON: JSON.stringify({ code: SOURCE_SENTINEL }),
    output: OUTPUT_SENTINEL,
    raw: CODE_CALL,
  };
  render(<Body item={item} live={false} disclosureScope="find-reveal-test" />);
  expect(screen.queryByText(SOURCE_SENTINEL)).toBeNull();
  act(() => revealForFind("find-reveal-test", item.id, findNeedle("sourceSentinel")));
  expect(screen.getByText(SOURCE_SENTINEL)).toBeTruthy();
});

test("Find opens the folded tail of nested activity on a hidden row's words", () => {
  const Body = toolRendererFor("run_code").body!;
  const item: ItemModel = {
    id: "item_reveal_calls",
    turnId: "turn_1",
    type: "commandExecution",
    text: "",
    toolName: "run_code",
    output: OUTPUT_SENTINEL,
    raw: CODE_CALL,
  };
  render(<Body item={item} live={false} disclosureScope="find-reveal-test" />);
  expect(screen.getAllByTestId("run-code-call")).toHaveLength(8);
  act(() => revealForFind("find-reveal-test", item.id, findNeedle("Checking the patch")));
  expect(screen.getAllByTestId("run-code-call")).toHaveLength(13);
});
