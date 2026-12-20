import {
  makeTranscriptDisplayConfig,
  type OverlayItem,
  projectThread,
  type Thread,
  type ThreadTurnsListResponse,
  type Turn,
  WireError,
} from "@evener/appwire-client";
import { callsTo, deferRequest, type FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, renderHook, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { Profiler, useMemo, useRef } from "react";
import { afterEach, beforeAll, beforeEach, expect, test, vi } from "vitest";
import { FindBar } from "../../panes/session/find/FindBar";
import { resetFindRequestsForTests, useFindRequest } from "../../panes/session/find/findRequest";
import { useFindInSession } from "../../panes/session/find/useFindInSession";
import { transcriptRowsForProjection } from "../../panes/session/transcript/TranscriptBody";
import { resetTranscriptPagingForTests, useTranscript } from "../../panes/session/transcript/useTranscript";
import { installLocalStorage, MemoryStorage } from "../../storageTestUtils";
import { BODY_HYDRATOR_BATCH_MS } from "../../stores/bodyHydrator";
import { useCommandCatalog } from "../../stores/commandCatalog";
import { resetConnectionStoreForTests } from "../../stores/connection";
import { IndexedDBTranscriptCachePort } from "../../stores/indexedDBTranscriptCache";
import { resetNavigationStoreForTests } from "../../stores/navigation/store";
import {
  currentTranscriptCachePort,
  localOutlineSession,
  outlineHydratorFor,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
} from "../../stores/outlineTranscriptSync";
import { resetThreadsStoreForTests, threadsStore } from "../../stores/threads";
import { MemoryTranscriptCachePort } from "../../stores/transcriptCachePort";
import { resetTranscriptDisplayStoreForTests, transcriptDisplayStore } from "../../stores/transcriptDisplay";
import { connectReadyFakeClient } from "../../testing/connectionTestUtils";
import { testThread } from "../../threadTestUtils";
import type { VirtualListHandle } from "../../widgets";
import { useOwnedDocument } from "../../widgets/internal/useOwnedDocument";
import { resetToastStoreForTests } from "../../widgets/toast/store";
import { NeedsYouProvider } from "../NeedsYouProvider";
import { resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { CommandPalette } from "./CommandPalette";
import { closePalette, openPalette, paletteStore } from "./paletteController";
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

function connectOutlineClient(): FakeClient {
  return connectReadyFakeClient((fake) => {
    fake.scriptHandshake({
      serverInfo: { name: "outline-fake", version: "0.0.0" },
      protocolVersion: 1,
      sourceId: "outline-test",
      features: { historyOutlineV1: true },
    } as never);
  });
}

interface PagedScript {
  requests: number;
  cursors: string[];
}

function scriptPagedSession(
  client: FakeClient,
  recent: Turn[],
  olderPages: string[],
  overlay?: OverlayItem[],
): PagedScript {
  const script: PagedScript = { requests: 0, cursors: [] };
  client.on("evener/search", () => ({ live: [], past: [] }));
  client.on("thread/read", (params) => ({
    thread: makeThread(recent),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: recent.length },
    requestGeneration: params.requestGeneration,
    ...(overlay ? { overlay } : {}),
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

// The hydrator batches ordinary requests for BODY_HYDRATOR_BATCH_MS, so a
// request queued by a keystroke reaches the wire after that window: let it
// pass before counting reads.
async function drainHydrationWindow(): Promise<void> {
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, BODY_HYDRATOR_BATCH_MS * 4));
  });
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
  const session = localOutlineSession(REF);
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
    findWindow: transcript.findWindow,
    cachePort: session && currentTranscriptCachePort(),
    hubScope: session?.hubScope,
    cacheKey: session?.cacheKey,
    returnToLive: transcript.returnToLive,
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
  act(() => threadsStore.getState().releaseThread(REF));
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

test("permanent older-history read failure raises a single alert and disables searchOlder even if re-clicked", async () => {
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
  const row = paletteRowsOfKind("searchOlder")[0] as HTMLElement;
  expect(row.getAttribute("aria-disabled")).toBe("true");
  expect(requests).toBe(1);

  // Re-clicking the disabled row keeps one deduplicated alert and sends no new request.
  await user.click(row);
  expect(screen.getAllByRole("alert")).toHaveLength(1);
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

function outlineTurn(entry: number, text: string) {
  const turn = wireTurn(`turn_${entry}`, text);
  return {
    ...turn,
    version: 1,
    items: turn.items?.map((item) => ({ ...item, transcriptKey: item.id, version: 1, position: { entry, item: 0 } })),
  };
}

test.each(["palette", "find"])("%s resumes search from the hub after exhausting the cache", async (surface) => {
  const user = userEvent.setup();
  setTranscriptCachePortForTests(
    new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory(), keyRange: IDBKeyRange }),
  );
  const client = connectOutlineClient();
  const turns = Array.from({ length: 41 }, (_, i) => outlineTurn(i + 1, i === 40 ? "latest" : "other"));
  const cut = { bootGeneration: "1", epoch: 1, snapshot: { incarnation: "inc-1", length: turns.length + 1 } };
  client.on("evener/search", () => ({ live: [], past: [] }));
  client.on("thread/read", ({ requestGeneration }) => ({
    ...cut,
    thread: makeThread(turns),
    requestGeneration,
    olderCursor: "page-0",
  }));
  const reply = deferRequest<ThreadTurnsListResponse>(client, "thread/turns/list");
  await hydrateFocusedSession();
  await settleOutlineWritesForTests();
  expect(localOutlineSession(REF)?.oldest?.entry).toBe(1);
  // A render loop starves even the timeout that would normally end the test.
  let commits = 0;
  const guard = () => {
    if (++commits > 40) throw new Error("search kept rendering without yielding to the hub reply");
  };
  render(
    <NeedsYouProvider>
      <Profiler id="search" onRender={guard}>
        <FindHarness />
        <CommandPalette />
      </Profiler>
    </NeedsYouProvider>,
  );
  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), surface === "palette" ? "needle" : "latest");
  commits = 0;
  if (surface === "palette") {
    await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
  } else {
    await user.click(paletteRowsOfKind("insession")[0] as HTMLElement);
    const bar = await screen.findByTestId("find-bar");
    await user.click(within(bar).getByTestId("find-older"));
  }
  await waitFor(() => expect(callsTo(client, "thread/turns/list")).toBe(1));
  await act(async () => reply({ ...cut, data: [outlineTurn(0, "latest needle")] }));
  if (surface === "palette") await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
  else await waitFor(() => expect(screen.getByTestId("find-bar").getAttribute("data-find-position")).toBe("2"));
  expect(callsTo(client, "thread/turns/list")).toBe(1);
});

