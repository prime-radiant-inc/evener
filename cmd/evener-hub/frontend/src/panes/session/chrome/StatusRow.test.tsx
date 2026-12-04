import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import type { ThreadModel } from "@evener/appwire-client";
import { applyNotification, effortLabel, hydrateThread } from "@evener/appwire-client";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, test } from "vitest";
import { resetConnectionStoreForTests } from "../../../stores/connection";
import { resetThreadsStoreForTests } from "../../../stores/threads";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { ALL_CAPABILITIES as CAPABILITIES } from "../../../threadTestUtils";
import { Toast } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import rawMeterStyles from "../../../widgets/meter/meter.module.css";
import { resetToastStoreForTests } from "../../../widgets/toast/store";
import rawModelSwitchStyles from "./modelswitch.module.css";
import { StatusRow } from "./StatusRow";
import statusRowStyles from "./statusrow.module.css";

const here = dirname(fileURLToPath(import.meta.url));

test("status CSS declares the approved 560, 480, and 400px compression thresholds", () => {
  const css = readFileSync(join(here, "statusrow.module.css"), "utf8");
  expect(css).toContain("@container (max-width: 559px)");
  expect(css).toContain("@container (max-width: 479px)");
  expect(css).toContain("@container (max-width: 399px)");
});

test("phone status CSS reserves a visible model label without dropping fixed facts", () => {
  const rowCss = readFileSync(join(here, "statusrow.module.css"), "utf8");
  const phoneBlock = /@container \(max-width: 399px\) \{([\s\S]*?)\n\}/.exec(rowCss)?.[1] ?? "";
  expect(phoneBlock).toContain("gap: var(--space-1)");

  const ultraNarrowBlock = /@container \(max-width: 132px\) \{([\s\S]*?)\n\}/.exec(rowCss)?.[1] ?? "";
  expect(ultraNarrowBlock).toContain(".context");
  expect(ultraNarrowBlock).toContain(".queue");
  expect(ultraNarrowBlock).toContain("display: none");

  // The trigger's own half of that compression moved behind its shrink prop,
  // so the row no longer pierces the Popover button's DOM.
  const triggerCss = readFileSync(join(here, "modelswitch.module.css"), "utf8");
  const triggerPhoneBlock = /@container \(max-width: 399px\) \{([\s\S]*?)\n\}/.exec(triggerCss)?.[1] ?? "";
  expect(triggerPhoneBlock).toContain("padding-inline: 0");
  expect(triggerPhoneBlock).toContain("min-width: 1rem");
});

function testModel(overrides: Partial<ThreadModel> = {}): ThreadModel {
  const { jobsTreeRevision = null, ...rest } = overrides;
  return {
    ref: "ref_a",
    threadId: "thr_a",
    name: "",
    status: { type: "idle" },
    modelProvider: "anthropic/claude-sonnet-4-5",
    model: "anthropic/claude-sonnet-4-5",
    visionModel: "",
    askPending: false,
    awaitingAnswer: false,
    pendingEscalations: [],
    turns: [],
    queue: null,
    tasks: null,
    jobsUpdatedAt: null,
    lastFrameAt: 0,
    capabilities: CAPABILITIES,
    goal: null,
    humanNote: "",
    agentNote: "",
    sessionUrls: [],
    contextUsed: 0,
    contextWindow: 0,
    contextPressure: 0,
    contextAssumed: false,
    compactionThreshold: 0,
    usage: null,
    workMillis: 0,
    reasoningEffortLevels: [],
    supportsReasoning: false,
    cwd: "/tmp/project",
    ...rest,
    jobsTreeRevision,
  };
}

/** A running session: the clock only reports an IN-FLIGHT turn, so it needs a
 * live turn anchor, not just an "active" status. */
function runningModel(overrides: Partial<ThreadModel> = {}): ThreadModel {
  return testModel({
    status: { type: "active" },
    activeTurnId: "turn_1",
    activeTurnStartedAt: new Date(1_000_000).toISOString(),
    ...overrides,
  });
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  // Toasts are module state and outlive cleanup(); without this a toast from
  // an earlier test here is still on screen when "a failed setReasoningEffort call surfaces an error
  // toast" below renders its own <Toast/> and looks for its own text.
  resetToastStoreForTests();
});

// --- what the strip does NOT carry any more --------------------------------
//
// The strip's job is "what makes me act in the next minute", not "every fact
// about this session". Each removal below has a specific home instead, and each
// of these tests exists to keep the fact from creeping back onto this altitude.

// The pane header already renders Cadence for this session (Session.tsx passes
// it to PaneScaffold), so a second dot two rows down restated it.
test("no state dot: the pane header already carries this session's cadence", () => {
  render(<StatusRow sessionRef="ref_a" model={runningModel()} now={1_000_000} />);
  expect(screen.queryByRole("img", { name: "Working" })).toBeNull();
});

