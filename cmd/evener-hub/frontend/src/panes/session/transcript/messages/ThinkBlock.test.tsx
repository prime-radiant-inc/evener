import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import type { ItemModel, TurnModel } from "@evener/appwire-client";
import { makeTranscriptDisplayConfig } from "@evener/appwire-client";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import type { ReactElement } from "react";
import { afterEach, expect, test } from "vitest";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import { resetDisclosureStoreForTests } from "../../../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../../../widgets/internal/requireClass";
import loaderStyles from "../../../../widgets/loader/loader.module.css";
import rawStreamingStyles from "../streamingtext.module.css";
import { TurnBlock } from "../TurnBlockTestUtils";
import { itemRendererFor } from "../types";
import { ThinkBlock } from "./ThinkBlock";
import rawThinkStyles from "./thinkblock.module.css";

const STREAMING_LIVE = requireClass(rawStreamingStyles.live, "streamingtext.module.css", "live");

afterEach(() => {
  cleanup();
  resetDisclosureStoreForTests();
});

function thinkCss(): string {
  const path = join(dirname(fileURLToPath(import.meta.url)), "thinkblock.module.css");
  return readFileSync(path, "utf8").replace(/\/\*[\s\S]*?\*\//g, "");
}

const turn: TurnModel = { id: "turn_1", status: "inProgress", items: [] };

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "reasoning", text: "", ...overrides };
}

// At activity level (the default config when no provider is used),
// expandByDefault is now true — the settled disclosure auto-expands. Tests
// that need a collapsed-by-default disclosure use a tools-level config where
// expandByDefault is false.
const toolsConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });

// The block's live flag: what the "Thinking…" eyebrow tells a reader.
function thinkBlockLive(): string | undefined {
  return screen.getByTestId("think-block").dataset.live;
}

// The settled summary's parts: the measured duration and the preview line,
// each undefined when the summary leaves it out.
function thoughtSummaryParts(root: ParentNode = document): { durationMs?: string; preview?: string } {
  const summary = root.querySelector('[data-testid="think-block"] summary');
  if (!summary) throw new Error("Missing settled thought summary");
  return {
    durationMs: summary.querySelector<HTMLElement>("[data-duration-ms]")?.dataset.durationMs,
    preview: summary.querySelector('[data-slot="preview"]')?.textContent ?? undefined,
  };
}

function renderTools(node: ReactElement) {
  return render(
    <TranscriptRenderProvider config={toolsConfig} surface="readOnly" disclosureScope="tb:tools">
      {node}
    </TranscriptRenderProvider>,
  );
}

function renderTurnTools(node: ReactElement) {
  return render(
    <TranscriptRenderProvider config={toolsConfig} surface="readOnly" disclosureScope="tb:turn">
      {node}
    </TranscriptRenderProvider>,
  );
}

// The full preset: reasoning on and thinking disclosures open by default, so
// body-structure tests see the trace without clicking. Tests must pin their
// own config rather than rely on the ambient default context's stance.
const fullConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "full" });

function renderFull(node: ReactElement) {
  return render(
    <TranscriptRenderProvider config={fullConfig} surface="readOnly" disclosureScope="tb:full">
      {node}
    </TranscriptRenderProvider>,
  );
}

test('self-registers under the wire\'s reasoning item type ("reasoning")', () => {
  expect(itemRendererFor("reasoning")).toBe(ThinkBlock);
});

test("is memoized: the comparator ignores turn identity but tracks the current-thought flip", () => {
  expect(ThinkBlock.$$typeof).toBe(Symbol.for("react.memo"));
  const compare = (ThinkBlock as unknown as { compare: (a: unknown, b: unknown) => boolean }).compare;
  const think = item({ id: "cmp_think", status: "inProgress", reasoningSummaries: [["x"]] });
  const later: ItemModel = { id: "cmp_later", turnId: "turn_1", type: "agentMessage", text: "", status: "inProgress" };
  const base = { item: think, turn: { ...turn, items: [think] }, live: true };
  // A fresh turn object with the thought still the tail: no re-render - the
  // whole point of ignoring turn identity on unrelated deltas survives.
  expect(compare(base, { ...base, turn: { ...turn, items: [think] } })).toBe(true);
  // A later item lands: the current-thought flip MUST re-render, or the
  // superseded thought would stay open in its draft state forever (the wire
  // never completes a reasoning item mid-turn).
  expect(compare(base, { ...base, turn: { ...turn, items: [think, later] } })).toBe(false);
  // A compact trace row's turn completes while the stale in-progress item is
  // still the tail: the live/settled bit flips, and without this comparison
  // the pulsing loader would keep pulsing on a finished turn.
  const compactBase = { item: think, turn: { ...turn, items: [think] }, live: true, contentFree: true };
  expect(compare(compactBase, { ...compactBase, turn: { ...turn, items: [think], status: "completed" } })).toBe(false);
  // The disclosure keys by the round display key when the projector provides
  // one, so the row must re-render when that key changes.
  expect(compare(base, { ...base, displayKey: "round:r1:reasoning" })).toBe(false);
  expect(compare({ ...base, displayKey: "round:r1:reasoning" }, { ...base, displayKey: "round:r1:reasoning" })).toBe(
    true,
  );
});

test("the reader's open state keys by the round display key, surviving the recorded item's new id", () => {
  const streaming = item({ id: "stream:r1/0:reasoning", status: "inProgress", reasoningSummaries: [["kept open"]] });
  const view = renderTools(
    <ThinkBlock
      item={streaming}
      turn={{ ...turn, status: "inProgress", items: [streaming] }}
      live={true}
      contentFree={true}
      displayKey="round:r1:reasoning"
    />,
  );
  const details = screen.getByRole("group") as HTMLDetailsElement;
  fireEvent.click(details.querySelector("summary")!);
  expect((screen.getByRole("group") as HTMLDetailsElement).open).toBe(true);
  // The round records: a fresh item id, the same round display key. The
  // disclosure id is unchanged, so the reader's open choice survives.
  const recorded = item({ id: "item_reasoning_1_0", status: "completed", reasoningSummaries: [["kept open"]] });
  view.rerender(
    <TranscriptRenderProvider config={toolsConfig} surface="readOnly" disclosureScope="tb:tools">
      <ThinkBlock
        item={recorded}
        turn={{ ...turn, status: "completed", items: [recorded] }}
        live={false}
        contentFree={true}
        displayKey="round:r1:reasoning"
      />
    </TranscriptRenderProvider>,
  );
  expect((screen.getByRole("group") as HTMLDetailsElement).open).toBe(true);
});

// --- live: open, Markdown, "Thinking…" ---------------------------------------

test("live shows a Thinking label and renders the reasoning text open (not collapsed)", () => {
  render(
    <ThinkBlock item={item({ reasoningSummaries: [["thinking about ", "the problem"]] })} turn={turn} live={true} />,
  );
  expect(thinkBlockLive()).toBe("true");
  expect(screen.getByTestId("think-block-live-body").textContent?.trim()).toBe("thinking about the problem");
  // Open while live: no collapsed <details> present at all.
  expect(document.querySelector("details")).toBeNull();
});