test.each(["hub", "local", "intermediate"])("steps from an older %s palette match in Find", async (source) => {
  const user = userEvent.setup();
  const local = source !== "hub";
  let disk: IndexedDBTranscriptCachePort | undefined;
  if (local) {
    disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory(), keyRange: IDBKeyRange });
    setTranscriptCachePortForTests(disk);
    const turns = Array.from({ length: 121 }, (_, entry) =>
      outlineTurn(entry, entry % 40 === 0 ? `frobnitz ${entry}` : "other"),
    );
    scriptPagedSession(connectOutlineClient(), turns, []);
  } else {
    scriptPagedSession(connectReadyFakeClient(), [wireTurn("recent", "recent frobnitz hit")], ["older frobnitz hit"]);
  }
  await hydrateFocusedSession();
  await settleOutlineWritesForTests();
  if (local) {
    const session = localOutlineSession(REF);
    if (!session) throw new Error("missing local outline session");
    session.readerPageSize = 40;
  }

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

  if (disk && source === "local") {
    const reads = vi.spyOn(disk, "readOutlineWindow").mockRejectedValueOnce(new Error("storage unavailable"));
    await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
    await waitFor(() => expect(paletteRowsOfKind("searchOlder")[0]?.getAttribute("aria-busy")).not.toBe("true"));
    expect(reads).toHaveBeenCalledTimes(1);
    expect(paletteRowsOfKind("insession")).toHaveLength(1);
    expect(screen.getAllByRole("alert")).toHaveLength(1);
  }
  await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(2));
  if (disk && source === "local") {
    expect(disk.readOutlineWindow).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole("alert")).toBeNull();
  }
  expect(paletteRowsOfKind("searchOlder")).toHaveLength(local ? 1 : 0);

  // Pick the older match (first chronological row -> oldest).
  if (local) expect(threadsStore.getState().threads.get(REF)?.turns).toHaveLength(40);
  await user.click(paletteRowsOfKind("insession")[0] as HTMLElement);
  expect(screen.queryByRole("dialog")).toBeNull();

  const bar = await screen.findByTestId("find-bar");
  await waitFor(() => {
    expect(bar.getAttribute("data-find-count")).toBe("2");
    expect(bar.getAttribute("data-find-status")).toBe("matches");
  });
  // FindBar positions are 1-based from newest: oldest of 2 is position 2.
  expect(bar.getAttribute("data-find-position")).toBe("2");

  // Step forward in FindBar to the newer match.
  await user.click(within(bar).getByTestId("find-newer"));
  expect(bar.getAttribute("data-find-position")).toBe("1");

  // Step back to the older match.
  await user.click(within(bar).getByTestId("find-older"));
  expect(bar.getAttribute("data-find-position")).toBe("2");
  const searchbox = within(bar).getByRole("searchbox");
  if (local) {
    // Go back far enough to push entries 80 and 120 out of the two-page reader.
    await user.clear(searchbox);
    await user.type(searchbox, "frobnitz 0");
    await user.click(within(bar).getByTestId("find-older"));
    await waitFor(() => expect(bar.getAttribute("data-find-position")).toBe("1"));
    expect(bar.getAttribute("data-find-more")).toBe("false");
  }

  // Escape closes FindBar cleanly.
  searchbox.focus();
  await user.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByTestId("find-bar")).toBeNull());
  if (local) {
    act(() => openPalette());
    const input = screen.getByRole("combobox");
    await user.type(input, source === "intermediate" ? "frobnitz 80" : "frobnitz 40");
    await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
    await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
    if (source === "local") {
      // The second older page evicted the latest reply. A new query can still find it.
      await user.clear(input);
      await user.type(input, "frobnitz 120");
      expect(paletteRowsOfKind("insession")).toHaveLength(1);
    }
    await user.click(paletteRowsOfKind("insession")[0] as HTMLElement);
    const reopened = await screen.findByTestId("find-bar");
    await waitFor(() => expect(reopened.getAttribute("data-find-position")).toBe("1"));
  }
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
  scriptPagedSession(client, [recentTurn], ["unrelated older turn", "older frobnitz target", "even older unused turn"]);
  client.on("thread/turns/list", async (params) => {
    pageCalls += 1;
    const cursor = String(params.cursor ?? "");
    if (cursor === "page-0") {
      await new Promise<void>((resolve) => {
        releaseFirstPage = resolve;
      });
      return { data: [wireTurn("old-0", "unrelated older turn")], nextCursor: "page-1" };
    }
    if (cursor === "page-1") {
      return { data: [wireTurn("old-1", "older frobnitz target")], nextCursor: "page-2" };
    }
    return { data: [wireTurn("old-2", "even older unused turn")], nextCursor: undefined };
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

  // Paging must continue past the non-matching first page and pause once the older hit arrives without pulling page-2.
  await waitFor(() => expect(pageCalls).toBe(2));
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(2));
  await waitFor(() => expect(paletteRowsOfKind("searchOlder")[0]?.getAttribute("aria-busy")).not.toBe("true"));
  expect(pageCalls).toBe(2);
  expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);
});

