import type { ActivityJob, ActivityTree, ItemModel, ThreadModel, TurnModel } from "@evener/appwire-client";
import {
  buildEntityView,
  type EntityView,
  makeTranscriptDisplayConfig,
  projectThread,
  WarningCodeMCPReconnected,
} from "@evener/appwire-client";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, test } from "vitest";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../../../shell/workspace";
import { readModuleCss, topRuleBlock } from "../../../../styles/cssBlock";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import { resetDisclosureStoreForTests } from "../../../../widgets/disclosure/disclosureStore";
import "../../index";
import { TurnBlock } from "../TurnBlockTestUtils";
import { SYSTEM_PROMPT_ITEM_ID } from "../transcriptVisibility";
import { itemRendererFor } from "../types";
import { SystemNoticeItem } from "./SystemNoticeItem";
import styles from "./systemnoticeitem.module.css";

afterEach(() => {
  cleanup();
  resetWorkspaceStoreForTests();
  resetDisclosureStoreForTests();
});

function item(id: string, overrides: Partial<ItemModel> = {}): ItemModel {
  return { id, turnId: "turn_1", type: "systemMessage", text: `notice ${id}`, ...overrides };
}

function turnWith(items: ItemModel[]): TurnModel {
  return { id: "turn_1", status: "completed", items };
}

// A collapsed group's summary: how many events it holds and the first one's
// words.
function groupSummary(): { count?: string; preview?: string | null } {
  const summary = screen.getByTestId("system-notice-group").querySelector(":scope > summary");
  return {
    count: summary?.querySelector<HTMLElement>("[data-count]")?.dataset.count,
    preview: summary?.querySelector('[data-slot="preview"]')?.textContent,
  };
}

// A scaffold disclosure's identity and the size its summary reports.
function scaffoldSummary(scaffold: HTMLElement = screen.getByTestId("system-notice-scaffold")): {
  kind?: string;
  chars?: string;
} {
  const identity = scaffold.querySelector<HTMLElement>(":scope > summary [data-chars]");
  return { kind: identity?.dataset.kind, chars: identity?.dataset.chars };
}

// At activity level (the default config when no provider is used),
// expandByDefault is now true — scaffold disclosures and system-event groups
// auto-expand. Tests that need a collapsed-by-default disclosure use a
// tools-level config where expandByDefault is false.
const toolsConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });

function renderTurnTools(turn: TurnModel, sessionRef?: string) {
  return render(
    <TranscriptRenderProvider config={toolsConfig} surface="readOnly" disclosureScope="sni:tools">
      <TurnBlock turn={turn} sessionRef={sessionRef} />
    </TranscriptRenderProvider>,
  );
}

test('self-registers under the wire\'s system-message item type ("systemMessage")', () => {
  expect(itemRendererFor("systemMessage")).toBe(SystemNoticeItem);
});

// --- below the grouping threshold: each item stands alone -------------------
// Parity: contracts-transcript-scroll-liveness.md #12 ("fewer than 3
// adjacent lifecycle events do not coalesce - each renders as its own
// visible block").

test("a single systemMessage item (run of 1) renders as its own standalone quiet line", () => {
  const a = item("a");
  render(<TurnBlock turn={turnWith([a])} />);
  expect(screen.getByText("notice a")).toBeTruthy();
  expect(screen.queryByTestId("system-notice-group")).toBeNull();
});

test("two consecutive systemMessage items (run of 2) both render standalone, not grouped", () => {
  const a = item("a");
  const b = item("b");
  render(<TurnBlock turn={turnWith([a, b])} />);
  expect(screen.getByText("notice a")).toBeTruthy();
  expect(screen.getByText("notice b")).toBeTruthy();
  expect(screen.queryByTestId("system-notice-group")).toBeNull();
});

// --- 3+ consecutive: one collapsed group ------------------------------------

test("three consecutive systemMessage items group into one collapsed disclosure", () => {
  const items = [item("a"), item("b"), item("c")];
  // At activity level the group auto-expands; use tools level to test the
  // collapsed default.
  renderTurnTools(turnWith(items));
  const group = screen.getByTestId("system-notice-group") as HTMLDetailsElement;
  expect(group.tagName).toBe("DETAILS");
  expect(group.open).toBe(false);
  // Only ONE group renders, not three - the non-first members contribute
  // nothing of their own.
  expect(screen.getAllByTestId("system-notice-group")).toHaveLength(1);
});

