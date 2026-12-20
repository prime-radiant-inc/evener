import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { lazy } from "react";
import { afterEach, beforeAll, beforeEach, expect, test, vi } from "vitest";
import { StubResizeObserver } from "../resizeObserverTestUtils";
import { installLocalStorage, MemoryStorage } from "../storageTestUtils";
import { resetNavigationStoreForTests } from "../stores/navigation/store";
import { resetThreadsStoreForTests } from "../stores/threads";
import { appendPopout } from "../widgets/internal/popoutTestUtils";
import { DockHost } from "./DockHost";
import { popOutPane } from "./paneActions";
import { registerPaneForTests } from "./paneRegistry";
import { getDockviewApi, resetWorkspaceStoreForTests, workspaceStore } from "./workspace";

const LAYOUT_STORAGE_KEY = "evener.workspace.layout.v2";

function DocFixture({ params }: { params: { ref?: string } }) {
  return <div>doc pane: {params.ref ?? "unknown"}</div>;
}

type FakePopout = ReturnType<typeof appendPopout>;

const fakePopouts: FakePopout[] = [];

function createFakePopoutWindow(): FakePopout {
  const popout = appendPopout();
  // A real popout starts sized to the group box; jsdom gives an iframe a
  // default innerWidth/innerHeight, but pin them so the dockview layout call
  // in addPopoutGroup runs against a known size.
  Object.defineProperty(popout.win, "innerWidth", { configurable: true, value: 960 });
  Object.defineProperty(popout.win, "innerHeight", { configurable: true, value: 700 });
  Object.defineProperty(popout.win, "close", { configurable: true, value: vi.fn() });
  Object.defineProperty(popout.win, "focus", { configurable: true, value: vi.fn() });
  fakePopouts.push(popout);
  return popout;
}

function installFakePopoutWindows(): void {
  vi.spyOn(window, "open").mockImplementation(() => {
    const popout = createFakePopoutWindow();
    queueMicrotask(() => popout.win.dispatchEvent(new Event("load")));
    return popout.win;
  });
}

function dispatchPopoutEvent(popout: FakePopout, type: string): void {
  const event = popout.win.document.createEvent("Event");
  event.initEvent(type, false, false);
  popout.win.dispatchEvent(event);
}

function queueResizeEndTimer(popout: FakePopout): void {
  vi.useFakeTimers();
  const setTimeoutSpy = vi.spyOn(window, "setTimeout");
  act(() => {
    dispatchPopoutEvent(popout, "resize");
  });
  expect(setTimeoutSpy.mock.calls.some(([, delay]) => delay === 100)).toBe(true);
}

async function openPopoutLayout(): Promise<{ paneId: string; popout: FakePopout }> {
  workspaceStore.getState().openPane("doc", { ref: "main" });
  const paneId = workspaceStore.getState().openPane("doc", { ref: "popout" });
  render(<DockHost />);
  await screen.findByText("doc pane: popout");

  popOutPane(paneId);
  const api = getDockviewApi();
  await waitFor(() => {
    expect(api?.getPopouts()).toHaveLength(1);
  });
  const popout = fakePopouts[0];
  if (!popout) throw new Error("popout window was not opened");
  return { paneId, popout };
}

async function restorePopoutLayout(): Promise<{ paneId: string; popout: FakePopout }> {
  const { paneId } = await openPopoutLayout();
  const saved = workspaceStore.getState().layoutJSON() as { popoutGroups?: unknown[] } | null;
  if (saved?.popoutGroups === undefined || saved.popoutGroups.length !== 1) {
    throw new Error("saved layout did not include the popout group");
  }
  localStorage.setItem(LAYOUT_STORAGE_KEY, JSON.stringify(saved));

  cleanup();
  for (const popout of fakePopouts.splice(0)) popout.frame.remove();
  resetWorkspaceStoreForTests();
  resetThreadsStoreForTests();
  resetNavigationStoreForTests();

  render(<DockHost />);
  await waitFor(
    () => {
      expect(getDockviewApi()?.getPopouts()).toHaveLength(1);
    },
    { timeout: 3000 },
  );
  const popout = fakePopouts[0];
  if (!popout) throw new Error("restored popout window was not opened");
  const restoredPane = workspaceStore.getState().panes.find((pane) => pane.id === paneId);
  if (!restoredPane) throw new Error("restored popout pane missing");
  return { paneId: restoredPane.id, popout };
}

beforeAll(() => {
  globalThis.ResizeObserver = StubResizeObserver;
  installLocalStorage(new MemoryStorage());
  registerPaneForTests({
    id: "doc",
    title: (params: { ref?: string }) => `Doc ${params.ref ?? "unknown"}`,
    component: lazy(() => Promise.resolve({ default: DocFixture })),
  });
});

beforeEach(() => {
  resetWorkspaceStoreForTests();
  resetThreadsStoreForTests();
  resetNavigationStoreForTests();
  localStorage.clear();
});

afterEach(() => {
  cleanup();
  for (const popout of fakePopouts.splice(0)) popout.frame.remove();
  vi.restoreAllMocks();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  resetWorkspaceStoreForTests();
});

test.each([
  {
    name: "closing the last popped-out tab immediately after a resize produces no opener error",
    restored: false,
    close: "tab",
  },
  {
    name: "closing a restored popout tab immediately after a resize produces no opener error",
    restored: true,
    close: "tab",
  },
  {
    name: "closing a popped-out window via beforeunload after a resize produces no opener error",
    restored: false,
    close: "window",
  },
  {
    name: "closing a restored popout window via beforeunload after a resize produces no opener error",
    restored: true,
    close: "window",
  },
] as const)("$name", async ({ restored, close }) => {
  installFakePopoutWindows();
  const { paneId, popout } = restored ? await restorePopoutLayout() : await openPopoutLayout();

  queueResizeEndTimer(popout);
  act(() => {
    if (close === "tab") workspaceStore.getState().closePane(paneId);
    else dispatchPopoutEvent(popout, "beforeunload");
  });
  expect(getDockviewApi()?.getPopouts()).toHaveLength(0);

  expect(() => vi.advanceTimersByTime(150)).not.toThrow();
});

test("unmounting DockHost while a resized restored popout stays open produces no opener error", async () => {
  installFakePopoutWindows();
  const { popout } = await restorePopoutLayout();
  expect(getDockviewApi()?.getPopouts()).toHaveLength(1);

  queueResizeEndTimer(popout);
  act(() => {
    cleanup();
  });
  expect(() => vi.advanceTimersByTime(150)).not.toThrow();
});
