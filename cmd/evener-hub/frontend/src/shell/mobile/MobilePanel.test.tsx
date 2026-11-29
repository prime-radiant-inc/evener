import { act, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { lazy } from "react";
import { afterAll, beforeAll, beforeEach, expect, test, vi } from "vitest";

import { readModuleCss } from "../../styles/cssBlock";
import dialogStyles from "../../widgets/dialog/dialog.module.css";

import { registerPaneForTests } from "../paneRegistry";
import { useHideRailCreateAction } from "../rail/railHeaderAction";
import { resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { MobilePanel } from "./MobilePanel";
import styles from "./MobilePanel.module.css";

// openPane("doc", ...) requires a registered pane type (openPane -> paneFor
// throws otherwise), so this file registers "doc" as a fixture - the same
// setup every sibling shell test (TreeDrawer.test.tsx, StackHost.test.tsx,
// DockHost.test.tsx) uses for the same reason.
function DocFixture() {
  return <div>doc</div>;
}

let restoreDocPane: () => void;

beforeAll(async () => {
  restoreDocPane = registerPaneForTests<{ ref: string }>({
    id: "doc",
    title: () => "Doc",
    component: lazy(() => Promise.resolve({ default: DocFixture })),
  });
});

afterAll(() => {
  restoreDocPane();
});

beforeEach(() => {
  resetWorkspaceStoreForTests();
});

function RailFixture() {
  const hideCreate = useHideRailCreateAction();
  return (
    <div data-testid="rail-fixture" data-hide-create={String(hideCreate)}>
      Rail
    </div>
  );
}

test("renders rail content when open", () => {
  render(<MobilePanel rail={<RailFixture />} open onClose={vi.fn()} />);
  expect(screen.getByTestId("rail-fixture")).toBeTruthy();
});

test("does not render an inline search box", () => {
  render(<MobilePanel rail={<RailFixture />} open onClose={vi.fn()} />);
  expect(screen.queryByRole("searchbox")).toBeNull();
});

test("makes the Sheet panel the mobile scroll owner", () => {
  render(<MobilePanel rail={<RailFixture />} open onClose={vi.fn()} />);
  const panel = screen.getByRole("dialog");

  expect(styles.singleScrollPanel).toBeTruthy();
  expect(panel.className.split(/\s+/)).toContain(styles.singleScrollPanel);
});

test("calls onClose when focusedPaneId changes while open", () => {
  workspaceStore.getState().openPane("doc", { ref: "ref_a" });
  const onClose = vi.fn();
  render(<MobilePanel rail={<RailFixture />} open onClose={onClose} />);
  expect(onClose).not.toHaveBeenCalled();
  // act() flushes the focus-change effect synchronously, the same idiom
  // TreeDrawer.test.tsx and StackHost.test.tsx use for a store mutation
  // issued after the component is already mounted.
  act(() => {
    workspaceStore.getState().openPane("doc", { ref: "ref_b" });
  });
  expect(onClose).toHaveBeenCalled();
});

test("renders leading Hide Sessions button before Sessions heading and Settings after it when edgeGutter is absent", async () => {
  const user = userEvent.setup();
  const onClose = vi.fn();
  render(<MobilePanel rail={<RailFixture />} open onClose={onClose} />);

  const dialog = screen.getByRole("dialog", { name: "Sessions" });
  const header = dialog.querySelector("header");
  expect(header).not.toBeNull();

  const hide = within(header!).getByRole("button", { name: "Hide Sessions" });
  const heading = within(header!).getByRole("heading", { level: 2, name: "Sessions" });
  const settings = within(header!).getByRole("button", { name: "Settings" });

  expect(hide.querySelector("svg")).not.toBeNull();
  expect(hide.compareDocumentPosition(heading) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  expect(heading.compareDocumentPosition(settings) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  expect(within(dialog).queryByRole("button", { name: "Close" })).toBeNull();

  await user.click(hide);
  expect(onClose).toHaveBeenCalledOnce();
});

test("places Hide Sessions at the trailing end after Settings when dismissPlacement is trailing", () => {
  render(<MobilePanel rail={<RailFixture />} open onClose={vi.fn()} dismissPlacement="trailing" />);

  const dialog = screen.getByRole("dialog", { name: "Sessions" });
  const header = dialog.querySelector("header");
  expect(header).not.toBeNull();

  const heading = within(header!).getByRole("heading", { level: 2, name: "Sessions" });
  const settings = within(header!).getByRole("button", { name: "Settings" });
  const hide = within(header!).getByRole("button", { name: "Hide Sessions" });

  expect(heading.compareDocumentPosition(settings) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  expect(settings.compareDocumentPosition(hide) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  expect(within(dialog).queryByRole("button", { name: "Close" })).toBeNull();
});

test("renders rail-new-session inside Sheet footer outside scrollable body on non-gutter phone, suppresses rail create action, and navigates to /new on click", async () => {
  const user = userEvent.setup();
  const onClose = vi.fn();
  try {
    render(<MobilePanel rail={<RailFixture />} open onClose={onClose} />);

    const dialog = screen.getByRole("dialog", { name: "Sessions" });
    const body = dialog.querySelector(`.${dialogStyles.body}`);
    const footer = dialog.querySelector(`.${dialogStyles.footer}`);
    const createButton = within(dialog).getByTestId("rail-new-session");

    expect(body).not.toBeNull();
    expect(footer).not.toBeNull();
    expect(body?.contains(createButton)).toBe(false);
    expect(footer?.contains(createButton)).toBe(true);
    expect(body!.compareDocumentPosition(footer!) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    expect(screen.getByTestId("rail-fixture").getAttribute("data-hide-create")).toBe("true");

    await user.click(createButton);
    expect(onClose).toHaveBeenCalledOnce();
    expect(window.location.pathname).toBe("/new");
  } finally {
    window.history.pushState({}, "", "/");
  }
});

test("renders edgeGutter inside the modal dialog FocusScope and omits header/Close when compactHeader is set", () => {
  render(
    <MobilePanel
      rail={
        <div>
          <input type="search" aria-label="Filter sessions" />
          <RailFixture />
        </div>
      }
      open
      onClose={vi.fn()}
      compactHeader
      edgeGutter={
        <div role="toolbar" aria-label="Sessions actions" data-home-toolbar="right">
          <button type="button">New session</button>
          <button type="button">Settings</button>
          <button type="button" aria-pressed="true">
            Sessions
          </button>
        </div>
      }
    />,
  );
  const dialog = screen.getByRole("dialog", { name: "Sessions" });
  expect(within(dialog).queryByRole("button", { name: "Close" })).toBeNull();
  expect(dialog.querySelector("header")).toBeNull();
  expect(within(dialog).queryByTestId("rail-new-session")).toBeNull();
  const toolbar = within(dialog).getByRole("toolbar", { name: "Sessions actions" });
  expect(toolbar).toBeTruthy();
  // The slide transform lives on the inner reading surface beside the gutter so
  // fixed gutter buttons stay anchored to the viewport during enter/exit motion.
  const css = readModuleCss(import.meta.url, "MobilePanel.module.css");
  expect(css).toMatch(/\.singleScrollPanel\.gutterHost[^{]*\{[^}]*animation:\s*none;/);
  expect(css).toMatch(/\.drawerSurface\s*\{[^}]*composes:\s*slideLeft\b/);
  expect(css).toMatch(/\.drawerSurface\s*\{[^}]*min-height:\s*100%;/);
  expect(css).not.toMatch(/\.drawerSurface\s*\{[^}]*overflow:\s*hidden;/);
  expect(dialog.className.split(/\s+/)).toContain(styles.gutterHost);
  const surface = screen.getByTestId("rail-fixture").closest(`.${styles.drawerSurface}`);
  expect(surface).toBeTruthy();
  expect(toolbar.closest(`.${styles.drawerSurface}`)).toBeNull();
  // Compact header keeps initial focus on the dialog container rather than jumping into the filter input.
  expect(document.activeElement).toBe(dialog);
});

test("system edge toolbar with compactHeader handles newSession by closing and navigating to /new", () => {
  const ua = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1 EvenerSessionsToolbar/1");
  let toolbarId: string | undefined;
  vi.stubGlobal("ReactNativeWebView", {
    postMessage(json: string) {
      const message = JSON.parse(json);
      if (message.type === "sessionsToolbar" && message.mode === "list") toolbarId = message.id;
    },
  });
  const onClose = vi.fn();
  try {
    render(<MobilePanel rail={<RailFixture />} open onClose={onClose} toolbarEdge="system" compactHeader />);
    const dialog = screen.getByRole("dialog", { name: "Sessions" });
    expect(dialog.querySelector("header")).toBeNull();
    expect(within(dialog).queryByRole("button", { name: "Close" })).toBeNull();
    expect(within(dialog).queryByTestId("rail-new-session")).toBeNull();
    expect(toolbarId).toBeDefined();

    act(() => {
      window.dispatchEvent(
        new MessageEvent("message", {
          data: JSON.stringify({ type: "sessionsAction", id: toolbarId, action: "newSession" }),
        }),
      );
    });
    expect(onClose).toHaveBeenCalledOnce();
    expect(window.location.pathname).toBe("/new");
  } finally {
    window.history.pushState({}, "", "/");
    vi.unstubAllGlobals();
    ua.mockRestore();
  }
});
