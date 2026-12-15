import { hydrateThread, type ItemModel, type TurnModel } from "@evener/appwire-client";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import type { SnapshotParams } from "../../../doc/openDoc";
import { ToolCallItem } from "../ToolCallItem";
import { toolRendererFor } from "../toolRenderers";
import "./index";
import { StubResizeObserver } from "../../../../resizeObserverTestUtils";
import { useIsMobile } from "../../../../shell/useIsMobile";
import { activityDetailsThread } from "../../../../stores/sessionActivityTestUtils";
import { SnapshotPane } from "./displayHtml";
import { SnapshotWorkspace } from "./SnapshotWorkspace";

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
afterEach(() => vi.unstubAllGlobals());

const turn: TurnModel = { id: "t", status: "completed", items: [item] };
// Clear re-points the serving session behind the stable ref; hydrateThread
// stamps imageSessionId verbatim and ConversationBody hands it to the workspace.
const hydratedServing = (sessionId: string) =>
  hydrateThread(activityDetailsThread("remote:work", { id: sessionId, sessionId }), "remote:work", 1000).imageSessionId;
const clearedItem: ItemModel = { ...item, id: "i2", raw: { version: 1, display_id: "b".repeat(64) } };
const ownerTree = (serving: string | undefined, row?: ItemModel) => (
  <SnapshotWorkspace sessionRef="remote:work" serving={serving}>
    <div data-testid="conversation" />
    {row && <ToolCallItem item={row} turn={turn} live={false} sessionRef="remote:work" />}
  </SnapshotWorkspace>
);
const workspaceTree = (serving?: string) => ownerTree(serving, item);
const inertSource = (resolved: string) => new Response(`source:${resolved}`);
const displayUrl = (resolved: string) => `/api/html-displays/${encodeURIComponent(resolved)}/${id}`;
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

test("expansion preserves the selected source across new revisions, row recycling and viewport changes", async () => {
  const old = "<script>first()</script>";
  const newer = "<div>second</div>";
  const fetch = vi.fn().mockResolvedValueOnce(new Response(old)).mockResolvedValueOnce(new Response(newer));
  vi.stubGlobal("fetch", fetch);
  const Body = toolRendererFor("display_html").body!;
  const next = { ...item, id: "next", raw: { version: 1, display_id: "b".repeat(64) } };
  const tree = (first: boolean, second: boolean) => (
    <SnapshotWorkspace>
      <div style={{ overflowY: "auto" }} data-testid="port">
        {first && <Body item={item} sessionRef="remote:s" live={false} />}
        {second && <Body item={next} sessionRef="remote:s" live={false} />}
      </div>
    </SnapshotWorkspace>
  );
  const view = render(tree(true, false));
  const source = await screen.findByText(old);
  const port = screen.getByTestId("port");
  port.scrollTop = 76;
  const trigger = within(port).getAllByRole("button")[1]!;
  trigger.focus();
  fireEvent.click(trigger);
  const pane = screen.getByRole("complementary");
  expect(pane.contains(source)).toBe(true);
  expect(within(pane).getByRole("button")).toBe(document.activeElement);
  view.rerender(tree(false, true));
  expect(await screen.findByText(newer)).toBeTruthy();
  expect(pane.contains(source)).toBe(true);
  vi.mocked(useIsMobile).mockReturnValue(true);
  view.rerender(tree(true, true));
  const dialog = await screen.findByRole("dialog");
  expect(dialog.contains(source)).toBe(true);
  port.scrollTop = 400;
  fireEvent.keyDown(dialog, { key: "Escape" });
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(port.contains(source)).toBe(true);
  expect(within(port).getAllByRole("button")[1]).toBe(document.activeElement);
  expect(port.scrollTop).toBe(76);
  expect(fetch).toHaveBeenCalledTimes(2);
  vi.mocked(useIsMobile).mockReturnValue(false);
});

test.each([true, false])("an enabled response selects the trusted viewer with moveBefore=%s", async (supported) => {
  const prior = Object.getOwnPropertyDescriptor(Element.prototype, "moveBefore");
  Object.defineProperty(Element.prototype, "moveBefore", {
    configurable: true,
    value: supported ? vi.fn() : undefined,
  });
  try {
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValue(new Response("<p>ignored source</p>", { headers: { "X-Evener-HTML-Interactive": "1" } })),
    );
    const Body = toolRendererFor("display_html").body!;
    const view = render(<Body item={item} sessionRef="remote:s" live={false} />);
    await waitFor(() =>
      expect(view.container.querySelector("iframe")?.getAttribute("src")).toBe(
        `/api/html-displays/remote%3As/${id}?viewer=1`,
      ),
    );
    expect(view.container.querySelector("pre")).toBeNull();
  } finally {
    if (prior) Object.defineProperty(Element.prototype, "moveBefore", prior);
    else Reflect.deleteProperty(Element.prototype, "moveBefore");
  }
});

