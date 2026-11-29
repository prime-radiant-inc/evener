import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test, vi } from "vitest";
import buttonStyles from "../../widgets/button/button.module.css";
import { requireClass } from "../../widgets/internal/requireClass";
import { type EdgeGutterMode, EdgeGutterRail } from "./EdgeGutterRail";
import gutterStyles from "./edgeGutterRail.module.css";

const CLUSTER_CLASS = requireClass(gutterStyles.cluster, "edgeGutterRail.module.css", "cluster");
const QUIET_CLASS = requireClass(buttonStyles.quiet, "button.module.css", "quiet");
const PRIMARY_CLASS = requireClass(buttonStyles.primary, "button.module.css", "primary");

const ALL_MODES: readonly EdgeGutterMode[] = ["welcome", "session", "navigation", "sessions-drawer", "overview"];

test.each(ALL_MODES)(
  "places the Sessions toggle last in %s mode on both edges so bottom-anchoring keeps dy=0",
  (mode) => {
    for (const edge of ["left", "right"] as const) {
      const { unmount } = render(
        <EdgeGutterRail
          edge={edge}
          mode={mode}
          sessionsActive={mode === "sessions-drawer"}
          onToggleSessions={vi.fn()}
          onToggleOverview={vi.fn()}
          onFind={vi.fn()}
          onBack={vi.fn()}
          onNewSession={vi.fn()}
          onSettings={vi.fn()}
        />,
      );
      const toolbar = screen.getByRole("toolbar");
      expect(toolbar.getAttribute("data-home-toolbar")).toBe(edge);
      const buttons = within(toolbar).getAllByRole("button");
      const last = buttons.at(-1);
      expect(last?.getAttribute("aria-label")).toBe("Sessions");
      unmount();
    }
  },
);

test("sessions-drawer mode orders New session, Settings, Sessions (aria-pressed=true) top-to-bottom", async () => {
  const user = userEvent.setup();
  const onNewSession = vi.fn();
  const onSettings = vi.fn();
  const onToggleSessions = vi.fn();

  render(
    <EdgeGutterRail
      edge="right"
      mode="sessions-drawer"
      sessionsActive
      onToggleSessions={onToggleSessions}
      onNewSession={onNewSession}
      onSettings={onSettings}
    />,
  );

  const buttons = within(screen.getByRole("toolbar")).getAllByRole("button");
  expect(buttons.map((button) => button.getAttribute("aria-label"))).toEqual(["New session", "Settings", "Sessions"]);
  expect(buttons[2]?.getAttribute("aria-pressed")).toBe("true");

  const [newButton, settingsButton, sessionsButton] = buttons;
  if (!newButton || !settingsButton || !sessionsButton) throw new Error("expected 3 drawer gutter buttons");
  // + New session matches the gutter cluster pill and quiet button theme rather than a standalone primary accent box.
  expect(newButton.parentElement?.className.split(/\s+/)).toContain(CLUSTER_CLASS);
  expect(newButton.parentElement).toBe(settingsButton.parentElement);
  expect(newButton.classList.contains(QUIET_CLASS)).toBe(true);
  expect(newButton.classList.contains(PRIMARY_CLASS)).toBe(false);
  await user.click(newButton);
  await user.click(settingsButton);
  await user.click(sessionsButton);
  expect(onNewSession).toHaveBeenCalledOnce();
  expect(onSettings).toHaveBeenCalledOnce();
  expect(onToggleSessions).toHaveBeenCalledOnce();
});

test("overview mode orders Overview (aria-pressed=true), Sessions top-to-bottom", async () => {
  const user = userEvent.setup();
  const onToggleOverview = vi.fn();
  const onToggleSessions = vi.fn();

  render(
    <EdgeGutterRail
      edge="right"
      mode="overview"
      onToggleOverview={onToggleOverview}
      onToggleSessions={onToggleSessions}
    />,
  );

  const buttons = within(screen.getByRole("toolbar")).getAllByRole("button");
  expect(buttons.map((button) => button.getAttribute("aria-label"))).toEqual(["Overview", "Sessions"]);
  expect(buttons[0]?.getAttribute("aria-pressed")).toBe("true");
  expect(buttons[1]?.getAttribute("aria-pressed")).toBe("false");

  const [overviewButton, sessionsButton] = buttons;
  if (!overviewButton || !sessionsButton) throw new Error("expected 2 overview gutter buttons");
  await user.click(overviewButton);
  await user.click(sessionsButton);
  expect(onToggleOverview).toHaveBeenCalledOnce();
  expect(onToggleSessions).toHaveBeenCalledOnce();
});

test("session mode orders Find in session, Overview, Sessions top-to-bottom and badges Sessions only when inactive", async () => {
  const user = userEvent.setup();
  const onFind = vi.fn();
  const onToggleOverview = vi.fn();
  const onToggleSessions = vi.fn();

  const { rerender } = render(
    <EdgeGutterRail
      edge="left"
      mode="session"
      needsYou={3}
      onFind={onFind}
      onToggleOverview={onToggleOverview}
      onToggleSessions={onToggleSessions}
    />,
  );

  const buttons = within(screen.getByRole("toolbar")).getAllByRole("button");
  expect(buttons.map((button) => button.getAttribute("aria-label"))).toEqual([
    "Find in session",
    "Overview",
    "Sessions (3 need attention)",
  ]);
  expect(buttons[1]?.getAttribute("aria-pressed")).toBe("false");
  expect(buttons[2]?.getAttribute("aria-pressed")).toBe("false");

  const [findButton, overviewButton, sessionsButton] = buttons;
  if (!findButton || !overviewButton || !sessionsButton) throw new Error("expected 3 session gutter buttons");
  await user.click(findButton);
  await user.click(overviewButton);
  await user.click(sessionsButton);
  expect(onFind).toHaveBeenCalledOnce();
  expect(onToggleOverview).toHaveBeenCalledOnce();
  expect(onToggleSessions).toHaveBeenCalledOnce();

  rerender(
    <EdgeGutterRail
      edge="left"
      mode="session"
      sessionsLabel="Board"
      sessionsActive
      needsYou={3}
      onFind={onFind}
      onToggleOverview={onToggleOverview}
      onToggleSessions={onToggleSessions}
    />,
  );

  const splitButtons = within(screen.getByRole("toolbar")).getAllByRole("button");
  expect(splitButtons.map((button) => button.getAttribute("aria-label"))).toEqual([
    "Find in session",
    "Overview",
    "Board",
  ]);
  expect(splitButtons[2]?.getAttribute("aria-pressed")).toBe("true");
});