// The composer's inline mount places the whole fact run beside the verbs;
// the footer keeps it at the leading edge.
test("align end packs the facts to the far end", () => {
  render(<StatusRow sessionRef="ref_a" model={runningModel()} now={1_000_000} align="end" />);
  expect(screen.getByTestId("status-row").className.split(" ")).toContain(statusRowStyles.rowEnd);
});

test("the default row keeps its leading edge", () => {
  render(<StatusRow sessionRef="ref_a" model={runningModel()} now={1_000_000} />);
  expect(screen.getByTestId("status-row").className.split(" ")).not.toContain(statusRowStyles.rowEnd);
});

// cwd / branch / project can't change mid-session, so they are reference
// material rather than status - DetailsPanel is where they live now (and
// DetailsPanel.test.tsx owns their behavior).
test("no location cluster: cwd, branch and project belong to the details sheet", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={runningModel({ gitBranch: "feature/x", projectPath: "/proj", cwd: "/proj/wt" })}
      now={1_000_000}
    />,
  );
  expect(screen.queryByTestId("status-row-location")).toBeNull();
  expect(screen.getByTestId("status-row").textContent).not.toContain("/proj/wt");
  expect(screen.getByTestId("status-row").textContent).not.toContain("feature/x");
});

// Raw token counts and cost are not part of the footer anymore.
test.each([
  {
    status: { type: "active" as const },
    activeTurnId: "turn_1",
    failedToolCalls: 4,
    cost: "~$1.23",
    usage: { inputTokens: 1_500, outputTokens: 320 },
  },
  {
    status: { type: "notLoaded" as const },
    failedToolCalls: 4,
    cost: "~$1.23",
    workMillis: 90_000,
    usage: { inputTokens: 1_500, outputTokens: 320 },
  },
])(
  "omits failure count, cost, and raw token counts from the footer in representative lifecycle states",
  (overrides) => {
    render(<StatusRow sessionRef="ref_a" model={testModel(overrides)} now={1_000_000} />);
    expect(screen.queryByTestId("status-row-failures")).toBeNull();
    expect(screen.queryByTestId("status-row-cost")).toBeNull();
    expect(screen.getByTestId("status-row").textContent).not.toContain("failed");
    expect(screen.getByTestId("status-row").textContent).not.toContain("~$1.23");
    expect(screen.getByTestId("status-row").textContent).not.toContain("↑");
    expect(screen.getByTestId("status-row").textContent).not.toContain("↓");
  },
);

test("groups model and effort visually while retaining two independent controls", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({
        supportsReasoning: true,
        reasoningEffortLevels: ["low", "medium", "high"],
        reasoningEffort: "medium",
      })}
      now={1_000_000}
    />,
  );
  const identity = screen.getByTestId("status-row-identity");
  expect(identity.contains(screen.getByTestId("model-switch-trigger"))).toBe(true);
  expect(identity.contains(screen.getByRole("combobox", { name: /reasoning effort/i }))).toBe(true);
  expect(identity.children).toHaveLength(2);
});

test("the row asks the model trigger to shrink rather than widen", () => {
  render(<StatusRow sessionRef="ref_a" model={testModel()} now={1000} />);
  expect(screen.getByTestId("model-switch-trigger").className.split(" ")).toContain(rawModelSwitchStyles.triggerShrink);
});

// --- model switcher ---------------------------------------------------------

test("shows a single model label when provider and model are still the same string (cold-hydrate shape)", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({ modelProvider: "anthropic/claude-sonnet-4-5", model: "anthropic/claude-sonnet-4-5" })}
      now={1000}
    />,
  );
  expect(screen.getByTestId("model-switch-value").textContent).toBe("anthropic/claude-sonnet-4-5");
});

test("shows provider/model once a live thread/model/changed has actually split them apart", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({ modelProvider: "anthropic", model: "claude-opus-5" })}
      now={1000}
    />,
  );
  expect(screen.getByTestId("model-switch-value").textContent).toBe("anthropic/claude-opus-5");
});

// A live switch to an equal provider/model pair (the bundled
// kimi-for-coding/kimi-for-coding instance) must keep the running row marked
// after the notification, not only once a snapshot supplies a profile. The
// trigger keeps its collapsed single-string label either way.
test("keeps the picker's running row marked after a live switch to an equal provider/model pair", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => ({ data: [{ provider: "kimi-for-coding", model: "kimi-for-coding" }] }));

  const hydrated = hydrateThread(
    {
      thread: {
        id: "thr_a",
        sessionId: "sess_a",
        preview: "",
        ephemeral: false,
        modelProvider: "kimi-for-coding",
        createdAt: 1000,
        updatedAt: 1000,
        status: { type: "idle" },
        cwd: "/tmp/project",
        cliVersion: "1.0.0",
        source: "evener",
        evener: {
          ref: "ref_a",
          capabilities: CAPABILITIES,
          queue: { revision: 0 },
          profile: "kimi-for-coding",
        },
      },
    },
    "ref_a",
    1000,
  );
  const switched = applyNotification(
    hydrated,
    {
      method: "thread/model/changed",
      params: { threadId: "thr_a", ref: "ref_a", modelProvider: "kimi-for-coding", model: "kimi-for-coding" },
    },
    2000,
  );

  render(<StatusRow sessionRef="ref_a" model={switched} now={2000} />);
  expect(screen.getByTestId("model-switch-value").textContent).toBe("kimi-for-coding");
  await user.click(screen.getByTestId("model-switch-trigger"));
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(1));
  expect(screen.getByRole("option", { name: /kimi-for-coding/i }).getAttribute("aria-selected")).toBe("true");
});

