import { cleanup, fireEvent, act as hookAct, render, renderHook, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { act, useState } from "react";
import { afterEach, expect, test, vi } from "vitest";
import { Chevron } from "../chevron";
import {
  beginDisclosureBaseline,
  isDisclosureOpen,
  resetDisclosureStoreForTests,
  setDisclosureOpen,
  toggleDisclosure,
} from "./disclosureStore";
import { Disclosure } from "./index";

// jsdom runs no animations, so A6's motion can only be asserted at the
// declaration level. Comments are stripped FIRST: a stylesheet grep that
// matches its own comment prose asserts nothing (this repo has that precedent).

// The fold-header row recipe (flex row, hover wash, focus ring, tap floor) is
// shared with DisclosureHeading; the assembly is what keeps it applying here.

afterEach(() => {
  cleanup();
  resetDisclosureStoreForTests();
});

function ControlledHarness({ disabled = false }: { disabled?: boolean }) {
  const [open, setOpen] = useState(false);
  return (
    <Disclosure open={open} onOpenChange={setOpen} summary="Customize & advanced" disabled={disabled}>
      <p>Advanced body</p>
    </Disclosure>
  );
}

test("starts collapsed by default; clicking the summary expands", () => {
  render(
    <Disclosure id="d1" summary="Head" data-testid="d">
      Body
    </Disclosure>,
  );
  expect(screen.queryByText("Body")).toBeNull();
  fireEvent.click(screen.getByText("Head"));
  expect(screen.getByText("Body")).toBeTruthy();
});

// The package tests createDisclosureStore directly. The web adapter must
// also re-render subscribers when the store changes.
test("the hook re-renders when the store changes", async () => {
  const { result } = renderHook(() => isDisclosureOpen("a", false));
  expect(result.current).toBe(false);

  await hookAct(async () => {
    setDisclosureOpen("a", true);
  });
  expect(result.current).toBe(true);

  await hookAct(async () => {
    toggleDisclosure("a", false);
  });
  expect(result.current).toBe(false);
});

test("open state survives remount because it lives in the store", () => {
  const { unmount } = render(
    <Disclosure id="keep" summary="Head">
      Body
    </Disclosure>,
  );
  fireEvent.click(screen.getByText("Head"));
  expect(screen.getByText("Body")).toBeTruthy();
  unmount();
  render(
    <Disclosure id="keep" summary="Head">
      Body
    </Disclosure>,
  );
  expect(screen.getByText("Body")).toBeTruthy(); // still open after remount
});

test("defaultOpen renders open when the store has no entry", () => {
  render(
    <Disclosure id="d2" summary="Head" defaultOpen>
      Body
    </Disclosure>,
  );
  expect(screen.getByText("Body")).toBeTruthy();
});

test("an expand-all baseline opens a store-backed disclosure, and one click closes it", () => {
  render(
    <Disclosure id={"scope\0row"} summary="Head" data-testid="d">
      Body
    </Disclosure>,
  );
  act(() => beginDisclosureBaseline("scope", ["row"], true));
  expect((screen.getByTestId("d") as HTMLDetailsElement).open).toBe(true);
  fireEvent.click(screen.getByText("Head"));
  expect((screen.getByTestId("d") as HTMLDetailsElement).open).toBe(false);
  expect(screen.queryByText("Body")).toBeNull();
});

test("ignoreBaseline keeps a disclosure on its default through expand-all while a reader's click still wins", () => {
  render(
    <Disclosure id={"scope\0row"} summary="Head" data-testid="d" ignoreBaseline>
      Body
    </Disclosure>,
  );
  act(() => beginDisclosureBaseline("scope", ["row"], true));
  expect((screen.getByTestId("d") as HTMLDetailsElement).open).toBe(false);
  fireEvent.click(screen.getByText("Head"));
  expect((screen.getByTestId("d") as HTMLDetailsElement).open).toBe(true);
  expect(screen.getByText("Body")).toBeTruthy();
});

test("variant defaults to the filled row and quiet is reported on the disclosure", () => {
  render(
    <>
      <Disclosure id="v-default" summary="Default" data-testid="default">
        Body
      </Disclosure>
      <Disclosure id="v-quiet" summary="Quiet" data-testid="quiet" variant="quiet">
        Body
      </Disclosure>
    </>,
  );
  expect(screen.getByTestId("default").dataset.variant).toBe("default");
  expect(screen.getByTestId("quiet").dataset.variant).toBe("quiet");
  fireEvent.click(screen.getByText("Quiet"));
  expect((screen.getByTestId("quiet") as HTMLDetailsElement).open).toBe(true);
});

test("leading receives the widget's open state and summaryClassName lands on the summary", () => {
  render(
    <Disclosure
      id="leading-row"
      summary={<span data-testid="summary-slot" />}
      data-testid="leading-details"
      summaryClassName="caller-summary"
      leading={(open) => (
        <span data-testid="leading-slot" data-open={open ? "true" : "false"}>
          <Chevron open={open} />
        </span>
      )}
    >
      <span data-testid="leading-body" />
    </Disclosure>,
  );
  const details = screen.getByTestId("leading-details");
  const summary = details.querySelector("summary");
  if (summary === null) throw new Error("the disclosure rendered no summary");
  const leading = screen.getByTestId("leading-slot");
  expect(summary.firstElementChild).toBe(leading);
  expect(summary.lastElementChild).toBe(screen.getByTestId("summary-slot"));
  expect(summary.querySelectorAll("svg")).toHaveLength(1);
  expect(leading.getAttribute("data-open")).toBe("false");
  expect(summary.className.split(" ")).toContain("caller-summary");

  fireEvent.click(summary);
  expect(screen.getByTestId("leading-slot").getAttribute("data-open")).toBe("true");
  expect(screen.getByTestId("leading-body")).toBeTruthy();
});

test("summaryAriaLabel names the summary per open state and leaves the visible summary alone", () => {
  const label = (open: boolean) => (open ? "Collapse section" : "Expand section");
  const view = (open: boolean, name: (open: boolean) => string | undefined) => (
    <Disclosure
      open={open}
      onOpenChange={() => {}}
      summary="Visible summary"
      summaryAriaLabel={name}
      data-testid="named"
    >
      <span>Body</span>
    </Disclosure>
  );

  const { rerender } = render(view(false, label));
  const details = screen.getByTestId("named");
  const summary = details.querySelector("summary");
  if (summary === null) throw new Error("the disclosure rendered no summary");
  expect(summary.getAttribute("aria-label")).toBe(label(false));
  expect(summary.textContent).toBe("Visible summary");

  rerender(view(true, label));
  expect(summary.getAttribute("aria-label")).toBe(label(true));

  // A caller that only needs a name in one state returns undefined there, so
  // the visible content stays the accessible name instead of an empty label.
  rerender(view(true, () => undefined));
  expect(summary.hasAttribute("aria-label")).toBe(false);
});

test("the rule variant is reported on the disclosure, drops the chevron, and toggles like the others", async () => {
  const user = userEvent.setup();
  render(
    <>
      <Disclosure id="v-rule" summary="Rule" data-testid="rule" variant="rule">
        Rule body
      </Disclosure>
      <Disclosure id="v-default-chevron" summary="Default" data-testid="default">
        Body
      </Disclosure>
    </>,
  );
  const details = screen.getByTestId("rule") as HTMLDetailsElement;
  const summary = details.querySelector("summary")!;
  expect(details.dataset.variant).toBe("rule");
  expect(summary.querySelector("svg")).toBeNull();
  expect(screen.getByTestId("default").querySelector("summary svg")).not.toBeNull();

  await user.click(summary);
  expect(details.open).toBe(true);
  expect(within(details).getByText("Rule body")).toBeTruthy();

  summary.focus();
  expect(document.activeElement).toBe(summary);
  await user.keyboard("{Enter}");
  fireEvent.click(summary);
  expect(details.open).toBe(false);
});

test("the rule variant is controllable like the others", () => {
  const onOpenChange = vi.fn();
  render(
    <Disclosure open={false} onOpenChange={onOpenChange} summary="Head" variant="rule" data-testid="controlled-rule">
      Body
    </Disclosure>,
  );
  expect(screen.getByTestId("controlled-rule").dataset.variant).toBe("rule");
  fireEvent.click(screen.getByText("Head"));
  expect(onOpenChange).toHaveBeenCalledExactlyOnceWith(true);
});

test("controlled harness owns the open state", () => {
  render(<ControlledHarness />);
  expect(screen.queryByText("Advanced body")).toBeNull();
  fireEvent.click(screen.getByText("Customize & advanced"));
  expect(screen.getByText("Advanced body")).toBeTruthy();
});

test("controlled mode starts from supplied open state and rerenders when it changes", () => {
  const onOpenChange = vi.fn();
  const { rerender } = render(
    <Disclosure open={false} onOpenChange={onOpenChange} summary="Head" data-testid="controlled">
      Body
    </Disclosure>,
  );
  expect(screen.queryByText("Body")).toBeNull();
  fireEvent.click(screen.getByText("Head"));
  expect(onOpenChange).toHaveBeenCalledExactlyOnceWith(true);

  rerender(
    <Disclosure open={true} onOpenChange={onOpenChange} summary="Head" data-testid="controlled">
      Body
    </Disclosure>,
  );
  expect(screen.getByText("Body")).toBeTruthy();
});

test("controlled native Enter and Space activation each request exactly one state change", async () => {
  const user = userEvent.setup();
  const onOpenChange = vi.fn();
  const { rerender } = render(
    <Disclosure open={false} onOpenChange={onOpenChange} summary="Head">
      Body
    </Disclosure>,
  );
  const summary = screen.getByText("Head").closest("summary")!;
  summary.focus();
  // jsdom/user-event dispatches the key events but does not implement the
  // browser's native <summary> default action, which is a follow-up click.
  await user.keyboard("{Enter}");
  fireEvent.click(summary);
  expect(onOpenChange).toHaveBeenCalledExactlyOnceWith(true);

  rerender(
    <Disclosure open={true} onOpenChange={onOpenChange} summary="Head">
      Body
    </Disclosure>,
  );
  await user.keyboard(" ");
  fireEvent.click(summary);
  expect(onOpenChange).toHaveBeenCalledTimes(2);
  expect(onOpenChange).toHaveBeenLastCalledWith(false);
});

test("controlled native toggle events do not call onOpenChange", () => {
  const onOpenChange = vi.fn();
  render(
    <Disclosure open={true} onOpenChange={onOpenChange} summary="Head" data-testid="controlled">
      Body
    </Disclosure>,
  );
  const details = screen.getByTestId("controlled");
  details.dispatchEvent(new Event("toggle", { bubbles: true }));
  expect(onOpenChange).not.toHaveBeenCalled();
});

test("disabled controlled disclosure preserves open state and is inert until reenabled", () => {
  const onOpenChange = vi.fn();
  const { rerender } = render(
    <Disclosure open={true} onOpenChange={onOpenChange} summary="Head" disabled data-testid="controlled-disabled">
      Body
    </Disclosure>,
  );
  const details = screen.getByTestId("controlled-disabled");
  const summary = details.querySelector("summary")!;
  expect(screen.getByText("Body")).toBeTruthy();
  expect(summary.getAttribute("aria-disabled")).toBe("true");
  expect(summary.getAttribute("tabindex")).toBe("-1");
  fireEvent.pointerDown(summary);
  fireEvent.keyDown(summary, { key: "Enter" });
  fireEvent.click(summary);
  expect(onOpenChange).not.toHaveBeenCalled();
  expect(details.hasAttribute("open")).toBe(true);

  rerender(
    <Disclosure open={true} onOpenChange={onOpenChange} summary="Head" data-testid="controlled-disabled">
      Body
    </Disclosure>,
  );
  expect(summary.getAttribute("tabindex")).toBe(null);
  fireEvent.click(screen.getByText("Head"));
  expect(onOpenChange).toHaveBeenCalledExactlyOnceWith(false);
  rerender(
    <Disclosure open={false} onOpenChange={onOpenChange} summary="Head" data-testid="controlled-disabled">
      Body
    </Disclosure>,
  );
  expect(screen.queryByText("Body")).toBeNull();
});

test("disabled store-backed disclosure does not mutate a collapsed or open state", () => {
  setDisclosureOpen("disabled-store-collapsed", false);
  const collapsed = render(
    <Disclosure id="disabled-store-collapsed" summary="Collapsed" disabled>
      Collapsed body
    </Disclosure>,
  );
  fireEvent.click(screen.getByText("Collapsed"));
  expect(screen.queryByText("Collapsed body")).toBeNull();
  collapsed.rerender(
    <Disclosure id="disabled-store-collapsed" summary="Collapsed">
      Collapsed body
    </Disclosure>,
  );
  expect(screen.queryByText("Collapsed body")).toBeNull();
  fireEvent.click(screen.getByText("Collapsed"));
  expect(screen.getByText("Collapsed body")).toBeTruthy();
  fireEvent.click(screen.getByText("Collapsed"));
  expect(screen.queryByText("Collapsed body")).toBeNull();
  collapsed.unmount();

  setDisclosureOpen("disabled-store-open", true);
  const open = render(
    <Disclosure id="disabled-store-open" summary="Open" disabled>
      Open body
    </Disclosure>,
  );
  const summary = screen.getByText("Open").closest("summary")!;
  expect(summary.getAttribute("aria-disabled")).toBe("true");
  expect(summary.getAttribute("tabindex")).toBe("-1");
  fireEvent.keyDown(summary, { key: "Enter" });
  fireEvent.click(summary);
  expect(screen.getByText("Open body")).toBeTruthy();
  open.rerender(
    <Disclosure id="disabled-store-open" summary="Open">
      Open body
    </Disclosure>,
  );
  expect(screen.getByText("Open body")).toBeTruthy();
  fireEvent.click(screen.getByText("Open"));
  expect(screen.queryByText("Open body")).toBeNull();
  fireEvent.click(screen.getByText("Open"));
  expect(screen.getByText("Open body")).toBeTruthy();
});
