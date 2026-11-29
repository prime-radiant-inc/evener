import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useRef, useState } from "react";
import { afterEach, expect, test, vi } from "vitest";
import { StubResizeObserver } from "../../resizeObserverTestUtils";
import { Button, Dialog, Menu } from "../../widgets";
import { connectIPhoneHost } from "../iPhoneHost";
import { IPhoneSessionHeader } from "./IPhoneSessionHeader";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function HeaderHarness({
  edgeToolbar = true,
  onAction = () => {},
}: {
  edgeToolbar?: boolean;
  onAction?: (action: "back" | "sessions" | "search" | "overview") => void;
}) {
  const barRef = useRef<HTMLDivElement>(null);
  const [modalOpen, setModalOpen] = useState(false);
  const [listboxOpen, setListboxOpen] = useState(false);
  const [inertModalOpen, setInertModalOpen] = useState(false);

  return (
    <div>
      <div ref={barRef} data-testid="session-bar" />
      <IPhoneSessionHeader
        bar={barRef}
        id="pane-1"
        sessionRef="local:s1"
        title="Session 1"
        leading="sessions"
        needsYou={0}
        collapsed={false}
        edgeToolbar={edgeToolbar}
        split={false}
        onAction={onAction}
      />
      <Menu
        trigger="Session actions"
        items={[
          {
            id: "rename",
            label: "Rename",
            onSelect: () => setModalOpen(true),
          },
        ]}
      />
      <Button onClick={() => setListboxOpen((prev) => !prev)}>Toggle listbox</Button>
      {listboxOpen && (
        <div role="listbox" aria-label="Completions">
          <div role="option" tabIndex={-1} aria-selected={true}>
            Option A
          </div>
        </div>
      )}
      <Button onClick={() => setInertModalOpen((prev) => !prev)}>Toggle inert modal</Button>
      {inertModalOpen && (
        <div inert>
          <div role="dialog" aria-modal="true" aria-label="Inert background modal" />
        </div>
      )}
      <Button onClick={() => setModalOpen(true)}>Open modal</Button>
      <Dialog open={modalOpen} onClose={() => setModalOpen(false)} title="Rename session" motion="none">
        <div>Modal body</div>
      </Dialog>
    </div>
  );
}

test("keeps native sessionHeader mounted across non-modal menus and listboxes and clears only on active modals", async () => {
  const user = userEvent.setup();
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1 EvenerSessionHeader/1");
  vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockReturnValue(56);
  const messages: Array<{ type: string; header?: { id: string } | null }> = [];
  vi.stubGlobal("ReactNativeWebView", {
    postMessage: (json: string) => {
      messages.push(JSON.parse(json));
    },
  });
  vi.stubGlobal("ResizeObserver", StubResizeObserver);

  render(<HeaderHarness />);

  const headerPayloads = () => messages.filter((m) => m.type === "sessionHeader").map((m) => m.header);
  await waitFor(() => expect(headerPayloads().at(-1)).toMatchObject({ id: "pane-1" }));
  expect(headerPayloads()).not.toContain(null);

  // Opening a non-modal [role="menu"] (which mounts a [data-focus-layer] portal) must not clear sessionHeader,
  // and tapping Overview or Sessions on the native side toolbar must dismiss the menu before forwarding the action.
  const onAction = vi.fn();
  cleanup();
  messages.length = 0;
  render(<HeaderHarness edgeToolbar={true} onAction={onAction} />);
  await waitFor(() => expect(headerPayloads().at(-1)).toMatchObject({ id: "pane-1" }));
  await user.click(screen.getByRole("button", { name: "Session actions" }));
  expect(await screen.findByRole("menu")).toBeTruthy();
  expect(headerPayloads()).not.toContain(null);
  const syntheticSpuriousEvents: string[] = [];
  const recordClick = () => syntheticSpuriousEvents.push("click");
  const recordPointerDown = () => syntheticSpuriousEvents.push("pointerdown");
  document.body.addEventListener("click", recordClick);
  document.body.addEventListener("pointerdown", recordPointerDown);
  try {
    act(() => {
      window.dispatchEvent(
        new MessageEvent("message", {
          data: JSON.stringify({ type: "headerAction", id: "pane-1", action: "overview" }),
        }),
      );
    });
  } finally {
    document.body.removeEventListener("click", recordClick);
    document.body.removeEventListener("pointerdown", recordPointerDown);
  }
  await waitFor(() => expect(screen.queryByRole("menu")).toBeNull());
  expect(onAction).toHaveBeenCalledWith("overview");
  expect(syntheticSpuriousEvents).toEqual([]);

  await user.click(screen.getByRole("button", { name: "Session actions" }));
  expect(await screen.findByRole("menu")).toBeTruthy();
  act(() => {
    window.dispatchEvent(
      new MessageEvent("message", {
        data: JSON.stringify({ type: "headerAction", id: "pane-1", action: "sessions" }),
      }),
    );
  });
  await waitFor(() => expect(screen.queryByRole("menu")).toBeNull());
  expect(onAction).toHaveBeenCalledWith("sessions");

  await user.click(screen.getByRole("button", { name: "Session actions" }));
  expect(await screen.findByRole("menu")).toBeTruthy();
  act(() => {
    window.dispatchEvent(
      new MessageEvent("message", {
        data: JSON.stringify({ type: "headerAction", id: "pane-1", action: "search" }),
      }),
    );
  });
  await waitFor(() => expect(screen.queryByRole("menu")).toBeNull());
  expect(onAction).toHaveBeenCalledWith("search");

  // Opening a non-modal [role="listbox"] popup must not clear sessionHeader either.
  await user.click(screen.getByRole("button", { name: "Toggle listbox" }));
  expect(await screen.findByRole("listbox", { name: "Completions" })).toBeTruthy();
  expect(headerPayloads()).not.toContain(null);
  await user.click(screen.getByRole("button", { name: "Toggle listbox" }));
  await waitFor(() => expect(screen.queryByRole("listbox", { name: "Completions" })).toBeNull());

  // An inert background [aria-modal="true"] must not clear sessionHeader.
  await user.click(screen.getByRole("button", { name: "Toggle inert modal" }));
  expect(headerPayloads()).not.toContain(null);

  // Opening an active [aria-modal="true"] dialog DOES clear sessionHeader, and closing restores it.
  await user.click(screen.getByRole("button", { name: "Open modal" }));
  expect(await screen.findByRole("dialog", { name: "Rename session" })).toBeTruthy();
  await waitFor(() => expect(headerPayloads().at(-1)).toBeNull());

  await user.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Rename session" })).toBeNull());
  await waitFor(() => expect(headerPayloads().at(-1)).toMatchObject({ id: "pane-1" }));
});

