// @vitest-environment jsdom
import type { NavigationSessionSummary } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { capability, manifest, wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactElement } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { NeedsYouProvider } from "../../shell/NeedsYouProvider";
import { installNeedsYouPage, needsYouRow, updateNeedsYouPage } from "../../shell/needsYouTestUtils";
import { closePalette, openPalette } from "../../shell/palette/paletteController";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../shell/workspace";
import { navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import { NextNeedsYou, useNextNeedsYouMount } from "./NextNeedsYou";
import "./index";

const row = needsYouRow;

function installRows(rows: NavigationSessionSummary[] = [row("local:a"), row("local:b")], manifestCount = rows.length) {
  installNeedsYouPage(0, rows);
  navigationStore.setState({ mode: "v3", manifest: manifestEntry({ count: manifestCount, loading: false }) });
}

/** A manifest resource reporting `count` needs-you sessions, or one whose read
 * is still in flight (`data: null`, `loading: true`). */
function manifestEntry({
  count = 0,
  loading,
}: {
  count?: number;
  loading: boolean;
}): NonNullable<ReturnType<typeof navigationStore.getState>["manifest"]> {
  const data = {
    generation_id: "g",
    revision: 1,
    sources: [],
    attentionSummary: { needsYou: count, error: 0, working: 0 },
    sections: { live: { count: 0 }, needs_you: { count }, pin_sections: { count: 0 } },
    catalogs: { projects: { count: 0 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
  };
  return {
    key: { kind: "manifest" },
    data: loading ? null : data,
    loadedRevision: loading ? null : 1,
    targetRevision: null,
    forceToken: 0,
    etag: null,
    loading,
    stale: false,
    error: null,
    generationID: "g",
  };
}

function seedSource(): string {
  window.history.replaceState({}, "", "/s/local%3Aa");
  const id = workspaceStore.getState().openPane("session", { ref: "local:a" });
  workspaceStore.getState().focusPane(id);
  return id;
}

function controlTree(hidden = false): ReactElement {
  return (
    <NeedsYouProvider>
      <NextNeedsYou sessionRef="local:a" viewId="view:a" hidden={hidden} />
    </NeedsYouProvider>
  );
}

function nextTrigger(): HTMLElement {
  return screen.getByTestId("next-needs-you-next");
}

function whenNavigation(predicate: (state: ReturnType<typeof navigationStore.getState>) => boolean): Promise<void> {
  if (predicate(navigationStore.getState())) return Promise.resolve();
  return new Promise((resolve) => {
    const unsubscribe = navigationStore.subscribe((state) => {
      if (!predicate(state)) return;
      unsubscribe();
      resolve();
    });
  });
}

beforeEach(() => {
  resetNavigationStoreForTests();
  resetWorkspaceStoreForTests();
  closePalette();
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  closePalette();
  resetNavigationStoreForTests();
  resetWorkspaceStoreForTests();
  window.history.replaceState({}, "", "/");
});

test("renders nothing when the shell has no needs-you owner", () => {
  const view = render(<NextNeedsYou sessionRef="local:a" viewId="view:a" hidden={false} />);

  expect(view.container.firstChild).toBeNull();
});

test("hold opens once without navigating", () => {
  vi.useFakeTimers();
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  const origin = seedSource();
  render(controlTree());

  expect(document.querySelectorAll('[data-testid="next-needs-you"]')).toHaveLength(1);
  const next = nextTrigger();

  fireEvent.pointerDown(next, { button: 0, clientX: 10, clientY: 10, pointerId: 1 });
  act(() => vi.advanceTimersByTime(499));
  expect(screen.queryByTestId("next-needs-you-list")).toBeNull();
  expect(window.location.pathname).toBe("/s/local%3Aa");

  act(() => vi.advanceTimersByTime(1));
  expect(screen.getByTestId("next-needs-you-list")).toBeTruthy();
  expect(workspaceStore.getState().focusedPaneId).toBe(origin);
  expect(window.location.pathname).toBe("/s/local%3Aa");

  fireEvent.pointerUp(next, { clientX: 10, clientY: 10, pointerId: 1 });
  fireEvent.click(next);
  // The release click belongs to the completed hold: it opens nothing else and
  // must not also navigate.
  expect(window.location.pathname).toBe("/s/local%3Aa");
  expect(workspaceStore.getState().focusedPaneId).toBe(origin);
  expect(screen.getByTestId("next-needs-you-list")).toBeTruthy();

  // The next intentional click is the trigger's ordinary action.
  fireEvent.click(next);
  expect(window.location.pathname).toBe("/s/local%3Ab");
  expect(workspaceStore.getState().focusedPaneId).not.toBe(origin);
});

test("a hold longer than the click window still consumes its release click", () => {
  vi.useFakeTimers();
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  const origin = seedSource();
  render(controlTree());
  const next = nextTrigger();

  fireEvent.pointerDown(next, { button: 0, clientX: 10, clientY: 10, pointerId: 5 });
  // The list opens at 500 ms. Keep the pointer down well past that plus the
  // 350 ms click window, so a suppression window that started at completion
  // would already have expired while the pointer is still held.
  act(() => vi.advanceTimersByTime(1200));
  expect(screen.getByTestId("next-needs-you-list")).toBeTruthy();

  fireEvent.pointerUp(next, { clientX: 10, clientY: 10, pointerId: 5 });
  fireEvent.click(next);
  // However long the hold lasted, its release click belongs to the hold.
  expect(window.location.pathname).toBe("/s/local%3Aa");
  expect(workspaceStore.getState().focusedPaneId).toBe(origin);
  expect(screen.getByTestId("next-needs-you-list")).toBeTruthy();
});

test("a completed hold keeps its suppression through a drift and a slow release", () => {
  vi.useFakeTimers();
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  const origin = seedSource();
  render(controlTree());
  const next = nextTrigger();

  fireEvent.pointerDown(next, { button: 0, clientX: 10, clientY: 10, pointerId: 7 });
  act(() => vi.advanceTimersByTime(600));
  expect(screen.getByTestId("next-needs-you-list")).toBeTruthy();

  // The hold already completed. The pointer then drifts off the button and its
  // capture goes away while the press is still down - the sequence that used to
  // arm the click window early, so a release inside Next more than 350ms later
  // navigated the reader away instead of belonging to the hold.
  fireEvent.pointerMove(next, { clientX: 80, clientY: 10, pointerId: 7 });
  fireEvent.lostPointerCapture(next, { pointerId: 7 });
  act(() => vi.advanceTimersByTime(600));
  fireEvent.pointerUp(next, { clientX: 20, clientY: 10, pointerId: 7 });
  fireEvent.click(next);

  expect(window.location.pathname).toBe("/s/local%3Aa");
  expect(workspaceStore.getState().focusedPaneId).toBe(origin);
  expect(screen.getByTestId("next-needs-you-list")).toBeTruthy();
});

test("cancellation does not poison the next click", () => {
  vi.useFakeTimers();
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  seedSource();
  render(controlTree());
  const next = nextTrigger();

  fireEvent.pointerDown(next, { button: 0, clientX: 10, clientY: 10, pointerId: 2 });
  // Ten CSS pixels is still a hold; eleven is a scroll.
  fireEvent.pointerMove(next, { clientX: 21, clientY: 10, pointerId: 2 });
  act(() => vi.advanceTimersByTime(600));
  expect(screen.queryByTestId("next-needs-you-list")).toBeNull();
  fireEvent.pointerUp(next, { pointerId: 2 });

  fireEvent.click(next);
  expect(window.location.pathname).toBe("/s/local%3Ab");
});

// A conversation in a Dockview popout publishes its pointer events in that
// window, so a gesture bound to the opener's window never sees the movement that
// should cancel the hold. jsdom cannot dispatch a cross-window pointer event,
// so this pins the binding itself: the press has to listen on its own document
// and not on the opener's window. Movement cancellation itself is covered
// behaviorally by the cases around it.
test("a hold listens for its gesture on the button's own document", ({ onTestFinished }) => {
  vi.useFakeTimers();
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  seedSource();
  render(controlTree());
  const next = nextTrigger();
  const documentListeners = vi.spyOn(document, "addEventListener");
  const windowListeners = vi.spyOn(window, "addEventListener");
  onTestFinished(() => {
    documentListeners.mockRestore();
    windowListeners.mockRestore();
  });

  fireEvent.pointerDown(next, { button: 0, clientX: 10, clientY: 10, pointerId: 13 });

  const boundTo = (spy: typeof documentListeners) => spy.mock.calls.map(([type]) => type);
  expect(boundTo(documentListeners)).toContain("pointermove");
  expect(boundTo(documentListeners)).toContain("pointerup");
  expect(boundTo(windowListeners)).not.toContain("pointermove");
});

test("a hidden document cancels a pending hold and never consumes the next click", () => {
  vi.useFakeTimers();
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  seedSource();
  render(controlTree());
  const next = nextTrigger();
  const visibility = vi.spyOn(document, "visibilityState", "get");

  fireEvent.pointerDown(next, { button: 0, clientX: 10, clientY: 10, pointerId: 4 });
  act(() => vi.advanceTimersByTime(200));
  visibility.mockReturnValue("hidden");
  act(() => fireEvent(document, new Event("visibilitychange")));
  act(() => vi.advanceTimersByTime(600));
  expect(screen.queryByTestId("next-needs-you-list")).toBeNull();

  visibility.mockReturnValue("visible");
  act(() => fireEvent(document, new Event("visibilitychange")));
  fireEvent.pointerUp(next, { pointerId: 4 });
  // The cancelled hold owns no click: this one navigates as usual.
  fireEvent.click(next);
  expect(window.location.pathname).toBe("/s/local%3Ab");
  visibility.mockRestore();
});

test.each(["release", "cancel", "lost-capture", "unmount"] as const)(
  "an early %s leaves the control usable and never opens the list",
  (ending) => {
    vi.useFakeTimers();
    installRows([row("local:a"), row("local:b"), row("local:c")]);
    seedSource();
    const view = render(controlTree());
    const next = nextTrigger();

    fireEvent.pointerDown(next, { button: 0, clientX: 10, clientY: 10, pointerId: 3 });
    act(() => vi.advanceTimersByTime(400));
    if (ending === "release") fireEvent.pointerUp(next, { pointerId: 3 });
    if (ending === "cancel") fireEvent.pointerCancel(next, { pointerId: 3 });
    if (ending === "lost-capture") fireEvent.lostPointerCapture(next, { pointerId: 3 });
    if (ending === "unmount") view.unmount();
    act(() => vi.advanceTimersByTime(600));

    expect(screen.queryByTestId("next-needs-you-list")).toBeNull();
    if (ending !== "unmount") {
      fireEvent.click(next);
      expect(window.location.pathname).toBe("/s/local%3Ab");
    }
  },
);

test("More lists the other sessions with full accessible titles and restores the trigger on Escape", () => {
  installRows([
    row("local:a"),
    row("local:b", "A deliberately long session title that is visually truncated by the row"),
    row("local:c"),
  ]);
  seedSource();
  render(controlTree());

  const more = screen.getByTestId("next-needs-you-more");
  expect(more.getAttribute("aria-label")).toBeTruthy();
  expect(more.querySelector('svg[aria-hidden="true"]')).toBeTruthy();
  more.focus();
  fireEvent.click(more);

  const list = screen.getByTestId("next-needs-you-list");
  expect(list).toBeTruthy();
  const longRow = screen.getByRole("button", {
    name: "A deliberately long session title that is visually truncated by the row",
  });
  expect(longRow).toBeTruthy();
  // Focus moves into the independent list, not into the editor.
  expect(document.activeElement).toBe(longRow);

  fireEvent.keyDown(longRow, { key: "Escape" });
  expect(screen.queryByTestId("next-needs-you-list")).toBeNull();
  expect(document.activeElement).toBe(more);
});

test("outside dismissal leaves focus where the click put it", () => {
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  seedSource();
  render(controlTree());
  const more = screen.getByTestId("next-needs-you-more");
  fireEvent.click(more);
  expect(screen.getByTestId("next-needs-you-list")).toBeTruthy();

  const editor = document.createElement("textarea");
  document.body.append(editor);
  // jsdom dispatches no default focus action for mousedown, so this focus is
  // where the browser's click would leave it. Nothing below restores it: a
  // dismissal that moved focus would show up in the assertion.
  editor.focus();
  fireEvent.mouseDown(editor);
  expect(screen.queryByTestId("next-needs-you-list")).toBeNull();
  expect(document.activeElement).toBe(editor);
  editor.remove();
});

test("outer scroll dismisses the list while its own scrolling does not", () => {
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  seedSource();
  render(controlTree());
  fireEvent.click(screen.getByTestId("next-needs-you-more"));
  const longRow = screen.getAllByTestId("next-needs-you-row")[0];
  if (!longRow) throw new Error("expected a list row");

  const transcript = document.createElement("div");
  document.body.append(transcript);
  fireEvent.scroll(transcript);
  transcript.remove();
  expect(screen.getByTestId("next-needs-you-list")).toBeTruthy();
  fireEvent.scroll(longRow);
  expect(screen.getByTestId("next-needs-you-list")).toBeTruthy();

  fireEvent.scroll(document.body);
  expect(screen.queryByTestId("next-needs-you-list")).toBeNull();
});

test("a row whose page turns stale after render is refused and never navigates", () => {
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  const origin = seedSource();
  render(controlTree());
  fireEvent.click(screen.getByTestId("next-needs-you-more"));
  const rowButton = screen.getByRole("button", { name: /^local:b/ });
  expect(rowButton.getAttribute("data-ref")).toBe("local:b");
  expect(rowButton.getAttribute("aria-disabled")).toBeNull();

  act(() => updateNeedsYouPage(0, { stale: true, loading: true }));

  expect(rowButton.getAttribute("aria-disabled")).toBe("true");
  expect(rowButton.getAttribute("data-refresh-state")).toBe("refreshing");

  act(() => updateNeedsYouPage(0, { stale: true, loading: false, error: new Error("refresh failed") }));
  expect(rowButton.getAttribute("aria-disabled")).toBe("true");
  expect(rowButton.getAttribute("data-refresh-state")).toBe("failed");
  fireEvent.click(rowButton);

  expect(window.location.pathname).toBe("/s/local%3Aa");
  expect(workspaceStore.getState().focusedPaneId).toBe(origin);
  expect(screen.getByTestId("next-needs-you-list")).toBeTruthy();
});

test("opening a list with refused rows focuses the first available control", () => {
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  seedSource();
  updateNeedsYouPage(0, { stale: true, error: new Error("refresh failed") });

  render(controlTree());
  fireEvent.click(screen.getByTestId("next-needs-you-more"));

  expect(document.activeElement).toBe(screen.getByTestId("next-needs-you-load-more"));
  for (const refused of screen.getAllByTestId("next-needs-you-row")) {
    expect(refused.getAttribute("data-refresh-state")).toBe("failed");
  }
});

test("opening a list with no available control focuses the list", () => {
  installRows([row("local:a"), row("local:b")]);
  seedSource();
  act(() => updateNeedsYouPage(0, { stale: true, loading: true }));

  render(controlTree());
  fireEvent.click(screen.getByTestId("next-needs-you-more"));

  expect(document.activeElement).toBe(screen.getByLabelText("Needs you sessions"));
});

test("a queue holding only the row being read offers nothing", () => {
  // The reader's own session is not a session to offer. With the page
  // refreshing (stale + loading, so demand stays true and the row is not
  // selectable) and no other row loaded, the control must stay unmounted
  // rather than mount with nowhere to go.
  installRows([row("local:a")], 1);
  seedSource();
  act(() => updateNeedsYouPage(0, { stale: true, loading: true }));

  render(controlTree());
  expect(screen.queryByTestId("next-needs-you")).toBeNull();

  act(() => updateNeedsYouPage(0, { stale: true, loading: false, error: new Error("refresh failed") }));
  expect(screen.queryByTestId("next-needs-you")).toBeNull();
});

test("a refused page does not refuse rows from another current page", () => {
  installRows([row("local:a"), row("local:b")]);
  installNeedsYouPage(50, [row("local:c")]);
  updateNeedsYouPage(0, { stale: true, error: new Error("refresh failed") });
  seedSource();
  render(controlTree());
  fireEvent.click(screen.getByTestId("next-needs-you-more"));

  const rows = screen.getAllByTestId("next-needs-you-row");
  const refused = rows.find((item) => item.getAttribute("data-ref") === "local:b");
  const current = rows.find((item) => item.getAttribute("data-ref") === "local:c");
  if (!refused || !current) throw new Error("expected the refused and current rows");
  expect(refused.getAttribute("aria-disabled")).toBe("true");
  expect(refused.getAttribute("data-refresh-state")).toBe("failed");
  expect(current.getAttribute("aria-disabled")).toBeNull();
  expect(current.getAttribute("data-refresh-state")).toBeNull();
  expect(document.activeElement).toBe(current);

  fireEvent.click(current);
  expect(window.location.pathname).toBe("/s/local%3Ac");
});

test("a selectable row closes the list and navigates", () => {
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  const origin = seedSource();
  render(controlTree());
  fireEvent.click(screen.getByTestId("next-needs-you-more"));

  fireEvent.click(screen.getByRole("button", { name: /^local:b/ }));

  expect(window.location.pathname).toBe("/s/local%3Ab");
  expect(workspaceStore.getState().focusedPaneId).not.toBe(origin);
  expect(screen.queryByTestId("next-needs-you-list")).toBeNull();
});

test("a refused row recovers when its page becomes current again", () => {
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  const origin = seedSource();
  render(controlTree());
  fireEvent.click(screen.getByTestId("next-needs-you-more"));

  act(() => updateNeedsYouPage(0, { stale: true, loading: true }));
  const refused = screen.getByRole("button", { name: /^local:b/ });
  expect(refused.getAttribute("aria-disabled")).toBe("true");
  expect(refused.getAttribute("data-refresh-state")).toBe("refreshing");
  act(() => updateNeedsYouPage(0, { stale: false, loading: false }));

  const rowButton = screen.getByRole("button", { name: /^local:b/ });
  expect(rowButton.getAttribute("aria-disabled")).toBeNull();
  fireEvent.click(rowButton);

  expect(window.location.pathname).toBe("/s/local%3Ab");
  expect(workspaceStore.getState().focusedPaneId).not.toBe(origin);
});

test("hidden and shared blocking suppression hide the control and clear automatically", async () => {
  installRows();
  seedSource();
  const view = render(controlTree());
  expect(screen.getByTestId("next-needs-you")).toBeTruthy();

  view.rerender(controlTree(true));
  expect(screen.queryByTestId("next-needs-you")).toBeNull();
  view.rerender(controlTree(false));
  expect(screen.getByTestId("next-needs-you")).toBeTruthy();

  act(() => openPalette());
  await waitFor(() => expect(screen.queryByTestId("next-needs-you")).toBeNull());
  act(() => closePalette());
  await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());

  const modal = document.createElement("div");
  modal.setAttribute("aria-modal", "true");
  document.body.append(modal);
  await waitFor(() => expect(screen.queryByTestId("next-needs-you")).toBeNull());
  modal.remove();
  await waitFor(() => expect(screen.getByTestId("next-needs-you")).toBeTruthy());
});

test("the control hides when the known queue holds no other eligible session", () => {
  installRows([row("local:a")], 1);
  seedSource();
  const view = render(controlTree());
  expect(screen.queryByTestId("next-needs-you")).toBeNull();

  act(() => {
    installRows([row("local:a"), row("local:b")], 2);
  });
  expect(screen.getByTestId("next-needs-you")).toBeTruthy();
  view.unmount();
});

// A control that offers "Needs you" over an empty queue is not an affordance,
// it is a false claim: the reader is told to look for a session that does not
// exist. Only a row the controller can actually offer may put it on screen;
// waiting on a read, a failed read and an unread manifest are all states where
// nothing is known to need the reader.
test.each([
  [
    "a manifest whose advertised queue returns no rows",
    () => {
      installNeedsYouPage(0, []);
      navigationStore.setState({ mode: "v3", manifest: manifestEntry({ count: 3, loading: false }) });
    },
  ],
  [
    "a manifest still loading over no loaded queue",
    () => {
      navigationStore.setState({ mode: "v3", manifest: manifestEntry({ loading: true }) });
    },
  ],
  [
    "a failed needs-you read over no rows",
    () => {
      installNeedsYouPage(0, [], { data: null, error: new Error("read failed") });
      navigationStore.setState({ mode: "v3", manifest: manifestEntry({ count: 0, loading: false }) });
    },
  ],
  [
    "an unavailable navigation surface",
    () => {
      navigationStore.setState({ mode: "error", manifest: null });
    },
  ],
])("%s leaves the control unmounted", (_case, seedNavigation) => {
  seedNavigation();
  seedSource();

  render(controlTree());

  expect(screen.queryByTestId("next-needs-you")).toBeNull();
});

// The queue is not empty once its own page says another page exists: the
// loaded rows are real sessions, and the last one has no known successor until
// that page arrives, so the control must stay to ask for it.
test("a loaded queue with more to read keeps the control mounted", () => {
  installNeedsYouPage(0, [row("local:a"), row("local:b")], {
    data: { generation_id: "g", revision: 1, sessions: [row("local:a"), row("local:b")], remaining: 3 },
  });
  navigationStore.setState({ mode: "v3", manifest: manifestEntry({ count: 5, loading: false }) });
  window.history.replaceState({}, "", "/s/local%3Ab");
  const id = workspaceStore.getState().openPane("session", { ref: "local:b" });
  workspaceStore.getState().focusPane(id);

  render(controlTree());

  expect(screen.getByTestId("next-needs-you")).toBeTruthy();
  fireEvent.click(screen.getByTestId("next-needs-you-more"));
  expect(screen.getByTestId("next-needs-you-load-more")).toBeTruthy();
});

// A row whose page is refreshing is still a session that needs the reader.
// Its page's refresh must not take the control away mid-cycle.
test("a refreshing page keeps the control mounted", () => {
  installRows();
  seedSource();
  render(controlTree());
  expect(screen.getByTestId("next-needs-you")).toBeTruthy();

  act(() => updateNeedsYouPage(0, { stale: true, loading: true }));

  expect(screen.getByTestId("next-needs-you")).toBeTruthy();
});

test("More requests the next bounded page when more data exists", async () => {
  const client = new FakeClient("ready");
  const offsets: number[] = [];
  client.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest") {
      return wireSnapshot(
        params,
        manifest({
          generation_id: "paging",
          sections: { live: { count: 0 }, needs_you: { count: 3 }, pin_sections: { count: 0 } },
        }),
        '"manifest"',
        1,
        "paging",
      );
    }
    if (params.resource === "section" && params.section === "needs_you") {
      offsets.push(params.offset ?? -1);
      const first = (params.offset ?? 0) === 0;
      return wireSnapshot(
        params,
        { sessions: first ? [row("local:a"), row("local:b")] : [row("local:c")], remaining: first ? 1 : 0 },
        `"page-${params.offset}"`,
        1,
        "paging",
      );
    }
    throw new Error(`unexpected navigation resource ${params.resource}`);
  });
  let release = () => {};
  try {
    await act(async () => {
      release = navigationStore.init(client, capability("paging"));
      await whenNavigation(
        (state) =>
          !!state.manifest?.data &&
          [...state.resources.values()].some(
            (resource) =>
              resource.key.kind === "section" &&
              resource.key.section === "needs_you" &&
              !!resource.data &&
              !resource.loading,
          ),
      );
    });
    seedSource();
    render(controlTree());
    fireEvent.click(screen.getByTestId("next-needs-you-more"));
    expect(screen.getByTestId("next-needs-you-load-more")).toBeTruthy();

    await act(async () => {
      fireEvent.click(screen.getByTestId("next-needs-you-load-more"));
      await whenNavigation((state) =>
        [...state.resources.values()].some(
          (resource) =>
            resource.key.kind === "section" &&
            resource.key.section === "needs_you" &&
            resource.key.offset === 2 &&
            !!resource.data &&
            !resource.loading,
        ),
      );
    });
    expect(offsets).toEqual([0, 2]);
    expect(screen.getAllByTestId("next-needs-you-row")).toHaveLength(2);
    expect(screen.queryByTestId("next-needs-you-load-more")).toBeNull();
    await act(async () => {});
  } finally {
    await act(async () => {
      release();
    });
  }
});

