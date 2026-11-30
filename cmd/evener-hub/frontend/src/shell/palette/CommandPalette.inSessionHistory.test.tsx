import { makeTranscriptDisplayConfig, projectThread, type Thread, type Turn, WireError } from "@evener/appwire-client";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, renderHook, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useMemo, useRef } from "react";
import { afterEach, beforeAll, beforeEach, expect, test, vi } from "vitest";
import { FindBar } from "../../panes/session/find/FindBar";
import { resetFindRequestsForTests, useFindRequest } from "../../panes/session/find/findRequest";
import { useFindInSession } from "../../panes/session/find/useFindInSession";
import { transcriptRowsForProjection } from "../../panes/session/transcript/TranscriptBody";
import { resetTranscriptPagingForTests, useTranscript } from "../../panes/session/transcript/useTranscript";
import { installLocalStorage, MemoryStorage } from "../../storageTestUtils";
import { useCommandCatalog } from "../../stores/commandCatalog";
import { resetConnectionStoreForTests } from "../../stores/connection";
import { resetNavigationStoreForTests } from "../../stores/navigation/store";
import { resetThreadsStoreForTests, threadsStore } from "../../stores/threads";
import { resetTranscriptDisplayStoreForTests, transcriptDisplayStore } from "../../stores/transcriptDisplay";
import { connectReadyFakeClient } from "../../testing/connectionTestUtils";
import { testThread } from "../../threadTestUtils";
import type { VirtualListHandle } from "../../widgets";
import { useOwnedDocument } from "../../widgets/internal/useOwnedDocument";
import { resetToastStoreForTests } from "../../widgets/toast/store";
import { NeedsYouProvider } from "../NeedsYouProvider";
import { resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { CommandPalette } from "./CommandPalette";
import { closePalette, openPalette, openSearchPalette, paletteStore } from "./paletteController";
import { paletteRowsOfKind, paletteSection, renderPalette as render } from "./paletteTestUtils";

const REF = "ref_history";
const PANE_ID = "pane_history";
const CONFIG = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });

function wireTurn(id: string, text: string): Turn {
  return {
    id,
    status: "completed",
    itemsView: "full",
    items: [{ id: `${id}-item`, turnId: id, type: "agentMessage", text, status: "completed" }],
  };
}

function makeThread(turns: Turn[]): Thread {
  return testThread(REF, { turns });
}

interface PagedScript {
  requests: number;
  cursors: string[];
}

function scriptPagedSession(client: FakeClient, recent: Turn[], olderPages: string[]): PagedScript {
  const script: PagedScript = { requests: 0, cursors: [] };
  client.on("evener/search", () => ({ live: [], past: [] }));
  client.on("thread/read", (params) => ({
    thread: makeThread(recent),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: recent.length },
    requestGeneration: params.requestGeneration,
    ...(olderPages.length > 0 ? { olderCursor: "page-0" } : {}),
  }));
  client.on("thread/turns/list", (params) => {
    const cursor = String(params.cursor ?? "");
    script.requests += 1;
    script.cursors.push(cursor);
    const index = Number(cursor.split("-")[1]);
    return {
      data: [wireTurn(`old-${index}`, olderPages[index] ?? "")],
      nextCursor: index + 1 < olderPages.length ? `page-${index + 1}` : undefined,
    };
  });
  return script;
}

async function hydrateFocusedSession(): Promise<void> {
  workspaceStore.setState({
    panes: [{ id: PANE_ID, type: "session", params: { ref: REF }, slot: "main" }],
    focusedPaneId: PANE_ID,
  });
  await threadsStore.getState().ensureThread(REF);
  // Keep a real foreground hold through the test so the store retains bodies.
  expect(threadsStore.getState().threads.get(REF)).toBeDefined();
}

