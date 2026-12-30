import {
  type HubTranscriptDisplayDefault,
  makeTranscriptDisplayConfig,
  type TranscriptDisplayConfigV1,
} from "@evener/appwire-client";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { afterEach, beforeEach, expect, onTestFinished, test, vi } from "vitest";
import { resetTranscriptDisplayStoreForTests, transcriptDisplayStore } from "../../../stores/transcriptDisplay";
import sheetStyles from "../../../widgets/sheet/sheet.module.css";
import { installMobileViewport } from "../testing/mobileViewport";
import { TranscriptDetailControl } from "./TranscriptDetailControl";

const hubDesktop: HubTranscriptDisplayDefault = {
  revision: 4,
  config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
};
const hubMobile: HubTranscriptDisplayDefault = {
  revision: 5,
  config: makeTranscriptDisplayConfig({ kind: "preset", level: "intent" }),
};

function seedStore(overrides: Partial<Parameters<typeof transcriptDisplayStore.setState>[0]> = {}): void {
  transcriptDisplayStore.setState({
    viewport: "desktop",
    local: {},
    hub: { desktop: hubDesktop, mobile: hubMobile },
    drafts: {},
    hubLoading: false,
    hubError: null,
    storageWarning: null,
    hubSupport: "supported",
    ...overrides,
  });
}

function config(level: "chat" | "intent" | "tools" | "activity" | "full"): TranscriptDisplayConfigV1 {
  return makeTranscriptDisplayConfig({ kind: "preset", level });
}

function ControlledDetail({
  layout,
  onEditHubDefaults = () => {},
}: {
  layout: "desktop" | "mobile";
  onEditHubDefaults?: () => void;
}) {
  const [open, setOpen] = useState(false);
  return (
    <>
      <button type="button" onClick={() => setOpen(true)}>
        Open conversation display
      </button>
      <TranscriptDetailControl
        open={open}
        onClose={() => setOpen(false)}
        layout={layout}
        onEditHubDefaults={onEditHubDefaults}
      />
    </>
  );
}

// Whose configuration the control is showing: "local" or "hub".
function detailScope(): string | null {
  return screen.getByTestId("transcript-detail-scope").getAttribute("data-scope");
}

function statusKinds(region: HTMLElement): (string | null)[] {
  return [...region.querySelectorAll("[data-kind]")].map((message) => message.getAttribute("data-kind"));
}

beforeEach(() => {
  resetTranscriptDisplayStoreForTests();
  seedStore();
});

afterEach(() => {
  cleanup();
  resetTranscriptDisplayStoreForTests();
});

test("renders a controlled desktop Dialog with full editor, scope, reset, and hub-default callback", async () => {
  const user = userEvent.setup();
  const onEditHubDefaults = vi.fn();
  render(<TranscriptDetailControl open onClose={() => {}} layout="desktop" onEditHubDefaults={onEditHubDefaults} />);

  const dialog = screen.getByRole("dialog", { name: "Conversation display" });
  expect(dialog.getAttribute("aria-modal")).toBe("true");
  expect(dialog.getAttribute("aria-labelledby")).not.toBeNull();
  expect(screen.getByRole("heading", { name: "Conversation display" })).toBeTruthy();

  expect(screen.getByRole("radio", { name: "Tools" })).toBeTruthy();
  expect(detailScope()).toBe("hub");
  expect(screen.queryByRole("button", { name: "Use shared default" })).toBeNull();

  const editButton = screen.getByRole("button", { name: "Edit shared defaults" });
  expect(editButton.className).toMatch(/quiet/);
  await user.click(screen.getByRole("button", { name: "Edit shared defaults" }));
  expect(onEditHubDefaults).toHaveBeenCalledOnce();
});

test("keeps the desktop Dialog body as the container for compact descendants", () => {
  render(<TranscriptDetailControl open onClose={() => {}} layout="desktop" onEditHubDefaults={() => {}} />);

  const dialog = screen.getByRole("dialog", { name: "Conversation display" });
  expect(dialog.querySelector('[class*="detailPanel"]')).toBeTruthy();
});