test("a hidden transition cancels the open list and a later click still works", () => {
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  const originId = seedSource();
  const view = render(controlTree());
  fireEvent.click(screen.getByTestId("next-needs-you-more"));
  expect(screen.getByTestId("next-needs-you-list")).toBeTruthy();

  view.rerender(controlTree(true));
  expect(screen.queryByTestId("next-needs-you-list")).toBeNull();
  expect(screen.queryByTestId("next-needs-you")).toBeNull();

  view.rerender(controlTree(false));
  expect(nextTrigger().getAttribute("aria-label")).toContain("local:b");
  expect(workspaceStore.getState().focusedPaneId).toBe(originId);
  fireEvent.click(nextTrigger());
  const focused = workspaceStore.getState().panes.find((pane) => pane.id === workspaceStore.getState().focusedPaneId);
  expect(focused?.id).not.toBe(originId);
  expect(focused?.params).toEqual({ ref: "local:b" });
  // The hop must move the URL with the pane, or Back and reload land on the
  // session the reader came from. An earlier probe of this case reported a
  // path/pane disagreement, so pin it here rather than trusting pane identity.
  expect(window.location.pathname).toBe("/s/local%3Ab");
});

test("the next action button names the full next session even when its display truncates", () => {
  installRows([row("local:a"), row("local:b", "A long next-session title that truncates in the control")]);
  seedSource();
  render(controlTree());
  const next = nextTrigger();
  expect(next.getAttribute("aria-label")).toContain("A long next-session title that truncates in the control");
});

