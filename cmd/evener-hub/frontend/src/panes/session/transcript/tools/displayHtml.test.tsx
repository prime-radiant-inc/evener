import { hydrateThread, type ItemModel, makeTranscriptDisplayConfig, type TurnModel } from "@evener/appwire-client";
import { act, fireEvent, type RenderResult, render, screen, waitFor } from "@testing-library/react";
import type { DockviewApi } from "dockview-core";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { closePanesForDeletedSessions } from "../../../../shell/deletedSessionPanes";
import { openSnapshotBeside, type SnapshotParams } from "../../../doc/openDoc";
import { ToolCallItem } from "../ToolCallItem";
import { toolRendererFor } from "../toolRenderers";
import "./index";
import { StubResizeObserver } from "../../../../resizeObserverTestUtils";
import { chromeStore, resetChromeStoreForTests, useChromeStore } from "../../../../shell/chromeStore";
import { PaneDocumentContext } from "../../../../shell/paneDocument";
import { PaneVisibilityContext } from "../../../../shell/paneVisibility";
import { useIsMobile } from "../../../../shell/useIsMobile";
import {
  documentPaneState,
  presentedPanes,
  registerDockviewApi,
  resetWorkspaceStoreForTests,
  useWorkspaceStore,
  workspaceStore,
} from "../../../../shell/workspace";
import { activityDetailsThread } from "../../../../stores/sessionActivityTestUtils";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import { Button } from "../../../../widgets";
import { appendPopout } from "../../../../widgets/internal/popoutTestUtils";
import { SnapshotPane } from "./displayHtml";
import { SnapshotSession, SnapshotWorkspace } from "./SnapshotWorkspace";

vi.mock("../../../../shell/useIsMobile", async (actual) => ({
  ...(await actual<object>()),
  useIsMobile: vi.fn(() => false),
}));

const id = "a".repeat(64);
const item: ItemModel = {
  id: "i",
  turnId: "t",
  text: "",
  type: "commandExecution",
  toolName: "display_html",
  status: "completed",
  raw: { version: 1, display_id: id },
};
afterEach(() => {
  registerDockviewApi(null);
  vi.unstubAllGlobals();
});

const turn: TurnModel = { id: "t", status: "completed", items: [item] };
// Clear re-points the serving session behind the stable ref; hydrateThread
// stamps imageSessionId verbatim and ConversationBody hands it to the workspace.
const hydratedServing = (sessionId: string) =>
  hydrateThread(activityDetailsThread("remote:work", { id: sessionId, sessionId }), "remote:work", 1000).imageSessionId;
const clearedItem: ItemModel = { ...item, id: "i2", raw: { version: 1, display_id: "b".repeat(64) } };
const ownerTree = (serving: string | undefined, row?: ItemModel) => (
  <SnapshotWorkspace>
    <SnapshotSession sessionRef="remote:work" serving={serving}>
      <div data-testid="conversation" />
      {row && rowView("remote:work", row)}
    </SnapshotSession>
    <DocTab />
  </SnapshotWorkspace>
);
const workspaceTree = (serving?: string) => ownerTree(serving, item);
const inertSource = (resolved: string) => new Response(`source:${resolved}`);
const displayUrl = (resolved: string) => `/api/html-displays/${encodeURIComponent(resolved)}/${id}`;
const sourcePane = "pane_session_test";
beforeEach(() => {
  resetWorkspaceStoreForTests();
  resetChromeStoreForTests();
  workspaceStore.setState({
    panes: [{ id: sourcePane, type: "session", params: { ref: "remote:work" }, slot: "main" }],
    focusedPaneId: sourcePane,
  });
});
const docs = () => presentedPanes(workspaceStore.getState().panes).filter((pane) => pane.type === "doc");
// The real registered snapshot pane renders for whatever document the shell
// holds, exactly as DocHost would mount it.
function DocTab({ visible = true }: { visible?: boolean }) {
  const panes = useWorkspaceStore((state) => state.panes);
  const doc = presentedPanes(panes).find((pane) => pane.type === "doc");
  const paneDocument = useChromeStore((state) => (doc ? (state.paneDocuments.get(doc.id) ?? document) : document));
  return (
    <PaneDocumentContext.Provider value={paneDocument}>
      <PaneVisibilityContext.Provider value={visible}>
        <div data-testid="doc-tab">{doc && <SnapshotPane params={doc.params as SnapshotParams} />}</div>
      </PaneVisibilityContext.Provider>
    </PaneDocumentContext.Provider>
  );
}
const localTree = (visible = true) => (
  <SnapshotWorkspace>
    <SnapshotSession sessionRef="local:s">
      <div data-testid="port">{rowView("local:s", item)}</div>
    </SnapshotSession>
    <DocTab visible={visible} />
  </SnapshotWorkspace>
);
const interactiveFetch = () => {
  const fetch = vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } }));
  vi.stubGlobal("fetch", fetch);
  return fetch;
};
const rowTree = (row?: ItemModel, session = true) => (
  <SnapshotWorkspace>
    {session && (
      <SnapshotSession sessionRef="local:s">
        <Button variant="quiet" data-testid="away" onClick={() => {}}>
          elsewhere
        </Button>
        <div data-testid="port">{row && rowView("local:s", row)}</div>
      </SnapshotSession>
    )}
    <DocTab />
  </SnapshotWorkspace>
);
const inlineFrame = (view: RenderResult) =>
  waitFor(() => {
    const preview = view.container.querySelector("iframe");
    if (!preview?.contentWindow) throw new Error("Waiting for the viewer");
    return preview;
  });