test("sets and clears only the browser-local value for the selected layout", async () => {
  const user = userEvent.setup();
  render(<TranscriptDetailControl open onClose={() => {}} layout="desktop" onEditHubDefaults={() => {}} />);
  await user.click(screen.getByRole("radio", { name: "Activity" }));

  expect(transcriptDisplayStore.getState().local.desktop).toEqual(config("activity"));
  expect(transcriptDisplayStore.getState().hub.desktop).toEqual(hubDesktop);
  expect(detailScope()).toBe("local");
  const useDefaultButton = screen.getByRole("button", { name: "Use shared default" });
  expect(useDefaultButton.className).toMatch(/secondary/);

  await user.click(screen.getByRole("button", { name: "Use shared default" }));
  expect(transcriptDisplayStore.getState().local.desktop).toBeUndefined();
  expect(transcriptDisplayStore.getState().hub.desktop).toEqual(hubDesktop);
  expect(detailScope()).toBe("hub");
});

test("keeps Custom and Advanced extras truthful in the editor summary", () => {
  const custom = makeTranscriptDisplayConfig(
    {
      kind: "custom",
      toolIntent: true,
      toolCalls: false,
      reasoning: true,
      expandByDefault: false,
      thinkingOpenByDefault: false,
    },
    { roundTimings: true, systemEvents: true },
  );
  seedStore({ local: { desktop: custom } });
  render(<TranscriptDetailControl open onClose={() => {}} layout="desktop" onEditHubDefaults={() => {}} />);
  const summary = screen.getByTestId("transcript-detail-summary");
  expect(summary.getAttribute("data-content")).toBe("custom");
  expect(summary.getAttribute("data-extras")).toBe("2");
  expect(detailScope()).toBe("local");
});

test("shows older-hub/loading/storage status without disabling local editing", async () => {
  const user = userEvent.setup();
  seedStore({ hubSupport: "unsupported", hubLoading: true, storageWarning: "Storage warning" });
  render(<TranscriptDetailControl open onClose={() => {}} layout="desktop" onEditHubDefaults={() => {}} />);

  expect(statusKinds(screen.getByRole("status"))).toEqual(["hub-loading", "hub-unsupported"]);
  expect(screen.getByRole("alert").textContent).toContain("Storage warning");

  const activityRadio = screen.getByRole("radio", { name: "Activity" });
  expect((activityRadio as HTMLButtonElement).disabled).toBe(false);
  await user.click(activityRadio);
  expect(transcriptDisplayStore.getState().local.desktop).toEqual(config("activity"));
});

test("consolidates passive status and failures into one announcement region each", async () => {
  seedStore({
    hubSupport: "unsupported",
    hubLoading: true,
    hubError: "Hub unavailable",
    storageWarning: "Storage warning",
  });
  render(<TranscriptDetailControl open onClose={() => {}} layout="desktop" onEditHubDefaults={() => {}} />);

  const statuses = screen.getAllByRole("status");
  expect(statuses).toHaveLength(1);
  expect(statusKinds(statuses[0] as HTMLElement)).toEqual(["hub-loading", "hub-unsupported"]);
  expect(statuses[0]?.textContent).not.toContain("Hub unavailable");

  const alerts = screen.getAllByRole("alert");
  expect(alerts).toHaveLength(1);
  expect(alerts[0]?.textContent).toContain("Hub unavailable");
  expect(alerts[0]?.textContent).toContain("Storage warning");
  expect(screen.getAllByText("Storage warning")).toHaveLength(1);
});

test("deduplicates identical raw hub and storage failures while retaining hub context", async () => {
  seedStore({ hubError: "Same failure", storageWarning: "Same failure" });
  render(<TranscriptDetailControl open onClose={() => {}} layout="desktop" onEditHubDefaults={() => {}} />);

  const alert = screen.getByRole("alert");
  expect(alert.querySelectorAll("p")).toHaveLength(1);
  expect(alert.textContent).toBe("Hub default status: Same failure");
});

test("controlled close requests dismissal without owning open state", async () => {
  const user = userEvent.setup();
  const onClose = vi.fn();
  render(<TranscriptDetailControl open onClose={onClose} layout="desktop" onEditHubDefaults={() => {}} />);

  await user.keyboard("{Escape}");
  expect(onClose).toHaveBeenCalledOnce();
  expect(screen.getByRole("dialog", { name: "Conversation display" })).toBeTruthy();
});

