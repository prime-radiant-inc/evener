// Find in the real session pane: the chord, the bar above the transcript, and
// the marks on the transcript's own entries. The search itself, and its paging,
// are covered against the real stores in find/useFindInSession.test.tsx.

import type { Thread, ThreadHistoryItemsFetchResponse } from "@evener/appwire-client";
import { callsTo } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeAll, beforeEach, expect, test, vi } from "vitest";
import { resetActivitySidebarStoreForTests } from "../../shell/activitybar/activitySidebarStore";
import { ClientProvider } from "../../shell/clientContext";
import { resetMobileViewportForTests } from "../../shell/useIsMobile";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../shell/workspace";
import { installLocalStorage, MemoryStorage } from "../../storageTestUtils";
import { BODY_HYDRATOR_BATCH_MS } from "../../stores/bodyHydrator";
import { resetConnectionStoreForTests } from "../../stores/connection";
import { MutationOutboxIndexedDB } from "../../stores/mutationOutboxIndexedDB";
import { resetNavigationStoreForTests } from "../../stores/navigation/store";
import {
  outlineHydratorFor,
  resetOutlineTranscriptSyncForTests,
  setTranscriptCachePortForTests,
} from "../../stores/outlineTranscriptSync";
import { resetThreadsStoreForTests, setMutationStorageForTests, threadsStore } from "../../stores/threads";
import { MemoryTranscriptCachePort } from "../../stores/transcriptCachePort";
import { connectReadyFakeClient } from "../../testing/connectionTestUtils";
import { resetDisclosureStoreForTests } from "../../widgets/disclosure/disclosureStore";
import { resetAskDockStoreForTests } from "./composer/askDock/askDockStore";
import { resetPendingTurnsStoreForTests } from "./composer/queue/pendingTurnsStore";
import { FIND_CURRENT_ATTRIBUTE } from "./find/findMarks";
import { requestFindInSession, resetFindRequestsForTests } from "./find/findRequest";
import "./index";
import { stubSessionSlots, testThread } from "./sessionTestUtils";
import { CommittedSession as Session } from "./testing/CommittedSession";
import { resetTranscriptPagingForTests } from "./transcript/useTranscript";
import "./testing/editorGeometry";

stubSessionSlots();

// jsdom lays nothing out; a stubbed height is what makes the virtual list
// render rows at all (see Session.test.tsx).
const CONTAINER_HEIGHT = 500;
let offsetHeightDescriptor: PropertyDescriptor | undefined;

beforeAll(() => {
  installLocalStorage(new MemoryStorage());
});

beforeEach(() => {
  stubSessionSlots();
  globalThis.indexedDB = new IDBFactory();
  globalThis.IDBKeyRange = IDBKeyRange;
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetTranscriptPagingForTests();
  resetAskDockStoreForTests();
  resetNavigationStoreForTests();
  resetActivitySidebarStoreForTests();
  resetMobileViewportForTests();
  resetFindRequestsForTests();
  resetDisclosureStoreForTests();
  setMutationStorageForTests(new MutationOutboxIndexedDB());
  resetPendingTurnsStoreForTests();
  localStorage.clear();
  offsetHeightDescriptor = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");
  Object.defineProperty(HTMLElement.prototype, "offsetHeight", { configurable: true, value: CONTAINER_HEIGHT });
});

afterEach(() => {
  cleanup();
  resetPendingTurnsStoreForTests();
  resetAskDockStoreForTests();
  resetActivitySidebarStoreForTests();
  resetMobileViewportForTests();
  resetWorkspaceStoreForTests();
  vi.restoreAllMocks();
  if (offsetHeightDescriptor) {
    Object.defineProperty(HTMLElement.prototype, "offsetHeight", offsetHeightDescriptor);
  }
});

function message(turnId: string, type: "userMessage" | "agentMessage", text: string) {
  return { id: `${turnId}-${type}`, turnId, type, text, status: "completed" as const };
}

function call(turnId: string, index: number, output: string) {
  return {
    id: `${turnId}-call-${index}`,
    turnId,
    type: "commandExecution",
    text: "",
    toolName: "read_file",
    callId: `${turnId}-call-${index}`,
    output,
    status: "completed" as const,
  };
}