// The mount hook exists so a ConversationBody-scale pane subscribes to one
// boolean, not to the controller's whole queue snapshot.
test("the mount boolean isolates queue churn from its subscribing pane", async () => {
  installRows();
  seedSource();
  const renders = { count: 0 };
  function MountProbe() {
    renders.count += 1;
    const mounts = useNextNeedsYouMount("local:a", false);
    return <div data-testid="mount-probe">{String(mounts)}</div>;
  }
  render(
    <NeedsYouProvider>
      <MountProbe />
    </NeedsYouProvider>,
  );

  await waitFor(() => expect(screen.getByTestId("mount-probe").textContent).toBe("true"));
  const settled = renders.count;

  // Churn: the next session's title changes, so the controller's snapshot
  // changes while the mount decision - the queue still offers local:b - is
  // the same boolean.
  await act(async () => {
    installRows([row("local:a"), needsYouRow("local:b", "renamed")]);
  });
  expect(screen.getByTestId("mount-probe").textContent).toBe("true");
  expect(renders.count).toBe(settled);

  // The subscription stays live: a decision flip re-renders the pane.
  await act(async () => {
    installRows([]);
  });
  await waitFor(() => expect(screen.getByTestId("mount-probe").textContent).toBe("false"));
  expect(renders.count).toBe(settled + 1);
});