function FindHarness() {
  const port = useRef<HTMLDivElement>(null);
  const list = useRef<VirtualListHandle>({
    scrollToIndex: () => {},
    getScrollElement: () => port.current,
    isLayoutCurrent: () => true,
    getVisibleRange: () => null,
  });
  const ownerDocument = useOwnedDocument(port);
  const transcript = useTranscript(REF, PANE_ID, ownerDocument);
  const { model } = transcript;
  const rows = useMemo(() => (model ? transcriptRowsForProjection(projectThread(model, CONFIG)) : []), [model]);
  const find = useFindInSession({
    ref: REF,
    paneId: PANE_ID,
    rows,
    config: CONFIG,
    disclosureScope: "palette-handoff",
    listRef: list,
    ownerDocument,
    jumpToRow: () => {},
    holdPosition: () => {},
    releaseHold: () => {},
    markGesture: () => {},
    olderPageKey: transcript.olderPageKey,
    olderLoading: transcript.loadingOlder,
    olderError: transcript.olderError,
    olderPermanent: transcript.olderPermanent,
    findOlder: transcript.findOlder,
    cancelFindOlder: transcript.cancelFindOlder,
    ownsKeyboard: () => true,
    itemLoaded: (itemId) => model?.turns.some((each) => each.items.some((item) => item.id === itemId)) ?? false,
    transcriptMounted: true,
  });
  return (
    <>
      {find.view && <FindBar view={find.view} />}
      <div ref={port} />
    </>
  );
}

beforeAll(() => {
  installLocalStorage(new MemoryStorage());
});

beforeEach(() => {
  paletteStore.setState({ open: false, query: "", searchFirst: false, openSeq: 0 });
  resetTranscriptPagingForTests();
  resetConnectionStoreForTests();
  useCommandCatalog.setState(useCommandCatalog.getInitialState());
  resetToastStoreForTests();
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
  resetNavigationStoreForTests();
  resetTranscriptDisplayStoreForTests();
  transcriptDisplayStore.setState({
    local: { desktop: CONFIG, mobile: CONFIG },
  });
  resetFindRequestsForTests();
  localStorage.clear();
  window.history.pushState({}, "", "/");
});

afterEach(() => {
  threadsStore.getState().releaseThread(REF);
  cleanup();
  resetTranscriptPagingForTests();
  resetTranscriptDisplayStoreForTests();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

test("pages older unloaded turns on demand until a match lands, keeps older option while more history remains, and hands off to Find", async () => {
  const user = userEvent.setup();
  const client = connectReadyFakeClient();
  const script = scriptPagedSession(
    client,
    [wireTurn("recent", "latest status only")],
    ["middle chatter without keyword", "found frobnitz in page one", "even older frobnitz in page two"],
  );
  await hydrateFocusedSession();
  const request = renderHook(() => useFindRequest(REF, PANE_ID));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");

  // Typing alone does not page older history, and In session offers the older-history search option.
  expect(paletteSection("in-session")).not.toBeNull();
  expect(paletteRowsOfKind("insession")).toHaveLength(0);
  expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);
  expect(script.requests).toBe(0);

  // Activating searchOlder skips non-matching page-0 and pauses once page-1 delivers a match.
  await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
  expect(script.requests).toBe(2);
  expect(script.cursors).toEqual(["page-0", "page-1"]);
  // Palette remains open and still offers searching page-2.
  expect(screen.getByRole("dialog", { name: "Command palette" })).toBeTruthy();
  expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);

  // Searching further back loads page-2, finds the second match, and removes searchOlder once history ends.
  await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(2));
  expect(script.requests).toBe(3);
  expect(paletteRowsOfKind("searchOlder")).toHaveLength(0);

  // Picking the oldest newly-loaded match closes the palette and requests Find on that item.
  await user.click(paletteRowsOfKind("insession")[0] as HTMLElement);
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({ query: "frobnitz", itemId: "old-2-item" });
});

test("exhausting older history with no matches clears searchOlder and stops paging", async () => {
  const user = userEvent.setup();
  const client = connectReadyFakeClient();
  const script = scriptPagedSession(client, [wireTurn("recent", "alpha")], ["beta", "gamma"]);
  await hydrateFocusedSession();

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "absentword");
  expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);

  await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
  await waitFor(() => expect(paletteRowsOfKind("searchOlder")).toHaveLength(0));
  expect(paletteSection("in-session")).toBeNull();
  expect(script.requests).toBe(2);
});

