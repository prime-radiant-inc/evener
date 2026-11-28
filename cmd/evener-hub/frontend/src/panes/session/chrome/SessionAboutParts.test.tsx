import { render, screen, within } from "@testing-library/react";
import { expect, test } from "vitest";
import { PropertyList } from "../../../widgets";
import {
  SESSION_ABOUT_GROUP_CLASS,
  SessionAboutGroup,
  SessionAboutHeader,
  SessionAboutPropertyGroup,
  SessionAboutStack,
  SessionHostValue,
  SessionMetricGrid,
  SessionModelValue,
  SessionStateValue,
  sessionDetailRow,
} from "./SessionAboutParts";
import rawStyles from "./sessionaboutparts.module.css";

const GROUP_LABEL = "Sentinel group label";
const ROW_LABEL = "Sentinel row label";
const ROW_VALUE = "sentinel-row-value";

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

test("SessionStateValue's danger tone and muted ink follow its props", () => {
  render(<SessionStateValue state="failed" text="sentinel failure" testId="sentinel-status" tone="danger" muted />);
  const status = screen.getByTestId("sentinel-status");
  expect(status.getAttribute("data-hue")).toBe("danger");
  expect(classesOf(status)).toEqual(expect.arrayContaining([rawStyles.stateDanger, rawStyles.stateMuted]));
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
  render(<SessionModelValue label="sentinel model" effort="sentinel effort" />);
  const effort = screen.getByTestId("session-details-effort");
  expect(effort.textContent).toBe("sentinel effort");
  expect(classesOf(effort)).toContain(rawStyles.effortInline);
});

test("SessionAboutHeader renders the untruncated title and shared state value in the Summary region", () => {
  const title = "sentinel title that must arrive whole";
  render(
    <SessionAboutHeader
      title={title}
      state="failed"
      statusText="sentinel header status"
      statusKind="failed"
      statusTestId="sentinel-header-status"
      statusTone="danger"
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
  render(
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