// --- content-free: the compact thinking row ----------------------------------
// While the reasoning content flag is off, every thinking row is a compact
// trace row: the loader placeholder grammar in the DISCLOSURE summary, the
// thought text only inside the unfoldable body. Chat omits these entries in
// the shared projector.

test("contentFree renders only the Loader placeholder and an approximate token count, never the thought text", () => {
  const live = item({ reasoningSummaries: [["abcdefghijklmnop"]] });
  render(<ThinkBlock item={live} turn={{ ...turn, items: [live] }} live={true} contentFree={true} />);
  expect(thinkBlockLive()).toBe("true");
  // 16 characters -> characters/4 -> 4, marked approximate.
  expect(screen.getByTestId("think-block").dataset.estimatedTokens).toBe("4");
  expect(screen.getByTestId("loader-grid")).toBeTruthy();
  // The trace is unfoldable, but the closed summary renders no thought text.
  const details = screen.getByRole("group") as HTMLDetailsElement;
  expect(details.open).toBe(false);
  expect(screen.queryByTestId("think-block-live-body")).toBeNull();
  expect(screen.queryByText("abcdefghijklmnop")).toBeNull();
});

test("contentFree with no chunks yet shows the label alone, never a fabricated token count", () => {
  const live = item({ reasoningSummaries: [] });
  render(<ThinkBlock item={live} turn={{ ...turn, items: [live] }} live={true} contentFree={true} />);
  expect(thinkBlockLive()).toBe("true");
  expect(screen.getByTestId("think-block").dataset.estimatedTokens).toBeUndefined();
});

test("a settled compact thought is a collapsed disclosure whose summary is its token estimate, and unfolding reveals the body", () => {
  renderTools(
    <ThinkBlock
      item={item({ id: "compact_settled", status: "completed", reasoningSummaries: [["the full reasoning text"]] })}
      turn={turn}
      live={false}
      contentFree={true}
    />,
  );
  const details = screen.getByRole("group") as HTMLDetailsElement;
  expect(details.open).toBe(false);
  // 22 characters -> characters/4 -> 6, marked approximate.
  expect(screen.getByTestId("think-block").dataset.estimatedTokens).toBe("6");
  expect(screen.queryByText("the full reasoning text")).toBeNull();
  fireEvent.click(details.querySelector("summary")!);
  expect(details.open).toBe(true);
  expect(screen.getByText("the full reasoning text")).toBeTruthy();
});

test("a settled compact thought shares the live row's railed icon and summary text grammar", () => {
  renderTools(
    <ThinkBlock
      item={item({ id: "compact_aligned", status: "completed", reasoningSummaries: [["aligned reasoning"]] })}
      turn={turn}
      live={false}
      contentFree={true}
    />,
  );
  const icon = screen.getByTestId("think-block-icon");
  expect(icon.getAttribute("aria-hidden")).toBe("true");
  expect(icon.className).toContain(rawThinkStyles.icon);
  const row = icon.parentElement;
  // The test CSS-modules stub does not expand `composes`; the following
  // declaration test pins the shared label/text recipes these classes compose.
  expect(row?.className).toContain(rawThinkStyles.compactSummary);
  expect(row?.lastElementChild?.className).toContain(rawThinkStyles.summaryText);
});

test("compact summaries reuse the railed label and UI type while keeping the measured item padding", () => {
  const css = thinkCss();
  const row = /\.compactSummary\s*\{([^}]*)\}/.exec(css);
  expect(row).not.toBeNull();
  expect(row![1]).toContain("composes: label");
  expect(row![1]).toContain("font-size: var(--font-size-ui)");
  const shared = /\.compactSummary\s*,\s*\.compactLiveSummary\s*\{([^}]*)\}/.exec(css);
  expect(shared).not.toBeNull();
  expect(shared![1]).toContain("line-height: var(--line-height-title)");
  // The block's 4px plus Disclosure's 4px summary padding total the intent
  // row's 8px rhythm-item inset. Keep both halves intact.
  const block = /\.block\s*\{([^}]*)\}/.exec(css);
  expect(block).not.toBeNull();
  expect(block![1]).toContain("padding: var(--space-1) 0");
});

test("the compact disclosure opens by default when thinking-open-by-default is on", () => {
  const thinkingOpenConfig = makeTranscriptDisplayConfig({
    kind: "custom",
    toolIntent: true,
    toolCalls: true,
    reasoning: false,
    expandByDefault: false,
    thinkingOpenByDefault: true,
  });
  render(
    <TranscriptRenderProvider config={thinkingOpenConfig} surface="readOnly" disclosureScope="tb:open">
      <ThinkBlock
        item={item({ id: "compact_open_default", status: "completed", reasoningSummaries: [["inner reasoning"]] })}
        turn={turn}
        live={false}
        contentFree={true}
      />
    </TranscriptRenderProvider>,
  );
  const details = screen.getByRole("group") as HTMLDetailsElement;
  expect(details.open).toBe(true);
  expect(screen.getByText("inner reasoning")).toBeTruthy();
});

test("an explicit reader choice on a compact row beats the config default and survives a re-render", () => {
  const thinkingOpenConfig = makeTranscriptDisplayConfig({
    kind: "custom",
    toolIntent: true,
    toolCalls: true,
    reasoning: false,
    expandByDefault: false,
    thinkingOpenByDefault: true,
  });
  const thought = item({ id: "compact_choice", status: "completed", reasoningSummaries: [["deliberately hidden"]] });
  const view = render(
    <TranscriptRenderProvider config={thinkingOpenConfig} surface="readOnly" disclosureScope="tb:choice">
      <ThinkBlock item={thought} turn={turn} live={false} contentFree={true} />
    </TranscriptRenderProvider>,
  );
  const details = screen.getByRole("group") as HTMLDetailsElement;
  expect(details.open).toBe(true);
  fireEvent.click(details.querySelector("summary")!);
  expect((screen.getByRole("group") as HTMLDetailsElement).open).toBe(false);
  view.rerender(
    <TranscriptRenderProvider config={thinkingOpenConfig} surface="readOnly" disclosureScope="tb:choice">
      <ThinkBlock
        item={{ ...thought, reasoningSummaries: [["deliberately hidden", " more"]] }}
        turn={turn}
        live={false}
        contentFree={true}
      />
    </TranscriptRenderProvider>,
  );
  expect((screen.getByRole("group") as HTMLDetailsElement).open).toBe(false);
});

test("a live compact thought streams its body inside the disclosure once opened, and collapses back on click", () => {
  const live = item({ id: "compact_live", status: "inProgress", reasoningSummaries: [["streaming thought text"]] });
  renderTools(<ThinkBlock item={live} turn={{ ...turn, items: [live] }} live={true} contentFree={true} />);
  const details = screen.getByRole("group") as HTMLDetailsElement;
  expect(details.open).toBe(false);
  expect(screen.queryByTestId("think-block-live-body")).toBeNull();
  fireEvent.click(details.querySelector("summary")!);
  expect((screen.getByRole("group") as HTMLDetailsElement).open).toBe(true);
  expect(screen.getByTestId("think-block-live-body").textContent).toContain("streaming thought text");
  fireEvent.click(document.querySelector("summary")!);
  expect((screen.getByRole("group") as HTMLDetailsElement).open).toBe(false);
  expect(screen.queryByTestId("think-block-live-body")).toBeNull();
});