test("a failed row retaining awaiting_answer reports the same failure reason as a failed-only row", () => {
  const failedWithAwait: NavigationSessionSummary = {
    ...row("local:b", "Failed while awaiting"),
    state: "errored",
    ask_pending: false,
    awaiting_answer: true,
    failure: { title: "Provider unavailable", cause_kind: "provider" },
  };
  const failedOnly: NavigationSessionSummary = {
    ...row("local:c", "Failed only"),
    state: "errored",
    ask_pending: false,
    awaiting_answer: false,
    failure: { title: "Provider unavailable", cause_kind: "provider" },
  };
  const awaitingOnly: NavigationSessionSummary = {
    ...row("local:d", "Awaiting only"),
    state: "awaiting",
    ask_pending: false,
    awaiting_answer: true,
  };
  installRows([row("local:a"), failedWithAwait, failedOnly, awaitingOnly]);
  seedSource();
  render(controlTree());
  fireEvent.click(screen.getByTestId("next-needs-you-more"));
  const rows = screen.getAllByTestId("next-needs-you-row");
  expect(rows).toHaveLength(3);
  const metaText = (el: HTMLElement, title: string) => (el.textContent ?? "").replace(title, "").trim();
  const failedWithAwaitMeta = metaText(rows[0] as HTMLElement, "Failed while awaiting");
  const failedOnlyMeta = metaText(rows[1] as HTMLElement, "Failed only");
  const awaitingOnlyMeta = metaText(rows[2] as HTMLElement, "Awaiting only");
  expect(failedWithAwaitMeta).not.toBe("");
  expect(failedWithAwaitMeta).toBe(failedOnlyMeta);
  expect(failedWithAwaitMeta).not.toBe(awaitingOnlyMeta);
});