const openTab = async (view: RenderResult) => {
  const frame = await inlineFrame(view);
  fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
  await waitFor(() => expect(screen.getByTestId("doc-tab").contains(frame)).toBe(true));
  return frame;
};
const rowView = (session: string, row: ItemModel) => (
  <TranscriptRenderProvider
    config={makeTranscriptDisplayConfig({ kind: "preset", level: "full" })}
    surface="readOnly"
    disclosureScope="test:doc-tab"
    sourcePaneId={sourcePane}
  >
    <ToolCallItem item={row} turn={turn} live={false} sessionRef={session} />
  </TranscriptRenderProvider>
);
function stubAtomicMoves() {
  const prior = Object.getOwnPropertyDescriptor(Element.prototype, "moveBefore");
  Object.defineProperty(Element.prototype, "moveBefore", {
    configurable: true,
    value: function moveBefore(this: Element, node: Node, child: Node | null) {
      // The real call rejects a node that is no longer connected.
      if (!node.isConnected) throw new DOMException("invalid hierarchy", "HierarchyRequestError");
      return child ? this.insertBefore(node, child) : this.appendChild(node);
    },
  });
  return () =>
    prior
      ? Object.defineProperty(Element.prototype, "moveBefore", prior)
      : Reflect.deleteProperty(Element.prototype, "moveBefore");
}
// A browser without atomic moves floats the live frame in a manual popover instead.
function stubFallbackBrowser() {
  const moves = Object.getOwnPropertyDescriptor(Element.prototype, "moveBefore");
  const popover = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "showPopover");
  Reflect.deleteProperty(Element.prototype, "moveBefore");
  Object.defineProperty(HTMLElement.prototype, "showPopover", { configurable: true, value: vi.fn() });
  vi.stubGlobal("ResizeObserver", StubResizeObserver);
  return () => {
    if (moves) Object.defineProperty(Element.prototype, "moveBefore", moves);
    else Reflect.deleteProperty(Element.prototype, "moveBefore");
    if (popover) Object.defineProperty(HTMLElement.prototype, "showPopover", popover);
    else Reflect.deleteProperty(HTMLElement.prototype, "showPopover");
  };
}
// Dockview brackets a structural change with these events and detaches a
// removed panel's DOM before React's unmount cleanup runs.
function stubDockviewMutations() {
  const will = new Set<() => void>();
  const did = new Set<() => void>();
  const subscribe = (listeners: Set<() => void>) => (listener: () => void) => {
    listeners.add(listener);
    return { dispose: () => listeners.delete(listener) };
  };
  registerDockviewApi({
    onWillMutateLayout: subscribe(will),
    onDidMutateLayout: subscribe(did),
  } as unknown as DockviewApi);
  return (change: () => void) => {
    for (const listener of will) listener();
    change();
    for (const listener of did) listener();
  };
}
const restored = {
  kind: "snapshot",
  session: "remote:stable",
  owner: "remote:owner",
  displayID: id,
  path: "should-not-be-read.txt",
  url: "/api/doc?session=remote:stable&path=should-not-be-read.txt",
} as SnapshotParams;

test("a restored snapshot reads its encoded owner and display, never its path or a file address", async () => {
  const fetch = vi.fn().mockResolvedValue(new Response("<p>restored</p>"));
  vi.stubGlobal("fetch", fetch);
  const view = render(<SnapshotPane params={restored} />);
  expect((await screen.findByText("<p>restored</p>")).tagName).toBe("PRE");
  expect(fetch).toHaveBeenCalledWith(
    `/api/html-displays/${encodeURIComponent("remote:owner")}/${id}`,
    expect.objectContaining({ credentials: "same-origin", redirect: "error" }),
  );
  view.rerender(<SnapshotPane params={{ ...restored, path: undefined } as unknown as SnapshotParams} />);
  expect(await screen.findByText("<p>restored</p>")).toBeTruthy();
});

test.each([
  { field: "dot owner", params: { ...restored, owner: ".." } },
  { field: "dot-segment owner", params: { ...restored, owner: "." } },
  { field: "empty owner", params: { ...restored, owner: "" } },
  { field: "non-string owner", params: { ...restored, owner: 7 } },
  { field: "empty session", params: { ...restored, session: "" } },
  { field: "dot session", params: { ...restored, session: "." } },
  { field: "traversal display id", params: { ...restored, displayID: "../other" } },
  { field: "short display id", params: { ...restored, displayID: "a".repeat(63) } },
])("a restored snapshot with $field is unavailable and never requests a display", async ({ params }) => {
  const fetch = vi.fn();
  vi.stubGlobal("fetch", fetch);
  render(<SnapshotPane params={params as unknown as SnapshotParams} />);
  await waitFor(() => expect(screen.getByTestId("empty-state").getAttribute("data-reason")).toBe("unavailable"));
  expect(fetch).not.toHaveBeenCalled();
});