test("the same scaffold item id has independent disclosure state in different sessions", () => {
  const shared = item("same_item", { eventKind: "system_prompt", text: "You are a helpful assistant." });
  // At activity level the scaffold auto-expands; use tools level to test
  // independent collapsed state. Use separate disclosureScopes per session
  // so disclosureScopeForSession creates per-session scopes.
  const toolsConfigScoped = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  render(
    <TranscriptRenderProvider config={toolsConfigScoped} surface="readOnly">
      <TurnBlock turn={turnWith([shared])} sessionRef="session_a" />
      <TurnBlock turn={turnWith([shared])} sessionRef="session_b" />
    </TranscriptRenderProvider>,
  );

  const scaffolds = screen.getAllByTestId("system-notice-scaffold") as HTMLDetailsElement[];
  expect(scaffolds).toHaveLength(2);
  expect(scaffolds[0]?.open).toBe(false);
  expect(scaffolds[1]?.open).toBe(false);

  fireEvent.click(scaffolds[0]!.querySelector("summary")!);
  expect(scaffolds[0]?.open).toBe(true);
  expect(scaffolds[1]?.open).toBe(false);
});

test("a collapsed group keeps its lines out of the document until a click opens it", () => {
  const items = [item("a"), item("b"), item("c")];
  renderTurnTools(turnWith(items));
  expect(screen.queryByText("notice b")).toBeNull();
  fireEvent.click(screen.getByTestId("system-notice-group").querySelector("summary")!);
  expect(screen.getByText("notice b")).toBeTruthy();
});

test("the group's summary names the count and the first event", () => {
  const items = [item("a", { text: "first thing happened" }), item("b"), item("c")];
  render(<TurnBlock turn={turnWith(items)} />);
  expect(groupSummary()).toEqual({ count: "3", preview: "first thing happened" });
});

// yt2q: the grouped-system-events disclosure's open/closed state lives in the
// shared disclosureStore keyed by the run's first item id, so expanding it
// survives the remount that would reset a native uncontrolled <details>.
test("an expanded system-events group stays open across an unmount+remount (store-backed by the run's first item id)", () => {
  const items = [item("a"), item("b"), item("c")];
  // At activity level the group auto-expands; use tools level to test the
  // collapsed→expanded→remount-persisted transition.
  const { unmount } = renderTurnTools(turnWith(items));
  const group = screen.getByTestId("system-notice-group") as HTMLDetailsElement;
  expect(group.open).toBe(false);
  fireEvent.click(group.querySelector("summary")!);
  expect((screen.getByTestId("system-notice-group") as HTMLDetailsElement).open).toBe(true);

  unmount();
  renderTurnTools(turnWith(items));
  expect((screen.getByTestId("system-notice-group") as HTMLDetailsElement).open).toBe(true);
});

test("expanding the group reveals every individual line", () => {
  const items = [item("a"), item("b"), item("c"), item("d")];
  render(<TurnBlock turn={turnWith(items)} />);
  const lines = screen.getAllByTestId("system-notice-line").map((line) => line.textContent);
  expect(lines).toEqual(["notice a", "notice b", "notice c", "notice d"]);
});

// --- a non-systemMessage entry between two runs breaks them apart ----------

test("a non-lifecycle entry between two systemMessage items breaks the run into two sub-threshold groups", () => {
  const items = [
    item("a"),
    item("b"),
    { id: "prose", turnId: "turn_1", type: "agentMessage", text: "hi" },
    item("c"),
    item("d"),
  ];
  render(<TurnBlock turn={turnWith(items)} />);
  // Neither side reaches 3, so no group renders at all - all four notices
  // stand alone.
  expect(screen.queryByTestId("system-notice-group")).toBeNull();
  expect(screen.getByText("notice a")).toBeTruthy();
  expect(screen.getByText("notice b")).toBeTruthy();
  expect(screen.getByText("notice c")).toBeTruthy();
  expect(screen.getByText("notice d")).toBeTruthy();
});

// --- blank text fallback -----------------------------------------------------

test("a systemMessage item with blank text falls back to a sentence-case category label, never an invisible row", () => {
  render(<TurnBlock turn={turnWith([item("a", { text: "" })])} />);
  const line = screen.getByTestId("system-notice-line");
  expect(line.dataset.fallback).toBe("true");
  expect(line.textContent?.trim()).not.toBe("");
});

// --- scaffold classification by typed eventKind (kata ckgw) ------------------
// Scaffolding (the system prompt, a compaction summary) is classified by the
// wire's typed ThreadItem.eventKind discriminator, NOT by a text-length
// heuristic. A short-text scaffold item still gets the disclosure; a long
// non-scaffold notice stays a quiet line.

test("a system_prompt eventKind item renders as a collapsed scaffold disclosure, even when its text is short", () => {
  // At activity level the scaffold auto-expands; use tools level to test the
  // collapsed default.
  renderTurnTools(turnWith([item("a", { text: "short", eventKind: "system_prompt" })]));
  const scaffold = screen.getByTestId("system-notice-scaffold") as HTMLDetailsElement;
  expect(scaffold.tagName).toBe("DETAILS");
  expect(scaffold.open).toBe(false);
  expect(scaffoldSummary(scaffold)).toEqual({ kind: "system-prompt", chars: "5" });
});

