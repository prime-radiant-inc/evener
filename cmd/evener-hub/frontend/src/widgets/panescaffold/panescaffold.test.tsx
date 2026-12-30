import { render, screen } from "@testing-library/react";
import { beforeEach, expect, test } from "vitest";
import { chromeStore, resetChromeStoreForTests } from "../../shell/chromeStore";
import { requestPaneFocus, resetWorkspaceStoreForTests } from "../../shell/workspace";
import { PaneScaffold } from "./index";

beforeEach(() => {
  resetWorkspaceStoreForTests();
  resetChromeStoreForTests();
});

// A replacement under the same pane id runs the outgoing scaffold's teardown
// too. If that teardown is passive it lands after the replacement's own
// publication and erases it, leaving shell observers on the wrong document
// until something else renders.
test("a replacement scaffold under the same pane id keeps its document", () => {
  const { rerender, unmount } = render(
    <PaneScaffold paneId="pane_replaced" title="First">
      first
    </PaneScaffold>,
  );
  expect(chromeStore.getState().paneDocuments.get("pane_replaced")).toBe(document);
  rerender(
    <PaneScaffold key="second" paneId="pane_replaced" title="Second">
      second
    </PaneScaffold>,
  );
  expect(chromeStore.getState().paneDocuments.get("pane_replaced")).toBe(document);
  unmount();
  expect(chromeStore.getState().paneDocuments.has("pane_replaced")).toBe(false);
});

test("renders the title as a heading", () => {
  render(<PaneScaffold title="Sessions">content</PaneScaffold>);
  expect(screen.getByRole("heading", { name: "Sessions" })).toBeTruthy();
});

test("renders children inside the scrollable body", () => {
  render(<PaneScaffold title="Sessions">the body content</PaneScaffold>);
  expect(screen.getByText("the body content")).toBeTruthy();
});

test("makes the content region focusable and consumes a toggle-open focus marker once", () => {
  requestPaneFocus("pane_sessionDetails_1");
  const previousFocus = document.createElement("button");
  document.body.append(previousFocus);
  previousFocus.focus();
  const { rerender, container } = render(
    <PaneScaffold title="Details" paneId="pane_sessionDetails_1" focused scaffoldMarker="session-panel:details:ref_a">
      content
    </PaneScaffold>,
  );

  const body = container.querySelector<HTMLElement>("[data-pane-scaffold]");
  expect(body).not.toBeNull();
  expect(body?.tabIndex).toBe(-1);
  expect(document.activeElement).toBe(body);

  previousFocus.focus();
  rerender(
    <PaneScaffold title="Details" paneId="pane_sessionDetails_1" focused scaffoldMarker="session-panel:details:ref_a">
      content
    </PaneScaffold>,
  );
  expect(document.activeElement).toBe(previousFocus);
  // A raw DOM node appended straight to document.body, outside any React
  // tree - cleanup() only unmounts React roots, so this would otherwise
  // outlive the test and false-positive a later test's own plain
  // getByRole("button")/queryByRole("button") query against the document.
  previousFocus.remove();
});

test.each([true, false])("requested focus stays in this pane when its footer editor exists: %s", (hasEditor) => {
  requestPaneFocus("source");
  const pane = (focused: boolean) => (
    <>
      <textarea aria-label="Other pane editor" />
      <PaneScaffold
        title="Source"
        paneId="source"
        focused={focused}
        focusSelector="textarea"
        scaffoldMarker="source"
        footer={hasEditor ? <textarea aria-label="Source editor" /> : undefined}
      >
        content
      </PaneScaffold>
    </>
  );
  const { container, rerender } = render(pane(true));
  const body = container.querySelector<HTMLElement>('[data-pane-scaffold="source"]');
  const target = hasEditor ? screen.getByRole("textbox", { name: "Source editor" }) : body;
  expect(document.activeElement).toBe(target);

  const other = screen.getByRole("textbox", { name: "Other pane editor" });
  other.focus();
  rerender(pane(false));
  rerender(pane(true));
  expect(document.activeElement).toBe(other);
});

