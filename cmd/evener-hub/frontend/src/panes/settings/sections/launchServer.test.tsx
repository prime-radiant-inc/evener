import type { LaunchConfigLayer, LaunchConfigResolved, LaunchOptionSchemaResponse } from "@evener/appwire-client";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, test } from "vitest";
import { resetConnectionStoreForTests } from "../../../stores/connection";
import { resetLaunchConfigStoreForTests } from "../../../stores/launchConfig";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { sessionSpawningOption } from "../../../testing/launchOptionFixtures";
import { LaunchServerSection } from "./launchServer";
import { shownReasons } from "./reasonTestUtils";

const SCHEMA: LaunchOptionSchemaResponse = {
  options: [
    {
      field: "agent",
      wireField: "agent",
      label: "Agent",
      group: "Agent",
      kind: "text",
      perLaunch: true,
      defaultableLayers: ["global", "project"],
    },
  ],
};

const LAYER: LaunchConfigLayer = { agent: "evener" };
const RESOLVED: LaunchConfigResolved = { effective: LAYER, layers: { global: LAYER }, provenance: { agent: "global" } };

beforeEach(() => {
  resetConnectionStoreForTests();
  resetLaunchConfigStoreForTests();
});

afterEach(() => {
  resetConnectionStoreForTests();
  cleanup();
});

describe("load sequence", () => {
  test("shows a loading placeholder, then fetches schema before getLayer (sequential, not parallel)", async () => {
    const fake = connectReadyFakeClient();
    const order: string[] = [];
    fake.on("evener/launch/schema", () => {
      order.push("schema");
      return SCHEMA;
    });
    fake.on("evener/launch/getLayer", () => {
      order.push("getLayer");
      return LAYER;
    });
    fake.on("evener/launch/resolve", () => RESOLVED);
    render(<LaunchServerSection sectionId="launch-evener" />);
    expect(screen.getByRole("status", { name: "Loading launch settings" })).toBeTruthy();
    await screen.findByLabelText("Agent");
    expect(order).toEqual(["schema", "getLayer"]);
    expect(fake.calls.filter((call) => call.method === "evener/launch/getLayer").map((call) => call.params)).toEqual([
      { cwd: "/", layer: "global" },
    ]);
  });

  test("on load failure, shows a failure message forever (2-state contract - no retry)", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/launch/schema", () => {
      throw new Error("network down");
    });
    render(<LaunchServerSection sectionId="launch-evener" />);
    await waitFor(() => expect(shownReasons()).toContain("load-failed"));
    // error is converted via friendlyErrorMessage: the raw string never appears
    expect(screen.queryByText(/network down/)).toBeNull();
  });

  test("a best-effort resolve('/') populates the diagnostics panel after load; its own failure is non-fatal", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/launch/schema", () => SCHEMA);
    fake.on("evener/launch/getLayer", () => LAYER);
    fake.on("evener/launch/resolve", () => {
      throw new Error("resolve failed");
    });
    render(<LaunchServerSection sectionId="launch-evener" />);
    await screen.findByLabelText("Agent");
    // The form is fully usable even though resolve() failed - "non-fatal".
    expect(screen.queryByTestId("diagnostics")).toBeNull();
  });

  test("renders warnings from the initial resolve()'s diagnostics", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/launch/schema", () => SCHEMA);
    fake.on("evener/launch/getLayer", () => LAYER);
    fake.on("evener/launch/resolve", () => ({
      ...RESOLVED,
      diagnostics: [{ layer: "global", field: "sandbox", message: "sandbox_net has no effect without a sandbox mode" }],
    }));
    render(<LaunchServerSection sectionId="launch-evener" />);
    await screen.findByTestId("diagnostics");
    expect(screen.getByText("sandbox: sandbox_net has no effect without a sandbox mode")).toBeTruthy();
  });
});