// composition proof only - ModelSwitch.test.tsx owns the full picker
// behavior (loading/filter/pick/failure); this just confirms StatusRow
// actually wires the ModelSwitch trigger in, for the SAME sessionRef.
test("wires the model-switch trigger in, acting on the SAME sessionRef passed to StatusRow", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => ({ data: [{ provider: "openai", model: "gpt-5.5" }] }));
  let called: unknown;
  fake.on("thread/model/set", (params) => {
    called = params;
    return {};
  });

  render(<StatusRow sessionRef="ref_a" model={testModel()} now={1000} />);
  await user.click(screen.getByTestId("model-switch-trigger"));
  // Named "Model" (widgets/modelCatalog's own aria-label); the effort control's
  // own combobox is named "Reasoning effort", so this is unambiguous even
  // though both roles now live on the same row.
  const combobox = await screen.findByRole("combobox", { name: "Model" });
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(1));
  await user.clear(combobox);
  await user.keyboard("gpt");
  await waitFor(() => expect(screen.getByRole("option", { name: /gpt-5\.5/i })).toBeTruthy());
  await user.click(screen.getByRole("option", { name: /gpt-5\.5/i }));

  await waitFor(() => expect(called).toEqual({ ref: "ref_a", modelProvider: "openai", model: "gpt-5.5" }));
});

// --- reasoning effort switcher ----------------------------------------------
//
// The effort control lost its bordered <select> box and became the same kind of
// quiet value-as-trigger the model switcher is - but it is STILL a real native
// <select> underneath, so every one of these behavior tests holds unchanged.

test("renders no reasoning-effort control when the model doesn't support reasoning and has no current value", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({ supportsReasoning: false, reasoningEffortLevels: [] })}
      now={1000}
    />,
  );
  expect(screen.queryByRole("combobox", { name: /reasoning effort/i })).toBeNull();
  expect(screen.queryByTestId("status-row-effort")).toBeNull();
});

test("renders an interactive select from reasoningEffortLevels, valued at the current reasoningEffort", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({
        supportsReasoning: true,
        reasoningEffortLevels: ["low", "medium", "high"],
        reasoningEffort: "medium",
      })}
      now={1000}
    />,
  );
  const select = screen.getByRole("combobox", { name: /reasoning effort/i }) as HTMLSelectElement;
  expect(select.value).toBe("medium");
  // A leading "(default)" option (value "") heads the ladder so an unset
  // effort has an honest home to sit at - see the none-vs-default tests below.
  expect(Array.from(select.options).map((o) => o.value)).toEqual(["", "low", "medium", "high"]);
});

// The visible readout is a separate, aria-hidden element laid UNDER the
// transparent select, so it has to track the same value or the row would show
// one thing and speak another.
test("the visible readout shows the same value the select carries", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({ supportsReasoning: true, reasoningEffortLevels: ["low", "high"], reasoningEffort: "high" })}
      now={1000}
    />,
  );
  expect(screen.getByTestId("status-row-effort-value").textContent).toBe("high");
});

// Losing the box must not cost the control its keyboard operability or its
// accessible name - the whole point of laying a real <select> over the readout
// rather than drawing a fake trigger.
test("the effort control is still keyboard-focusable and accessibly named without its box", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({ supportsReasoning: true, reasoningEffortLevels: ["low", "high"], reasoningEffort: "low" })}
      now={1000}
    />,
  );
  const select = screen.getByRole("combobox", { name: /reasoning effort/i }) as HTMLSelectElement;
  select.focus();
  expect(document.activeElement).toBe(select);
  expect(select.disabled).toBe(false);
});

// The readout is aria-hidden precisely so the value isn't announced twice (the
// select already speaks it).
test("the visible readout is hidden from assistive tech, so the value is spoken once", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({ supportsReasoning: true, reasoningEffortLevels: ["low", "high"], reasoningEffort: "low" })}
      now={1000}
    />,
  );
  expect(screen.getByTestId("status-row-effort-value").getAttribute("aria-hidden")).toBe("true");
});