test.each([
  { serving: hydratedServing("remote:s3"), resolved: "remote:s3" },
  { serving: hydratedServing("s3"), resolved: "remote:s3" },
  { serving: hydratedServing("remote:next"), resolved: "remote:next" },
  { serving: undefined, resolved: "remote:work" },
])("a mounted workspace routes through its resolved serving session ($serving)", async ({ serving, resolved }) => {
  const fetch = vi.fn().mockResolvedValue(inertSource(resolved));
  vi.stubGlobal("fetch", fetch);
  render(workspaceTree(serving));
  expect(await screen.findByText(`source:${resolved}`)).toBeTruthy();
  expect(fetch).toHaveBeenCalledWith(displayUrl(resolved), expect.objectContaining({ credentials: "same-origin" }));
});

test("a mounted display re-routes when the workspace resolves a newer serving session", async () => {
  const fetch = vi.fn().mockResolvedValueOnce(inertSource("remote:s3")).mockResolvedValue(inertSource("remote:next"));
  vi.stubGlobal("fetch", fetch);
  const view = render(workspaceTree(hydratedServing("remote:s3")));
  await screen.findByText("source:remote:s3");
  view.rerender(workspaceTree(hydratedServing("remote:next")));
  await screen.findByText("source:remote:next");
  expect(fetch).toHaveBeenCalledWith(
    displayUrl("remote:next"),
    expect.objectContaining({ credentials: "same-origin" }),
  );
});

test("the qualified owning session supplies inert source", async () => {
  const source = "<b>fixture source</b>";
  const fetch = vi.fn().mockResolvedValue(new Response(source));
  vi.stubGlobal("fetch", fetch);
  const Body = toolRendererFor("display_html").body!;
  const view = render(<Body item={item} sessionRef="remote:s" live={false} />);
  expect((await screen.findByText(source)).tagName).toBe("PRE");
  expect(view.container.querySelector("b")).toBeNull();
  expect(fetch).toHaveBeenCalledExactlyOnceWith(
    `/api/html-displays/remote%3As/${id}`,
    expect.objectContaining({ credentials: "same-origin", redirect: "error" }),
  );
});

test("failed calls and invalid handles never request a snapshot", () => {
  const fetch = vi.fn();
  vi.stubGlobal("fetch", fetch);
  const Body = toolRendererFor("display_html").body!;
  const view = render(<Body item={{ ...item, status: "failed" }} sessionRef="remote:s" live={false} />);
  view.rerender(<Body item={{ ...item, raw: { version: 1, display_id: ".." } }} sessionRef="remote:s" live={false} />);
  expect(fetch).not.toHaveBeenCalled();
});

test("opening a snapshot shows the same live frame in one real document tab", async () => {
  const fetch = vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } }));
  vi.stubGlobal("fetch", fetch);
  const view = render(
    <SnapshotWorkspace>
      <SnapshotSession sessionRef="remote:work">
        <div data-testid="conversation">
          <TranscriptRenderProvider
            config={makeTranscriptDisplayConfig({ kind: "preset", level: "full" })}
            surface="readOnly"
            disclosureScope="test:doc-tab"
            sourcePaneId={sourcePane}
          >
            <ToolCallItem item={item} turn={turn} live={false} sessionRef="remote:work" />
          </TranscriptRenderProvider>
        </div>
      </SnapshotSession>
      <DocTab />
    </SnapshotWorkspace>,
  );
  const frame = await waitFor(() => {
    const preview = view.container.querySelector("iframe");
    if (!preview) throw new Error("Waiting for the inline viewer");
    return preview;
  });
  const open = view.container.querySelector("[data-open-shell] button");
  expect(open).toBeTruthy();
  fireEvent.click(open!);
  expect(docs()).toHaveLength(1);
  expect(documentPaneState(docs()[0]!)?.origin?.id).toBe(sourcePane);
  expect(docs()[0]!.params).toEqual({
    kind: "snapshot",
    session: "remote:work",
    owner: "remote:work",
    displayID: id,
    path: id.slice(0, 12),
  });
  await waitFor(() => expect(screen.getByTestId("doc-tab").contains(frame)).toBe(true));
  const toggle = screen.getByRole("button", { expanded: true });
  fireEvent.click(toggle);
  expect(screen.getByTestId("doc-tab").contains(frame)).toBe(true);
  fireEvent.click(toggle);
  fireEvent.click(open!);
  expect(docs()).toHaveLength(1);
  expect(screen.getByTestId("doc-tab").contains(frame)).toBe(true);
  expect(fetch).toHaveBeenCalledOnce();
});

