import type { EntityView, ThreadModel, TranscriptMetadataVisibility } from "@evener/appwire-client";
import {
  contentVectorForConfig,
  makeTranscriptDisplayConfig,
  projectThread,
  scopedDisclosureId,
  type TranscriptDisplayConfigV1,
} from "@evener/appwire-client";
import { act, cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, test } from "vitest";
import {
  disclosureDefault,
  isDisclosureOpen,
  resetDisclosureStoreForTests,
  setDisclosureOpen,
} from "../widgets/disclosure/disclosureStore";
import {
  expandDetailsByDefault,
  summaryOpenByDefault,
  type TranscriptRenderContextValue,
  TranscriptRenderProvider,
  thinkingOpenByDefault,
  useTranscriptRenderContext,
} from "./renderContext";

const metadata: TranscriptMetadataVisibility = {
  roundTimings: false,
  tokenCounts: false,
  estimatedCost: false,
  systemEvents: false,
  promptEvents: false,
  hookExits: "none",
};

let observedContext: TranscriptRenderContextValue | undefined;

function ContextProbe() {
  const context = useTranscriptRenderContext();
  observedContext = context;
  return (
    <output
      data-testid="context-probe"
      data-config={context.config.content.kind === "preset" ? context.config.content.level : "custom"}
      data-eligible={context.eligibleDisclosureIds.join(",")}
      data-cwd={context.thread?.cwd ?? ""}
      data-delegates={String(context.thread?.delegates?.length ?? 0)}
    />
  );
}

afterEach(() => {
  cleanup();
  observedContext = undefined;
  resetDisclosureStoreForTests();
});

beforeEach(() => resetDisclosureStoreForTests());

test("keeps provider context identity across projection objects with equal semantic content", () => {
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "activity" });
  const firstProjection = { metadata: { ...metadata }, eligibleDisclosureIds: ["tool_a", "tool_b"] };
  const { rerender } = render(
    <TranscriptRenderProvider
      config={config}
      projection={firstProjection}
      surface="live"
      disclosureScope="live:token-flood"
    >
      <ContextProbe />
    </TranscriptRenderProvider>,
  );
  const firstContextValue = observedContext;
  if (firstContextValue === undefined) throw new Error("provider probe did not render");
  const firstContext = screen.getByTestId("context-probe").getAttribute("data-eligible");
  const secondProjection = { metadata: { ...metadata }, eligibleDisclosureIds: ["tool_a", "tool_b"] };
  rerender(
    <TranscriptRenderProvider
      config={{ ...config, advanced: { ...config.advanced } }}
      projection={secondProjection}
      surface="live"
      disclosureScope="live:token-flood"
    >
      <ContextProbe />
    </TranscriptRenderProvider>,
  );

  expect(observedContext).toBe(firstContextValue);
  expect(screen.getByTestId("context-probe").getAttribute("data-eligible")).toBe(firstContext);

  rerender(
    <TranscriptRenderProvider
      config={config}
      projection={{ metadata: { ...metadata, systemEvents: true }, eligibleDisclosureIds: ["tool_a", "tool_b"] }}
      surface="live"
      disclosureScope="live:token-flood"
    >
      <ContextProbe />
    </TranscriptRenderProvider>,
  );
  expect(observedContext).not.toBe(firstContextValue);
  expect(screen.getByTestId("context-probe").getAttribute("data-config")).toBe("activity");
});

test("does not key render-context identity on the entity map it no longer carries", () => {
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "activity" });
  const entities = new Map<string, EntityView>();
  const { rerender } = render(
    <TranscriptRenderProvider config={config} entities={entities}>
      <ContextProbe />
    </TranscriptRenderProvider>,
  );
  const firstContextValue = observedContext;
  if (firstContextValue === undefined) throw new Error("provider probe did not render");

  // Equal semantic content with a fresh config object keeps the identity.
  rerender(
    <TranscriptRenderProvider config={{ ...config }} entities={entities}>
      <ContextProbe />
    </TranscriptRenderProvider>,
  );
  expect(observedContext).toBe(firstContextValue);

  // The map moved to its own provider (EntityViewsProvider). Replacing it must
  // not mint a new render context, which would re-render every transcript
  // consumer below; only the entity provider's own consumers see the swap.
  const replacement = new Map(entities);
  rerender(
    <TranscriptRenderProvider config={config} entities={replacement}>
      <ContextProbe />
    </TranscriptRenderProvider>,
  );
  expect(observedContext).toBe(firstContextValue);
});