test("expanding and returning without atomic moves keeps the same browsing context", async () => {
  const move = Object.getOwnPropertyDescriptor(Element.prototype, "moveBefore");
  const show = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "showPopover");
  Object.defineProperty(Element.prototype, "moveBefore", { configurable: true, value: undefined });
  const showPopover = vi.fn();
  Object.defineProperty(HTMLElement.prototype, "showPopover", { configurable: true, value: showPopover });
  vi.stubGlobal("ResizeObserver", StubResizeObserver);
  try {
    const fetch = vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } }));
    vi.stubGlobal("fetch", fetch);
    const Body = toolRendererFor("display_html").body!;
    const view = render(
      <SnapshotWorkspace>
        <Body item={item} sessionRef="local:s" live={false} />
      </SnapshotWorkspace>,
    );
    const frame = await waitFor(() => {
      const preview = view.container.querySelector("iframe");
      if (!preview?.contentWindow) throw new Error("Waiting for the viewer");
      return preview;
    });
    const original = frame.contentWindow;
    fireEvent.click(screen.getByRole("button", { expanded: true }));
    fireEvent.click(screen.getByRole("button", { name: new RegExp(id.slice(0, 12)) }));
    expect(showPopover).toHaveBeenCalledOnce();
    expect(frame.closest("[hidden]")).toBeNull();
    expect(frame.contentWindow).toBe(original);
    fireEvent.click(within(screen.getByRole("complementary")).getByRole("button"));
    expect(frame.closest("[hidden]")).toBeTruthy();
    expect(frame.contentWindow).toBe(original);
    expect(fetch).toHaveBeenCalledOnce();
  } finally {
    if (move) Object.defineProperty(Element.prototype, "moveBefore", move);
    else Reflect.deleteProperty(Element.prototype, "moveBefore");
    if (show) Object.defineProperty(HTMLElement.prototype, "showPopover", show);
    else Reflect.deleteProperty(HTMLElement.prototype, "showPopover");
  }
});

test("a phone without atomic moves keeps the expanded app inside the dialog", async () => {
  vi.mocked(useIsMobile).mockReturnValue(true);
  const move = Object.getOwnPropertyDescriptor(Element.prototype, "moveBefore");
  const show = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "showPopover");
  Object.defineProperty(Element.prototype, "moveBefore", { configurable: true, value: undefined });
  const showPopover = vi.fn();
  Object.defineProperty(HTMLElement.prototype, "showPopover", { configurable: true, value: showPopover });
  vi.stubGlobal("ResizeObserver", StubResizeObserver);
  try {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(new Response("", { headers: { "X-Evener-HTML-Interactive": "1" } })),
    );
    const Body = toolRendererFor("display_html").body!;
    const view = render(
      <SnapshotWorkspace>
        <div style={{ overflowY: "auto" }} data-testid="port">
          <Body item={item} sessionRef="local:s" live={false} />
        </div>
      </SnapshotWorkspace>,
    );
    await waitFor(() => expect(view.container.querySelector("iframe")).toBeTruthy());
    const trigger = within(screen.getByTestId("port")).getAllByRole("button")[1]!;
    trigger.focus();
    fireEvent.click(trigger);
    const dialog = screen.getByRole("dialog");
    expect(dialog.querySelector("iframe")).toBeTruthy();
    expect(dialog.contains(document.activeElement)).toBe(true);
    fireEvent.keyDown(dialog, { key: "Escape" });
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(trigger).toBe(document.activeElement);
  } finally {
    vi.mocked(useIsMobile).mockReturnValue(false);
    if (move) Object.defineProperty(Element.prototype, "moveBefore", move);
    else Reflect.deleteProperty(Element.prototype, "moveBefore");
    if (show) Object.defineProperty(HTMLElement.prototype, "showPopover", show);
    else Reflect.deleteProperty(HTMLElement.prototype, "showPopover");
  }
});

test("clearing the serving owner closes the predecessor's selected preview", async () => {
  const fetch = vi.fn().mockResolvedValueOnce(inertSource("remote:s3")).mockResolvedValue(inertSource("remote:next"));
  vi.stubGlobal("fetch", fetch);
  const view = render(ownerTree(hydratedServing("remote:s3"), item));
  const conversation = screen.getByTestId("conversation");
  const source = await screen.findByText("source:remote:s3");
  fireEvent.click(screen.getByRole("button", { name: new RegExp(id.slice(0, 12)) }));
  expect(screen.getByRole("complementary").contains(source)).toBe(true);
  view.rerender(ownerTree(hydratedServing("remote:next"), clearedItem));
  await screen.findByText("source:remote:next");
  await waitFor(() => expect(screen.queryByRole("complementary")).toBeNull());
  expect(screen.queryByText("source:remote:s3")).toBeNull();
  expect(conversation.isConnected).toBe(true);
  expect(fetch).toHaveBeenCalledTimes(2);
});

test("clearing the serving owner releases the predecessor's parked preview", async () => {
  const prior = Object.getOwnPropertyDescriptor(Element.prototype, "moveBefore");
  Object.defineProperty(Element.prototype, "moveBefore", {
    configurable: true,
    value: function moveBefore(this: Element, node: Node, child: Node | null) {
      return child ? this.insertBefore(node, child) : this.appendChild(node);
    },
  });
  try {
    const fetch = vi.fn().mockResolvedValueOnce(inertSource("remote:s3"));
    vi.stubGlobal("fetch", fetch);
    const view = render(ownerTree(hydratedServing("remote:s3"), item));
    const source = await screen.findByText("source:remote:s3");
    const conversation = screen.getByTestId("conversation");
    fireEvent.click(screen.getByRole("button", { name: new RegExp(id.slice(0, 12)) }));
    // The virtualized row is dropped while the same owner still serves it.
    view.rerender(ownerTree(hydratedServing("remote:s3")));
    fireEvent.click(within(screen.getByRole("complementary")).getByRole("button"));
    expect(source.closest("div[hidden]")).toBeTruthy();
    // Clear hands the workspace to a new owner that renders no display row.
    view.rerender(ownerTree(hydratedServing("remote:next")));
    expect(screen.queryByText("source:remote:s3")).toBeNull();
    expect(conversation.isConnected).toBe(true);
    expect(fetch).toHaveBeenCalledTimes(1);
  } finally {
    if (prior) Object.defineProperty(Element.prototype, "moveBefore", prior);
    else Reflect.deleteProperty(Element.prototype, "moveBefore");
  }
});
