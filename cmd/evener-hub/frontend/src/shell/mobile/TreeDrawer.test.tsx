import { keyID } from "@evener/appwire-client/state/navigation";
import { act, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { lazy } from "react";
import { beforeAll, beforeEach, expect, test, vi } from "vitest";
import { navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import { registerPaneForTests } from "../paneRegistry";
import { resetWorkspaceStoreForTests } from "../workspace";
import { TreeDrawer } from "./TreeDrawer";

function needsYouNode(n: number) {
  return {
    ref: `local:s${n}`,
    host_id: "local",
    session_id: `s${n}`,
    title: `Needs you ${n}`,
    project: "proj",
    state: "awaiting",
    kind: "session",
    live: true,
    children: [],
  };
}
function setNeedsYou(count: number): void {
  const key = { kind: "section", section: "needs_you", offset: 0, limit: 50 } as const;
  const rows = Array.from({ length: count }, (_, i) => needsYouNode(i));
  navigationStore.setState({
    mode: "v3",
    clientGenerationID: "generation_test",
    visibleResourceKeys: new Set([keyID(key)]),
    resources: new Map([
      [
        keyID(key),
        {
          key,
          data: { generation_id: "generation_test", revision: 1, sessions: rows, remaining: 0, truncated: false },
          loadedRevision: 1,
          targetRevision: null,
          forceToken: 0,
          etag: "etag",
          loading: false,
          stale: false,
          error: null,
          generationID: "generation_test",
        },
      ],
    ]),
  });
}

function DocFixture() {
  return <div>doc</div>;
}

beforeAll(async () => {
  registerPaneForTests<{ ref: string }>({
    id: "doc",
    title: () => "Doc",
    component: lazy(() => Promise.resolve({ default: DocFixture })),
  });
  await import("../../panes/welcome/Welcome");
  await import("../../panes/welcome");
});

beforeEach(() => {
  resetWorkspaceStoreForTests();
  resetNavigationStoreForTests();
});

test("renders a trigger button labeled Sessions", () => {
  render(<TreeDrawer onToggle={vi.fn()} />);
  expect(screen.getByRole("button", { name: "Sessions" })).toBeTruthy();
});

// UX fix: parity with RailHost's own hidden-rail ☰ chip, which already shows
test("the trigger has no visible badge when sessions need attention", () => {
  setNeedsYou(2);
  render(<TreeDrawer onToggle={vi.fn()} />);
  expect(screen.queryByText("2")).toBeNull();
});

test("no Badge overlay when nothing needs attention", () => {
  setNeedsYou(0);
  render(<TreeDrawer onToggle={vi.fn()} />);
  expect(screen.queryByText("0")).toBeNull();
});

test("trigger calls onToggle instead of opening a Sheet", async () => {
  const onToggle = vi.fn();
  const user = userEvent.setup();
  render(<TreeDrawer onToggle={onToggle} />);
  await user.click(screen.getByRole("button", { name: "Sessions" }));
  expect(onToggle).toHaveBeenCalled();
  // No dialog (Sheet) should be rendered by TreeDrawer anymore
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("a screen reader hears the needs-you count in the trigger's name", () => {
  setNeedsYou(3);
  const { rerender } = render(<TreeDrawer onToggle={vi.fn()} />);
  expect(screen.getByRole("button").getAttribute("aria-label")).toMatch(/\b3\b/);
  act(() => setNeedsYou(0));
  rerender(<TreeDrawer onToggle={vi.fn()} />);
  expect(screen.getByRole("button").getAttribute("aria-label")).not.toMatch(/\d/);
});
