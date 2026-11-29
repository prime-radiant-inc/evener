import type { ThreadModel } from "@evener/appwire-client";
import { render, screen, within } from "@testing-library/react";
import { expect, test } from "vitest";
import { ALL_CAPABILITIES } from "../../../threadTestUtils";
import { PropertyList } from "../../../widgets";
import {
  SESSION_ABOUT_GROUP_CLASS,
  SessionAboutGroup,
  SessionAboutHeader,
  SessionAboutPropertyGroup,
  SessionAboutStack,
  SessionGoalReadOnlyGroup,
  SessionHostValue,
  SessionMetricGrid,
  SessionModelValue,
  SessionStateValue,
  SessionUsageGroup,
  sessionDetailRow,
} from "./SessionAboutParts";
import rawStyles from "./sessionaboutparts.module.css";

const GROUP_LABEL = "Sentinel group label";
const ROW_LABEL = "Sentinel row label";
const ROW_VALUE = "sentinel-row-value";

// A live session carrying every accounting figure SessionUsageGroup reads.
function usageModel(overrides: Partial<ThreadModel> = {}): ThreadModel {
  const { jobsTreeRevision = null, ...rest } = overrides;
  return {
    ref: "local:033uaztQj6XPP6eF7pS0OW",
    threadId: "033uaztQj6XPP6eF7pS0OW",
    name: "",
    status: { type: "idle" },
    modelProvider: "anthropic",
    model: "claude",
    visionModel: "",
    askPending: false,
    pendingEscalations: [],
    turns: [],
    queue: null,
    tasks: null,
    jobsUpdatedAt: null,
    lastFrameAt: 0,
    capabilities: ALL_CAPABILITIES,
    goal: null,
    humanNote: "",
    agentNote: "",
    sessionUrls: [],
    contextUsed: 42_000,
    contextWindow: 100_000,
    contextPressure: 0.42,
    contextAssumed: false,
    compactionThreshold: 0,
    usage: { inputTokens: 100_000, outputTokens: 20_000 },
    cost: "~$1.00",
    workMillis: 4200,
    reasoningEffortLevels: [],
    supportsReasoning: false,
    cwd: "/tmp/project",
    ...rest,
    jobsTreeRevision,
  };
}

function classesOf(element: Element): string[] {
  return element.className.split(" ").filter(Boolean);
}

test("SessionAboutPropertyGroup renders nothing for a list with no present rows", () => {
  const { container } = render(<SessionAboutPropertyGroup label={GROUP_LABEL} rows={[null, undefined, false]} />);
  expect(container.childElementCount).toBe(0);
  expect(screen.queryByRole("region")).toBeNull();
});

test("SessionAboutPropertyGroup renders an inline property list inside its labelled region", () => {
  render(
    <SessionAboutPropertyGroup
      label={GROUP_LABEL}
      rows={[null, sessionDetailRow(ROW_LABEL, ROW_VALUE, { testId: "sentinel-row" }), false]}
    />,
  );
  const region = screen.getByRole("region", { name: GROUP_LABEL });
  expect(region.querySelector("dl")).toBeTruthy();
  const definition = within(region).getByTestId("sentinel-row");
  expect(definition.closest("dd")).toBeTruthy();
  expect(definition.textContent).toBe(ROW_VALUE);
  expect(within(region).getByRole("term").textContent).toBe(ROW_LABEL);
});

test("SessionMetricGrid renders nothing for a list with no present items", () => {
  const { container } = render(<SessionMetricGrid items={[null, undefined, false]} />);
  expect(container.querySelector("dl")).toBeNull();
});

test("SessionMetricGrid pairs each present item's term and definition with its test hooks", () => {
  render(
    <SessionMetricGrid
      items={[
        null,
        {
          key: "jobs",
          label: "Sentinel metric label",
          value: "sentinel metric value",
          testId: "sentinel-metric",
          scope: "session",
          capitalizeLabel: true,
        },
        false,
      ]}
    />,
  );
  const definition = screen.getByTestId("sentinel-metric");
  expect(definition.tagName).toBe("DD");
  expect(definition.getAttribute("data-scope")).toBe("session");
  expect(definition.textContent).toBe("sentinel metric value");
  const cell = definition.parentElement;
  if (!cell) throw new Error("metric definition has no cell");
  const term = within(cell).getByRole("term");
  expect(term.textContent).toBe("Sentinel metric label");
  expect(classesOf(term)).toContain(rawStyles.metricLabelCapitalize);
  expect(screen.getAllByRole("term")).toHaveLength(1);
});