test("a second revision and a recycled row leave the open app in its tab", async () => {
  const old = "<script>first()</script>";
  const newer = "<div>second</div>";
  const fetch = vi.fn().mockResolvedValueOnce(new Response(old)).mockResolvedValueOnce(new Response(newer));
  vi.stubGlobal("fetch", fetch);
  const next = { ...item, id: "next", raw: { version: 1, display_id: "b".repeat(64) } };
  const tree = (row?: ItemModel) => (
    <SnapshotWorkspace>
      <SnapshotSession sessionRef="remote:s">
        <div style={{ overflowY: "auto" }} data-testid="port">
          {row && rowView("remote:s", row)}
        </div>
      </SnapshotSession>
      <DocTab />
    </SnapshotWorkspace>
  );
  const view = render(tree(item));
  const source = await screen.findByText(old);
  fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
  await waitFor(() => expect(screen.getByTestId("doc-tab").contains(source)).toBe(true));
  const port = screen.getByTestId("port");
  port.scrollTop = 76;
  view.rerender(tree(next));
  expect(await screen.findByText(newer)).toBeTruthy();
  // The open app keeps its own seat while the transcript row is recycled.
  expect(screen.getByTestId("doc-tab").contains(source)).toBe(true);
  view.rerender(tree());
  expect(source.isConnected).toBe(true);
  expect(screen.getByTestId("doc-tab").contains(source)).toBe(true);
  view.rerender(tree(item));
  expect(screen.getByTestId("doc-tab").contains(source)).toBe(true);
  expect(port.scrollTop).toBe(76);
  expect(fetch).toHaveBeenCalledTimes(2);
});

test("an enabled response selects the trusted viewer", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn().mockResolvedValue(new Response("<p>ignored source</p>", { headers: { "X-Evener-HTML-Interactive": "1" } })),
  );
  const Body = toolRendererFor("display_html").body!;
  const view = render(<Body item={item} sessionRef="remote:s" live={false} />);
  await waitFor(() =>
    expect(view.container.querySelector("iframe")?.getAttribute("src")).toBe(
      `/api/html-displays/remote%3As/${id}?viewer=1`,
    ),
  );
  expect(view.container.querySelector("pre")).toBeNull();
});

test("closing the tab returns focus and scroll to the opener without a reload", async () => {
  const restore = stubAtomicMoves();
  try {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } })),
    );
    const view = render(
      <SnapshotWorkspace>
        <SnapshotSession sessionRef="local:s">
          <div style={{ overflowY: "auto" }} data-testid="port">
            {rowView("local:s", item)}
            <Button variant="quiet" data-testid="away" onClick={() => {}}>
              elsewhere
            </Button>
          </div>
        </SnapshotSession>
        <DocTab />
      </SnapshotWorkspace>,
    );
    const frame = await waitFor(() => {
      const preview = view.container.querySelector("iframe");
      if (!preview?.contentWindow) throw new Error("Waiting for the viewer");
      return preview;
    });
    const open = view.container.querySelector("[data-open-shell] button")!;
    const port = screen.getByTestId("port");
    fireEvent.click(open);
    await waitFor(() => expect(screen.getByTestId("doc-tab").contains(frame)).toBe(true));
    screen.getByTestId("away").focus();
    port.scrollTop = 90;
    act(() => workspaceStore.getState().closePane(docs()[0]!.id));
    await waitFor(() => expect(screen.getByTestId("doc-tab").contains(frame)).toBe(false));
    expect(frame.isConnected).toBe(true);
    expect(port.contains(frame)).toBe(true);
    expect(port.scrollTop).toBe(90);
    expect(document.activeElement).toBe(open);
    fireEvent.click(open);
    await waitFor(() => expect(screen.getByTestId("doc-tab").contains(frame)).toBe(true));
    expect(view.container.querySelectorAll("iframe")).toHaveLength(1);
    expect(view.container.querySelector("iframe")).toBe(frame);
    expect(fetch).toHaveBeenCalledOnce();
  } finally {
    restore();
  }
});

test("without atomic moves the live frame floats over the tab and keeps its window", async () => {
  const prior = Object.getOwnPropertyDescriptor(Element.prototype, "moveBefore");
  const popover = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "showPopover");
  Reflect.deleteProperty(Element.prototype, "moveBefore");
  Object.defineProperty(HTMLElement.prototype, "showPopover", { configurable: true, value: vi.fn() });
  vi.stubGlobal("ResizeObserver", StubResizeObserver);
  try {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } })),
    );
    const view = render(
      <SnapshotWorkspace>
        <SnapshotSession sessionRef="local:s">{rowView("local:s", item)}</SnapshotSession>
        <DocTab />
      </SnapshotWorkspace>,
    );
    const frame = await waitFor(() => {
      const preview = view.container.querySelector("iframe");
      if (!preview?.contentWindow) throw new Error("Waiting for the viewer");
      return preview;
    });
    const original = frame.contentWindow;
    fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
    await waitFor(() => expect(docs()).toHaveLength(1));
    expect(screen.getByTestId("doc-tab").contains(frame)).toBe(false);
    expect(vi.mocked(HTMLElement.prototype.showPopover)).toHaveBeenCalled();
    expect(frame.contentWindow).toBe(original);
  } finally {
    if (prior) Object.defineProperty(Element.prototype, "moveBefore", prior);
    else Reflect.deleteProperty(Element.prototype, "moveBefore");
    if (popover) Object.defineProperty(HTMLElement.prototype, "showPopover", popover);
    else Reflect.deleteProperty(HTMLElement.prototype, "showPopover");
  }
});