test.each([
  { withAnchoredNotice: false, label: "inside the boundary turn" },
  {
    withAnchoredNotice: true,
    label: "inside the boundary turn even when a live notice is anchored earlier in the same turn",
  },
] as const)(
  "Search older messages stops when an older page adds a matching item $label",
  async ({ withAnchoredNotice }) => {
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
    const earlierNotice: OverlayItem = {
      key: "notice:1",
      kind: "notice",
      turnId: "long-turn",
      anchor: { entry: 1, item: 1 << 30, sub: 1 },
      item: {
        id: "notice:1",
        turnId: "long-turn",
        type: "warning",
        text: "earlier live notice",
        status: "completed",
      },
    };
    scriptPagedSession(client, [boundaryTurn], ["page-0", "page-1"], withAnchoredNotice ? [earlierNotice] : undefined);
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
    if (withAnchoredNotice) {
      expect(
        threadsStore
          .getState()
          .threads.get(REF)
          ?.turns[0]?.items.map((item) => item.id),
      ).toEqual(["notice:1", "long-tail"]);
    }

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );

    if (withAnchoredNotice) {
      // Live notices stay searchable in the preview list.
      act(() => openPalette());
      await user.type(screen.getByRole("combobox"), "earlier live notice");
      expect(paletteRowsOfKind("insession")).toHaveLength(1);
      act(() => closePalette());
    }

    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "frobnitz");
    expect(paletteRowsOfKind("insession")).toHaveLength(0);
    expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);

    await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
    await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
    await waitFor(() => expect(paletteRowsOfKind("searchOlder")[0]?.getAttribute("aria-busy")).not.toBe("true"));
    expect(pageCalls).toBe(1);
    expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);
  },
);