test.each(["edit", "close"] as const)(
  "cancels in-flight older-history search when the user %ss mid-seek",
  async (action) => {
    const user = userEvent.setup();
    const client = connectReadyFakeClient();
    client.on("evener/search", () => ({ live: [], past: [] }));
    client.on("thread/read", (params) => ({
      thread: makeThread([wireTurn("recent", "latest")]),
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
      requestGeneration: params.requestGeneration,
      olderCursor: "page-0",
    }));
    let resolvePage0: (() => void) | null = null;
    let requests = 0;
    client.on("thread/turns/list", (params) => {
      requests += 1;
      if (params.cursor === "page-0") {
        return new Promise((resolve) => {
          resolvePage0 = () =>
            resolve({
              data: [wireTurn("old-0", "still nothing")],
              nextCursor: "page-1",
            });
        });
      }
      return {
        data: [wireTurn("old-1", "frobnitz here")],
        nextCursor: undefined,
      };
    });
    await hydrateFocusedSession();

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );

    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "frobnitz");
    await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
    await waitFor(() => expect(requests).toBe(1));
    expect(resolvePage0).not.toBeNull();

    if (action === "edit") {
      await user.type(screen.getByRole("combobox"), "z");
    } else {
      await user.keyboard("{Escape}");
      expect(screen.queryByRole("dialog")).toBeNull();
    }

    await act(async () => {
      resolvePage0?.();
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(requests).toBe(1);
  },
);

test("permanent older-history read failure raises an alert and disables searchOlder", async () => {
  const user = userEvent.setup();
  const client = connectReadyFakeClient();
  client.on("evener/search", () => ({ live: [], past: [] }));
  client.on("thread/read", (params) => ({
    thread: makeThread([wireTurn("recent", "latest")]),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 1 },
    requestGeneration: params.requestGeneration,
    olderCursor: "page-0",
  }));
  let requests = 0;
  client.on("thread/turns/list", () => {
    requests += 1;
    throw new WireError("opaque", -32000, { evenerErrorInfo: "upgradeRequired" });
  });
  await hydrateFocusedSession();

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);

  const alert = await screen.findByRole("alert");
  expect(alert.textContent).not.toBe("");
  const row = paletteRowsOfKind("searchOlder")[0];
  expect(row?.getAttribute("aria-disabled")).toBe("true");
  expect(requests).toBe(1);
});

test("In session section action hands off directly to FindBar with the typed query without shifting option order", async () => {
  const user = userEvent.setup();
  const client = connectReadyFakeClient();
  scriptPagedSession(client, [wireTurn("recent", "frobnitz in loaded turn")], ["older frobnitz"]);
  await hydrateFocusedSession();
  const request = renderHook(() => useFindRequest(REF, PANE_ID));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  const openFind = screen.getByTestId("palette-open-find");
  expect(openFind.getAttribute("role")).not.toBe("option");

  await user.click(openFind);
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({ query: "frobnitz", target: PANE_ID });
  expect(request.result.current?.itemId).toBeUndefined();
});

test("end-to-end: CommandPalette older-history match hands off to FindBar for Next/Prev match stepping", async () => {
  const user = userEvent.setup();
  const client = connectReadyFakeClient();
  scriptPagedSession(client, [wireTurn("recent", "recent frobnitz hit")], ["older frobnitz hit"]);
  await hydrateFocusedSession();

  render(
    <NeedsYouProvider>
      <FindHarness />
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  expect(paletteRowsOfKind("insession")).toHaveLength(1);
  expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);

  await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(2));
  expect(paletteRowsOfKind("searchOlder")).toHaveLength(0);

  // Pick the older match (first chronological row -> oldest).
  await user.click(paletteRowsOfKind("insession")[0] as HTMLElement);
  expect(screen.queryByRole("dialog")).toBeNull();

  const bar = await screen.findByTestId("find-bar");
  expect(bar.getAttribute("data-find-status")).toBe("matches");
  expect(bar.getAttribute("data-find-count")).toBe("2");
  // FindBar positions are 1-based from newest: oldest of 2 is position 2.
  expect(bar.getAttribute("data-find-position")).toBe("2");

  // Step forward in FindBar to the newer match.
  await user.click(within(bar).getByTestId("find-newer"));
  expect(bar.getAttribute("data-find-position")).toBe("1");

  // Step back to the older match.
  await user.click(within(bar).getByTestId("find-older"));
  expect(bar.getAttribute("data-find-position")).toBe("2");

  // Escape closes FindBar cleanly.
  const searchbox = within(bar).getByRole("searchbox");
  searchbox.focus();
  await user.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByTestId("find-bar")).toBeNull());
  act(() => closePalette());
});