function DisclosureProbe({ id }: { id: string }) {
  const context = useTranscriptRenderContext();
  const scopedId = scopedDisclosureId(context.disclosureScope, id);
  const fallback = expandDetailsByDefault(context.config) || disclosureDefault(context.disclosureScope, id, false);
  return (
    <output data-testid={`disclosure-${id}`} data-open={isDisclosureOpen(scopedId, fallback) ? "true" : "false"} />
  );
}

const equivalentFull = makeTranscriptDisplayConfig({
  kind: "custom",
  ...contentVectorForConfig(makeTranscriptDisplayConfig({ kind: "preset", level: "full" })),
});
const namedFull = makeTranscriptDisplayConfig({ kind: "preset", level: "full" });

function baselineProvider(config: TranscriptDisplayConfigV1, eligibleDisclosureIds: readonly string[]) {
  return (
    <TranscriptRenderProvider config={config} disclosureScope="scope" eligibleDisclosureIds={eligibleDisclosureIds}>
      <DisclosureProbe id="tool-a" />
    </TranscriptRenderProvider>
  );
}

test("a round-keyed thought's close is cleared when the Full baseline reaches its display key", () => {
  // The thinking disclosure keys by the round display key, and the projector's
  // baseline inventory names that same key (see the projector's own test), so
  // entering Full clears an earlier close and the row reopens.
  const thought = {
    id: "item_reasoning_1_0",
    turnId: "t1",
    type: "reasoning",
    status: "completed",
    text: "",
    roundId: "r-thought",
    reasoningSummaries: [["oval"]],
  };
  const model = { turns: [{ id: "t1", status: "completed", items: [thought] }] } as unknown as ThreadModel;
  const tools = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  const full = makeTranscriptDisplayConfig({ kind: "preset", level: "full" });
  const inventoryAt = (config: TranscriptDisplayConfigV1) => projectThread(model, config).eligibleDisclosureIds;
  const providerAt = (config: TranscriptDisplayConfigV1) => (
    <TranscriptRenderProvider config={config} disclosureScope="scope-round" eligibleDisclosureIds={inventoryAt(config)}>
      <DisclosureProbe id="round:r-thought:reasoning" />
    </TranscriptRenderProvider>
  );
  const open = () => screen.getByTestId("disclosure-round:r-thought:reasoning").dataset.open;

  expect(inventoryAt(full)).toEqual(["round:r-thought:reasoning"]);
  const view = render(providerAt(full));
  expect(open()).toBe("true");
  // The reader closes it at Full; the choice stands while Full holds.
  act(() => setDisclosureOpen(scopedDisclosureId("scope-round", "round:r-thought:reasoning"), false));
  expect(open()).toBe("false");
  // Tools keeps the compact row's own fallback: not part of that inventory.
  view.rerender(providerAt(tools));
  expect(open()).toBe("false");
  // Back to Full: the open-everything baseline clears the earlier close.
  view.rerender(providerAt(full));
  expect(open()).toBe("true");

  cleanup();
});