// The wire CAN emit supportsReasoning:true with an empty ladder: the daemon's
// Profile sets p.reasoning and p.effortLevels from independent conditions
// (agent/provider/profile.go:454 vs :442), and the reducer coerces the absent
// ladder to [] (reducer.ts:263). Restore the legacy 4-level fallback
// (model-switch.js:30 DEFAULT_EFFORT_LEVELS) so a reasoning model still gets a
// switcher; the daemon clamps to what it actually accepts.
test("falls back to the default effort ladder when the model reasons but names no levels", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({ supportsReasoning: true, reasoningEffortLevels: [], reasoningEffort: "medium" })}
      now={1000}
    />,
  );
  const select = screen.getByRole("combobox", { name: /reasoning effort/i }) as HTMLSelectElement;
  expect(select.value).toBe("medium");
  expect(Array.from(select.options).map((o) => o.value)).toEqual(["", "minimal", "low", "medium", "high"]);
});

// none-vs-(default): an unset reasoning effort is the model running on its own
// default, NOT the user having picked a level. With no resolved tier (an older
// daemon, an unresolved row) it must read "(default)", never the first ladder
// level (which a value-"" select would otherwise display) and never a literal
// "none".
test("an unset reasoning effort with no resolved tier shows as (default), never the first ladder level or an explicit 'none'", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({ supportsReasoning: true, reasoningEffortLevels: ["low", "medium", "high"] })}
      now={1000}
    />,
  );
  const select = screen.getByRole("combobox", { name: /reasoning effort/i }) as HTMLSelectElement;
  expect(select.value).toBe("");
  const ladder = ["low", "medium", "high"];
  expect(select.options[select.selectedIndex]?.textContent).toBe(effortLabel("", ladder));
  expect(select.options[select.selectedIndex]?.textContent).not.toBe(effortLabel("low", ladder));
  expect(Array.from(select.options).map((o) => o.value)).not.toContain("none");
  // The VISIBLE readout must say the same thing - a quiet trigger whose face
  // showed "low" while its select sat at "" would be the exact lie this rule
  // exists to prevent.
  expect(screen.getByTestId("status-row-effort-value").textContent).toBe(effortLabel("", ladder));
});

function effortOptionText(select: HTMLSelectElement, value: string): string | null | undefined {
  return Array.from(select.options).find((option) => option.value === value)?.textContent;
}

// When the daemon resolves the tier an unset effort runs at, the closed
// readout shows that tier - what the session actually runs at - exactly as it
// would show the tier pinned, while the open list keeps the unset option as
// its own "<tier> (default)" choice so following the default stays distinct
// from pinning it.
test("an unset effort shows its resolved tier when closed, and the open list marks that tier as the default", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({
        supportsReasoning: true,
        reasoningEffortLevels: ["low", "medium", "high"],
        defaultReasoningEffort: "high",
      })}
      now={1000}
    />,
  );
  const select = screen.getByRole("combobox", { name: /reasoning effort/i }) as HTMLSelectElement;
  expect(select.value).toBe("");
  const pinned = effortOptionText(select, "high");
  expect(pinned).toBeDefined();
  expect(screen.getByTestId("status-row-effort-value").textContent).toBe(pinned);
  // The unset option names the resolved tier but is not that tier pinned.
  const unset = effortOptionText(select, "");
  expect(unset).toContain("high");
  expect(unset).not.toBe(pinned);
  expect(Array.from(select.options).map((o) => o.value)).toEqual(["", "low", "medium", "high"]);
});

test("a pinned effort shows itself, whatever the unset effort would resolve to", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({
        supportsReasoning: true,
        reasoningEffortLevels: ["low", "medium", "high"],
        reasoningEffort: "low",
        defaultReasoningEffort: "high",
      })}
      now={1000}
    />,
  );
  const select = screen.getByRole("combobox", { name: /reasoning effort/i }) as HTMLSelectElement;
  expect(select.value).toBe("low");
  expect(screen.getByTestId("status-row-effort-value").textContent).toBe(effortOptionText(select, "low"));
});

// Wire-true: the resolved tier rides the thread snapshot, and a model switch
// replaces it with the new model's, so the readout never names the previous
// model's default.
test("the resolved tier comes off the thread snapshot and follows a model switch", () => {
  const hydrated = hydrateThread(
    {
      thread: {
        id: "thr_a",
        sessionId: "sess_a",
        preview: "",
        ephemeral: false,
        modelProvider: "anthropic/claude-sonnet-4-5",
        createdAt: 1000,
        updatedAt: 1000,
        status: { type: "idle" },
        cwd: "/tmp/project",
        cliVersion: "1.0.0",
        source: "evener",
        evener: {
          ref: "ref_a",
          capabilities: CAPABILITIES,
          queue: { revision: 0 },
          reasoningEffortLevels: ["low", "medium", "high"],
          supportsReasoning: true,
          defaultReasoningEffort: "medium",
        },
      },
    },
    "ref_a",
    1000,
  );

  const { rerender } = render(<StatusRow sessionRef="ref_a" model={hydrated} now={1000} />);
  const select = () => screen.getByRole("combobox", { name: /reasoning effort/i }) as HTMLSelectElement;
  expect(select().value).toBe("");
  expect(screen.getByTestId("status-row-effort-value").textContent).toBe(effortOptionText(select(), "medium"));

  const switched = applyNotification(
    hydrated,
    {
      method: "thread/model/changed",
      params: {
        threadId: "thr_a",
        ref: "ref_a",
        modelProvider: "anthropic",
        model: "claude-opus-4-1",
        reasoningEffortLevels: ["low", "high", "max"],
        supportsReasoning: true,
        defaultReasoningEffort: "max",
      },
    },
    2000,
  );
  rerender(<StatusRow sessionRef="ref_a" model={switched} now={2000} />);
  expect(select().value).toBe("");
  expect(screen.getByTestId("status-row-effort-value").textContent).toBe(effortOptionText(select(), "max"));
  expect(effortOptionText(select(), "")).toContain("max");
});