test("live streaming match in the current turn does not stop Search older messages before reaching older hits", async () => {
  const user = userEvent.setup();
  const client = connectReadyFakeClient();
  let pageCalls = 0;
  let releaseFirstPage: (() => void) | null = null;
  const recentTurn: Turn = {
    id: "recent",
    status: "inProgress",
    itemsView: "full",
    items: [
      {
        id: "recent-item",
        turnId: "recent",
        type: "agentMessage",
        text: "initial reply",
        status: "completed",
        position: { entry: 0, item: 0 },
      },
    ],
  };
  scriptPagedSession(client, [recentTurn], ["unrelated older turn", "older frobnitz target"]);
  client.on("thread/turns/list", async (params) => {
    pageCalls += 1;
    const cursor = String(params.cursor ?? "");
    if (cursor === "page-0") {
      await new Promise<void>((resolve) => {
        releaseFirstPage = resolve;
      });
      return { data: [wireTurn("old-0", "unrelated older turn")], nextCursor: "page-1" };
    }
    return { data: [wireTurn("old-1", "older frobnitz target")], nextCursor: undefined };
  });
  await hydrateFocusedSession();

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  expect(paletteRowsOfKind("insession")).toHaveLength(0);
  expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);

  await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
  await waitFor(() => expect(pageCalls).toBe(1));

  // While page 1 is in flight, the current live reply streams the same query term.
  const threadId = threadsStore.getState().threads.get(REF)?.threadId ?? `thr_${REF}`;
  act(() => {
    client.emitNotification({
      method: "overlay/upserted",
      params: {
        ref: REF,
        threadId,
        item: {
          key: "stream:r1/0:agentMessage",
          kind: "stream",
          turnId: "recent",
          roundId: "r1",
          streamId: "r1/0",
          item: {
            type: "agentMessage",
            id: "stream:r1/0:agentMessage",
            turnId: "recent",
            text: "live ",
            status: "inProgress",
          },
        },
      },
    });
    client.emitNotification({
      method: "overlay/delta",
      params: {
        ref: REF,
        threadId,
        key: "stream:r1/0:agentMessage",
        field: "text",
        delta: "frobnitz reply",
      },
    });
  });

  // Live match is shown immediately while older-history paging stays active.
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));

  await act(async () => {
    releaseFirstPage?.();
  });

  // Paging must continue past the non-matching first page until the older hit arrives.
  await waitFor(() => expect(pageCalls).toBe(2));
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(2));
  expect(paletteRowsOfKind("searchOlder")).toHaveLength(0);
});

test("mobile Search magnifier searches multi-component absolute paths literally while desktop Cmd-K preserves raw slash fallthrough", async () => {
  const user = userEvent.setup();
  const client = connectReadyFakeClient();
  scriptPagedSession(client, [wireTurn("recent", "Inspect /tmp/build.log for details")], []);
  client.on("turn/start", (params) => ({
    receipt: {
      clientMutationId: params.clientMutationId,
      disposition: "applied",
      threadId: `thr_${REF}`,
      projectionState: "reflected",
    },
    turn: { id: "t-slash", status: "inProgress", itemsView: "" },
  }));
  await hydrateFocusedSession();
  const request = renderHook(() => useFindRequest(REF, PANE_ID));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  // 1. Mobile Search magnifier keeps /tmp/build.log in literal search without sending.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "/tmp/build.log");
  expect(paletteRowsOfKind("insession")).toHaveLength(1);

  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(client.calls.some((call) => call.method === "turn/start")).toBe(false);
  expect(request.result.current).toMatchObject({ query: "/tmp/build.log", target: PANE_ID, itemId: "recent-item" });

  // 2. Desktop Cmd-K preserves raw slash-message fallthrough for /tmp/build.log.
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "/tmp/build.log");
  await user.keyboard("{Enter}");
  await waitFor(() => expect(client.calls.some((call) => call.method === "turn/start")).toBe(true));
});