test("SessionStateValue carries the status text and one decorative state dot", () => {
  render(
    <SessionStateValue
      state="needs-you"
      text="sentinel status text"
      testId="sentinel-status"
      statusKind="approval"
      tone="attention"
    />,
  );
  const status = screen.getByTestId("sentinel-status");
  expect(status.textContent).toBe("sentinel status text");
  expect(status.getAttribute("data-status-kind")).toBe("approval");
  expect(status.getAttribute("data-hue")).toBe("attention");
  expect(classesOf(status)).toContain(rawStyles.stateAttention);
  expect(screen.queryAllByRole("img")).toHaveLength(0);
  const dots = status.querySelectorAll("[data-state]");
  expect(dots).toHaveLength(1);
  expect(dots[0]?.getAttribute("data-state")).toBe("needs-you");
  expect(dots[0]?.getAttribute("aria-hidden")).toBe("true");
});

test("SessionStateValue carries the danger tone", () => {
  render(<SessionStateValue state="failed" text="sentinel failure" testId="sentinel-status" tone="danger" />);
  const status = screen.getByTestId("sentinel-status");
  expect(status.getAttribute("data-hue")).toBe("danger");
  expect(classesOf(status)).toContain(rawStyles.stateDanger);
});

test("SessionHostValue leaves a reachable or unknown host unmarked", () => {
  for (const online of [true, null] as const) {
    const label = `sentinel host ${String(online)}`;
    const { unmount } = render(<SessionHostValue host={{ label, online }} />);
    expect(screen.getByText(label)).toBeTruthy();
    expect(screen.queryByTestId("session-details-host-state")).toBeNull();
    unmount();
  }
});

test("SessionHostValue marks a known-offline host with the shared danger recipe", () => {
  render(<SessionHostValue host={{ label: "sentinel host", online: false }} />);
  expect(screen.getByText("sentinel host")).toBeTruthy();
  const state = screen.getByTestId("session-details-host-state");
  expect(state.getAttribute("data-online")).toBe("false");
  expect(classesOf(state)).toContain(rawStyles.hostOffline);
});

test("SessionModelValue shows the model label alone without an effort readout", () => {
  render(<SessionModelValue label="sentinel model" />);
  expect(screen.getByText("sentinel model").textContent).toBe("sentinel model");
  expect(screen.queryByTestId("session-details-effort")).toBeNull();
});

test("SessionModelValue appends the effort readout when one is present", () => {
  const { rerender } = render(<SessionModelValue label="sentinel model" effort="sentinel effort" />);
  const label = screen.getByText("sentinel model");
  const effort = screen.getByTestId("session-details-effort");
  expect(classesOf(label)).not.toContain(rawStyles.modelLabelClamp);
  expect(effort.textContent).toBe("sentinel effort");
  expect(classesOf(effort)).toContain(rawStyles.effortInline);

  rerender(<SessionModelValue label="sentinel model" effort="sentinel effort" clampLabel />);
  expect(classesOf(screen.getByText("sentinel model"))).toContain(rawStyles.modelLabelClamp);
  expect(classesOf(screen.getByTestId("session-details-effort"))).not.toContain(rawStyles.modelLabelClamp);
});

test("SessionAboutHeader renders the untruncated title and shared state value in the Summary region", () => {
  const title = "sentinel title that must arrive whole";
  const { rerender } = render(
    <SessionAboutHeader
      title={title}
      state="failed"
      statusText="sentinel header status"
      statusKind="failed"
      statusTestId="sentinel-header-status"
      statusTone="danger"
      detail="sentinel header detail"
      detailTestId="sentinel-header-detail"
    />,
  );
  const summary = screen.getByRole("region", { name: "Summary" });
  const titleNode = within(summary).getByText(title);
  expect(titleNode.textContent).toBe(title);
  expect(classesOf(titleNode)).toContain(rawStyles.headerTitle);
  const status = within(summary).getByTestId("sentinel-header-status");
  expect(status.textContent).toBe("sentinel header status");
  expect(status.getAttribute("data-status-kind")).toBe("failed");
  expect(status.getAttribute("data-hue")).toBe("danger");
  expect(screen.queryAllByRole("img")).toHaveLength(0);
  const dots = summary.querySelectorAll("[data-state]");
  expect(dots).toHaveLength(1);
  expect(dots[0]?.getAttribute("data-state")).toBe("failed");
  expect(dots[0]?.getAttribute("aria-hidden")).toBe("true");
  expect(classesOf(summary)).toContain(SESSION_ABOUT_GROUP_CLASS);
  const detail = within(summary).getByTestId("sentinel-header-detail");
  expect(detail.textContent).toBe("sentinel header detail");
  expect(classesOf(detail)).toContain(rawStyles.headerDetail);
  expect(classesOf(detail)).toContain(rawStyles.clampTwoLines);

  rerender(<SessionAboutHeader title={title} state="failed" statusText="sentinel header status" />);
  expect(screen.queryByTestId("sentinel-header-detail")).toBeNull();
});