// "none" is an explicit off the user chose (llm.ReasoningEffortNone), distinct
// from unset: a session running at "none" must say so, never masquerade as
// "(default)" (which now means "the session default applies"), and a ladder
// that lists "none" offers it as its own labelled option.
test("shows a current 'none' effort as its own selected 'none (off)' option, distinct from (default)", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({
        supportsReasoning: true,
        reasoningEffortLevels: ["none", "low", "medium", "high"],
        reasoningEffort: "none",
      })}
      now={1000}
    />,
  );
  const select = screen.getByRole("combobox", { name: /reasoning effort/i }) as HTMLSelectElement;
  expect(select.value).toBe("none");
  const ladder = ["none", "low", "medium", "high"];
  expect(select.options[select.selectedIndex]?.textContent).toBe(effortLabel("none", ladder));
  expect(select.options[select.selectedIndex]?.textContent).not.toBe(effortLabel("", ladder));
  expect(Array.from(select.options).map((o) => o.value)).toEqual(["", "none", "low", "medium", "high"]);
  expect(screen.getByTestId("status-row-effort-value").textContent).toBe(effortLabel("none", ladder));
});

// A model whose ladder has no "none" level cannot actually turn thinking off:
// an explicit none omits the field and the provider default applies, so the
// label must not claim "off".
test("a current 'none' on a model without an off level reads 'none (provider default)'", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({
        supportsReasoning: true,
        reasoningEffortLevels: ["low", "medium", "high"],
        reasoningEffort: "none",
      })}
      now={1000}
    />,
  );
  const select = screen.getByRole("combobox", { name: /reasoning effort/i }) as HTMLSelectElement;
  expect(select.value).toBe("none");
  const ladder = ["low", "medium", "high"];
  // Not the "off" label a ladder listing "none" would earn.
  expect(select.options[select.selectedIndex]?.textContent).toBe(effortLabel("none", ladder));
  expect(select.options[select.selectedIndex]?.textContent).not.toBe(effortLabel("none", ["none", ...ladder]));
  expect(Array.from(select.options).map((o) => o.value)).toEqual(["", "low", "medium", "high", "none"]);
  expect(screen.getByTestId("status-row-effort-value").textContent).toBe(effortLabel("none", ladder));
});

test("changing the reasoning-effort select calls setReasoningEffort with the new level", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let called: unknown;
  fake.on("thread/reasoning-effort/set", (params) => {
    called = params;
    return {};
  });

  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({
        supportsReasoning: true,
        reasoningEffortLevels: ["low", "medium", "high"],
        reasoningEffort: "medium",
      })}
      now={1000}
    />,
  );
  const select = screen.getByRole("combobox", { name: /reasoning effort/i });
  await user.selectOptions(select, "high");

  await waitFor(() => expect(called).toEqual({ ref: "ref_a", reasoningEffort: "high" }));
});

test("a failed setReasoningEffort call surfaces an error toast", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("thread/reasoning-effort/set", () => {
    throw new Error("boom");
  });

  render(
    <>
      <StatusRow
        sessionRef="ref_a"
        model={testModel({ supportsReasoning: true, reasoningEffortLevels: ["low", "high"], reasoningEffort: "low" })}
        now={1000}
      />
      <Toast />
    </>,
  );
  await user.selectOptions(screen.getByRole("combobox", { name: /reasoning effort/i }), "high");

  await screen.findByText(/boom/i);
});

test("a reasoning model with a current effort but no named ladder gets the default-ladder switcher, valued at that effort", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({ supportsReasoning: true, reasoningEffortLevels: [], reasoningEffort: "high" })}
      now={1000}
    />,
  );
  const select = screen.getByRole("combobox", { name: /reasoning effort/i }) as HTMLSelectElement;
  expect(select.value).toBe("high");
  expect(Array.from(select.options).map((o) => o.value)).toEqual(["", "minimal", "low", "medium", "high"]);
});