function renderSession(focusedPane = "p1") {
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => ({
    thread: testThread("ref_a", {
      turns: [
        {
          id: "turn_1",
          status: "completed",
          itemsView: "full",
          items: [
            message("turn_1", "userMessage", "read the files"),
            call("turn_1", 0, "plain"),
            call("turn_1", 1, "the quokka lives here"),
            call("turn_1", 2, "plain"),
            message("turn_1", "agentMessage", "Done reading about the quokka."),
          ],
        },
        {
          id: "turn_2",
          status: "completed",
          itemsView: "full",
          items: [
            message("turn_2", "userMessage", "what about the quokka?"),
            message("turn_2", "agentMessage", "No more to say."),
          ],
        },
      ],
    }),
  }));
  workspaceStore.setState({
    panes: [
      { id: "p1", type: "session", params: { ref: "ref_a" }, slot: "main" },
      { id: "p2", type: "welcome", params: {}, slot: "secondary" },
    ],
    focusedPaneId: focusedPane,
  });
  return render(
    <ClientProvider client={fake}>
      <Session params={{ ref: "ref_a" }} paneId="p1" focused={focusedPane === "p1"} />
    </ClientProvider>,
  );
}

function pressFind(): KeyboardEvent {
  const event = new KeyboardEvent("keydown", { key: "f", code: "KeyF", ctrlKey: true, cancelable: true });
  act(() => {
    window.dispatchEvent(event);
  });
  return event;
}

const marked = () => document.querySelector(`[${FIND_CURRENT_ATTRIBUTE}]`);

// The hydrator batches ordinary requests for BODY_HYDRATOR_BATCH_MS, so a
// request queued by a render reaches the wire after that window: let it pass
// before counting reads.
async function drainHydrationWindow(): Promise<void> {
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, BODY_HYDRATOR_BATCH_MS * 4));
  });
}

// The outline mount the hydration tests share: one outline turn holding the
// given items, a scripted body read, and the session pane focused.
function renderOutlineSession(
  items: NonNullable<Thread["turns"]>[number]["items"],
  fetch: () => ThreadHistoryItemsFetchResponse = () => ({ items: [] }),
) {
  setTranscriptCachePortForTests(new MemoryTranscriptCachePort());
  const fake = connectReadyFakeClient((client) => {
    client.scriptHandshake({
      serverInfo: { name: "outline-fake", version: "0.0.0" },
      protocolVersion: 1,
      sourceId: "outline-test",
      features: { historyOutlineV1: true },
    } as never);
  });
  fake.on("thread/read", () => ({
    thread: testThread("ref_a", {
      turns: [{ id: "turn_1", status: "completed", itemsView: "outline", items }],
    }),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 1 },
  }));
  fake.on("evener/thread/history/items/fetch", fetch);
  workspaceStore.setState({
    panes: [{ id: "p1", type: "session", params: { ref: "ref_a" }, slot: "main" }],
    focusedPaneId: "p1",
  });
  render(
    <ClientProvider client={fake}>
      <Session params={{ ref: "ref_a" }} paneId="p1" focused />
    </ClientProvider>,
  );
  return fake;
}

test("the find chord opens Find over the focused conversation and marks the newest match's entry", async () => {
  const view = renderSession();
  await screen.findByText("No more to say.");

  expect(pressFind().defaultPrevented).toBe(true);
  const field = screen.getByRole("searchbox");
  expect(document.activeElement).toBe(field);
  // The bar sits above the transcript, clear of the composer below it.
  const transcript = screen.getByTestId("transcript-virtual-list");
  expect(
    screen.getByTestId("find-bar").compareDocumentPosition(transcript) & Node.DOCUMENT_POSITION_FOLLOWING,
  ).not.toBe(0);

  fireEvent.change(field, { target: { value: "quokka" } });
  const bar = screen.getByTestId("find-bar");
  expect(bar.getAttribute("data-find-count")).toBe("3");
  expect(bar.getAttribute("data-find-position")).toBe("1");
  await waitFor(() => expect(marked()?.getAttribute("data-view-anchor-id")).toBe("turn_2-userMessage"));

  fireEvent.keyDown(field, { key: "Escape" });
  expect(screen.queryByTestId("find-bar")).toBeNull();
  expect(marked()).toBeNull();
  view.unmount();
});