test("a system prompt mounts its Markdown body below the summary only once opened", () => {
  const text = `## Identity\n\n${"You are a careful assistant. ".repeat(1000)}`;
  // At activity level the scaffold auto-expands; use tools level to test the
  // collapsed default and structure.
  renderTurnTools(turnWith([item("prompt", { text, eventKind: "system_prompt" })]));
  const scaffold = screen.getByTestId("system-notice-scaffold") as HTMLDetailsElement;
  const summary = scaffold.querySelector("summary");
  expect(scaffoldSummary(scaffold)).toEqual({ kind: "system-prompt", chars: String(text.length) });
  expect(scaffold.open).toBe(false);
  expect(scaffold.querySelectorAll("details")).toHaveLength(0);
  expect(scaffold.children).toHaveLength(1);
  expect(scaffold.children[0]).toBe(summary);
  expect(screen.queryByTestId("system-notice-scaffold-body")).toBeNull();
  expect(summary?.tagName).toBe("SUMMARY");
  expect(summary?.getAttribute("role")).toBeNull();

  fireEvent.click(summary!);
  expect(scaffold.open).toBe(true);
  const body = screen.getByTestId("system-notice-scaffold-body");
  expect(scaffold.children).toHaveLength(2);
  expect(scaffold.children[1]?.contains(body)).toBe(true);
  expect(body.querySelector("h2")?.textContent).toBe("Identity");
  expect(body?.textContent).toContain("You are a careful assistant.");
});

test("the system prompt body is a full-width block row under the summary", () => {
  const css = readModuleCss(import.meta.url, "systemnoticeitem.module.css");
  const rule = (selector: string): string => {
    const match = css.match(new RegExp(`\\.${selector}\\s*\\{([^}]*)\\}`));
    return match?.[1] ?? "";
  };
  expect(rule("scaffoldBody")).toContain("display: block");
  expect(rule("scaffoldBody")).toContain("min-width: 0");
  expect(rule("scaffoldBody")).toContain("width: 100%");
});

test("a compaction eventKind item renders as a scaffold disclosure", () => {
  render(<TurnBlock turn={turnWith([item("a", { text: "kept context", eventKind: "compaction" })])} />);
  expect(screen.getByTestId("system-notice-scaffold")).toBeTruthy();
  expect(screen.queryByTestId("system-notice-line")).toBeNull();
});

test.each(["system_prompt", "compaction"] as const)(
  "%s keeps explicit disclosure choices through Full baselines, level changes, and remounts",
  (eventKind) => {
    const scaffold = item("scaffold", { eventKind, text: "## Opaque scaffold body" });
    const turn = turnWith([scaffold]);
    const atLevel = (level: "tools" | "full") => (
      <TranscriptRenderProvider
        config={makeTranscriptDisplayConfig({ kind: "preset", level })}
        surface="readOnly"
        disclosureScope={`scaffold:${eventKind}`}
        eligibleDisclosureIds={[scaffold.id]}
      >
        <SystemNoticeItem item={scaffold} turn={turn} live={false} />
      </TranscriptRenderProvider>
    );
    const disclosure = () => screen.getByTestId("system-notice-scaffold") as HTMLDetailsElement;
    const click = () => fireEvent.click(disclosure().querySelector("summary")!);
    const view = render(atLevel("full"));
    expect(disclosure().open).toBe(true);
    click();
    expect(disclosure().open).toBe(false);
    view.rerender(atLevel("tools"));
    expect(disclosure().open).toBe(false);
    click();
    expect(disclosure().open).toBe(true);
    view.unmount();
    const remount = render(atLevel("tools"));
    expect(disclosure().open).toBe(true);
    remount.rerender(atLevel("full"));
    expect(disclosure().open).toBe(true);
    click();
    expect(disclosure().open).toBe(false);
  },
);

const notesText =
  "<shared-notes>\nHuman: **keep literal**\nAgent: context & <tags>\nURLs: https://example.com/\n</shared-notes>";
const notesItem = () => item("notes", { eventKind: "notes-context", text: notesText });

function notesTurn(
  level: "chat" | "intent" | "tools" | "activity" | "full",
  sessionRef = "notes-session",
  items = [notesItem()],
) {
  const config = makeTranscriptDisplayConfig({ kind: "preset", level }, { systemEvents: true });
  const projection = projectThread({ turns: [turnWith(items)] } as ThreadModel, config);
  const projected = projection.turns[0];
  if (!projected) throw new Error("no projected turn");
  return (
    <TranscriptRenderProvider config={config} projection={projection} surface="readOnly" sessionRef={sessionRef}>
      <TurnBlock turn={projected} sessionRef={sessionRef} />
    </TranscriptRenderProvider>
  );
}

test.each(["intent", "tools", "activity", "full"] as const)(
  "shared notes stay folded by default at %s and expand to the literal snapshot",
  (level) => {
    render(notesTurn(level));
    const disclosure = screen.getByTestId("system-notice-scaffold") as HTMLDetailsElement;
    expect(disclosure.open).toBe(false);
    const summary = disclosure.querySelector("summary");
    expect(scaffoldSummary(disclosure)).toEqual({ kind: "notes-context", chars: String(notesText.length) });
    expect(screen.queryByTestId("system-notice-line")).toBeNull();
    fireEvent.click(summary!);
    expect(disclosure.open).toBe(true);
    const body = screen.getByTestId("system-notice-scaffold-body");
    expect(body.textContent).toBe(notesText);
    expect(body.querySelector("strong, a, shared-notes, tags")).toBeNull();
  },
);