// A cold (not-loaded, daemonless) session reads its reasoning trio from the
// hub's past-entry projection — current effort from the saved Config, ladder
// and supportsReasoning from the registry row — so the effort control renders
// beside the model picker without a live daemon, and a pick sends the same
// wire call the hub resumes the session behind.
test("a not-loaded session with the hub-stamped trio renders the effort control and a pick sends the wire call", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let called: unknown;
  fake.on("thread/reasoning-effort/set", (params) => {
    called = params;
    return {};
  });

  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({
        status: { type: "notLoaded" },
        reasoningEffort: "high",
        reasoningEffortLevels: ["low", "medium", "high", "xhigh"],
        supportsReasoning: true,
      })}
      now={1000}
    />,
  );
  const select = screen.getByRole("combobox", { name: /reasoning effort/i }) as HTMLSelectElement;
  expect(select.value).toBe("high");
  await user.selectOptions(select, "medium");

  await waitFor(() => expect(called).toEqual({ ref: "ref_a", reasoningEffort: "medium" }));
});

// --- work-time clock --------------------------------------------------------
//
// The clock reports an IN-FLIGHT turn's elapsed time, so it renders only while
// one is running: a strip that keeps showing a frozen number implies otherwise.
// The banked total is still one click away in Session details.

test("adds the live elapsed time of the in-flight turn to workMillis while one is active", () => {
  const startedAt = new Date(1_000_000).toISOString();
  render(
    <StatusRow
      sessionRef="ref_a"
      model={runningModel({ workMillis: 60_000, activeTurnStartedAt: startedAt })}
      now={1_000_000 + 30_000}
    />,
  );
  // 60s accumulated + 30s of the still-running turn = 90s = "1m".
  expect(screen.getByTestId("status-row-work-time").textContent).toBe("1m");
});

test("shows no clock at all when no turn is running, even with banked work time", () => {
  render(<StatusRow sessionRef="ref_a" model={testModel({ workMillis: 90_000 })} now={1_000_000} />);
  expect(screen.queryByTestId("status-row-work-time")).toBeNull();
});

// THE FABRICATED "1s" BUG. formatWorkDuration clamps up to a 1s minimum so a
// real sub-second duration never reads "0s" - correct for a measurement, a lie
// for the absence of one. An unmeasured session (workMillis 0, which is Go's
// unset zero value on the wire, not a measurement of zero) must show NOTHING.
// Same gate DetailsPanel's own work-time row uses; formatWorkDuration itself is
// deliberately left alone.
test("an unmeasured work time renders no clock, never a fabricated '1s'", () => {
  const startedAt = new Date(1_000_000).toISOString();
  render(
    <StatusRow
      sessionRef="ref_a"
      model={runningModel({ workMillis: 0, activeTurnStartedAt: startedAt })}
      now={1_000_000}
    />,
  );
  expect(screen.queryByTestId("status-row-work-time")).toBeNull();
  expect(screen.getByTestId("status-row").textContent).not.toContain("1s");
});

// Wire-true reproduction of the W6-close punch item: a present-but-zero
// EvenerThread.ActiveTurnStartedAt (the daemon's zero value) runs through the
// REAL reducer, whose epochMsToISO turns it into "1970-01-01T00:00:00.000Z"
// (proven here first), and the status row must NOT render the resulting
// now-minus-epoch span as an absurd "500000h" clock.
test("renders no now-minus-epoch clock for a zero-valued activeTurnStartedAt off the wire", () => {
  const now = 1_800_000_000_000;
  const model = hydrateThread(
    {
      thread: {
        id: "thr_a",
        sessionId: "sess_a",
        preview: "",
        ephemeral: false,
        modelProvider: "anthropic/claude-sonnet-4-5",
        createdAt: 1000,
        updatedAt: 1000,
        status: { type: "active" },
        cwd: "/tmp/project",
        cliVersion: "1.0.0",
        source: "evener",
        evener: {
          ref: "ref_a",
          capabilities: CAPABILITIES,
          queue: { revision: 0 },
          workMillis: 45_000,
          activeTurnStartedAt: 0,
        },
      },
    },
    "ref_a",
    now,
  );
  // The reducer's source guard maps the wire's zero sentinel to absent, so
  // the render takes the no-active-turn path - and therefore shows no clock.
  expect(model.activeTurnStartedAt).toBeUndefined();

  render(<StatusRow sessionRef="ref_a" model={model} now={now} />);
  expect(screen.queryByTestId("status-row-work-time")).toBeNull();
  expect(screen.getByTestId("status-row").textContent).not.toMatch(/\d+h/);
});

test("renders the banked work time, not an absurd span, if an epoch anchor reaches the model by another path", () => {
  // Defense-in-depth: statusFormat rejects at-or-before-epoch anchors on its
  // own, independent of the reducer's source guard.
  const now = 1_800_000_000_000;
  render(
    <StatusRow
      sessionRef="ref_a"
      model={testModel({
        status: { type: "active" },
        activeTurnId: "turn_1",
        workMillis: 45_000,
        activeTurnStartedAt: new Date(0).toISOString(),
      })}
      now={now}
    />,
  );
  expect(screen.getByTestId("status-row-work-time").textContent).toBe("45s");
});