test("a chat that unmounts while its app is open keeps the document frame connected", async () => {
  vi.mocked(useIsMobile).mockReturnValue(true);
  const restore = stubAtomicMoves();
  try {
    const fetch = vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } }));
    vi.stubGlobal("fetch", fetch);
    const tree = (chat: boolean) => (
      <SnapshotWorkspace>
        <SnapshotSession sessionRef="local:s">{chat && rowView("local:s", item)}</SnapshotSession>
        <DocTab />
      </SnapshotWorkspace>
    );
    const view = render(tree(true));
    const frame = await waitFor(() => {
      const preview = view.container.querySelector("iframe");
      if (!preview?.contentWindow) throw new Error("Waiting for the viewer");
      return preview;
    });
    fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
    await waitFor(() => expect(screen.getByTestId("doc-tab").contains(frame)).toBe(true));
    view.rerender(tree(false));
    expect(frame.isConnected).toBe(true);
    expect(screen.getByTestId("doc-tab").contains(frame)).toBe(true);
    expect(fetch).toHaveBeenCalledOnce();
  } finally {
    vi.mocked(useIsMobile).mockReturnValue(false);
    restore();
  }
});

test("clearing the serving owner retires the predecessor's tab and reads the new owner", async () => {
  const move = Object.getOwnPropertyDescriptor(Element.prototype, "moveBefore");
  Object.defineProperty(Element.prototype, "moveBefore", {
    configurable: true,
    value: function moveBefore(this: Element, node: Node, child: Node | null) {
      return child ? this.insertBefore(node, child) : this.appendChild(node);
    },
  });
  try {
    const fetch = vi.fn().mockResolvedValueOnce(inertSource("remote:s3")).mockResolvedValue(inertSource("remote:next"));
    vi.stubGlobal("fetch", fetch);
    const view = render(ownerTree(hydratedServing("remote:s3"), item));
    const conversation = screen.getByTestId("conversation");
    const source = await screen.findByText("source:remote:s3");
    fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
    await waitFor(() => expect(screen.getByTestId("doc-tab").contains(source)).toBe(true));
    expect(docs()).toHaveLength(1);
    // Clear serves the same stable ref from a new owner and shows a new display.
    view.rerender(ownerTree(hydratedServing("remote:next"), clearedItem));
    await screen.findByText("source:remote:next");
    await waitFor(() => expect(docs()).toHaveLength(0));
    expect(screen.queryByText("source:remote:s3")).toBeNull();
    expect(conversation.isConnected).toBe(true);
    expect(fetch).toHaveBeenCalledTimes(2);
  } finally {
    if (move) Object.defineProperty(Element.prototype, "moveBefore", move);
    else Reflect.deleteProperty(Element.prototype, "moveBefore");
  }
});

test("clearing the serving owner closes the tab of a dropped row", async () => {
  const fetch = vi.fn().mockResolvedValueOnce(inertSource("remote:s3"));
  vi.stubGlobal("fetch", fetch);
  const view = render(ownerTree(hydratedServing("remote:s3"), item));
  const conversation = screen.getByTestId("conversation");
  const source = await screen.findByText("source:remote:s3");
  fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
  await waitFor(() => expect(screen.getByTestId("doc-tab").contains(source)).toBe(true));
  // The virtualized row is dropped while the same owner still serves it.
  view.rerender(ownerTree(hydratedServing("remote:s3")));
  expect(source.isConnected).toBe(true);
  expect(screen.getByTestId("doc-tab").contains(source)).toBe(true);
  // Clear hands the workspace to an owner with no display row.
  view.rerender(ownerTree(hydratedServing("remote:next")));
  await waitFor(() => expect(docs()).toHaveLength(0));
  expect(screen.queryByText("source:remote:s3")).toBeNull();
  expect(conversation.isConnected).toBe(true);
  expect(fetch).toHaveBeenCalledTimes(1);
});

test("a deleted conversation retires its snapshot tab", async () => {
  const prior = Object.getOwnPropertyDescriptor(Element.prototype, "moveBefore");
  Object.defineProperty(Element.prototype, "moveBefore", {
    configurable: true,
    value: function moveBefore(this: Element, node: Node, child: Node | null) {
      return child ? this.insertBefore(node, child) : this.appendChild(node);
    },
  });
  try {
    const fetch = vi.fn().mockResolvedValue(inertSource("remote:s3"));
    vi.stubGlobal("fetch", fetch);
    const view = render(ownerTree(hydratedServing("remote:s3"), item));
    const source = await screen.findByText("source:remote:s3");
    fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
    await waitFor(() => expect(screen.getByTestId("doc-tab").contains(source)).toBe(true));
    // The deleted conversation keeps the stable ref but owns no display.
    view.rerender(
      <SnapshotWorkspace>
        <SnapshotSession sessionRef="remote:work" retire>
          <div data-testid="deleted" />
        </SnapshotSession>
        <DocTab />
      </SnapshotWorkspace>,
    );
    await waitFor(() => expect(docs()).toHaveLength(0));
    expect(source.isConnected).toBe(false);
    expect(screen.queryByText("source:remote:s3")).toBeNull();
    expect(fetch).toHaveBeenCalledTimes(1);
  } finally {
    if (prior) Object.defineProperty(Element.prototype, "moveBefore", prior);
    else Reflect.deleteProperty(Element.prototype, "moveBefore");
  }
});