// The live and settled rows pull their bulb glyph into the icon rail via the
// .label/.summary gutter pull (thinkblock.module.css); the content-free row's
// status glyph is the Loader grid, so it reaches the same seat through the
// Loader's rail variant. Asserted as the variant class on the row's one
// role="status" element (the Loader root) - the same module-class technique
// the streaming assertions above use.
test("contentFree seats its status glyph in the icon rail like the live and settled rows seat theirs", () => {
  const live = item({ reasoningSummaries: [["abcdefghijklmnop"]] });
  render(<ThinkBlock item={live} turn={{ ...turn, items: [live] }} live={true} contentFree={true} />);
  expect(screen.getByRole("status").className).toContain(loaderStyles.rail);
});

// --- redacted: critical reasoning on a broken turn ----------------------------
// The neutral label stays the collapsed summary; the thought itself is behind
// the unfold (ruling 2026-11-01: a broken turn may show its thought on
// demand - the old never-show stance is reversed).

test("redacted keeps the projector's summary as the collapsed label and unfolds to the thought", () => {
  renderTools(
    <ThinkBlock
      item={item({ id: "redacted_failed", status: "failed", reasoningSummaries: [["the failure reasoning"]] })}
      turn={turn}
      live={false}
      redacted={true}
      projectedSummary="Thought failed"
    />,
  );
  const details = screen.getByRole("group") as HTMLDetailsElement;
  expect(details.open).toBe(false);
  expect(screen.getByTestId("think-block-redacted").textContent).toContain("Thought failed");
  expect(screen.getByTestId("think-block-icon").className).toContain(rawThinkStyles.icon);
  expect(screen.queryByText("the failure reasoning")).toBeNull();
  fireEvent.click(details.querySelector("summary")!);
  expect((screen.getByRole("group") as HTMLDetailsElement).open).toBe(true);
  expect(screen.getByText("the failure reasoning")).toBeTruthy();
});

test("redacted keeps a disclosure for an outlined thought whose body is omitted", () => {
  renderTools(
    <ThinkBlock
      item={item({
        id: "redacted_outlined",
        status: "failed",
        text: "",
        reasoningSummaries: [],
        bodyOmitted: true,
      })}
      turn={turn}
      live={false}
      redacted={true}
      projectedSummary="Thought failed"
    />,
  );
  const details = screen.getByRole("group") as HTMLDetailsElement;
  expect(details.open).toBe(false);
  expect(screen.getByTestId("think-block-redacted").textContent).toContain("Thought failed");
  fireEvent.click(details.querySelector("summary")!);
  expect(details.open).toBe(true);
  expect(screen.getByTestId("think-block-hydrating")).toBeTruthy();
});

test("redacted rows open with the thinking switch like every other thinking disclosure", () => {
  const thinkingOpenConfig = makeTranscriptDisplayConfig({
    kind: "custom",
    toolIntent: true,
    toolCalls: true,
    reasoning: false,
    expandByDefault: false,
    thinkingOpenByDefault: true,
  });
  render(
    <TranscriptRenderProvider config={thinkingOpenConfig} surface="readOnly" disclosureScope="tb:redacted">
      <ThinkBlock
        item={item({ id: "redacted_open", status: "failed", reasoningSummaries: [["the failure reasoning"]] })}
        turn={turn}
        live={false}
        redacted={true}
        projectedSummary="Thought not shown"
      />
    </TranscriptRenderProvider>,
  );
  const details = screen.getByRole("group") as HTMLDetailsElement;
  // The neutral label stays the summary; the switch opens the body.
  expect(screen.getByTestId("think-block-redacted").textContent).toContain("Thought not shown");
  expect(details.open).toBe(true);
  expect(screen.getByText("the failure reasoning")).toBeTruthy();
  // The reader's explicit close still beats the switch.
  fireEvent.click(details.querySelector("summary")!);
  expect((screen.getByRole("group") as HTMLDetailsElement).open).toBe(false);
});

// Jesse's review call: a blinking caret inside a read-only reasoning view
// reads as an edit cursor. Liveness is carried by the "Thinking…" eyebrow
// and the visibly growing text, so the live view mounts no StreamingText at
// all - the caret glyph cannot appear. (Agent prose keeps the caret - it is
// the design system's reserved streaming cue THERE.)
test("live streaming shows NO blinking caret", () => {
  const { container } = render(
    <ThinkBlock item={item({ reasoningSummaries: [["streaming"]] })} turn={turn} live={true} />,
  );
  expect(screen.queryByTestId("streaming-text")).toBeNull();
  expect(container.querySelector(`.${STREAMING_LIVE}`)).toBeNull();
});

// The layout contract behind the second review pass: both the live view and
// the expanded settled view are stacked rows (eyebrow/label line, then a
// full-width body), never a label-beside-body column that squeezes the
// thought into a narrow offset strip.
test("live stacks the label above the streaming body - no flex gutter", () => {
  expect(thinkCss()).not.toMatch(/\.live\s*\{[^}]*display:\s*flex/);
});

// --- the kind icon: the thought row leads with the lightbulb ----------------
// Jesse's review call: "thinking should also have an icon" - the same
// leading-icon grammar the tool rows use (widgets/toolicon).

test("the live eyebrow leads with the thought icon, decorative only", () => {
  render(<ThinkBlock item={item({ reasoningSummaries: [["streaming"]] })} turn={turn} live={true} />);
  const icon = screen.getByTestId("think-block-icon");
  expect(icon.getAttribute("aria-hidden")).toBe("true");
  expect(icon.querySelector("svg")).not.toBeNull();
});

test("the settled summary leads with the thought icon, ahead of the label text", () => {
  render(<ThinkBlock item={item({ reasoningSummaries: [["done thinking"]] })} turn={turn} live={false} />);
  const summary = document.querySelector("summary");
  const icon = screen.getByTestId("think-block-icon");
  expect(summary?.contains(icon)).toBe(true);
  expect(summary?.firstElementChild?.firstElementChild).toBe(icon);
});

test("the thought icon is a centred flex-none glyph (baseline alignment would seat it on its bottom edge)", () => {
  const css = thinkCss();
  const rule = /\.icon\s*\{([^}]*)\}/.exec(css);
  expect(rule).not.toBeNull();
  expect(rule![1]).toContain("flex: none");
  expect(rule![1]).toContain("align-self: center");
});