test("shared notes keep expansion across remount and level changes within their own session", () => {
  const view = render(notesTurn("tools"));
  fireEvent.click(screen.getByTestId("system-notice-scaffold").querySelector("summary")!);
  view.rerender(notesTurn("chat"));
  expect(screen.queryByTestId("system-notice-scaffold")).toBeNull();
  expect(screen.queryByText(/Human:/)).toBeNull();
  view.rerender(notesTurn("full"));
  expect((screen.getByTestId("system-notice-scaffold") as HTMLDetailsElement).open).toBe(true);
  view.unmount();
  const remount = render(notesTurn("tools"));
  expect((screen.getByTestId("system-notice-scaffold") as HTMLDetailsElement).open).toBe(true);
  remount.rerender(notesTurn("tools", "another-session"));
  expect((screen.getByTestId("system-notice-scaffold") as HTMLDetailsElement).open).toBe(false);
});

test("shared notes break lifecycle groups instead of leaking a snapshot into their summary", () => {
  render(notesTurn("activity", "notes-session", [notesItem(), item("a"), item("b"), item("c")]));
  expect(groupSummary()).toEqual({ count: "3", preview: "notice a" });
  expect(screen.getAllByTestId("system-notice-scaffold")).toHaveLength(1);
  expect((screen.getByTestId("system-notice-scaffold") as HTMLDetailsElement).open).toBe(false);
});

test("hidden shared notes leave the failed turn's error visible", () => {
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "chat" }, { systemEvents: true });
  const projected = projectThread({ turns: [failedTurn([notesItem()])] } as ThreadModel, config).turns[0];
  if (!projected) throw new Error("no projected turn");
  render(
    <TranscriptRenderProvider config={config} surface="readOnly">
      <TurnBlock turn={projected} />
    </TranscriptRenderProvider>,
  );
  expect(screen.queryByText(/Human:/)).toBeNull();
  expect(screen.queryByTestId("system-notice-scaffold")).toBeNull();
  expect(screen.getAllByText(/openai error \(status=401\)/)).toHaveLength(1);
});

test("a long systemMessage notice with no scaffold eventKind stays a plain quiet line (no char-count heuristic)", () => {
  const wall = "x".repeat(2000);
  render(<TurnBlock turn={turnWith([item("a", { text: wall })])} />);
  expect(screen.getByTestId("system-notice-line")).toBeTruthy();
  expect(screen.queryByTestId("system-notice-scaffold")).toBeNull();
});

// --- a turn failure is marked, not quiet (kata 0wb6) -------------------------
// A reloaded turn failure arrives as a systemMessage item with the typed
// "error" eventKind. Every other system notice is lifecycle churn a reader
// scrolls past; this one is the thing readers hunt for, so it carries the same
// row-level mark a failed tool call does and full-contrast ink.

function failureItem(overrides: Partial<ItemModel> = {}): ItemModel {
  return item("boom", {
    text: "openai error (status=401): incorrect API key",
    description: "Turn failed",
    error: "openai error (status=401): incorrect API key",
    status: "failed",
    eventKind: "error",
    ...overrides,
  });
}

// The daemon writes a failure's message both onto turn.error and as the
// failure item's text (apptranscript's TurnFailure item), so the pair agrees.
function failedTurn(items: ItemModel[]): TurnModel {
  return { id: "turn_1", status: "failed", items, error: { message: "openai error (status=401): incorrect API key" } };
}

test("a turn failure renders the failure mark, not a quiet lifecycle line", () => {
  render(<TurnBlock turn={turnWith([failureItem()])} />);
  expect(screen.getByTestId("system-notice-failure")).toBeTruthy();
  expect(screen.queryByTestId("system-notice-line")).toBeNull();
  expect(screen.getByTestId("failure-glyph")).toBeTruthy();
});

test("a turn failure carries the same urgent-anchor marker a failed tool row does", () => {
  render(<TurnBlock turn={turnWith([failureItem()])} />);
  expect(screen.getByTestId("system-notice-failure").getAttribute("data-attention")).toBe("error");
});

test("an ordinary system notice carries no attention marker and no failure mark", () => {
  render(<TurnBlock turn={turnWith([item("a", { text: "model switched to gpt-5.4" })])} />);
  expect(screen.queryByTestId("system-notice-failure")).toBeNull();
  expect(screen.getByTestId("system-notice-line").getAttribute("data-attention")).toBeNull();
});