test.each([
  { hasLoadedPreview: false, hasMorePages: true, label: "without a loaded preview match" },
  { hasLoadedPreview: true, hasMorePages: true, label: "even when a loaded reply already matches" },
  {
    hasLoadedPreview: true,
    hasMorePages: false,
    label: "on the final older page when a loaded reply already matches",
  },
] as const)(
  "Search older messages stops on an older clipped job notification $label and hands off its itemId",
  async ({ hasLoadedPreview, hasMorePages }) => {
    const user = userEvent.setup();
    const client = connectReadyFakeClient();
    let pageCalls = 0;
    const recentTurn: Turn = {
      id: "recent",
      status: "completed",
      itemsView: "full",
      items: [
        {
          id: "recent-item",
          turnId: "recent",
          type: "agentMessage",
          text: hasLoadedPreview ? "recent reply mentioning older-clipped-needle" : "recent summary without needle",
          status: "completed",
          position: { entry: 5, item: 0 },
        },
      ],
    };
    scriptPagedSession(client, [recentTurn], hasMorePages ? ["page-0", "page-1"] : ["page-0"]);
    client.on("thread/turns/list", (params) => {
      pageCalls += 1;
      const cursor = String(params.cursor ?? "");
      if (cursor === "page-0") {
        return {
          data: [
            {
              id: "old-job-turn",
              status: "completed",
              itemsView: "full",
              items: [
                {
                  id: "old-job-item",
                  turnId: "old-job-turn",
                  type: "steering",
                  text: [
                    '<job-notification job_id="j1" event="completed" job_type="shell" status="completed" reason="exit_zero" output_bytes="900" exit_code="0">',
                    "Job j1 completed.",
                    "excerpt:",
                    "older-clipped-needle-in-raw-disclosure",
                    "tail-output-padding ".repeat(40),
                    "</job-notification>",
                  ].join("\n"),
                  position: { entry: 2, item: 0 },
                },
              ],
            },
          ],
          nextCursor: hasMorePages ? "page-1" : undefined,
        };
      }
      return { data: [wireTurn("older-turn", "unrelated older turn")], nextCursor: undefined };
    });
    await hydrateFocusedSession();
    const request = renderHook(() => useFindRequest(REF, PANE_ID));

    render(
      <NeedsYouProvider>
        <CommandPalette />
      </NeedsYouProvider>,
    );

    act(() => openPalette());
    await user.type(screen.getByRole("combobox"), "older-clipped-needle");
    expect(paletteRowsOfKind("insession")).toHaveLength(hasLoadedPreview ? 1 : 0);
    expect(paletteRowsOfKind("findInSession")).toHaveLength(0);
    expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);

    await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
    await waitFor(() => expect(paletteRowsOfKind("findInSession")).toHaveLength(1));
    if (hasMorePages) {
      await waitFor(() => expect(paletteRowsOfKind("searchOlder")[0]?.getAttribute("aria-busy")).not.toBe("true"));
    } else {
      expect(paletteRowsOfKind("searchOlder")).toHaveLength(0);
    }
    expect(pageCalls).toBe(1);
    expect(paletteRowsOfKind("insession")).toHaveLength(hasLoadedPreview ? 1 : 0);

    await user.click(paletteRowsOfKind("findInSession")[0] as HTMLElement);
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(request.result.current).toMatchObject({
      query: "older-clipped-needle",
      target: PANE_ID,
      itemId: "old-job-item",
    });

    if (hasLoadedPreview) {
      act(() => openPalette());
      await user.type(screen.getByRole("combobox"), "older-clipped-needle");
      expect(paletteRowsOfKind("insession")).toHaveLength(1);
      await user.click(paletteRowsOfKind("insession")[0] as HTMLElement);
      expect(request.result.current).toMatchObject({
        query: "older-clipped-needle",
        target: PANE_ID,
        itemId: "recent-item",
      });
    }
  },
);