test("only named Full establishes a baseline across equivalent Custom transitions", () => {
  const { rerender, unmount } = render(
    baselineProvider(makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }), ["tool-a"]),
  );

  act(() => setDisclosureOpen(scopedDisclosureId("scope", "tool-a"), false));
  rerender(baselineProvider(equivalentFull, ["tool-a"]));
  expect(screen.getByTestId("disclosure-tool-a").dataset.open).toBe("false");

  rerender(baselineProvider(namedFull, ["tool-a"]));
  expect(screen.getByTestId("disclosure-tool-a").dataset.open).toBe("true");

  act(() => setDisclosureOpen(scopedDisclosureId("scope", "tool-a"), false));
  rerender(baselineProvider(namedFull, ["tool-a"]));
  expect(screen.getByTestId("disclosure-tool-a").dataset.open).toBe("false");

  rerender(baselineProvider(equivalentFull, ["tool-a"]));
  expect(screen.getByTestId("disclosure-tool-a").dataset.open).toBe("false");

  unmount();
  resetDisclosureStoreForTests();
  render(baselineProvider(equivalentFull, ["tool-a"]));
  expect(screen.getByTestId("disclosure-tool-a").dataset.open).toBe("true");
  cleanup();
  render(baselineProvider(namedFull, ["tool-a"]));
  expect(screen.getByTestId("disclosure-tool-a").dataset.open).toBe("true");
});

test("refreshes a mounted Full baseline for new rows without reopening a manual close", () => {
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "full" });
  const { rerender } = render(
    <TranscriptRenderProvider
      config={config}
      surface="live"
      disclosureScope="live:baseline"
      eligibleDisclosureIds={["old"]}
    >
      <DisclosureProbe id="old" />
      <DisclosureProbe id="new" />
    </TranscriptRenderProvider>,
  );
  expect(screen.getByTestId("disclosure-old").getAttribute("data-open")).toBe("true");
  act(() => setDisclosureOpen(scopedDisclosureId("live:baseline", "old"), false));
  rerender(
    <TranscriptRenderProvider
      config={config}
      surface="live"
      disclosureScope="live:baseline"
      eligibleDisclosureIds={["old", "new"]}
    >
      <DisclosureProbe id="old" />
      <DisclosureProbe id="new" />
    </TranscriptRenderProvider>,
  );
  expect(screen.getByTestId("disclosure-old").getAttribute("data-open")).toBe("false");
  expect(screen.getByTestId("disclosure-new").getAttribute("data-open")).toBe("true");
});

test("clears a stale pre-baseline close when a row becomes eligible", () => {
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "full" });
  act(() => setDisclosureOpen(scopedDisclosureId("live:stale", "new"), false));
  render(
    <TranscriptRenderProvider
      config={config}
      surface="live"
      disclosureScope="live:stale"
      eligibleDisclosureIds={["new"]}
    >
      <DisclosureProbe id="new" />
    </TranscriptRenderProvider>,
  );
  expect(screen.getByTestId("disclosure-new").getAttribute("data-open")).toBe("true");
});

test("refreshes snapshot-derived renderer inputs when only ThreadModel identity changes", () => {
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  const firstThread = { cwd: "/first", delegates: [{ delegateId: "delegate-1" }] } as unknown as ThreadModel;
  const secondThread = {
    cwd: "/second",
    delegates: [{ delegateId: "delegate-1" }, { delegateId: "delegate-2" }],
  } as unknown as ThreadModel;
  const projection = { metadata: { ...metadata }, eligibleDisclosureIds: ["tool"] };
  const { rerender } = render(
    <TranscriptRenderProvider
      config={config}
      projection={projection}
      surface="live"
      disclosureScope="live:snapshot"
      thread={firstThread}
    >
      <ContextProbe />
    </TranscriptRenderProvider>,
  );
  const firstContextValue = observedContext;
  expect(screen.getByTestId("context-probe").getAttribute("data-cwd")).toBe("/first");
  expect(screen.getByTestId("context-probe").getAttribute("data-delegates")).toBe("1");
  rerender(
    <TranscriptRenderProvider
      config={{ ...config, advanced: { ...config.advanced } }}
      projection={{ metadata: { ...metadata }, eligibleDisclosureIds: ["tool"] }}
      surface="live"
      disclosureScope="live:snapshot"
      thread={secondThread}
    >
      <ContextProbe />
    </TranscriptRenderProvider>,
  );
  expect(observedContext).not.toBe(firstContextValue);
  expect(screen.getByTestId("context-probe").getAttribute("data-cwd")).toBe("/second");
  expect(screen.getByTestId("context-probe").getAttribute("data-delegates")).toBe("2");
});

