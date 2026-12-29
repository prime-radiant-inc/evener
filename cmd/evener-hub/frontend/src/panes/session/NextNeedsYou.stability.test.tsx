// @vitest-environment jsdom

import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, test } from "vitest";
import { NeedsYouProvider, useNeedsYou } from "../../shell/NeedsYouProvider";
import { installNeedsYouPage, needsYouRow, updateNeedsYouPage } from "../../shell/needsYouTestUtils";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../shell/workspace";
import { resetNavigationStoreForTests } from "../../stores/navigation/store";
import { NextNeedsYou } from "./NextNeedsYou";
import "./index";

function reorder(...names: string[]) {
  act(() =>
    installNeedsYouPage(
      0,
      names.map((name) => needsYouRow(`local:${name}`, name)),
    ),
  );
}

function Harness() {
  const { controller } = useNeedsYou();
  return (
    <>
      <NextNeedsYou sessionRef="local:a" viewId="view:a" hidden={false} />
      <button type="button" onClick={() => void controller.next()}>
        Shortcut
      </button>
    </>
  );
}

function mount() {
  window.history.replaceState({}, "", "/s/local%3Aa");
  workspaceStore.getState().openPane("session", { ref: "local:a" });
  reorder("b", "c");
  render(
    <NeedsYouProvider>
      <Harness />
    </NeedsYouProvider>,
  );
  return screen.getByTestId("next-needs-you-next");
}

afterEach(() => {
  cleanup();
  resetNavigationStoreForTests();
  resetWorkspaceStoreForTests();
  window.history.replaceState({}, "", "/");
});

test("hover holds the displayed candidate through a reorder and releases on exit", () => {
  const next = mount();
  fireEvent.pointerOver(next);
  reorder("c", "b");
  expect(next.getAttribute("aria-label")).toBe("Next needs you: b");
  fireEvent.pointerOut(next);
  expect(next.getAttribute("aria-label")).toBe("Next needs you: c");
});

test("keyboard focus and the shared shortcut keep the same still-waiting session", () => {
  const next = mount();
  act(() => next.focus());
  act(() => updateNeedsYouPage(0, { stale: true, loading: true }));
  expect(next.getAttribute("aria-label")).toBe("Next needs you: b");
  reorder("d", "b", "c");
  expect(next.getAttribute("aria-label")).toBe("Next needs you: b");
  fireEvent.click(screen.getByText("Shortcut"));
  expect(window.location.pathname).toBe("/s/local%3Ab");
});

test("touch release opens the displayed session after a new arrival", () => {
  const next = mount();
  fireEvent.pointerDown(next, { pointerType: "touch", pointerId: 1, button: 0 });
  reorder("d", "b", "c");
  expect(next.getAttribute("aria-label")).toBe("Next needs you: b");
  fireEvent.pointerUp(next, { pointerType: "touch", pointerId: 1 });
  fireEvent.click(next);
  expect(window.location.pathname).toBe("/s/local%3Ab");
});

test("a replacement cannot inherit a press that started on a resolved session", () => {
  const next = mount();
  fireEvent.pointerDown(next, { pointerType: "touch", pointerId: 1, button: 0 });
  reorder("c", "d");
  fireEvent.pointerUp(next, { pointerType: "touch", pointerId: 1 });
  fireEvent.click(next);
  expect(window.location.pathname).toBe("/s/local%3Aa");
  expect(next.getAttribute("aria-label")).toBe("Next needs you: c");
  fireEvent.click(next);
  expect(window.location.pathname).toBe("/s/local%3Ac");
});

test("open menu holds row positions, disables completed items and resumes sidebar order on reopen", () => {
  mount();
  const toggle = screen.getByTestId("next-needs-you-more");
  const rows = () => screen.getAllByTestId("next-needs-you-row");
  const order = () => rows().map((e) => e.dataset.ref);
  fireEvent.click(toggle);
  const b = rows()[0]!;
  reorder("d", "c");
  expect(order()).toEqual(["local:b", "local:c", "local:d"]);
  expect(b.textContent).toContain("No longer waiting");
  expect(b.getAttribute("aria-disabled")).toBe("true");
  fireEvent.click(b);
  expect(window.location.pathname).toBe("/s/local%3Aa");
  fireEvent.click(toggle);
  fireEvent.click(toggle);
  expect(order()).toEqual(["local:d", "local:c"]);
});