test("SessionAboutStack applies compact width and the caller's state", () => {
  const { container, rerender } = render(
    <SessionAboutStack dataState="working">
      <span>sentinel child</span>
    </SessionAboutStack>,
  );
  const stack = container.firstElementChild as HTMLElement;
  expect(classesOf(stack)).toContain(rawStyles.stack);
  expect(classesOf(stack)).not.toContain(rawStyles.compact);
  expect(stack.getAttribute("data-state")).toBe("working");

  rerender(
    <SessionAboutStack compact>
      <span>sentinel child</span>
    </SessionAboutStack>,
  );
  const compact = container.firstElementChild as HTMLElement;
  expect(classesOf(compact)).toContain(rawStyles.compact);
  expect(compact.getAttribute("data-state")).toBeNull();
});

test("SessionAboutGroup is a labelled region carrying the shared group recipe", () => {
  render(
    <SessionAboutGroup label={GROUP_LABEL}>
      <span>sentinel child</span>
    </SessionAboutGroup>,
  );
  const region = screen.getByRole("region", { name: GROUP_LABEL });
  expect(region.textContent).toBe("sentinel child");
  expect(classesOf(region)).toContain(SESSION_ABOUT_GROUP_CLASS);
});

test("sessionDetailRow gives its value the shared value recipe and the caller's title", () => {
  const { rerender } = render(
    <PropertyList
      layout="inline"
      rows={[
        sessionDetailRow(ROW_LABEL, ROW_VALUE, { testId: "sentinel-detail", mono: true, title: "sentinel title" }),
      ]}
    />,
  );
  const value = screen.getByTestId("sentinel-detail");
  expect(value.textContent).toBe(ROW_VALUE);
  expect(value.getAttribute("title")).toBe("sentinel title");
  expect(classesOf(value)).toContain(rawStyles.value);

  rerender(
    <PropertyList
      layout="inline"
      rows={[sessionDetailRow(ROW_LABEL, ROW_VALUE, { testId: "sentinel-detail", clampLines: 2 })]}
    />,
  );
  const clamped = screen.getByTestId("sentinel-detail");
  expect(classesOf(clamped)).toEqual(expect.arrayContaining([rawStyles.value, rawStyles.clampTwoLines]));

  rerender(
    <PropertyList
      layout="inline"
      rows={[sessionDetailRow(ROW_LABEL, ROW_VALUE, { testId: "sentinel-detail", clampLines: 1 })]}
    />,
  );
  expect(classesOf(screen.getByTestId("sentinel-detail"))).toEqual(
    expect.arrayContaining([rawStyles.value, rawStyles.clampOneLine]),
  );
});

test("sessionDetailRow places a copy action beside a wrapping value", () => {
  render(
    <PropertyList
      layout="inline"
      rows={[
        sessionDetailRow(ROW_LABEL, ROW_VALUE, {
          testId: "sentinel-detail",
          copyAction: <span data-testid="sentinel-copy">sentinel copy</span>,
        }),
      ]}
    />,
  );
  const value = screen.getByTestId("sentinel-detail");
  expect(classesOf(value)).toContain(rawStyles.wrapValue);
  expect(value.parentElement?.contains(screen.getByTestId("sentinel-copy"))).toBe(true);
});

test("SessionGoalReadOnlyGroup renders nothing for an empty objective", () => {
  const { container } = render(<SessionGoalReadOnlyGroup objective="   " status="blocked" />);
  expect(container.childElementCount).toBe(0);
  expect(screen.queryByRole("region", { name: "Goal" })).toBeNull();
});