test("a tab Dockview detaches before unmount keeps the same live frame", async () => {
  const restore = stubAtomicMoves();
  const mutate = stubDockviewMutations();
  try {
    const fetch = vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } }));
    vi.stubGlobal("fetch", fetch);
    const view = render(localTree());
    const frame = await waitFor(() => {
      const preview = view.container.querySelector("iframe");
      if (!preview?.contentWindow) throw new Error("Waiting for the viewer");
      return preview;
    });
    fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
    await waitFor(() => expect(screen.getByTestId("doc-tab").contains(frame)).toBe(true));
    const tab = screen.getByTestId("doc-tab");
    act(() =>
      mutate(() => {
        // The panel's DOM leaves the document while React still holds the tree.
        tab.remove();
        workspaceStore.getState().closePane(docs()[0]!.id);
      }),
    );
    // React still owns this node, so give it back to its parent for test teardown.
    view.container.appendChild(tab);
    await waitFor(() => expect(screen.getByTestId("port").contains(frame)).toBe(true));
    expect(frame.isConnected).toBe(true);
    expect(view.container.querySelectorAll("iframe")).toHaveLength(1);
    expect(fetch).toHaveBeenCalledOnce();
  } finally {
    restore();
  }
});

test("a layout move restores the frame into its surviving tab", async () => {
  const restore = stubAtomicMoves();
  const mutate = stubDockviewMutations();
  try {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } })),
    );
    const view = render(localTree());
    const frame = await waitFor(() => {
      const preview = view.container.querySelector("iframe");
      if (!preview) throw new Error("Waiting for the viewer");
      return preview;
    });
    fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
    await waitFor(() => expect(screen.getByTestId("doc-tab").contains(frame)).toBe(true));
    const tab = screen.getByTestId("doc-tab");
    const holder = document.createElement("div");
    view.container.appendChild(holder);
    act(() => mutate(() => holder.appendChild(tab)));
    expect(tab.contains(frame)).toBe(true);
    expect(frame.isConnected).toBe(true);
    view.container.appendChild(tab);
    holder.remove();
  } finally {
    restore();
  }
});

test("a tab visibility flip leaves the frame in its tab", async () => {
  const restore = stubAtomicMoves();
  try {
    const fetch = vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } }));
    vi.stubGlobal("fetch", fetch);
    const view = render(localTree());
    const frame = await waitFor(() => {
      const preview = view.container.querySelector("iframe");
      if (!preview) throw new Error("Waiting for the viewer");
      return preview;
    });
    fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
    await waitFor(() => expect(screen.getByTestId("doc-tab").contains(frame)).toBe(true));
    const tab = screen.getByTestId("doc-tab");
    view.rerender(localTree(false));
    expect(tab.contains(frame)).toBe(true);
    view.rerender(localTree());
    expect(tab.contains(frame)).toBe(true);
    expect(fetch).toHaveBeenCalledOnce();
  } finally {
    restore();
  }
});

test("an inline app does not take focus when it mounts", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } })),
  );
  const view = render(localTree());
  const open = await waitFor(() => {
    const button = view.container.querySelector<HTMLElement>("[data-open-shell] button");
    if (!button) throw new Error("Waiting for the opener");
    return button;
  });
  expect(document.activeElement).not.toBe(open);
});

test("without atomic moves closing the tab releases the inline row height", async () => {
  const restore = stubFallbackBrowser();
  try {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } })),
    );
    const view = render(localTree());
    await waitFor(() => expect(view.container.querySelector("iframe")).toBeTruthy());
    fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
    await waitFor(() => expect(docs()).toHaveLength(1));
    const held = await waitFor(() => {
      const element = view.container.querySelector<HTMLElement>('[style*="min-block-size"]');
      if (!element) throw new Error("Waiting for the held row");
      return element;
    });
    expect(held.style.minBlockSize).not.toBe("");
    act(() => workspaceStore.getState().closePane(docs()[0]!.id));
    await waitFor(() => expect(held.style.minBlockSize).toBe(""));
    expect(view.container.querySelector("iframe")).toBeTruthy();
  } finally {
    restore();
  }
});

test("without atomic moves a hidden tab's frame does not float over the visible one", async () => {
  const restore = stubFallbackBrowser();
  try {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } })),
    );
    const view = render(localTree());
    const frame = await waitFor(() => {
      const preview = view.container.querySelector("iframe");
      if (!preview) throw new Error("Waiting for the viewer");
      return preview;
    });
    fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
    const overlay = frame.parentElement;
    if (!overlay) throw new Error("Waiting for the floating frame");
    expect(overlay.style.visibility).toBe("");
    view.rerender(localTree(false));
    expect(overlay.style.visibility).toBe("hidden");
    expect(view.container.querySelector("iframe")).toBe(frame);
    view.rerender(localTree());
    expect(overlay.style.visibility).toBe("");
  } finally {
    restore();
  }
});