test("keeps an arrow-picked row highlighted when older-history search settles with a match", async () => {
  const user = userEvent.setup();
  const client = connectReadyFakeClient();
  const script = scriptPagedSession(
    client,
    [
      wireTurn("recent-newest", "frobnitz in the newest turn"),
      wireTurn("recent-previous", "frobnitz in the previous turn"),
    ],
    ["older page placeholder"],
  );
  let releasePage0: () => void = () => {};
  client.on("thread/turns/list", () => {
    script.requests += 1;
    return new Promise((resolve) => {
      releasePage0 = () =>
        resolve({
          data: [wireTurn("old-0", "frobnitz only in older history")],
          nextCursor: undefined,
        });
    });
  });
  await hydrateFocusedSession();
  const request = renderHook(() => useFindRequest(REF, PANE_ID));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "frobnitz");
  expect(paletteRowsOfKind("insession")).toHaveLength(2);
  expect(paletteRowsOfKind("searchOlder")).toHaveLength(1);

  // Start the older-history search, then arrow off its row while page-0 is
  // still in flight.
  await user.click(paletteRowsOfKind("searchOlder")[0] as HTMLElement);
  await waitFor(() => expect(script.requests).toBe(1));
  await user.keyboard("{ArrowUp}");
  expect(screen.getByRole("option", { selected: true }).textContent).toContain("frobnitz in the previous turn");

  await act(async () => {
    releasePage0();
  });

  // The older hit lands, but the highlight stays on the arrowed row, so
  // Enter opens that row rather than the newly loaded older hit.
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(3));
  expect(screen.getByRole("option", { selected: true }).getAttribute("data-kind")).toBe("insession");
  await user.keyboard("{Enter}");
  expect(request.result.current).toMatchObject({ query: "frobnitz", itemId: "recent-previous-item" });
});

test("Command Palette In session finds text beyond an outline preview once hydrated", async () => {
  setTranscriptCachePortForTests(new MemoryTranscriptCachePort());
  const user = userEvent.setup();
  const fullText = `Outline preview opening. ${"padding ".repeat(80)}palettehydratedneedle`;
  const client = connectOutlineClient();
  client.on("evener/search", () => ({ live: [], past: [] }));
  client.on("evener/thread/history/items/fetch", () => ({ items: [] }));
  client.on("thread/read", () => ({
    thread: makeThread([
      {
        id: "turn_1",
        status: "completed",
        itemsView: "outline",
        items: [
          {
            id: "hydrated-msg",
            turnId: "turn_1",
            type: "agentMessage",
            text: "Outline preview opening.",
            bodyOmitted: true,
            transcriptKey: "key_pal_1",
            position: { entry: 1, item: 0 },
            version: 1,
            status: "completed",
          },
        ],
      },
    ]),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 1 },
  }));
  await hydrateFocusedSession();
  const request = renderHook(() => useFindRequest(REF, PANE_ID));

  render(
    <NeedsYouProvider>
      <CommandPalette />
    </NeedsYouProvider>,
  );

  act(() => openPalette());
  await user.type(screen.getByRole("combobox"), "palettehydratedneedle");
  expect(paletteRowsOfKind("insession")).toHaveLength(0);
  // Typing never reads a body or a page: the outline already loaded is all
  // the search scans.
  await drainHydrationWindow();
  expect(callsTo(client, "evener/thread/history/items/fetch")).toBe(0);

  // Hydrate the body into the session's BodyHydrator while the palette is open.
  act(() => {
    outlineHydratorFor(REF)?.remember([
      {
        id: "hydrated-msg",
        turnId: "turn_1",
        type: "agentMessage",
        text: fullText,
        transcriptKey: "key_pal_1",
        position: { entry: 1, item: 0 },
        version: 1,
        status: "completed",
      },
    ]);
  });

  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
  expect(paletteRowsOfKind("insession")[0]?.textContent).toContain("palettehydratedneedle");
  // A keystroke after hydration recomputes from the resident body: the
  // extended query lists nothing, and neither keystroke reads the wire.
  await user.type(screen.getByRole("combobox"), "x");
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(0));
  await drainHydrationWindow();
  expect(callsTo(client, "evener/thread/history/items/fetch")).toBe(0);
  await user.keyboard("{Backspace}");
  await waitFor(() => expect(paletteRowsOfKind("insession")).toHaveLength(1));
  await drainHydrationWindow();
  expect(callsTo(client, "evener/thread/history/items/fetch")).toBe(0);

  // Selecting the hydrated In-session match hands off to Find on that item.
  await user.click(paletteRowsOfKind("insession")[0] as HTMLElement);
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(request.result.current).toMatchObject({
    query: "palettehydratedneedle",
    target: PANE_ID,
    itemId: "hydrated-msg",
  });
});
