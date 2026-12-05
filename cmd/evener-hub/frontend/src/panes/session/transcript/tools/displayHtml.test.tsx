import type { ItemModel } from "@evener/appwire-client";
import { render, screen } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import { toolRendererFor } from "../toolRenderers";
import "./index";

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