test("SessionGoalReadOnlyGroup presents the objective and its exception status in the Goal region", () => {
  const objective = "sentinel objective";
  render(<SessionGoalReadOnlyGroup objective={objective} status="blocked" />);
  const region = screen.getByRole("region", { name: "Goal" });
  const objectiveNode = within(region).getByTestId("session-details-goal");
  expect(objectiveNode.textContent).toBe(objective);
  expect(classesOf(objectiveNode)).toContain(rawStyles.goalReadOnly);
  expect(classesOf(objectiveNode)).not.toContain(rawStyles.goalReadOnlyClamp);
  const status = within(region).getByTestId("session-details-goal-status");
  expect(status.getAttribute("data-state")).toBe("blocked");
  expect(classesOf(status)).toContain(rawStyles.goalBlocked);
});

test("SessionGoalReadOnlyGroup suppresses the default active status", () => {
  render(<SessionGoalReadOnlyGroup objective="sentinel objective" status="active" />);
  expect(screen.getByTestId("session-details-goal")).toBeTruthy();
  expect(screen.queryByTestId("session-details-goal-status")).toBeNull();
});

test("SessionGoalReadOnlyGroup clamps a long objective only when asked", () => {
  const { rerender } = render(<SessionGoalReadOnlyGroup objective="sentinel objective" status="complete" clamp />);
  expect(classesOf(screen.getByTestId("session-details-goal"))).toEqual(
    expect.arrayContaining([rawStyles.goalReadOnly, rawStyles.goalReadOnlyClamp]),
  );
  rerender(<SessionGoalReadOnlyGroup objective="sentinel objective" status="complete" />);
  expect(classesOf(screen.getByTestId("session-details-goal"))).not.toContain(rawStyles.goalReadOnlyClamp);
});

test("SessionUsageGroup renders the live context ring and the persisted metric grid", () => {
  render(<SessionUsageGroup model={usageModel({ queue: { revision: 1, depth: 2 }, failedToolCalls: 3 })} now={0} />);
  const region = screen.getByRole("region", { name: "Usage" });
  const context = within(region).getByTestId("session-details-context");
  expect(context.textContent).toContain("42%");
  const meter = within(region).getByRole("meter", { name: /Context/ });
  expect(meter.dataset.variant).toBe("ring");
  expect(meter.getAttribute("aria-valuenow")).toBe("42000");
  expect(meter.getAttribute("aria-valuemax")).toBe("100000");
  expect(within(region).getByTestId("session-details-cost").textContent).toBe("~$1.00");
  expect(within(region).getByTestId("session-details-work-time").textContent).toContain("4s");
  const tokens = within(region).getByTestId("session-details-tokens");
  expect(tokens.getAttribute("data-scope")).toBe("session");
  expect(within(region).getByTestId("session-details-failed-tool-calls").textContent).toBe("3");
  expect(within(region).getByTestId("session-details-queue").textContent).toContain("2");
});

test("SessionUsageGroup omits live context for an ended session while keeping persisted metrics", () => {
  render(<SessionUsageGroup model={usageModel({ status: { type: "ended" } })} now={0} />);
  expect(screen.getByRole("region", { name: "Usage" })).toBeTruthy();
  expect(screen.queryByTestId("session-details-context")).toBeNull();
  expect(screen.getByTestId("session-details-cost")).toBeTruthy();
  expect(screen.getByTestId("session-details-work-time")).toBeTruthy();
  expect(screen.getByTestId("session-details-tokens")).toBeTruthy();
});

test("SessionUsageGroup renders nothing when a session has neither context nor metrics", () => {
  const { container } = render(
    <SessionUsageGroup
      model={usageModel({
        status: { type: "ended" },
        contextWindow: 0,
        contextUsed: 0,
        contextPressure: 0,
        usage: null,
        cost: null,
        workMillis: 0,
        turns: [],
      })}
      now={0}
    />,
  );
  expect(container.childElementCount).toBe(0);
  expect(screen.queryByRole("region", { name: "Usage" })).toBeNull();
});

test("SessionUsageGroup summaryOnly keeps the context ring and drops the accounting grid", () => {
  const { rerender, container } = render(<SessionUsageGroup model={usageModel()} now={0} summaryOnly />);
  const region = screen.getByRole("region", { name: "Usage" });
  expect(within(region).getByTestId("session-details-context")).toBeTruthy();
  expect(within(region).queryByTestId("session-details-cost")).toBeNull();
  expect(within(region).queryByTestId("session-details-work-time")).toBeNull();
  expect(within(region).queryByTestId("session-details-tokens")).toBeNull();

  rerender(<SessionUsageGroup model={usageModel({ status: { type: "ended" } })} now={0} summaryOnly />);
  expect(container.childElementCount).toBe(0);
  expect(screen.queryByRole("region", { name: "Usage" })).toBeNull();
});