// --- context gauge -----------------------------------------------------------

test("renders no context gauge when the thread has no context window data", () => {
  render(<StatusRow sessionRef="ref_a" model={runningModel({ contextWindow: 0 })} now={1_000_000} />);
  expect(screen.queryByRole("meter")).toBeNull();
});

test("renders exact context counts on the meter and percentage in its hover tooltip", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={runningModel({ contextUsed: 12_345, contextWindow: 128_001, contextPressure: 0.096 })}
      now={1_000_000}
    />,
  );
  const meter = screen.getByRole("meter");
  expect(meter.tagName).toBe("DIV");
  expect(meter.getAttribute("aria-valuenow")).toBe("12345");
  expect(meter.getAttribute("aria-valuemax")).toBe("128001");
  expect(meter.getAttribute("aria-label")).toBeTruthy();
  expect(screen.getByTestId("status-row-context").getAttribute("title")).toBe(
    "Context: 12345 of 128001 tokens used, 10 percent",
  );
});

// An assumed window (#4596): the daemon budgets an unknown window against a
// conservative default and says so on the wire (contextAssumed). The strip's
// spoken and hover label marks the CAPACITY with the same "~" that marks the
// cost row's derived estimate, never as an error. Asserted structurally -
// figures and the mark, not label prose - so wording tweaks don't break this
// while the estimate indicator stays pinned, including its absence once a
// window something vouches for arrives.
test("an assumed context window marks only the capacity figure as an estimate", () => {
  const { rerender } = render(
    <StatusRow
      sessionRef="ref_a"
      model={runningModel({ contextUsed: 64_000, contextWindow: 128_000, contextPressure: 0.5, contextAssumed: true })}
      now={1_000_000}
    />,
  );
  const meter = screen.getByRole("meter");
  expect(meter.getAttribute("aria-valuenow")).toBe("64000");
  expect(meter.getAttribute("aria-valuemax")).toBe("128000");
  const label = meter.getAttribute("aria-label") ?? "";
  expect(label).toContain("~128000");
  expect(label).not.toContain("~64000");
  expect(screen.getByTestId("status-row-context").getAttribute("title") ?? "").toContain("~128000");
  rerender(
    <StatusRow
      sessionRef="ref_a"
      model={runningModel({ contextUsed: 64_000, contextWindow: 128_000, contextPressure: 0.5, contextAssumed: false })}
      now={1_000_000}
    />,
  );
  expect(screen.getByRole("meter").getAttribute("aria-label") ?? "").not.toContain("~");
});

// The gauge's severity comes from the shared contextTone ladder (see
// statusFormat.ts), which the details panel reads too - the same session must
// never look calm on one surface and alarming on the other. DetailsPanel.test
// pins the SAME three tiers against the same class table, so a drifted
// threshold breaks one surface's expectations without the other's.
const meterToneClass = {
  neutral: requireClass(rawMeterStyles.fillNeutral, "meter.module.css", "fillNeutral"),
  attention: requireClass(rawMeterStyles.fillAttention, "meter.module.css", "fillAttention"),
  danger: requireClass(rawMeterStyles.fillDanger, "meter.module.css", "fillDanger"),
};

test.each([
  { pressure: 0.42, tone: "neutral" as const },
  { pressure: 0.8, tone: "attention" as const },
  { pressure: 0.95, tone: "danger" as const },
])("the context gauge renders the $tone tone at pressure $pressure", ({ pressure, tone }) => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={runningModel({ contextUsed: pressure * 128_000, contextWindow: 128_000, contextPressure: pressure })}
      now={1_000_000}
    />,
  );
  expect(screen.getByTestId("meter-fill").classList.contains(meterToneClass[tone])).toBe(true);
});