test("a popped-out tab carries the live frame into its window and returns it when closed", async () => {
  const restore = stubAtomicMoves();
  const popout = appendPopout();
  interactiveFetch();
  const view = render(
    <SnapshotWorkspace>
      <SnapshotSession sessionRef="local:s">{rowView("local:s", item)}</SnapshotSession>
      <DocTab />
    </SnapshotWorkspace>,
  );
  let tab: HTMLElement | undefined;
  try {
    const frame = await inlineFrame(view);
    expect(view.container.contains(frame)).toBe(true);
    fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
    await waitFor(() => expect(docs()).toHaveLength(1));
    expect(view.container.querySelector('[style*="min-block-size"]')).not.toBeNull();
    const adopted = screen.getByTestId("doc-tab");
    tab = adopted;
    expect(adopted.contains(frame)).toBe(true);
    // Dockview adopts the panel's DOM into the popout window and the shell
    // republishes the pane's document without touching the slot.
    act(() => {
      popout.doc.body.append(adopted);
      chromeStore.getState().setPaneDocumentsFor([docs()[0]!.id], popout.doc);
    });
    await waitFor(() => expect(popout.doc.contains(frame)).toBe(true));
    // The one live frame follows its tab; closing there returns it to the row.
    expect(frame.ownerDocument).toBe(popout.doc);
    expect(frame.isConnected).toBe(true);
    expect(frame.parentElement?.style.visibility).toBe("");
    act(() => workspaceStore.getState().closePane(docs()[0]!.id));
    await waitFor(() => expect(view.container.contains(frame)).toBe(true));
    expect(frame.ownerDocument).toBe(document);
    expect(popout.doc.querySelector("iframe")).toBeNull();
    expect(view.container.querySelector('[style*="min-block-size"]')).toBeNull();
  } finally {
    if (tab) view.container.appendChild(tab);
    view.unmount();
    popout.frame.remove();
    restore();
  }
});

test("without atomic moves a popped-out tab adopts the floating frame instead of leaving it in the opener", async () => {
  const restore = stubFallbackBrowser();
  const popout = appendPopout();
  interactiveFetch();
  const view = render(
    <SnapshotWorkspace>
      <SnapshotSession sessionRef="local:s">{rowView("local:s", item)}</SnapshotSession>
      <DocTab />
    </SnapshotWorkspace>,
  );
  let tab: HTMLElement | undefined;
  try {
    const frame = await inlineFrame(view);
    expect(view.container.contains(frame)).toBe(true);
    fireEvent.click(view.container.querySelector("[data-open-shell] button")!);
    await waitFor(() => expect(docs()).toHaveLength(1));
    const adopted = screen.getByTestId("doc-tab");
    tab = adopted;
    // The desktop fallback floats the frame over the tab's slot instead.
    expect(adopted.contains(frame)).toBe(false);
    act(() => {
      popout.doc.body.append(adopted);
      chromeStore.getState().setPaneDocumentsFor([docs()[0]!.id], popout.doc);
    });
    // A popover in the opener cannot cover a tab in a second window, so the
    // frame is adopted into the window rather than left behind.
    await waitFor(() => expect(popout.doc.contains(frame)).toBe(true));
    expect(frame.ownerDocument).toBe(popout.doc);
    expect(frame.isConnected).toBe(true);
    act(() => workspaceStore.getState().closePane(docs()[0]!.id));
    await waitFor(() => expect(view.container.contains(frame)).toBe(true));
    expect(frame.ownerDocument).toBe(document);
    expect(popout.doc.querySelector("iframe")).toBeNull();
  } finally {
    if (tab) view.container.appendChild(tab);
    view.unmount();
    popout.frame.remove();
    restore();
  }
});

test("closing the tab while its opener is scrolled away keeps the live app", async () => {
  const restore = stubAtomicMoves();
  try {
    const fetch = interactiveFetch();
    const view = render(rowTree(item));
    const frame = await openTab(view);
    // The transcript recycles the opener's row while the document tab is open.
    view.rerender(rowTree());
    expect(screen.getByTestId("doc-tab").contains(frame)).toBe(true);
    act(() => workspaceStore.getState().closePane(docs()[0]!.id));
    // Closing the tab with no row to return to must keep the app alive for it.
    expect(frame.isConnected).toBe(true);
    view.rerender(rowTree(item));
    await waitFor(() => expect(screen.getByTestId("port").contains(frame)).toBe(true));
    expect(view.container.querySelector("iframe")).toBe(frame);
    expect(fetch).toHaveBeenCalledOnce();
  } finally {
    restore();
  }
});

test("collapsing and reopening the row keeps the running app in its slot", async () => {
  const fetch = interactiveFetch();
  const view = render(localTree());
  const before = await inlineFrame(view);
  const originalWindow = before.contentWindow!;
  fireEvent.click(screen.getByRole("button", { expanded: true }));
  fireEvent.click(screen.getByRole("button", { expanded: false }));
  await waitFor(() => expect(screen.getByTestId("port").contains(before)).toBe(true));
  // Reparenting the frame drops its browsing context; jsdom throws reading the dead window.
  expect(before.contentWindow === originalWindow).toBe(true);
  expect(view.container.querySelector("iframe")).toBe(before);
  expect(fetch).toHaveBeenCalledOnce();
});