test("hides the in-content native sessionHeader (edgeToolbar=false) while a non-modal menu is open and restores it on close", async () => {
  const user = userEvent.setup();
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1 EvenerSessionHeader/1");
  vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockReturnValue(56);
  const messages: Array<{ type: string; header?: { id: string } | null }> = [];
  vi.stubGlobal("ReactNativeWebView", {
    postMessage: (json: string) => {
      messages.push(JSON.parse(json));
    },
  });
  vi.stubGlobal("ResizeObserver", StubResizeObserver);

  render(<HeaderHarness edgeToolbar={false} />);

  const headerPayloads = () => messages.filter((m) => m.type === "sessionHeader").map((m) => m.header);
  await waitFor(() => expect(headerPayloads().at(-1)).toMatchObject({ id: "pane-1" }));

  // In-content top SessionHeader floats over the WebView, so opening a web Menu
  // must hide the native header so top menu items stay uncovered and tappable.
  await user.click(screen.getByRole("button", { name: "Session actions" }));
  expect(await screen.findByRole("menu")).toBeTruthy();
  await waitFor(() => expect(headerPayloads().at(-1)).toBeNull());

  await user.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByRole("menu")).toBeNull());
  await waitFor(() => expect(headerPayloads().at(-1)).toMatchObject({ id: "pane-1" }));
});

test("connectIPhoneHost and IPhoneSessionHeader share active-modal semantics for directly-inert modals", async () => {
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1 EvenerSessionHeader/1");
  const messages: Array<{ type: string; active?: boolean }> = [];
  vi.stubGlobal("ReactNativeWebView", {
    postMessage: (json: string) => {
      messages.push(JSON.parse(json));
    },
  });
  const disconnect = connectIPhoneHost(() => {});
  const modal = document.createElement("div");
  modal.setAttribute("aria-modal", "true");
  modal.setAttribute("inert", "");
  try {
    document.body.appendChild(modal);
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(messages.filter((m) => m.type === "covered")).toEqual([]);

    modal.removeAttribute("inert");
    await waitFor(() =>
      expect(messages.filter((m) => m.type === "covered").at(-1)).toEqual({ type: "covered", active: true }),
    );

    modal.setAttribute("inert", "");
    await waitFor(() =>
      expect(messages.filter((m) => m.type === "covered").at(-1)).toEqual({ type: "covered", active: false }),
    );
  } finally {
    modal.remove();
    disconnect?.();
  }
});