test("does not focus after a scaffold mounts inactive or on an ordinary remount", () => {
  requestPaneFocus("pane_sessionDetails_1");
  const { rerender, unmount, container } = render(
    <PaneScaffold title="Details" paneId="pane_sessionDetails_1" focused={false}>
      content
    </PaneScaffold>,
  );
  const body = container.querySelector<HTMLElement>(".body");
  expect(document.activeElement).not.toBe(body);

  rerender(
    <PaneScaffold title="Details" paneId="pane_sessionDetails_1" focused>
      content
    </PaneScaffold>,
  );
  expect(document.activeElement).not.toBe(container.querySelector<HTMLElement>(".body"));
  unmount();

  const remounted = render(
    <PaneScaffold title="Details" paneId="pane_sessionDetails_1" focused>
      content
    </PaneScaffold>,
  );
  expect(document.activeElement).not.toBe(remounted.container.querySelector<HTMLElement>(".body"));
});

test("renders no cadence slot when the cadence prop is omitted", () => {
  const { container } = render(<PaneScaffold title="Sessions">content</PaneScaffold>);
  expect(container.querySelector('[data-testid="pane-cadence-slot"]')).toBeNull();
});

test("renders the cadence slot when provided", () => {
  render(
    <PaneScaffold title="Sessions" cadence={<span data-testid="my-cadence" />}>
      content
    </PaneScaffold>,
  );
  expect(screen.getByTestId("my-cadence")).toBeTruthy();
});

test("renders no actions cluster when the actions prop is omitted", () => {
  const { container } = render(<PaneScaffold title="Sessions">content</PaneScaffold>);
  expect(container.querySelector('[data-testid="pane-actions"]')).toBeNull();
});

test("renders no header row when title, cadence, and actions are all omitted", () => {
  const { container } = render(<PaneScaffold scaffoldMarker="headless">content</PaneScaffold>);
  const pane = container.firstElementChild;
  const body = container.querySelector('[data-pane-scaffold="headless"]');
  expect(pane?.firstElementChild).toBe(body);
  expect(pane?.hasAttribute("data-has-header")).toBe(false);
});

test("renders the actions cluster when provided", () => {
  render(
    <PaneScaffold
      title="Sessions"
      actions={
        <button type="button" data-testid="my-action">
          Go
        </button>
      }
    >
      content
    </PaneScaffold>,
  );
  expect(screen.getByTestId("my-action")).toBeTruthy();
});

test("renders no footer when the footer prop is omitted", () => {
  const { container } = render(<PaneScaffold title="Sessions">content</PaneScaffold>);
  expect(container.querySelector('[data-testid="pane-footer"]')).toBeNull();
});

test("renders the footer when provided", () => {
  render(
    <PaneScaffold title="Sessions" footer={<span data-testid="my-footer" />}>
      content
    </PaneScaffold>,
  );
  expect(screen.getByTestId("my-footer")).toBeTruthy();
});