// The end cap beneath restates the message with its taxonomy chip, hint and
// recovery action. The row says WHAT happened; the cap says the detail. Saying
// the same sentence twice, ten pixels apart, is what the reloaded failure did
// before.
test("with the end cap present the failure row names the event instead of repeating the message", () => {
  render(<TurnBlock turn={failedTurn([failureItem()])} />);
  expect(screen.getByTestId("system-notice-failure").textContent).toBe(failureItem().description);
  // The message itself still appears exactly once, in the end cap.
  expect(screen.getAllByText(/openai error \(status=401\)/)).toHaveLength(1);
});

// A client or daemon that carries the item without a turn-level error has no
// cap to lean on, so the row must carry the message itself. A failure is never
// left unstated.
test("with no end cap the failure row carries the message itself", () => {
  render(<TurnBlock turn={turnWith([failureItem()])} />);
  const row = screen.getByTestId("system-notice-failure");
  expect(row.textContent).toBe("openai error (status=401): incorrect API key");
  expect(row.dataset.fallback).toBeUndefined();
});

test("a failure with neither description nor text names the event rather than filing it as a generic notice", () => {
  render(<TurnBlock turn={failedTurn([failureItem({ text: "", description: "" })])} />);
  const row = screen.getByTestId("system-notice-failure");
  expect(row.dataset.fallback).toBe("true");
  expect(row.textContent?.trim()).not.toBe("");
  expect(screen.queryByTestId("system-notice-line")).toBeNull();
});

test("with no end cap and no message, the row falls back to the wire's own description", () => {
  render(<TurnBlock turn={turnWith([failureItem({ text: "", description: "Provider rejected the request" })])} />);
  expect(screen.getByTestId("system-notice-failure").textContent).toBe("Provider rejected the request");
});

test("a failure among lifecycle notices is never folded into their collapsed group", () => {
  const items = [item("a"), item("b"), failureItem(), item("c"), item("d")];
  render(<TurnBlock turn={turnWith(items)} />);
  expect(screen.getByTestId("system-notice-failure")).toBeTruthy();
  // Two runs of two remain either side; neither reaches the grouping threshold,
  // so nothing collapses and no summary can describe the failure away.
  expect(screen.queryByTestId("system-notice-group")).toBeNull();
});

test("a failure adjacent to a group that does collapse is left outside it, and uncounted", () => {
  const items = [item("a"), item("b"), item("c"), failureItem()];
  render(<TurnBlock turn={turnWith(items)} />);
  expect(screen.getByTestId("system-notice-failure")).toBeTruthy();
  expect(groupSummary()).toEqual({ count: "3", preview: "notice a" });
});

// The stable item_system_prompt id remains a narrow fallback for a system
// prompt projected by an older daemon that predates the typed eventKind, so a
// heterogeneous-version relay still collapses it correctly.
test("the item_system_prompt id still classifies as scaffold when the wire carries no eventKind (old-daemon fallback)", () => {
  render(<TurnBlock turn={turnWith([item(SYSTEM_PROMPT_ITEM_ID, { text: "You are Evener." })])} />);
  // The fallback disclosure, not a plain quiet line: this is the behavior an
  // older daemon's untyped item depends on, not a count of its characters.
  expect(screen.getByTestId("system-notice-scaffold")).toBeTruthy();
  expect(screen.queryByTestId("system-notice-line")).toBeNull();
  // scaffoldLabel's own id-based fallback names it "System prompt", the same
  // as the typed eventKind path - never a snippet of the prompt text.
  expect(scaffoldSummary().kind).toBe("system-prompt");
});

// --- round timings redesign (kata 7zkv) ------------------------------------
// A round_timings item's raw dump ("Round 0 total=6.411312958s
// llm=4.935822084s context=8.625µs ...") answered "where did this round go"
// only if a reader did the arithmetic themselves. It renders ONE quiet line
// leading with the dominant phase - no disclosure (Jesse's review call on
// the tiered-density follow-up) - with the full per-phase breakdown on the
// line's hover title, built from item.raw's structured numbers, not by
// re-parsing that prose.

function roundTimingsItem(id: string, fields: Record<string, number> = {}): ItemModel {
  return item(id, {
    eventKind: "round_timings",
    text: "Round 0 total=6.411312958s llm=4.935822084s context=8.625µs tools=1.462408667s prompt=83ns history=12.5µs tool_defs=0s persistence=8.742792ms after_action=500ns overhead=4.317707ms",
    raw: {
      roundTimings: {
        round: 0,
        total_round_ns: 6_411_312_958,
        llm_call_ns: 4_935_822_084,
        context_mgmt_ns: 8_625,
        tool_exec_ns: 1_462_408_667,
        system_prompt_ns: 83,
        history_expand_ns: 12_500,
        tool_defs_ns: 0,
        persistence_ns: 8_742_792,
        after_action_ns: 500,
        loop_overhead_ns: 4_317_707,
        ...fields,
      },
    },
  });
}

test("a round_timings item with structured raw renders ONE quiet line naming the dominant phase - no disclosure, not the raw dump", () => {
  render(<TurnBlock turn={turnWith([roundTimingsItem("rt")])} />);
  const line = screen.getByTestId("system-notice-line");
  expect(line.dataset.round).toBe("0");
  expect(line.dataset.dominantPhase).toBe("llm_call_ns");
  expect(screen.queryByTestId("system-notice-timings")).toBeNull();
  expect(screen.queryByText(/total=6\.411312958s/)).toBeNull();
});