test("live and settled thought icons both seat in the speaker-avatar rail column on desktop", () => {
  const css = thinkCss();
  const rule = /\.icon\s*\{([^}]*)\}/.exec(css);
  expect(rule).not.toBeNull();
  expect(rule![1]).toContain("opacity: 0.5");
  expect(rule![1]).toContain("width: var(--speaker-avatar-size)");
  expect(rule![1]).toContain("margin-right: var(--speaker-gap)");
  expect(rule![1]).not.toContain("margin-left: calc(-1 * var(--speaker-gutter))");
  const mediaRule = /@media \(min-width: 700px\) \{\s*\.label\s*\{([^}]*)\}/.exec(css);
  expect(mediaRule).not.toBeNull();
  expect(mediaRule![1]).toContain("margin-left: calc(-1 * var(--speaker-gutter))");
  const summaryIconRule = /\.summaryIcon\s*\{([^}]*)\}/.exec(css);
  expect(summaryIconRule).not.toBeNull();
  expect(summaryIconRule![1]).toContain('composes: seat from "../../../../styles/railseat.module.css"');
  expect(summaryIconRule![1]).toContain('composes: ambient from "../../../../styles/railseat.module.css"');
  expect(summaryIconRule![1]).toContain('composes: gutterPull from "../../../../styles/railseat.module.css"');
});

test("an expanded thought renders as a full-width row below its summary - no column chrome", () => {
  const css = thinkCss();
  // No [open] flex row squeezing the body beside the label...
  expect(css).not.toMatch(/\.details\[open\]\s*\{[^}]*display:\s*flex/);
  // ...and no left border/inset making the body an offset column.
  const body = /\.body\s*\{([^}]*)\}/.exec(css);
  expect(body).not.toBeNull();
  expect(body![1]).not.toContain("border-left");
  expect(body![1]).not.toContain("padding-left");
});

// jsdom does not evaluate CSS cascade, so the live quiet-ink contract is
// checked at the stylesheet boundary: the live body overrides the Markdown
// widget's --markdown-ink hook with the same --ink-mid the settled body uses
// (see .body in thinkblock.module.css), so a thought reads quieter than agent
// prose in BOTH states.
test("ThinkBlock quiets the live markdown body through the Markdown widget's ink hook", () => {
  const css = thinkCss();
  const liveBody = /\.liveBody\s*\{([^}]*)\}/.exec(css);
  expect(liveBody).not.toBeNull();
  expect(liveBody![1]).toContain("--markdown-ink: var(--ink-mid);");
  const body = /\.body\s*\{([^}]*)\}/.exec(css);
  expect(body).not.toBeNull();
  expect(body![1]).toContain("--markdown-ink: var(--ink-mid);");
});

test("live with zero chunks so far still shows the open Thinking label (a reasoning item exists the instant it starts)", () => {
  render(<ThinkBlock item={item({ reasoningSummaries: undefined })} turn={turn} live={true} />);
  expect(thinkBlockLive()).toBe("true");
});

test("live joins every summaryIndex into ONE markdown document, blank-line separated so each stays its own block", () => {
  render(
    <ThinkBlock
      item={item({
        reasoningSummaries: [["first ", "thought"], ["# second thought"]],
      })}
      turn={turn}
      live={true}
    />,
  );
  const body = screen.getByTestId("think-block-live-body");
  // Blank-line joined: the second index is parsed as its own block-level
  // token, not swallowed into the first index's paragraph - the same source
  // shape the settled body renders.
  expect(body.querySelector("p")?.textContent).toBe("first thought");
  expect(screen.getByRole("heading", { level: 1, name: "second thought" })).toBeTruthy();
});

test("live incremental growth on one summaryIndex does not disturb another index's already-rendered text", () => {
  const { rerender } = render(
    <ThinkBlock item={item({ reasoningSummaries: [["a"], ["x"]] })} turn={turn} live={true} />,
  );
  let paragraphs = screen.getByTestId("think-block-live-body").querySelectorAll("p");
  expect(Array.from(paragraphs).map((p) => p.textContent)).toEqual(["a", "x"]);

  // A delta lands on the EARLIER index after the LATER index already
  // started - the interleaving case. The live view re-parses the whole
  // document per render (no append-only DOM contract), so the later index's
  // rendered text is recomputed, never corrupted.
  rerender(<ThinkBlock item={item({ reasoningSummaries: [["a", "b"], ["x"]] })} turn={turn} live={true} />);
  paragraphs = screen.getByTestId("think-block-live-body").querySelectorAll("p");
  expect(Array.from(paragraphs).map((p) => p.textContent)).toEqual(["ab", "x"]);
});

test("live skips a zero-chunk summaryIndex (no empty-paragraph gap) until it gets content", () => {
  const { rerender } = render(
    <ThinkBlock item={item({ reasoningSummaries: [[], ["second"]] })} turn={turn} live={true} />,
  );
  const body = screen.getByTestId("think-block-live-body");
  expect(body.querySelectorAll("p")).toHaveLength(1);
  expect(body.textContent?.trim()).toBe("second");

  rerender(<ThinkBlock item={item({ reasoningSummaries: [["first"], ["second"]] })} turn={turn} live={true} />);
  expect(body.querySelectorAll("p")).toHaveLength(2);
  expect(Array.from(body.querySelectorAll("p")).map((p) => p.textContent)).toEqual(["first", "second"]);
});

// --- superseded live thoughts settle --------------------------------------
// The wire never emits item/completed for a reasoning item (TurnBlock's
// isItemLive comment defers the per-type nuance to this renderer): once
// anything later starts in the turn, the thought is no longer the current
// activity, and with the live view now CAPPED, leaving it live would hide
// the head of the thought for the rest of the turn. Tail position - not
// wire status - is what "still thinking" means.

test("an inProgress reasoning item that is no longer the turn's tail renders the settled disclosure, with no invented duration", () => {
  const think = item({
    id: "think_superseded",
    status: "inProgress",
    reasoningSummaries: [["done reasoning\n\nfinal line"]],
  });
  const later: ItemModel = {
    id: "msg_after",
    turnId: "turn_1",
    type: "agentMessage",
    text: "answering",
    status: "inProgress",
  };
  renderTools(<ThinkBlock item={think} turn={{ ...turn, items: [think, later] }} live={true} />);
  const summary = document.querySelector("summary");
  expect(thoughtSummaryParts()).toEqual({ durationMs: undefined, preview: "final line" });
  expect(summary?.textContent).not.toMatch(/\d/);
  expect(thinkBlockLive()).toBe("false");
});

test("an inProgress reasoning item that IS the turn's tail stays live", () => {
  const think = item({ id: "think_tail", status: "inProgress", reasoningSummaries: [["still going"]] });
  render(<ThinkBlock item={think} turn={{ ...turn, items: [think] }} live={true} />);
  expect(thinkBlockLive()).toBe("true");
  expect(document.querySelector("details")).toBeNull();
});

test("through TurnBlock: a later item landing in the turn collapses the live thought to its disclosure", () => {
  const think = item({ id: "think_flow", status: "inProgress", reasoningSummaries: [["deep thought line"]] });
  const { rerender } = renderTurnTools(<TurnBlock turn={{ ...turn, items: [think] }} />);
  expect(thinkBlockLive()).toBe("true");

  const later: ItemModel = {
    id: "msg_next",
    turnId: "turn_1",
    type: "agentMessage",
    text: "now answering",
    status: "inProgress",
  };
  rerender(
    <TranscriptRenderProvider config={toolsConfig} surface="readOnly" disclosureScope="tb:turn">
      <TurnBlock turn={{ ...turn, items: [think, later] }} />
    </TranscriptRenderProvider>,
  );
  expect(thinkBlockLive()).toBe("false");
  expect(thoughtSummaryParts()).toEqual({ durationMs: undefined, preview: "deep thought line" });
});