// The circular ring inside the model identity pill alone shows the pressure;
// the exact numbers are still reachable - spoken from the meter's label, and
// on hover from the title, following the row's "key value" tooltip convention.
test("context announces through one exposed ring meter inside identity before the model trigger", () => {
  render(
    <StatusRow
      sessionRef="ref_a"
      model={runningModel({ contextUsed: 64_000, contextWindow: 128_000, contextPressure: 0.5 })}
      now={1_000_000}
    />,
  );
  const identity = screen.getByTestId("status-row-identity");
  const context = screen.getByTestId("status-row-context");
  const modelTrigger = screen.getByTestId("model-switch-trigger");
  const meter = screen.getByRole("meter");
  expect(meter.tagName).toBe("DIV");
  expect(meter.getAttribute("data-variant")).toBe("ring");
  expect(meter.closest('[aria-hidden="true"]')).toBeNull();
  expect(meter.getAttribute("aria-label")).toBeTruthy();
  expect(meter.getAttribute("aria-valuenow")).toBe("64000");
  expect(meter.getAttribute("aria-valuemax")).toBe("128000");
  expect(context.tagName).toBe("SPAN");
  expect(context.contains(meter)).toBe(true);
  expect(identity.contains(context)).toBe(true);
  expect(context.compareDocumentPosition(modelTrigger) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  expect(modelTrigger.contains(context)).toBe(false);
  expect(screen.queryByTestId("status-row-context-meter")).toBeNull();
  expect(screen.queryByTestId("status-row-context-percent")).toBeNull();
  expect(screen.getAllByRole("meter")).toHaveLength(1);
  expect(document.querySelector("meter")).toBeNull();
});

test("uses compactionThreshold as the gauge ceiling, percentage, and tone when compactionThreshold > 0", () => {
  const { rerender } = render(
    <StatusRow
      sessionRef="ref_a"
      model={runningModel({
        contextUsed: 200_000,
        contextWindow: 1_000_000,
        contextPressure: 0.2,
        contextAssumed: false,
        compactionThreshold: 250_000,
      })}
      now={1_000_000}
    />,
  );
  const meter = screen.getByRole("meter");
  expect(meter.getAttribute("aria-valuenow")).toBe("200000");
  expect(meter.getAttribute("aria-valuemax")).toBe("250000");
  expect(meter.getAttribute("aria-label") ?? "").toMatch(/\b80\b/);
  expect(screen.getByTestId("meter-fill").classList.contains(meterToneClass.attention)).toBe(true);
  expect(meter.getAttribute("aria-label") ?? "").toContain("1000000");
  expect(screen.queryByTestId("status-row-context-percent")).toBeNull();

  rerender(
    <StatusRow
      sessionRef="ref_a"
      model={runningModel({
        contextUsed: 200_000,
        contextWindow: 277_778,
        contextPressure: 200_000 / 277_778,
        contextAssumed: true,
        compactionThreshold: 250_000,
      })}
      now={1_000_000}
    />,
  );
  const assumedLabel = screen.getByRole("meter").getAttribute("aria-label") ?? "";
  expect(assumedLabel).toContain("200000");
  expect(assumedLabel).toContain("250000");
  expect(assumedLabel).not.toContain("277778");
  expect(assumedLabel).not.toContain("~");
});

test.each(["ended", "closed", "notLoaded"] as const)(
  "a %s session keeps model, effort, and context while omitting settled work and cost",
  (type) => {
    render(
      <StatusRow
        sessionRef="ref_a"
        model={testModel({
          status: { type },
          modelProvider: "anthropic",
          model: "claude-opus-5",
          supportsReasoning: true,
          reasoningEffortLevels: ["low", "high"],
          reasoningEffort: "high",
          contextUsed: 64_000,
          contextWindow: 128_000,
          contextPressure: 0.5,
          contextAssumed: false,
          workMillis: 840_000,
          cost: "~$1.83",
        })}
        now={1_000_000}
      />,
    );
    expect(screen.getByTestId("model-switch-trigger")).toBeTruthy();
    expect(screen.getByRole("combobox", { name: /reasoning effort/i })).toBeTruthy();
    expect(screen.getByRole("meter", { name: /64000 of 128000 tokens used, 50 percent/i })).toBeTruthy();
    expect(screen.queryByTestId("status-row-work-time")).toBeNull();
    expect(screen.queryByTestId("status-row-cost")).toBeNull();
  },
);

// --- queue depth -------------------------------------------------------------
//
// Send's effect on a running session has to be visible somewhere, and the far
// right of the strip is cheaper than a second row of chrome.

test("a queued count supplies full and compact visuals through one accessible item", () => {
  render(<StatusRow sessionRef="ref_a" model={runningModel({ queue: { revision: 0, depth: 3 } })} now={1_000_000} />);
  const queue = screen.getByTestId("status-row-queue");
  expect(screen.getByRole("status", { name: "3 queued" })).toBe(queue);
  expect(queue.getAttribute("aria-label")).toBe("3 queued");
  expect(queue.getAttribute("title")).toBe("3 queued");
  expect(screen.getByTestId("status-row-queue-full").textContent).toBe("3 queued");
  expect(screen.getByTestId("status-row-queue-compact").textContent).toBe("Q3");
  expect(screen.getByTestId("status-row-queue-full").getAttribute("aria-hidden")).toBe("true");
  expect(screen.getByTestId("status-row-queue-compact").getAttribute("aria-hidden")).toBe("true");
});

test("shows no queue readout when the queue is empty - the normal case is not news", () => {
  render(<StatusRow sessionRef="ref_a" model={runningModel({ queue: { revision: 0, depth: 0 } })} now={1_000_000} />);
  expect(screen.queryByTestId("status-row-queue")).toBeNull();
});

test("shows no queue readout when the wire carries no queue at all", () => {
  render(<StatusRow sessionRef="ref_a" model={runningModel({ queue: null })} now={1_000_000} />);
  expect(screen.queryByTestId("status-row-queue")).toBeNull();
});