test("the full phase breakdown rides the line's hover title, sub-1ms phases folded into an omitted count", () => {
  render(<TurnBlock turn={turnWith([roundTimingsItem("rt")])} />);
  const line = screen.getByTestId("system-notice-line");
  // llm, tools, persistence and overhead reach 1ms: one breakdown row each,
  // then one row folding the rest.
  expect((line.getAttribute("title") ?? "").split("\n")).toHaveLength(5);
  // context (8.625µs), prompt (83ns), history (12.5µs), after_action (500ns)
  // all round under 1ms; folded into a count, not shown as false "1ms" rows.
  expect(line.dataset.omittedPhases).toBe("4");
});

test("a round_timings item renders nothing expandable - no details element, no disclosure state to persist", () => {
  const { container } = render(<TurnBlock turn={turnWith([roundTimingsItem("rt")])} />);
  expect(container.querySelector("details")).toBeNull();
  expect(container.querySelector("summary")).toBeNull();
});

test("a round_timings item with no raw (older daemon) falls back to the plain prose line", () => {
  const oldItem = item("rt", { eventKind: "round_timings", text: "Round 0 total=1.5s llm=1.2s" });
  render(<TurnBlock turn={turnWith([oldItem])} />);
  expect(screen.getByTestId("system-notice-line").textContent).toBe("Round 0 total=1.5s llm=1.2s");
  expect(screen.queryByTestId("system-notice-timings")).toBeNull();
});

test("a round_timings item whose raw fails to narrow (malformed) falls back to the plain prose line", () => {
  const badItem = item("rt", {
    eventKind: "round_timings",
    text: "Round 0 total=1.5s",
    raw: { roundTimings: "garbage" },
  });
  render(<TurnBlock turn={turnWith([badItem])} />);
  expect(screen.getByTestId("system-notice-line").textContent).toBe("Round 0 total=1.5s");
});

// --- daemon warnings (#3387) -------------------------------------------------
// A daemon warning arrives as a systemMessage with eventKind "warning" and its
// title, hint and code on raw.warning. One that isn't informational is a
// failure a human should see: it renders as the warning block (the attention
// chip with its title, the message, the hint beneath), as a type:"warning"
// item does. An informational one keeps the quiet line at Full.

const fullConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "full" });

function renderTurnFull(turn: TurnModel) {
  return render(
    <TranscriptRenderProvider config={fullConfig} surface="readOnly" disclosureScope="sni:full">
      <TurnBlock turn={turn} />
    </TranscriptRenderProvider>,
  );
}

test("an uncoded daemon warning renders as the warning block, with its title, message and hint", () => {
  const warning = item("w", {
    eventKind: "warning",
    text: "inspect delegate attention: open delegates.jsonl: permission denied",
    raw: { warning: { title: "Evener error", hint: "Check the session's state directory." } },
  });
  renderTurnFull(turnWith([warning]));
  const block = screen.getByTestId("warning-item");
  expect(block.textContent).toContain("Evener error");
  expect(screen.getByTestId("warning-message").textContent).toBe(
    "inspect delegate attention: open delegates.jsonl: permission denied",
  );
  expect(screen.getByTestId("warning-hint").textContent).toBe("Check the session's state directory.");
  expect(screen.queryByTestId("system-notice-line")).toBeNull();
});

// A warning's words show once each (warningWords): a title-only warning's
// title is its message, under the generic chip, and a hint that repeats the
// message draws no second line.
test("a daemon warning with only a title reads it as its message, under the generic chip", () => {
  const titleOnly = item("t", { eventKind: "warning", text: " ", raw: { warning: { title: "Evener error" } } });
  renderTurnFull(turnWith([titleOnly]));
  expect(screen.getByTestId("warning-item").dataset.fallback).toBe("true");
  expect(screen.getByTestId("warning-message").textContent).toBe("Evener error");
});

test("a daemon warning whose hint repeats its message draws the hint once", () => {
  const repeated = item("r", { eventKind: "warning", text: "disk full", raw: { warning: { hint: "disk full" } } });
  renderTurnFull(turnWith([repeated]));
  expect(screen.getByTestId("warning-message").textContent).toBe("disk full");
  expect(screen.queryByTestId("warning-hint")).toBeNull();
});

test("an informational daemon warning keeps the quiet line", () => {
  const budget = item("b", {
    eventKind: "warning",
    text: "Output clamped to fit the context window",
    raw: { warning: { title: "Context budget", code: "context_budget" } },
  });
  renderTurnFull(turnWith([budget]));
  expect(screen.getByTestId("system-notice-line").textContent).toBe("Output clamped to fit the context window");
  expect(screen.queryByTestId("warning-item")).toBeNull();
});