test("stepping older lands on the earlier message, then on what a folded tool call returned", async () => {
  renderSession();
  await screen.findByText("No more to say.");

  pressFind();
  const field = screen.getByRole("searchbox");
  fireEvent.change(field, { target: { value: "quokka" } });
  fireEvent.keyDown(field, { key: "Enter" });

  expect(screen.getByTestId("find-bar").getAttribute("data-find-position")).toBe("2");
  await waitFor(() => expect(marked()?.getAttribute("data-view-anchor-id")).toBe("turn_1-agentMessage"));
  expect(marked()?.textContent).toContain("Done reading about the quokka.");

  // One step older reaches the folded call that returned the same word: Find
  // opens its run and its body, so the words it counted are on screen.
  fireEvent.keyDown(field, { key: "Enter" });
  expect(screen.getByTestId("find-bar").getAttribute("data-find-position")).toBe("3");
  await waitFor(() => expect(marked()?.getAttribute("data-item-id")).toBe("turn_1-call-1"));
  await waitFor(() => expect(marked()?.textContent).toContain("the quokka lives here"));
});

test("a pane that does not hold the keyboard leaves the find chord to the browser", async () => {
  renderSession("p2");
  await screen.findByText("No more to say.");
  expect(pressFind().defaultPrevented).toBe(false);
  expect(screen.queryByTestId("find-bar")).toBeNull();
});

test("a request from the menu or the palette opens Find on the named item", async () => {
  renderSession();
  await screen.findByText("No more to say.");
  act(() => requestFindInSession("ref_a", { target: "p1", query: "quokka", itemId: "turn_1-agentMessage" }));

  const bar = screen.getByTestId("find-bar");
  expect((screen.getByRole("searchbox") as HTMLInputElement).value).toBe("quokka");
  expect(bar.getAttribute("data-find-position")).toBe("2");
  await waitFor(() => expect(marked()?.getAttribute("data-view-anchor-id")).toBe("turn_1-agentMessage"));
});

test("a popout holding only a dormant session still opens Find in that popout", async () => {
  // The dormant surface replaces the transcript subtree, so a container ref
  // inside the transcript never attaches. Document ownership therefore has to
  // come from the pane the seat names, which the scaffold registers whether or
  // not the transcript is mounted.
  const fake = connectReadyFakeClient();
  fake.on("thread/read", () => ({ thread: testThread("ref_a", { turns: [] }) }));
  workspaceStore.setState({
    panes: [{ id: "p1", type: "session", params: { ref: "ref_a" }, slot: "main" }],
    focusedPaneId: "p1",
  });
  const frame = document.createElement("iframe");
  document.body.append(frame);
  const popup = frame.contentWindow;
  const popdoc = frame.contentDocument;
  if (!popup || !popdoc) throw new Error("missing popout window");
  await act(async () => {
    await threadsStore.getState().ensureThread("ref_a");
  });

  const mounted = render(
    <ClientProvider client={fake}>
      <Session params={{ ref: "ref_a" }} paneId="p1" focused />
    </ClientProvider>,
    { container: popdoc.body },
  );

  // The reader is in the popout; the opener holds focus of its own.
  const openerTarget = document.createElement("button");
  openerTarget.tabIndex = 0;
  document.body.append(openerTarget);
  act(() => openerTarget.focus());
  const inPopout = popdoc.createElement("button");
  inPopout.tabIndex = 0;
  popdoc.body.append(inPopout);
  act(() => inPopout.focus());
  const chord = new (popup as Window & { KeyboardEvent: typeof KeyboardEvent }).KeyboardEvent("keydown", {
    key: "f",
    code: "KeyF",
    ctrlKey: true,
    bubbles: true,
    cancelable: true,
  });
  act(() => {
    inPopout.dispatchEvent(chord);
  });

  expect(chord.defaultPrevented).toBe(true);
  const bar = popdoc.querySelector("[data-find-bar]");
  expect(bar).not.toBeNull();
  expect(document.querySelector("[data-find-bar]")).toBeNull();
  // Escape must not move the reader's keyboard into the opener's window. The
  // dormant surface has no scroll element, so the remembered target comes from
  // the supplied document; an opener element is focusable and `isConnected`,
  // and restoring it would pull focus out of the popout.
  fireEvent.keyDown(bar as HTMLElement, { key: "Escape" });
  expect(popdoc.querySelector("[data-find-bar]")).toBeNull();
  expect(document.activeElement).not.toBe(openerTarget);
  expect(popdoc.activeElement).toBe(inPopout);
  mounted.unmount();
  openerTarget.remove();
  frame.remove();
});

