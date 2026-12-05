import type { ItemModel } from "@evener/appwire-client";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import { toolRendererFor } from "../toolRenderers";
import "./index";
import { useIsMobile } from "../../../../shell/useIsMobile";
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

test("only an enabled response and a state-preserving browser select the trusted viewer", async () => {
  const prior = Object.getOwnPropertyDescriptor(Element.prototype, "moveBefore");
  Object.defineProperty(Element.prototype, "moveBefore", { configurable: true, value: vi.fn() });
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