// Like a failure, a daemon warning a human should see never folds into a run
// of lifecycle notices: at a collapsed level the group's summary would hide
// it behind "N system events" (#3387).
test("a daemon warning among lifecycle notices is never folded into their collapsed group", () => {
  const warning = item("w", {
    eventKind: "warning",
    text: "inspect delegate attention: permission denied",
    raw: { warning: { title: "Evener error" } },
  });
  renderTurnTools(turnWith([item("a"), item("b"), warning, item("c"), item("d")]));
  expect(screen.getByTestId("warning-item")).toBeTruthy();
  expect(screen.queryByTestId("system-notice-group")).toBeNull();
});

test("MCP recovery overlay stays quiet at full detail", () => {
  renderTurnFull(
    turnWith([
      item("recovery", {
        eventKind: "warning",
        text: "connection-1",
        raw: { warning: { code: WarningCodeMCPReconnected } },
      }),
    ]),
  );
  expect(screen.getByTestId("system-notice-line")).toBeTruthy();
  expect(screen.queryByTestId("warning-item")).toBeNull();
});

test("a clean quiet_yield notice renders in agent-message prose tokens with no disclosure, distinct from lifecycle lines", () => {
  const quiet = item("qy1", { eventKind: "quiet_yield", text: "quiet-line-sentinel" });
  const { container } = renderTurnTools(turnWith([quiet]));
  const quietLine = screen.getByTestId("system-notice-line");
  expect(quietLine.textContent?.trim()).toBe("quiet-line-sentinel");
  expect(quietLine.className).toBe(styles.quietYield);
  expect(quietLine.className).not.toBe(styles.line);
  expect(quietLine.getAttribute("data-message-body")).toBe("");
  expect(container.querySelector("details")).toBeNull();

  const css = readModuleCss(import.meta.url, "systemnoticeitem.module.css");
  const summaryBody = topRuleBlock(css, ".quietYieldSummary");
  expect(summaryBody).toMatch(/font-family:\s*var\(--font-prose\)/);
  expect(summaryBody).toMatch(/font-size:\s*var\(--font-size-prose\)/);
  expect(summaryBody).toMatch(/line-height:\s*var\(--line-height-prose\)/);
  expect(summaryBody).toMatch(/color:\s*var\(--ink-low\)/);
  const quietYieldBody = topRuleBlock(css, ".quietYield");
  expect(quietYieldBody).toMatch(/composes:\s*quietYieldSummary;/);
  expect(quietYieldBody).toMatch(/padding:\s*var\(--rhythm-line\)\s+0/);
  const lineBody = topRuleBlock(css, ".line");
  expect(lineBody).toMatch(/font-family:\s*var\(--font-sans\)/);
  expect(lineBody).toMatch(/font-size:\s*var\(--font-size-caption\)/);

  cleanup();
  renderTurnTools(turnWith([item("regular_1", { text: "model switched" })]));
  expect(screen.getByTestId("system-notice-line").className).toBe(styles.line);
});

test("a quiet_yield notice with demoted commentary renders collapsed by default even at full and opens to show commentary", () => {
  const quiet = item("qy2", {
    eventKind: "quiet_yield",
    text: "quiet-line-sentinel",
    raw: { commentary: "demoted-commentary-sentinel" },
  });
  renderTurnFull(turnWith([quiet]));
  const disclosure = screen.getByTestId("system-notice-quiet-yield") as HTMLDetailsElement;
  expect(disclosure.open).toBe(false);
  expect(disclosure.dataset.variant).toBe("quiet");
  expect(screen.queryByTestId("system-notice-quiet-yield-body")).toBeNull();
  expect(screen.queryByText("demoted-commentary-sentinel")).toBeNull();

  const summary = disclosure.querySelector(":scope > summary");
  if (!summary) throw new Error("missing summary");
  const summarySpan = summary.querySelector(`.${styles.quietYieldSummary}`);
  expect(summarySpan?.className).toBe(styles.quietYieldSummary);
  fireEvent.click(summary);

  expect(disclosure.open).toBe(true);
  expect(screen.getByTestId("system-notice-quiet-yield-body").textContent).toContain("demoted-commentary-sentinel");
});

test("a quiet_yield notice arriving after the Full baseline is active starts collapsed and preserves explicit opens", () => {
  const { rerender } = renderTurnFull(turnWith([item("initial_1")]));
  const quiet = item("qy_late", {
    eventKind: "quiet_yield",
    text: "quiet-line-sentinel",
    raw: { commentary: "late-commentary-sentinel" },
  });
  rerender(
    <TranscriptRenderProvider config={fullConfig} surface="readOnly" disclosureScope="sni:full">
      <TurnBlock turn={turnWith([item("initial_1"), quiet])} />
    </TranscriptRenderProvider>,
  );
  const disclosure = screen.getByTestId("system-notice-quiet-yield") as HTMLDetailsElement;
  expect(disclosure.open).toBe(false);
  expect(screen.queryByTestId("system-notice-quiet-yield-body")).toBeNull();

  const summary = disclosure.querySelector(":scope > summary");
  if (!summary) throw new Error("missing summary");
  fireEvent.click(summary);
  expect(disclosure.open).toBe(true);
});