test("keeps provider context identity when a new ThreadModel keeps every context-read field unchanged", () => {
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  const delegates = [{ delegateId: "delegate-1" }];
  const firstThread = {
    ref: "local:s",
    name: "Session",
    cwd: "/workspace",
    artifactsDir: "/artifacts",
    scratchDir: "/scratch",
    delegates,
    tasks: { total: 1, done: 0, current: { id: 1, description: "active" } },
    turns: [{ id: "t1", status: "inProgress", items: [] }],
  } as unknown as ThreadModel;
  const secondThread = {
    ...firstThread,
    tasks: { total: 2, done: 0, current: { id: 1, description: "active" } },
    turns: [{ id: "t1", status: "inProgress", items: [{ id: "delta", type: "agentMessage" }] }],
  } as unknown as ThreadModel;
  const projection = { metadata: { ...metadata }, eligibleDisclosureIds: ["tool"] };
  const { rerender } = render(
    <TranscriptRenderProvider
      config={config}
      projection={projection}
      surface="live"
      disclosureScope="live:delta-stable"
      thread={firstThread}
    >
      <ContextProbe />
    </TranscriptRenderProvider>,
  );
  const firstContextValue = observedContext;
  if (firstContextValue === undefined) throw new Error("provider probe did not render");

  rerender(
    <TranscriptRenderProvider
      config={config}
      projection={{ metadata: { ...metadata }, eligibleDisclosureIds: ["tool"] }}
      surface="live"
      disclosureScope="live:delta-stable"
      thread={secondThread}
    >
      <ContextProbe />
    </TranscriptRenderProvider>,
  );
  expect(observedContext).toBe(firstContextValue);

  rerender(
    <TranscriptRenderProvider
      config={config}
      projection={{ metadata: { ...metadata }, eligibleDisclosureIds: ["tool"] }}
      surface="live"
      disclosureScope="live:delta-stable"
      thread={{ ...secondThread, name: "Renamed" } as unknown as ThreadModel}
    >
      <ContextProbe />
    </TranscriptRenderProvider>,
  );
  expect(observedContext).not.toBe(firstContextValue);
});

test("summaryOpenByDefault returns false for chat/intent and true for tools/activity/full", () => {
  expect(summaryOpenByDefault({ content: { kind: "preset", level: "chat" } } as TranscriptDisplayConfigV1)).toBe(false);
  expect(summaryOpenByDefault({ content: { kind: "preset", level: "intent" } } as TranscriptDisplayConfigV1)).toBe(
    false,
  );
  expect(summaryOpenByDefault({ content: { kind: "preset", level: "tools" } } as TranscriptDisplayConfigV1)).toBe(true);
  expect(summaryOpenByDefault({ content: { kind: "preset", level: "activity" } } as TranscriptDisplayConfigV1)).toBe(
    true,
  );
  expect(summaryOpenByDefault({ content: { kind: "preset", level: "full" } } as TranscriptDisplayConfigV1)).toBe(true);
});

test("thinkingOpenByDefault returns true only for the full preset", () => {
  expect(thinkingOpenByDefault({ content: { kind: "preset", level: "chat" } } as TranscriptDisplayConfigV1)).toBe(
    false,
  );
  expect(thinkingOpenByDefault({ content: { kind: "preset", level: "intent" } } as TranscriptDisplayConfigV1)).toBe(
    false,
  );
  expect(thinkingOpenByDefault({ content: { kind: "preset", level: "tools" } } as TranscriptDisplayConfigV1)).toBe(
    false,
  );
  expect(thinkingOpenByDefault({ content: { kind: "preset", level: "activity" } } as TranscriptDisplayConfigV1)).toBe(
    false,
  );
  expect(thinkingOpenByDefault({ content: { kind: "preset", level: "full" } } as TranscriptDisplayConfigV1)).toBe(true);
});

test("switching off custom reasoning keeps traces closed despite saved expansion", () => {
  const vector = contentVectorForConfig(namedFull);
  expect(thinkingOpenByDefault(makeTranscriptDisplayConfig({ kind: "custom", ...vector, reasoning: false }))).toBe(
    false,
  );
  expect(thinkingOpenByDefault(equivalentFull)).toBe(true);
});