// --- live: open and unbounded while running ---------------------------------
// The whole of an in-flight thought is on screen: it stays OPEN and
// unbounded for as long as it runs (Jesse, bh8h), scrolling with the
// transcript like every other growing item.

// --- the always-italic body ---------------------------------------------------
// A thought's body is italic in BOTH states - in flight and inside the
// settled disclosure (Jesse, 2026-08-03: thinking is always italic) - and
// the ONE exception is content the agent itself marked up as italic: <em>
// inside the body inverts to roman, so deliberate emphasis still stands out
// against the italic field instead of vanishing into it. The collapsed
// summary line is chrome, not thought content, and stays roman.

test("the thinking body is ALWAYS italic - live and settled - never roman-on-settle (declaration-level)", () => {
  const css = thinkCss();
  const liveBody = /\.liveBody\s*\{([^}]*)\}/.exec(css);
  expect(liveBody).not.toBeNull();
  expect(liveBody![1]).toContain("font-style: italic");
  const body = /\.body\s*\{([^}]*)\}/.exec(css);
  expect(body).not.toBeNull();
  expect(body![1]).toContain("font-style: italic");
  // The summary chrome is never italicized.
  expect(css).not.toMatch(/\.summary\s*\{[^}]*font-style/);
});

test("emphasis inside a thinking body inverts to roman - live and settled (declaration-level)", () => {
  const css = thinkCss();
  const rule = /\.(liveBody|body)\s+:where\(em\)\s*,\s*\.(liveBody|body)\s+:where\(em\)\s*\{([^}]*)\}/.exec(css);
  expect(rule).not.toBeNull();
  expect(rule![3]).toContain("font-style: normal");
});

test("an emphasized span inside a settled thought renders as an em element (the CSS inversion's hook)", () => {
  const { container } = renderFull(
    <ThinkBlock item={item({ reasoningSummaries: [["thoughts with *emphasized* words"]] })} turn={turn} live={false} />,
  );
  expect(container.querySelector("em")?.textContent).toBe("emphasized");
});

test("a running thought is not height-bounded - the whole block is readable as it streams", () => {
  const css = thinkCss();
  // Every rule the live subtree wears, checked for a cap of any shape: a
  // max-height, a line clamp, or a clipping box to hide an overflow inside.
  const liveRules = [...css.matchAll(/\.(live|liveBody|liveScroll)\s*\{([^}]*)\}/g)];
  expect(liveRules.length).toBeGreaterThanOrEqual(2);
  for (const [, name, declarations] of liveRules) {
    expect(`.${name} {${declarations}}`).not.toMatch(/max-height|line-clamp|overflow:\s*hidden/);
  }
  // And no element between the italic wrapper and the markdown body to clip it.
  render(<ThinkBlock item={item({ reasoningSummaries: [["first\n", "second"]] })} turn={turn} live={true} />);
  const body = screen.getByTestId("think-block-live-body");
  expect(screen.queryByTestId("think-block-live-scroll")).toBeNull();
  expect(body.querySelector("p")?.closest('[data-testid="think-block-live-body"]')).toBe(body);
  expect(body.textContent).toContain("first");
  expect(body.textContent).toContain("second");
});

test("the live wrapper carries its stylesheet class - the italic actually binds to the DOM", () => {
  render(<ThinkBlock item={item({ reasoningSummaries: [["bound"]] })} turn={turn} live={true} />);
  const body = screen.getByTestId("think-block-live-body");
  expect(body.classList.contains(requireClass(rawThinkStyles.liveBody, "thinkblock.module.css", "liveBody"))).toBe(
    true,
  );
});

test("no fade and no clip flag over the live draft - nothing is cut off to mark", () => {
  const css = thinkCss();
  expect(css).not.toMatch(/data-clipped/);
  expect(css).not.toMatch(/\.liveBody(\[[^\]]*\])?::before/);
  render(<ThinkBlock item={item({ reasoningSummaries: [["plain"]] })} turn={turn} live={true} />);
  expect(screen.getByTestId("think-block-live-body").dataset.clipped).toBeUndefined();
});

// --- settled: duration + final context --------------------------------------

test("settled collapses to a closed details with duration and the final nonblank context line", () => {
  renderTools(
    <ThinkBlock
      item={item({ reasoningSummaries: [["The answer is 42.\nmore reasoning"]] })}
      turn={turn}
      live={false}
    />,
  );
  const details = screen.getByRole("group") as HTMLDetailsElement;
  expect(details.tagName).toBe("DETAILS");
  expect(details.open).toBe(false);
  expect(thoughtSummaryParts()).toEqual({ durationMs: undefined, preview: "more reasoning" });
});

test("opening the disclosure drops the preview from the summary", () => {
  const think = item({
    id: "think_open_preview",
    reasoningSummaries: [["First line of reasoning\n\nsecond paragraph"]],
  });
  renderTools(<ThinkBlock item={think} turn={turn} live={false} />);
  expect(thoughtSummaryParts().preview).toBe("second paragraph");
  fireEvent.click(document.querySelector("summary")!);
  expect(thoughtSummaryParts().preview).toBeUndefined();
});

test("the open disclosure keeps the dot-joined duration label - never the old 'for' phrasing", () => {
  renderTools(
    <ThinkBlock
      item={item({
        id: "think_open_duration",
        reasoningSummaries: [["content"]],
        startedAt: "2026-01-01T00:00:00.000Z",
        completedAt: "2026-01-01T00:00:04.000Z",
      })}
      turn={turn}
      live={false}
    />,
  );
  expect(thoughtSummaryParts()).toEqual({ durationMs: "4000", preview: "content" });
  fireEvent.click(document.querySelector("summary")!);
  expect(thoughtSummaryParts()).toEqual({ durationMs: "4000", preview: undefined });
});

test("a thought that took no measurable time still shows a duration of at least one millisecond", () => {
  renderTools(
    <ThinkBlock
      item={item({
        id: "think_zero_duration",
        reasoningSummaries: [["content"]],
        startedAt: "2026-01-01T00:00:00.000Z",
        completedAt: "2026-01-01T00:00:00.000Z",
      })}
      turn={turn}
      live={false}
    />,
  );
  expect(document.querySelector("[data-duration-ms]")?.textContent).toBe("1ms");
});

// --- the settled thought is a Disclosure ------------------------------------

test("the settled summary opens and closes the thought", () => {
  renderTools(
    <ThinkBlock item={item({ id: "think_toggle", reasoningSummaries: [["deep thought"]] })} turn={turn} live={false} />,
  );
  const details = screen.getByRole("group") as HTMLDetailsElement;
  const summary = details.querySelector("summary");
  expect(details.open).toBe(false);
  fireEvent.click(summary!);
  expect(details.open).toBe(true);
  fireEvent.click(summary!);
  expect(details.open).toBe(false);
});