test("renders a flush edge footer after the padded footer", () => {
  const { container, rerender } = render(
    <PaneScaffold
      title="Sessions"
      scaffoldMarker="session:local:test"
      footer={<span data-testid="my-footer" />}
      edgeFooter={<span data-testid="my-edge-footer" />}
    >
      content
    </PaneScaffold>,
  );

  const body = container.querySelector('[data-pane-scaffold="session:local:test"]');
  const pane = body?.closest("[data-pane-scaffold-root]");
  const footer = screen.getByTestId("pane-footer");
  const edgeFooter = screen.getByTestId("pane-edge-footer");
  expect.soft(pane?.getAttribute("data-pane-scaffold-root")).toBe(body?.getAttribute("data-pane-scaffold"));
  expect.soft(pane?.hasAttribute("data-has-header")).toBe(true);
  expect.soft(pane?.hasAttribute("data-has-edge-footer")).toBe(true);
  expect(body?.getAttribute("data-has-edge-footer")).toBe("true");
  expect(footer.contains(edgeFooter)).toBe(false);
  expect(footer.compareDocumentPosition(edgeFooter) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

  rerender(
    <PaneScaffold title="Sessions" scaffoldMarker="session:local:test" footer={<span data-testid="my-footer" />}>
      content
    </PaneScaffold>,
  );
  expect(
    container.querySelector('[data-pane-scaffold="session:local:test"]')?.getAttribute("data-has-edge-footer"),
  ).toBeNull();
  expect(pane?.hasAttribute("data-has-edge-footer")).toBe(false);
});

test("renders title, cadence, actions and children in that document order", () => {
  const { container } = render(
    <PaneScaffold
      title="Sessions"
      cadence={<span data-testid="my-cadence" />}
      actions={
        <button type="button" data-testid="my-action">
          Go
        </button>
      }
    >
      content
    </PaneScaffold>,
  );
  const positions = ["Sessions", "my-cadence", "my-action"].map((needle) => container.innerHTML.indexOf(needle));
  expect(positions[0]).toBeLessThan(positions[1]!);
  expect(positions[1]).toBeLessThan(positions[2]!);
});

// jsdom performs no real layout, so title truncation (text-overflow: ellipsis)
// and body scrolling (overflow-y: auto) can't be observed by measuring boxes
// or scroll positions in a test - see also virtuallist.test.tsx, which hits
// the same jsdom limitation for a different reason. Instead this reads the
// CSS module's own source, the same way button.test.tsx verifies its
// :focus-visible rule this way.
// The footer used to carry a .footer:has([data-ask-response-dock]) special
// case while AskDock lived in it; the dock is the transcript's trailing row
// now (Session.tsx -> TranscriptBody's trailingRow), so the footer is back
// to the one fixed-slot contract every pane shares.
// The composer's bottom safe-area accommodation lives where it docks - this
// footer - not on StackHost's container (StackHost.module.css's .host
// comment): the footer's own chrome fills the home-indicator band while its
// padding keeps the composer controls above it. env() is 0 on desktop, so
// the padding resolves to plain --space-3 there.
// Footer-less panes (welcome, settings, spawn, doc) had their end-of-scroll
// content covered by StackHost's blanket host padding; with that gone (the
// composer owns its own dock), the body's scroll padding carries the inset
// so the last content still clears the home indicator.
//
// That inset belongs to the pane's bottom edge. Any slot below the body (the
// session pane's composer footer, or a flush edgeFooter alone) hands the edge
// to that surface, so the inset there would be a dead band
// between the last row and the surface. The step is a property on .body so the
// phone block can change it at (0,1,0); a .body:last-child override there would
// be (0,2,0) and beat .bodyNoScroll, padding the cascade's flush columns.
// Every step composes the shared --dock-clearance token.
// The chrome-store title channel (2026-07-30-mobile-session-layout-design.md,
// decision 2): PaneScaffold always publishes its title, host-agnostically -
// StackHost renders it in the mobile top bar, DockHost never reads it.
test("publishes its title to the chrome store on mount", async () => {
  const { resetChromeStoreForTests, chromeStore } = await import("../../shell/chromeStore");
  resetChromeStoreForTests();
  render(<PaneScaffold title="Sessions">content</PaneScaffold>);
  expect(chromeStore.getState().paneTitle).toBe("Sessions");
});

test("publishes mobileTitle in preference to title when both are given", async () => {
  const { resetChromeStoreForTests, chromeStore } = await import("../../shell/chromeStore");
  resetChromeStoreForTests();
  render(
    <PaneScaffold title="A very long desktop title" mobileTitle="Short">
      content
    </PaneScaffold>,
  );
  expect(chromeStore.getState().paneTitle).toBe("Short");
});

test("republishes when the title prop changes", async () => {
  const { resetChromeStoreForTests, chromeStore } = await import("../../shell/chromeStore");
  resetChromeStoreForTests();
  const { rerender } = render(<PaneScaffold title="Before">content</PaneScaffold>);
  rerender(<PaneScaffold title="After">content</PaneScaffold>);
  expect(chromeStore.getState().paneTitle).toBe("After");
});

test("clears the chrome store title on unmount", async () => {
  const { resetChromeStoreForTests, chromeStore } = await import("../../shell/chromeStore");
  resetChromeStoreForTests();
  const { unmount } = render(<PaneScaffold title="Sessions">content</PaneScaffold>);
  unmount();
  expect(chromeStore.getState().paneTitle).toBeNull();
});

// Approved editorial-instrument spec (2026-09-09): page headings are not bands.

test.each([
  ["reperl", "sfo", "reperl@sfo"],
  ["ledger", undefined, "ledger"],
  [undefined, "sfo", "sfo"],
])("labels project %s and host %s", (projectName, host, label) => {
  render(
    <PaneScaffold title="Session" projectName={projectName} host={host}>
      content
    </PaneScaffold>,
  );
  expect(screen.getByText(label ?? "")).toBeTruthy();
});