test("Search older messages stops when an older page adds a matching item inside the boundary turn", async () => {
  const user = userEvent.setup();
  const client = connectReadyFakeClient();
  let pageCalls = 0;
  const boundaryTurn: Turn = {
    id: "long-turn",
    status: "completed",
    itemsView: "full",
    items: [
      {
        id: "long-tail",
        turnId: "long-turn",
        type: "agentMessage",
        text: "tail of long turn",
        status: "completed",
        position: { entry: 5, item: 0 },
      },
    ],
  };
  scriptPagedSession(client, [boundaryTurn], ["page-0", "page-1"]);
  client.on("thread/turns/list", (params) => {
    pageCalls += 1;
    const cursor = String(params.cursor ?? "");
    if (cursor === "page-0") {
      return {
        data: [
          {
            id: "long-turn",
            status: "completed",
            itemsView: "full",
            items: [
              {
                id: "long-head",
                turnId: "long-turn",
                type: "agentMessage",
                text: "frobnitz earlier in same turn",
                status: "completed",
                position: { entry: 2, item: 0 },
              },
            ],
          },
        ],
        nextCursor: "page-1",
      };
    }
    return { data: [wireTurn("older-turn", "unrelated older turn")], nextCursor: undefined };
  });
  await hydrateFocusedSession();

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  expect(paletteRowsOfKind("insession")).toHaveLength(0);
  expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);

  await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
  await waitFor(() => expect(paletteRowsOfKind("searchOlder")[0]?.getAttribute("aria-busy")).not.toBe("true"));
  expect(pageCalls).toBe(1);
});

test("live stream updates preserve the highlighted in-session search result across view rebuilds", async () => {
  const user = userEvent.setup();
  const client = connectReadyFakeClient();
  const liveTurn: Turn = {
    id: "live-turn",
    status: "inProgress",
    itemsView: "full",
    items: [
      {
        id: "hit-first",
        turnId: "live-turn",
        type: "agentMessage",
        text: "first frobnitz hit",
        status: "completed",
        position: { entry: 0, item: 0 },
      },
      {
        id: "hit-second",
        turnId: "live-turn",
        type: "agentMessage",
        text: "second frobnitz hit",
        status: "completed",
        position: { entry: 1, item: 0 },
      },
    ],
  };
  scriptPagedSession(client, [liveTurn], []);
  await hydrateFocusedSession();
  const request = renderHook(() => useFindRequest(REF, PANE_ID));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openPalette());
  const input = screen.getByRole("combobox");
  await user.type(input, "frobnitz");
  expect(paletteRowsOfKind("insession")).toHaveLength(2);

  // Move selection from default (hit-first) down to hit-second.
  await user.keyboard("{ArrowDown}");
  expect(paletteRowsOfKind("insession")[1]?.getAttribute("aria-selected")).toBe("true");

  // Stream a live chunk before pressing Enter; selection must stay on hit-second.
  const threadId = threadsStore.getState().threads.get(REF)?.threadId ?? `thr_${REF}`;
  act(() => {
    client.emitNotification({
      method: "overlay/upserted",
      params: {
        ref: REF,
        threadId,
        item: {
          key: "stream:r2/0:agentMessage",
          kind: "stream",
          turnId: "live-turn",
          roundId: "r2",
          streamId: "r2/0",
          item: {
            type: "agentMessage",
            id: "stream:r2/0:agentMessage",
            turnId: "live-turn",
            text: "streaming chunk",
            status: "inProgress",
          },
        },
      },
    });
  });

  await waitFor(() => expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items).toHaveLength(3));
  expect(paletteRowsOfKind("insession")[1]?.getAttribute("aria-selected")).toBe("true");

  await user.keyboard("{Enter}");
  expect(request.result.current).toMatchObject({ query: "frobnitz", target: PANE_ID, itemId: "hit-second" });
});