test("the live eyebrow is not a disclosure - there is nothing to disclose while streaming", () => {
  render(<ThinkBlock item={item({ reasoningSummaries: [["streaming"]] })} turn={turn} live={true} />);
  expect(document.querySelector("summary")).toBeNull();
});

test("the summary text ellipsizes in its own span so the trailing chevron is never pushed out of view", () => {
  const rule = /\.summaryText\s*\{([^}]*)\}/.exec(thinkCss());
  expect(rule).not.toBeNull();
  expect(rule![1]).toContain('composes: truncate from "../../../../styles/text.module.css"');
});

test("the collapsed summary keeps the final context and opening mounts the complete body", () => {
  const { container } = renderTools(
    <ThinkBlock
      item={item({ reasoningSummaries: [["Delegating simple directory inspection task\n\nmore detail"]] })}
      turn={turn}
      live={false}
    />,
  );
  const summary = container.querySelector("summary");
  // The collapsed line previews the fixture's final context, not its first line.
  expect(thoughtSummaryParts(container).preview).toBe("more detail");
  expect(screen.queryByText(/Delegating simple directory inspection task/)).toBeNull();
  fireEvent.click(summary!);
  expect(screen.getByText(/Delegating simple directory inspection task/)).toBeTruthy();
});

test("the plain context removes common Markdown decoration while the expanded body still parses Markdown", () => {
  const { container } = renderTools(
    <ThinkBlock
      item={item({ reasoningSummaries: [["**Delegating simple directory inspection task**"]] })}
      turn={turn}
      live={false}
    />,
  );
  const summary = container.querySelector("summary");
  expect(thoughtSummaryParts(container).preview).toBe("Delegating simple directory inspection task");
  expect(summary?.textContent).not.toMatch(/\*/);
  fireEvent.click(summary!);
  expect(container.querySelector("details > div strong")?.textContent).toBe(
    "Delegating simple directory inspection task",
  );
});

test("a long final context line is honestly truncated in the collapsed summary", () => {
  const longLine = `final context ${"x".repeat(180)}`;
  renderTools(<ThinkBlock item={item({ reasoningSummaries: [[longLine]] })} turn={turn} live={false} />);
  const summary = document.querySelector("summary")?.textContent ?? "";
  expect(summary.endsWith("…")).toBe(true);
  expect(summary).not.toContain(longLine);
});

test("settled body holds the full reasoning text (not just the preview) once expanded", () => {
  render(<ThinkBlock item={item({ reasoningSummaries: [["full reasoning text here"]] })} turn={turn} live={false} />);
  expect(screen.getByText("full reasoning text here")).toBeTruthy();
});

// --- settled: markdown ------------------------------------------------------
// Agents write their reasoning in markdown, so the settled body parses it the
// same way AgentMessageItem parses a settled agent message.

test("settled renders the reasoning through Markdown - a heading token becomes a real heading, not literal source", () => {
  renderFull(
    <ThinkBlock item={item({ reasoningSummaries: [["## The plan\n\nfigure it out"]] })} turn={turn} live={false} />,
  );
  expect(screen.getByRole("heading", { level: 2, name: "The plan" })).toBeTruthy();
  expect(screen.queryByText("## The plan")).toBeNull();
});

test("settled parses lists, emphasis and code spans in reasoning text", () => {
  const { container } = renderFull(
    <ThinkBlock
      item={item({ reasoningSummaries: [["- check `serve.go`\n- then **commit**"]] })}
      turn={turn}
      live={false}
    />,
  );
  expect(Array.from(container.querySelectorAll("li")).map((li) => li.textContent?.trim())).toEqual([
    "check serve.go",
    "then commit",
  ]);
  expect(container.querySelector("code")?.textContent).toBe("serve.go");
  expect(container.querySelector("strong")?.textContent).toBe("commit");
});

test("settled joins every summaryIndex into ONE markdown document, blank-line separated so each stays its own block", () => {
  const { container } = renderFull(
    <ThinkBlock
      item={item({ reasoningSummaries: [["first thought"], ["# second thought"]] })}
      turn={turn}
      live={false}
    />,
  );
  // Blank-line joined: the second index is parsed as its own block-level
  // token, not swallowed into the first index's paragraph.
  expect(container.querySelector("p")?.textContent).toBe("first thought");
  expect(screen.getByRole("heading", { level: 1, name: "second thought" })).toBeTruthy();
});

test("settled does not re-wrap markdown output in any paragraph class of its own (Markdown owns its own block layout)", () => {
  const { container } = renderFull(
    <ThinkBlock item={item({ reasoningSummaries: [["plain thought"]] })} turn={turn} live={false} />,
  );
  const paragraph = container.querySelector("p");
  expect(paragraph?.textContent).toBe("plain thought");
  expect(paragraph?.className).toBe("");
});

// --- live parses markdown too ------------------------------------------------
// Agents write reasoning in markdown; the live view parses it through the
// same Markdown widget as the settled body, from the same joined source, so
// the live-to-settled transition changes chrome (draft italic -> roman
// disclosure), never the document. See ThinkBlock.tsx's top comment for the
// re-parse-per-delta trade-off this accepts.

test("live parses markdown while streaming - a heading token becomes a real heading, not literal source", () => {
  const { container } = render(
    <ThinkBlock item={item({ reasoningSummaries: [["## heading and **bold**"]] })} turn={turn} live={true} />,
  );
  expect(screen.getByRole("heading", { level: 2, name: "heading and bold" })).toBeTruthy();
  expect(container.querySelector("strong")?.textContent).toBe("bold");
  expect(screen.queryByText("## heading and **bold**")).toBeNull();
  expect(screen.queryByTestId("streaming-text")).toBeNull();
});

test("live auto-closes an unterminated marker - bold renders BEFORE its closer streams in", () => {
  const { container, rerender } = render(
    <ThinkBlock item={item({ reasoningSummaries: [["**bol"]] })} turn={turn} live={true} />,
  );
  // The stream tail is treated as open-ended: the truncated ** is closed for
  // the live render (see widgets/markdown/streaming.ts), so the thought
  // shows its formatting while streaming, not literal marker source.
  expect(container.querySelector("strong")?.textContent).toBe("bol");

  rerender(<ThinkBlock item={item({ reasoningSummaries: [["**bol", "d**"]] })} turn={turn} live={true} />);
  expect(container.querySelector("strong")?.textContent).toBe("bold");
});

test("a genuinely unterminated marker in the SETTLED source stays literal (auto-close is a live-only preview)", () => {
  const { container } = render(
    <ThinkBlock item={item({ reasoningSummaries: [["**bol"]] })} turn={turn} live={false} />,
  );
  expect(container.querySelector("strong")).toBeNull();
  expect(container.textContent).toContain("**bol");
});