test("Find searches hydrated body text beyond an outline preview once resident", async () => {
  const fullText = `Outline preview opening. ${"padding ".repeat(80)}tailphrase beyond preview`;
  renderOutlineSession(
    [
      {
        id: "turn_1-agentMessage",
        turnId: "turn_1",
        type: "agentMessage",
        text: "Outline preview opening.",
        bodyOmitted: true,
        transcriptKey: "key_msg_1",
        position: { entry: 1, item: 0 },
        version: 1,
        status: "completed",
      },
    ],
    () => ({
      items: [
        {
          id: "turn_1-agentMessage",
          turnId: "turn_1",
          type: "agentMessage",
          text: fullText,
          transcriptKey: "key_msg_1",
          position: { entry: 1, item: 0 },
          version: 1,
          status: "completed",
        },
      ],
    }),
  );
  try {
    // Wait until the visible message hydrates its full text on screen.
    await screen.findByText(/tailphrase beyond preview/);

    pressFind();
    const field = screen.getByRole("searchbox");
    fireEvent.change(field, { target: { value: "tailphrase beyond preview" } });

    await waitFor(() => expect(screen.getByTestId("find-bar").getAttribute("data-find-count")).toBe("1"));
    await waitFor(() => expect(marked()?.textContent).toContain("tailphrase beyond preview"));
  } finally {
    resetOutlineTranscriptSyncForTests();
  }
});

test("a body that hydrates after the words are typed becomes matchable without a read at search time", async () => {
  const fake = renderOutlineSession([
    {
      id: "turn_1-call-1",
      turnId: "turn_1",
      type: "commandExecution",
      text: "",
      toolName: "mcp__fixture__scan",
      callId: "call-1",
      output: "",
      bodyOmitted: true,
      bodyBytes: 4096,
      transcriptKey: "key_call_1",
      position: { entry: 1, item: 0 },
      version: 1,
      status: "completed",
    },
  ]);
  try {
    await screen.findByTestId("transcript-virtual-list");
    // A folded tool run requests no body until its disclosure opens, so any
    // request here is one a search path issued.
    await drainHydrationWindow();
    expect(callsTo(fake, "evener/thread/history/items/fetch")).toBe(0);
    pressFind();
    const field = screen.getByRole("searchbox");
    fireEvent.change(field, { target: { value: "typedbeforehydrate" } });
    await waitFor(() => expect(screen.getByTestId("find-bar").getAttribute("data-find-count")).toBe("0"));
    await drainHydrationWindow();
    expect(callsTo(fake, "evener/thread/history/items/fetch")).toBe(0);

    // The reader opens the call after the words were typed; the hydrator's
    // revision is what makes the visible text searchable.
    const hydrator = outlineHydratorFor("ref_a");
    expect(hydrator).toBeDefined();
    act(() => {
      hydrator?.remember([
        {
          id: "turn_1-call-1",
          turnId: "turn_1",
          type: "commandExecution",
          text: "",
          toolName: "mcp__fixture__scan",
          callId: "call-1",
          output: "typedbeforehydrate",
          transcriptKey: "key_call_1",
          version: 1,
          status: "completed",
        },
      ]);
    });

    await waitFor(() => expect(screen.getByTestId("find-bar").getAttribute("data-find-count")).toBe("1"));
    await drainHydrationWindow();
    expect(callsTo(fake, "evener/thread/history/items/fetch")).toBe(0);
  } finally {
    resetOutlineTranscriptSyncForTests();
  }
});