test("mobile Search magnifier keeps unmatched single-component paths like /bin in literal search without sending, while keeping matching slash commands", async () => {
  const user = userEvent.setup();
  const client = connectReadyFakeClient();
  scriptPagedSession(client, [wireTurn("recent", "Check /bin for the helper")], []);
  await hydrateFocusedSession();
  const request = renderHook(() => useFindRequest(REF, PANE_ID));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  // 1. Opening from the Search magnifier and submitting /bin finds the in-session hit without sending.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "/bin");
  expect(paletteRowsOfKind("insession")).toHaveLength(1);

  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(client.calls.some((call) => call.method === "turn/start")).toBe(false);
  expect(request.result.current).toMatchObject({ query: "/bin", target: PANE_ID, itemId: "recent-item" });

  // 2. Explicit matching slash commands (e.g. /settings) remain selectable from the magnifier.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "/set");
  expect(paletteRowsOfKind("command").length).toBeGreaterThan(0);
});

test("mobile Search magnifier prioritizes transcript matches ahead of Live rows and exact commands on Enter while preserving explicit selection and Cmd-K defaults", async () => {
  const user = userEvent.setup();
  const client = connectReadyFakeClient();
  scriptPagedSession(client, [wireTurn("recent", "Adjust the settings file before deploying")], []);
  client.on("evener/search", () => ({
    live: [{ id: REF, ref: REF, title: "Settings review", project: "proj", state: "active", age: "now" }],
    past: [],
  }));
  await hydrateFocusedSession();
  const request = renderHook(() => useFindRequest(REF, PANE_ID));
  window.history.replaceState({}, "", `/s/${encodeURIComponent(REF)}`);

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  // 1. Plain-text query matching an exact command ("settings"), a Live title ("Settings review"),
  //    and a transcript hit prioritizes the in-session match when opened from the Search magnifier.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "settings");
  await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));
  expect(paletteRowsOfKind("command").length).toBeGreaterThan(0);
  expect(paletteRowsOfKind("insession")).toHaveLength(1);
  expect(paletteRowsOfKind("insession")[0]?.getAttribute("aria-selected")).toBe("true");
  expect(paletteRowsOfKind("live")[0]?.getAttribute("aria-selected")).toBe("false");
  expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("false");

  await user.keyboard("{Enter}");
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(window.location.pathname).toBe(`/s/${encodeURIComponent(REF)}`);
  expect(request.result.current).toMatchObject({ query: "settings", target: PANE_ID, itemId: "recent-item" });

  // 2. Explicit click on the command row still opens Settings.
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "settings");
  await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));
  await user.click(paletteRowsOfKind("command")[0] as HTMLElement);
  await waitFor(() => expect(window.location.pathname).toBe("/settings"));

  // 3. Explicit ArrowUp past Live to the command + Enter still activates Open settings.
  window.history.replaceState({}, "", `/s/${encodeURIComponent(REF)}`);
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "settings");
  await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));
  await user.keyboard("{ArrowUp}");
  expect(paletteRowsOfKind("live")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{ArrowUp}");
  expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  await waitFor(() => expect(window.location.pathname).toBe("/settings"));

  // 4. Explicit slash command from the magnifier keeps command priority.
  window.history.replaceState({}, "", `/s/${encodeURIComponent(REF)}`);
  act(() => openSearchPalette());
  await user.type(screen.getByRole("combobox"), "/settings");
  expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  await waitFor(() => expect(window.location.pathname).toBe("/settings"));

  // 5. Ordinary Cmd-K preserves exact-command priority on plain-text "settings".
  window.history.replaceState({}, "", `/s/${encodeURIComponent(REF)}`);
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "settings");
  await waitFor(() => expect(paletteRowsOfKind("live")).toHaveLength(1));
  expect(paletteRowsOfKind("command")[0]?.getAttribute("aria-selected")).toBe("true");
  await user.keyboard("{Enter}");
  await waitFor(() => expect(window.location.pathname).toBe("/settings"));
});