test("uses a controlled bottom mobile Sheet and restores focus to the external trigger", async () => {
  onTestFinished(installMobileViewport());
  const user = userEvent.setup();
  seedStore({ local: { mobile: config("intent") } });
  render(<ControlledDetail layout="mobile" />);

  const trigger = screen.getByRole("button", { name: "Open conversation display" });
  await user.click(trigger);

  const dialog = screen.getByRole("dialog", { name: "Conversation display" });
  expect(dialog).toBeTruthy();
  expect(dialog.getAttribute("aria-modal")).toBe("true");
  expect(dialog.className).toContain("bottom");
  expect(dialog.className.split(" ")).toContain(sheetStyles.wide);
  expect(screen.getByRole("combobox", { name: "Transcript detail" })).toHaveProperty("value", "intent");
  expect(screen.getByRole("button", { name: "Use shared default" }).className).toMatch(/secondary/);
  expect(screen.getByRole("button", { name: "Edit shared defaults" }).className).toMatch(/quiet/);

  await user.keyboard("{Escape}");
  expect(screen.queryByRole("dialog", { name: "Conversation display" })).toBeNull();
  expect(document.activeElement).toBe(trigger);
});

test("exits the mobile Sheet through Edit shared defaults", async () => {
  onTestFinished(installMobileViewport());
  const user = userEvent.setup();
  const onEditHubDefaults = vi.fn();
  seedStore({ local: { mobile: config("activity") } });
  render(<ControlledDetail layout="mobile" onEditHubDefaults={onEditHubDefaults} />);

  await user.click(screen.getByRole("button", { name: "Open conversation display" }));
  await user.click(screen.getByRole("button", { name: "Edit shared defaults" }));

  expect(onEditHubDefaults).toHaveBeenCalledOnce();
  expect(screen.queryByRole("dialog", { name: "Conversation display" })).toBeNull();
});

test("keeps Desktop focus after reset so Escape closes and restores external trigger focus", async () => {
  const user = userEvent.setup();
  seedStore({ local: { desktop: config("activity") } });
  render(<ControlledDetail layout="desktop" />);

  const trigger = screen.getByRole("button", { name: "Open conversation display" });
  await user.click(trigger);
  const useDefault = screen.getByRole("button", { name: "Use shared default" });
  const edit = screen.getByRole("button", { name: "Edit shared defaults" });
  await user.click(useDefault);

  expect(document.activeElement).toBe(edit);
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("dialog", { name: "Conversation display" })).toBeNull();
  expect(document.activeElement).toBe(trigger);
});

test("keeps Mobile focus after reset so Escape closes and restores external trigger focus", async () => {
  onTestFinished(installMobileViewport());
  const user = userEvent.setup();
  seedStore({ local: { mobile: config("activity") } });
  render(<ControlledDetail layout="mobile" />);

  const trigger = screen.getByRole("button", { name: "Open conversation display" });
  await user.click(trigger);
  const useDefault = screen.getByRole("button", { name: "Use shared default" });
  const edit = screen.getByRole("button", { name: "Edit shared defaults" });
  await user.click(useDefault);

  expect(document.activeElement).toBe(edit);
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("dialog", { name: "Conversation display" })).toBeNull();
  expect(document.activeElement).toBe(trigger);
});

test("sets and resets only Mobile local state when Desktop local state already exists", async () => {
  onTestFinished(installMobileViewport());
  const user = userEvent.setup();
  const desktopLocal = config("tools");
  seedStore({ local: { desktop: desktopLocal } });
  render(<TranscriptDetailControl open onClose={() => {}} layout="mobile" onEditHubDefaults={() => {}} />);

  expect(screen.queryByRole("button", { name: "Use shared default" })).toBeNull();
  expect(screen.getByRole("button", { name: "Edit shared defaults" }).className).toMatch(/quiet/);
  await user.selectOptions(screen.getByRole("combobox", { name: "Transcript detail" }), "activity");
  expect(transcriptDisplayStore.getState().local.mobile).toEqual(config("activity"));
  expect(transcriptDisplayStore.getState().local.desktop).toEqual(desktopLocal);
  expect(transcriptDisplayStore.getState().hub).toEqual({ desktop: hubDesktop, mobile: hubMobile });

  await user.click(screen.getByRole("button", { name: "Use shared default" }));
  expect(transcriptDisplayStore.getState().local.mobile).toBeUndefined();
  expect(transcriptDisplayStore.getState().local.desktop).toEqual(desktopLocal);
  expect(transcriptDisplayStore.getState().hub).toEqual({ desktop: hubDesktop, mobile: hubMobile });
});