test("a single destination has no dropdown or long-press menu", () => {
  vi.useFakeTimers();
  installRows();
  seedSource();
  render(controlTree());
  expect(screen.queryByTestId("next-needs-you-more")).toBeNull();
  fireEvent.pointerDown(nextTrigger(), { button: 0, clientX: 10, clientY: 10, pointerId: 6 });
  act(() => vi.advanceTimersByTime(600));
  expect(screen.queryByTestId("next-needs-you-list")).toBeNull();
});

test("keyboard focus follows the next available row when a session is resolved elsewhere", () => {
  installRows([row("local:a"), row("local:b"), row("local:c"), row("local:d")]);
  seedSource();
  render(controlTree());
  fireEvent.click(screen.getByTestId("next-needs-you-more"));
  expect(document.activeElement?.getAttribute("data-ref")).toBe("local:b");

  act(() => installRows([row("local:a"), row("local:c"), row("local:d")]));
  expect(document.activeElement?.getAttribute("data-ref")).toBe("local:c");
  act(() => installRows([row("local:a"), row("local:d")]));
  expect(document.activeElement?.getAttribute("data-ref")).toBe("local:d");
  fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
  expect(screen.queryByTestId("next-needs-you-more")).toBeNull();
  expect(document.activeElement).toBe(nextTrigger());
});

test("a focused dropdown returns to Next if another client clears its last alternative", () => {
  installRows([row("local:a"), row("local:b"), row("local:c")]);
  seedSource();
  render(controlTree());
  screen.getByTestId("next-needs-you-more").focus();
  act(() => installRows([row("local:a"), row("local:c")]));
  expect(screen.queryByTestId("next-needs-you-more")).toBeNull();
  expect(document.activeElement).toBe(nextTrigger());
});