test("reopening the row retries a failed inline read in place", async () => {
  const fetch = vi
    .fn()
    .mockResolvedValueOnce(new Response(null, { status: 503 }))
    .mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } }));
  vi.stubGlobal("fetch", fetch);
  const view = render(localTree());
  await waitFor(() => expect(fetch).toHaveBeenCalledOnce());
  await act(async () => {});
  fireEvent.click(screen.getByRole("button", { expanded: true }));
  fireEvent.click(screen.getByRole("button", { expanded: false }));
  const frame = await inlineFrame(view);
  expect(screen.getByTestId("port").contains(frame)).toBe(true);
  expect(fetch).toHaveBeenCalledTimes(2);
});

test("a confirmed delete closes an open snapshot after its origin pane is gone", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } })),
  );
  const childPane = "pane_child_test";
  const params: SnapshotParams = {
    kind: "snapshot",
    session: "local:child",
    owner: "local:child",
    displayID: id,
    path: "report.html",
  };
  workspaceStore.setState({
    panes: [
      { id: sourcePane, type: "session", params: { ref: "local:parent" }, slot: "main" },
      { id: childPane, type: "session", params: { ref: "local:child" }, slot: "secondary" },
    ],
    focusedPaneId: childPane,
  });
  const view = render(
    <SnapshotWorkspace>
      <SnapshotSession sessionRef="local:child">
        <div data-testid="conversation" />
      </SnapshotSession>
      <DocTab />
    </SnapshotWorkspace>,
  );
  act(() => openSnapshotBeside(params, childPane));
  expect(docs()).toHaveLength(1);
  const frame = await waitFor(() => {
    const preview = view.container.querySelector("iframe");
    if (!preview) throw new Error("Waiting for the viewer");
    return preview;
  });
  // Closing the origin pane leaves the document and its loaded frame running.
  act(() => workspaceStore.getState().closePane(childPane));
  expect(docs()).toHaveLength(1);
  expect(frame.isConnected).toBe(true);
  // The origin conversation, and its retirement watcher, unmounts with its pane.
  view.rerender(
    <SnapshotWorkspace>
      <div data-testid="conversation" />
      <DocTab />
    </SnapshotWorkspace>,
  );
  act(() => closePanesForDeletedSessions(["child"]));
  // A real delete must close the document too, even with no watcher left.
  expect(docs()).toHaveLength(0);
  expect(frame.isConnected).toBe(false);
});

test("a pending return is released when its conversation unmounts", async () => {
  const restore = stubAtomicMoves();
  try {
    const fetch = interactiveFetch();
    const view = render(rowTree(item));
    const frame = await openTab(view);
    // The row recycles, then the tab closes with no row to return to.
    view.rerender(rowTree());
    act(() => workspaceStore.getState().closePane(docs()[0]!.id));
    expect(frame.isConnected).toBe(true);
    // The conversation itself goes away: its pending frame must not leak.
    view.rerender(rowTree(undefined, false));
    expect(frame.isConnected).toBe(false);
    expect(view.container.querySelector("iframe")).toBeNull();
    expect(fetch).toHaveBeenCalledOnce();
  } finally {
    restore();
  }
});

test("a delayed row remount reclaims the pending frame without stealing focus", async () => {
  const restore = stubAtomicMoves();
  try {
    const fetch = interactiveFetch();
    const view = render(rowTree(item));
    const frame = await openTab(view);
    view.rerender(rowTree());
    act(() => workspaceStore.getState().closePane(docs()[0]!.id));
    expect(frame.isConnected).toBe(true);
    const away = screen.getByTestId("away");
    away.focus();
    view.rerender(rowTree(item));
    await waitFor(() => expect(screen.getByTestId("port").contains(frame)).toBe(true));
    expect(document.activeElement).toBe(away);
    expect(document.activeElement).not.toBe(view.container.querySelector("[data-open-shell] button"));
    expect(fetch).toHaveBeenCalledOnce();
  } finally {
    restore();
  }
});

test("a recycled inline frame with no document tab is released", async () => {
  const fetch = interactiveFetch();
  const view = render(rowTree(item));
  const frame = await inlineFrame(view);
  expect(docs()).toHaveLength(0);
  view.rerender(rowTree());
  expect(frame.isConnected).toBe(false);
  expect(view.container.querySelector("iframe")).toBeNull();
  expect(fetch).toHaveBeenCalledOnce();
});

test("deleting a session closes its snapshot but not an ordinary document", () => {
  const snapshot: SnapshotParams = {
    kind: "snapshot",
    session: "local:child",
    owner: "local:child",
    displayID: id,
    path: "report.html",
  };
  workspaceStore.setState({
    panes: [
      { id: sourcePane, type: "session", params: { ref: "local:parent" }, slot: "main" },
      { id: "pane_snapshot", type: "doc", params: snapshot, slot: "secondary" },
      {
        id: "pane_file",
        type: "doc",
        params: { kind: "file", session: "local:child", path: "notes.md" },
        slot: "secondary",
      },
      {
        id: "pane_survivor",
        type: "doc",
        params: { ...snapshot, session: "local:other", owner: "local:other" },
        slot: "secondary",
      },
    ],
    focusedPaneId: "pane_snapshot",
  });
  closePanesForDeletedSessions(["child"]);
  expect(workspaceStore.getState().panes.map((pane) => pane.id)).toEqual([sourcePane, "pane_file", "pane_survivor"]);
});