describe("save", () => {
  test("saving calls evener/launch/setLayer(/, global, collected) and refreshes diagnostics from ITS OWN returned resolved config", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/launch/schema", () => SCHEMA);
    fake.on("evener/launch/getLayer", () => LAYER);
    fake.on("evener/launch/resolve", () => RESOLVED); // no diagnostics initially
    fake.on("evener/launch/setLayer", () => ({
      ...RESOLVED,
      diagnostics: [{ layer: "global", field: "", message: "post-save warning" }],
    }));
    render(<LaunchServerSection sectionId="launch-evener" />);
    await screen.findByLabelText("Agent");
    const user = userEvent.setup();
    await user.click(screen.getByTestId("save-defaults"));
    await waitFor(() => expect(screen.getByText("post-save warning")).toBeTruthy());
    const savedCalls = fake.calls.filter((call) => call.method === "evener/launch/setLayer");
    expect(savedCalls).toHaveLength(1);
    expect(savedCalls[0]?.params).toMatchObject({ cwd: "/", layer: "global" });
  });

  test("a global-only session spawning option saves explicit false to the global layer", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/launch/schema", () => ({ options: [sessionSpawningOption] }));
    fake.on("evener/launch/getLayer", () => ({}));
    fake.on("evener/launch/resolve", () => RESOLVED);
    const saved: unknown[] = [];
    fake.on("evener/launch/setLayer", (params) => {
      saved.push(params);
      return RESOLVED;
    });
    const { container } = render(<LaunchServerSection sectionId="launch-evener" />);
    const select = await waitFor(() => {
      const control = container.querySelector<HTMLSelectElement>("#launch-field-session_spawning");
      if (!control) throw new Error("session spawning control was not rendered");
      return control;
    });
    expect(select.value).toBe("");
    const user = userEvent.setup();
    await user.selectOptions(select, "false");
    await user.click(screen.getByTestId("save-defaults"));
    await waitFor(() => expect(saved).toHaveLength(1));
    expect(saved[0]).toMatchObject({ cwd: "/", layer: "global", config: { sessionSpawning: false } });
  });
});

describe("resolved-default labels", () => {
  // A boolean field is the readable case: its unset marker is the generic
  // "(default)", which the resolve's effective layer turns into
  // "On (default)" / "Off (default)".
  const BOOL_SCHEMA: LaunchOptionSchemaResponse = {
    options: [
      {
        field: "sandbox_net",
        wireField: "sandboxNet",
        label: "Sandbox network egress",
        group: "Sandbox",
        kind: "boolean",
        perLaunch: true,
        defaultableLayers: ["global", "project"],
      },
    ],
  };

  function boolOptionLabels(): (string | null)[] {
    const select = screen.getByLabelText("Sandbox network egress") as HTMLSelectElement;
    return Array.from(select.options).map((o) => o.textContent);
  }

  test("an unset field names the effective layer's value once the initial resolve lands", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/launch/schema", () => BOOL_SCHEMA);
    fake.on("evener/launch/getLayer", () => ({}));
    fake.on("evener/launch/resolve", () => ({
      effective: { sandboxNet: true },
      layers: {},
      provenance: {},
    }));
    render(<LaunchServerSection sectionId="launch-evener" />);

    await screen.findByLabelText("Sandbox network egress");
    await waitFor(() => expect(boolOptionLabels()).toEqual(["On (default)", "On", "Off"]));
  });

  test("a failed resolve leaves the plain (default) marker", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/launch/schema", () => BOOL_SCHEMA);
    fake.on("evener/launch/getLayer", () => ({}));
    fake.on("evener/launch/resolve", () => {
      throw new Error("resolve failed");
    });
    render(<LaunchServerSection sectionId="launch-evener" />);

    await screen.findByLabelText("Sandbox network egress");
    expect(boolOptionLabels()).toEqual(["Default", "On", "Off"]);
  });

  test("saving refreshes the labels from setLayer's own returned resolved config", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/launch/schema", () => BOOL_SCHEMA);
    fake.on("evener/launch/getLayer", () => ({}));
    fake.on("evener/launch/resolve", () => ({ effective: { sandboxNet: true }, layers: {}, provenance: {} }));
    fake.on("evener/launch/setLayer", () => ({ effective: { sandboxNet: false }, layers: {}, provenance: {} }));
    render(<LaunchServerSection sectionId="launch-evener" />);

    await screen.findByLabelText("Sandbox network egress");
    await waitFor(() => expect(boolOptionLabels()).toEqual(["On (default)", "On", "Off"]));

    const user = userEvent.setup();
    await user.click(screen.getByTestId("save-defaults"));
    await waitFor(() => expect(boolOptionLabels()).toEqual(["Off (default)", "On", "Off"]));
  });
});

test("reopening session defaults restores the draft until a successful save", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/launch/schema", () => SCHEMA);
  fake.on("evener/launch/getLayer", () => LAYER);
  fake.on("evener/launch/resolve", () => RESOLVED);
  fake.on("evener/launch/setLayer", () => RESOLVED);
  const visit = () => render(<LaunchServerSection sectionId="launch-evener" />);
  const first = visit();
  const user = userEvent.setup();
  const input = await screen.findByDisplayValue(LAYER.agent as string);
  await user.clear(input);
  await user.type(input, "custom");
  first.unmount();
  const second = visit();
  await screen.findByDisplayValue("custom");
  await user.click(screen.getByTestId("save-defaults"));
  await waitFor(() => expect(screen.getByTestId("launch-config-status").dataset.state).toBe("saved"));
  second.unmount();
  visit();
  await screen.findByDisplayValue(LAYER.agent as string);
});