test("markdown in a thought is parsed identically while live and once settled (same item, same text)", () => {
  const markdown = "## Decision\n\n- ship it";
  const liveItem = item({ reasoningSummaries: [[markdown]] });
  const { container, rerender } = renderFull(<ThinkBlock item={liveItem} turn={turn} live={true} />);
  expect(screen.getByRole("heading", { level: 2, name: "Decision" })).toBeTruthy();
  expect(container.querySelector("li")?.textContent?.trim()).toBe("ship it");

  rerender(
    <TranscriptRenderProvider config={fullConfig} surface="readOnly" disclosureScope="tb:full">
      <ThinkBlock item={liveItem} turn={{ ...turn, status: "completed" }} live={false} />
    </TranscriptRenderProvider>,
  );
  expect(screen.getByRole("heading", { level: 2, name: "Decision" })).toBeTruthy();
  expect(container.querySelector("li")?.textContent?.trim()).toBe("ship it");
  expect(screen.queryByTestId("think-block-live-body")).toBeNull();
});

// yt2q: the settled think block's open/closed state lives in the shared
// disclosureStore keyed by item.id, so expanding it survives the remount that
// would reset a native uncontrolled <details>.
test("an expanded settled think block stays open across an unmount+remount with the same item id (store-backed)", () => {
  const think = item({ id: "item_think_remount", reasoningSummaries: [["deep thoughts here"]] });
  const { unmount } = renderTools(<ThinkBlock item={think} turn={turn} live={false} />);
  const details = screen.getByRole("group") as HTMLDetailsElement;
  expect(details.open).toBe(false);
  fireEvent.click(details.querySelector("summary")!);
  expect((screen.getByRole("group") as HTMLDetailsElement).open).toBe(true);

  unmount();
  renderTools(<ThinkBlock item={think} turn={turn} live={false} />);
  expect((screen.getByRole("group") as HTMLDetailsElement).open).toBe(true);
});

test("the same settled think item id has independent disclosure state in different sessions", () => {
  const shared = item({ id: "same_item", reasoningSummaries: [["deep thoughts here"]] });
  // Thinking rows start collapsed at every level but full; use tools level to
  // test independent collapsed state. Do NOT set a custom disclosureScope so
  // disclosureScopeForSession creates per-session scopes.
  const toolsConfigScoped = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  render(
    <TranscriptRenderProvider config={toolsConfigScoped} surface="readOnly">
      <ThinkBlock item={shared} turn={turn} live={false} sessionRef="session_a" />
      <ThinkBlock item={shared} turn={turn} live={false} sessionRef="session_b" />
    </TranscriptRenderProvider>,
  );

  const blocks = screen.getAllByRole("group") as HTMLDetailsElement[];
  expect(blocks).toHaveLength(2);
  expect(blocks[0]?.open).toBe(false);
  expect(blocks[1]?.open).toBe(false);

  fireEvent.click(blocks[0]!.querySelector("summary")!);
  expect(blocks[0]?.open).toBe(true);
  expect(blocks[1]?.open).toBe(false);
});

test("no fabricated duration: without real item.startedAt/completedAt, the label omits a number entirely (never invents one)", () => {
  renderTools(<ThinkBlock item={item({ reasoningSummaries: [["content"]] })} turn={turn} live={false} />);
  const summary = document.querySelector("summary");
  expect(thoughtSummaryParts()).toEqual({ durationMs: undefined, preview: "content" });
  expect(summary?.textContent).not.toMatch(/\d/);
});

test("a replay item's real startedAt/completedAt pair produces a duration label", () => {
  renderTools(
    <ThinkBlock
      item={item({
        reasoningSummaries: [["content"]],
        startedAt: "2026-01-01T00:00:00.000Z",
        completedAt: "2026-01-01T00:00:04.000Z",
      })}
      turn={turn}
      live={false}
    />,
  );
  expect(thoughtSummaryParts()).toEqual({ durationMs: "4000", preview: "content" });
});

test("a live-observed timing pair (no wire pair) produces a real duration label once settled", () => {
  renderTools(
    <ThinkBlock
      item={item({
        reasoningSummaries: [["content"]],
        observedStartedAt: "2026-01-01T00:00:00.000Z",
        observedCompletedAt: "2026-01-01T00:00:03.000Z",
      })}
      turn={turn}
      live={false}
    />,
  );
  expect(thoughtSummaryParts()).toEqual({ durationMs: "3000", preview: "content" });
});

test("the wire pair wins over the observed pair when both are present", () => {
  renderTools(
    <ThinkBlock
      item={item({
        reasoningSummaries: [["content"]],
        startedAt: "2026-01-01T00:00:00.000Z",
        completedAt: "2026-01-01T00:00:04.000Z",
        observedStartedAt: "2026-01-01T00:00:00.000Z",
        observedCompletedAt: "2026-01-01T00:00:09.000Z",
      })}
      turn={turn}
      live={false}
    />,
  );
  expect(thoughtSummaryParts()).toEqual({ durationMs: "4000", preview: "content" });
});

test("a completed sub-second thought reports milliseconds, not a rounded second", () => {
  renderTools(
    <ThinkBlock
      item={item({
        reasoningSummaries: [["content"]],
        startedAt: "2026-01-01T00:00:00.000Z",
        completedAt: "2026-01-01T00:00:00.250Z",
      })}
      turn={turn}
      live={false}
    />,
  );
  expect(thoughtSummaryParts()).toEqual({ durationMs: "250", preview: "content" });
});

test("an in-progress streaming thought never shows a duration summary", () => {
  render(
    <ThinkBlock
      item={item({
        status: "inProgress",
        reasoningSummaries: [["still thinking"]],
        observedStartedAt: "2026-01-01T00:00:00.000Z",
        observedCompletedAt: undefined,
      })}
      turn={turn}
      live={true}
    />,
  );
  expect(thinkBlockLive()).toBe("true");
  expect(document.querySelector("summary")).toBeNull();
  expect(document.querySelector("details")).toBeNull();
});

test("an in-progress item stays live even if a stale caller passes live=false", () => {
  render(
    <ThinkBlock item={item({ status: "inProgress", reasoningSummaries: [["still live"]] })} turn={turn} live={false} />,
  );
  expect(thinkBlockLive()).toBe("true");
  expect(document.querySelector("details")).toBeNull();
});

// --- empty thoughts removed --------------------------------------------------

test("settled with no reasoningSummaries at all renders nothing (empty thought removed)", () => {
  const { container } = render(<ThinkBlock item={item({ reasoningSummaries: undefined })} turn={turn} live={false} />);
  expect(container.firstChild).toBeNull();
});

test("settled with only whitespace-only summary chunks renders nothing", () => {
  const { container } = render(
    <ThinkBlock item={item({ reasoningSummaries: [["   "], ["\n"]] })} turn={turn} live={false} />,
  );
  expect(container.firstChild).toBeNull();
});

// --- the live-to-settled transition: the canonical T1 pattern --------------