// --- quiet_yield lines render as Markdown ----------------------------------
// The quiet-wait sentence an agent writes names the jobs it is waiting for as
// Markdown links; the line must show the labels and open the jobs in-app.

const OWNER = "02wMz5TxvEMoJEDTDGOTil";
const QUIET_JOB_A = `job_${OWNER}_000000000123`;
const QUIET_JOB_B = `job_${OWNER}_000000000124`;
const LABEL_A = "n=5 shootout";
const LABEL_B = "n=5 TB 2.1";
const quietThread = { ref: `local:${OWNER}`, cwd: "/workspace/project" } as ThreadModel;
const QUIET_WAIT = `Waiting quietly for [${LABEL_A}](${QUIET_JOB_A}) and [${LABEL_B}](${QUIET_JOB_B}) to finish.`;

function quietEntities(): ReadonlyMap<string, EntityView> {
  const job = (jobId: string, description: string): ActivityJob => ({
    jobId,
    ownerSessionId: OWNER,
    ownerRef: quietThread.ref,
    type: "shell",
    status: "running",
    terminal: false,
    background: true,
    hasOutput: false,
    description,
    command: "sleep 1",
    startedAt: "2026-09-13T20:00:00Z",
    outputBytes: 0,
  });
  const tree: ActivityTree = {
    revision: 1,
    root: {
      kind: "session",
      sessionId: OWNER,
      ref: quietThread.ref,
      label: "root",
      aggregate: "running",
      counts: { active: 2, failed: 0, completed: 0, complete: true },
      entries: [
        { kind: "shell", job: job(QUIET_JOB_A, "shootout") },
        { kind: "shell", job: job(QUIET_JOB_B, "TB 2.1") },
      ],
      branch: {},
    },
  };
  return buildEntityView({ sessionRef: quietThread.ref, tree, turns: [], stale: false, ended: false });
}

function renderQuietYield(text: string, extra: Partial<ItemModel> = {}) {
  const quiet = item("qy_links", { eventKind: "quiet_yield", text, ...extra });
  return render(
    <TranscriptRenderProvider
      config={toolsConfig}
      surface="readOnly"
      disclosureScope="sni:quiet-links"
      sessionRef={quietThread.ref}
      thread={quietThread}
      sourcePaneId="pane_fixture"
      entities={quietEntities()}
    >
      <TurnBlock turn={turnWith([quiet])} sessionRef={quietThread.ref} thread={quietThread} />
    </TranscriptRenderProvider>,
  );
}

function quietTranscripts() {
  return workspaceStore.getState().panes.filter((pane) => pane.type === "transcript");
}

test("a standalone quiet_yield line renders its Markdown links and opens the job", () => {
  renderQuietYield(QUIET_WAIT);
  const line = screen.getByTestId("system-notice-line");
  expect(line.textContent).not.toContain("job_");
  const link = screen.getByRole("link", { name: `${LABEL_A} job` });
  expect(link.getAttribute("href")).toBe(QUIET_JOB_A);

  fireEvent.click(link);
  expect(quietTranscripts()).toMatchObject([{ params: { ref: `job:${QUIET_JOB_A}`, parentRef: quietThread.ref } }]);
});

test("a quiet_yield summary link opens the job without toggling the disclosure", () => {
  renderQuietYield(QUIET_WAIT, { raw: { commentary: "Still watching." } });
  const disclosure = screen.getByTestId("system-notice-quiet-yield") as HTMLDetailsElement;
  const summary = disclosure.querySelector(":scope > summary");
  if (!summary) throw new Error("missing summary");
  expect(summary.textContent).not.toContain("job_");

  fireEvent.click(screen.getByRole("link", { name: `${LABEL_B} job` }));
  expect(disclosure.open).toBe(false);
  expect(quietTranscripts()).toMatchObject([{ params: { ref: `job:${QUIET_JOB_B}`, parentRef: quietThread.ref } }]);
});

test("an HTTPS link in a quiet_yield summary keeps normal navigation without toggling the disclosure", () => {
  renderQuietYield("Waiting on [release notes](https://example.com/notes) before continuing.", {
    raw: { commentary: "Companion note." },
  });
  const disclosure = screen.getByTestId("system-notice-quiet-yield") as HTMLDetailsElement;
  const link = screen.getByRole("link", { name: "release notes" });
  expect(link.getAttribute("href")).toBe("https://example.com/notes");

  const click = new MouseEvent("click", { bubbles: true, cancelable: true });
  fireEvent(link, click);
  expect(click.defaultPrevented).toBe(false);
  expect(disclosure.open).toBe(false);

  const summary = disclosure.querySelector(":scope > summary");
  if (!summary) throw new Error("missing summary");
  fireEvent.click(summary);
  expect(disclosure.open).toBe(true);
});