test("live streaming settles cleanly into the collapsed disclosure, no leftover live body", () => {
  const liveItem = item({ reasoningSummaries: [["thinking..."]] });
  const { rerender } = renderTools(<ThinkBlock item={liveItem} turn={turn} live={true} />);
  expect(screen.getByTestId("think-block-live-body").textContent?.trim()).toBe("thinking...");

  const settledItem = { ...liveItem, status: "completed" };
  rerender(
    <TranscriptRenderProvider config={toolsConfig} surface="readOnly" disclosureScope="tb:tools">
      <ThinkBlock item={settledItem} turn={{ ...turn, status: "completed" }} live={false} />
    </TranscriptRenderProvider>,
  );

  expect(screen.queryByTestId("think-block-live-body")).toBeNull();
  expect(thinkBlockLive()).toBe("false");
  expect(thoughtSummaryParts().preview).toBe("thinking...");
});

test("a reset (a new item id replacing the live one) discards prior streamed text without residue", () => {
  // Mirrors RawItemView.test.tsx's own reset test: the "new item id -> no
  // residue" guarantee comes from TurnBlock's `key={item.id}` forcing a
  // full remount (a fresh live body), not from anything ThinkBlock does on
  // its own - so this exercises it through TurnBlock, the same way every
  // renderer in this stream is actually used in practice.
  const itemA = item({ id: "item_A", status: "inProgress", reasoningSummaries: [["chunk-a"]] });
  const turnWithA = { ...turn, items: [itemA] };
  const { rerender } = render(<TurnBlock turn={turnWithA} />);
  expect(screen.getByTestId("think-block-live-body").textContent?.trim()).toBe("chunk-a");

  const itemB = item({ id: "item_B", status: "inProgress", reasoningSummaries: [["chunk-b"]] });
  const turnWithB = { ...turn, items: [itemB] };
  rerender(<TurnBlock turn={turnWithB} />);
  expect(screen.queryByText("chunk-a")).toBeNull();
  expect(screen.getByTestId("think-block-live-body").textContent?.trim()).toBe("chunk-b");
});

test("both live and settled render inside the same stable wrapper testid", () => {
  const { container, rerender } = render(
    <ThinkBlock item={item({ reasoningSummaries: [["x"]] })} turn={turn} live={true} />,
  );
  expect(container.querySelector('[data-testid="think-block"]')).toBeTruthy();
  rerender(<ThinkBlock item={item({ reasoningSummaries: [["x"]] })} turn={turn} live={false} />);
  expect(container.querySelector('[data-testid="think-block"]')).toBeTruthy();
});

// --- expanded trace: Beautiful UI's Thinking step anatomy -------------------
// Steps only appear when segmentReasoningTrace actually finds more than one
// section, which requires top-level markdown headings - a thought with no
// heading (however many summaryIndex paragraphs it has) keeps rendering as
// one undivided Markdown document, covered by the settled-markdown tests
// above.

test("a headed thought expands into a step trace: one row per heading section, ordinal markers, no leftover single-document render", () => {
  renderFull(
    <ThinkBlock
      item={item({ reasoningSummaries: [["## Survey\n\nlook around\n\n## Decide\n\nship it"]] })}
      turn={turn}
      live={false}
    />,
  );
  const trace = screen.getByTestId("think-block-trace");
  const steps = trace.querySelectorAll("li");
  expect(steps).toHaveLength(2);
  expect(steps[0]?.textContent).toContain("01");
  expect(steps[0]?.textContent).toContain("Survey");
  expect(steps[0]?.textContent).toContain("look around");
  expect(steps[1]?.textContent).toContain("02");
  expect(steps[1]?.textContent).toContain("Decide");
  expect(steps[1]?.textContent).toContain("ship it");
  // Each heading still renders as a real heading element inside its step.
  expect(screen.getByRole("heading", { level: 2, name: "Survey" })).toBeTruthy();
  expect(screen.getByRole("heading", { level: 2, name: "Decide" })).toBeTruthy();
});

test("multiple summaryIndex paragraphs with no heading anywhere fall through to the single-document render - no rail, no reflow risk", () => {
  renderFull(
    <ThinkBlock
      item={item({ reasoningSummaries: [["first thought"], ["second thought"], ["third thought"]] })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.queryByTestId("think-block-trace")).toBeNull();
  const paragraphs = document.querySelectorAll('[data-testid="think-block"] p');
  expect(Array.from(paragraphs).map((p) => p.textContent)).toEqual([
    "first thought",
    "second thought",
    "third thought",
  ]);
});

test("a single undivided paragraph renders no trace list at all - the plain Markdown fallback stays the default", () => {
  render(<ThinkBlock item={item({ reasoningSummaries: [["just one plain thought"]] })} turn={turn} live={false} />);
  expect(screen.queryByTestId("think-block-trace")).toBeNull();
});

test("the trace panel sits on --surface-inset with --radius-control, stripped of default list styling (declaration-level)", () => {
  const rule = /\.trace\s*\{([^}]*)\}/.exec(thinkCss());
  expect(rule).not.toBeNull();
  expect(rule![1]).toContain("background: var(--surface-inset)");
  expect(rule![1]).toContain("border-radius: var(--radius-control)");
  expect(rule![1]).toContain("list-style: none");
});

test("steps are separated by a hairline --edge divider, not a border on every row (no double-up at the shared edge)", () => {
  const css = thinkCss();
  expect(/\.step\s*\{([^}]*)\}/.exec(css)?.[1]).not.toContain("border");
  const dividerRule = /\.step\s*\+\s*\.step\s*\{([^}]*)\}/.exec(css);
  expect(dividerRule).not.toBeNull();
  expect(dividerRule![1]).toContain("border-top: 1px solid var(--edge)");
});

test("the step marker is mono caption, medium-weight ink-mid - strong enough to carry the sequence framing (declaration-level)", () => {
  const rule = /\.stepMarker\s*\{([^}]*)\}/.exec(thinkCss());
  expect(rule).not.toBeNull();
  expect(rule![1]).toContain("font-family: var(--font-mono)");
  expect(rule![1]).toContain("font-size: var(--font-size-caption)");
  expect(rule![1]).toContain("color: var(--ink-mid)");
  expect(rule![1]).toContain("font-weight: var(--font-weight-medium)");
});

test("the step marker is decorative - the ordinal is visual chrome, not read out as separate content", () => {
  renderFull(
    <ThinkBlock item={item({ reasoningSummaries: [["## One\n\na\n\n## Two\n\nb"]] })} turn={turn} live={false} />,
  );
  const marker = screen.getByTestId("think-block-trace").querySelector("li span");
  expect(marker?.getAttribute("aria-hidden")).toBe("true");
});

// A closed <details> hides its non-summary children through the UA's own
// skipped-contents mechanism, which any `display` set on the <details> element
// A `display` value set on a <details> element REPLACES the UA's skipped-
// contents mechanism that hides a collapsed details' body - so any
// display:flex/grid on .details (the old gutter row had one, scoped to
// [open]) is both the column layout the second review pass removed AND a
// potential body-leak-while-collapsed if its scope is ever dropped. The
// invariant is now total: .details never sets display at all, the UA hides
// the collapsed body natively. jsdom evaluates no cascade, so this asserts
// the declaration - comments stripped first so the rule cannot match its
// own prose.
test("a collapsed thought cannot leak its body - .details never overrides the UA's native hiding", () => {
  expect(thinkCss()).not.toMatch(/\.details(\[open\])?\s*\{[^}]*display:/);
});
