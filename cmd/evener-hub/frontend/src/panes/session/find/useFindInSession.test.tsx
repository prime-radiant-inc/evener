// Find against the real thread store and the real paging owner: a scripted
// client answers reads and older pages, and a plain list stands in for the
// virtualized transcript so the marks have anchors to land on.
import {
  ACTIONS,
  type ItemModel,
  makeTranscriptDisplayConfig,
  type ProjectedEntry,
  projectThread,
  type Thread,
  type ThreadHistoryItemsFetchResponse,
  type ThreadItem,
  type ThreadItemPosition,
  type ThreadModel,
  type Turn,
  WireError,
} from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { useCallback, useMemo, useRef } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { keybindingsRegistry } from "../../../keybindings/appRegistry";
import { resetWorkspaceStoreForTests } from "../../../shell/workspace";
import { BodyHydrator } from "../../../stores/bodyHydrator";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { resetThreadsStoreForTests, threadsStore } from "../../../stores/threads";
import type { TranscriptCachePort } from "../../../stores/transcriptCachePort";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { testThread } from "../../../threadTestUtils";
import { makeTranscriptPreviewModel } from "../../../transcriptDisplay/previewFixture";
import type { VirtualListHandle } from "../../../widgets";
import { useOwnedDocument } from "../../../widgets/internal/useOwnedDocument";
import { useTranscriptScroll } from "../transcript/flow/useTranscriptScroll";
import { stableEntryKey } from "../transcript/stableEntryKey";
import { transcriptRowsForProjection } from "../transcript/TranscriptBody";
import { resetTranscriptPagingForTests, useTranscript } from "../transcript/useTranscript";
import "../index";
import { useTestDrivenFakeTimers } from "../../../testing/fakeTimers";
import { noteMermaidRender, resetMermaidRenderStateForTests } from "../../../widgets/mermaid/renderState";
import { FindBar } from "./FindBar";
import { FIND_CURRENT_ATTRIBUTE } from "./findMarks";
import { requestFindInSession, resetFindRequestsForTests } from "./findRequest";
import { useFindInSession } from "./useFindInSession";

const REF = "ref_a";
const CONFIG = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
const rangeRect = Object.getOwnPropertyDescriptor(Range.prototype, "getBoundingClientRect");

function turn(id: string, text: string): Turn {
  return {
    id,
    status: "completed",
    itemsView: "full",
    items: [{ id: `${id}-item`, turnId: id, type: "agentMessage", text, status: "completed" }],
  };
}

const thread = (turns: Turn[]): Thread => testThread(REF, { turns });

// Older history as a chain of pages, newest page first. Each page is one turn.
interface Script {
  pages: string[];
  requests: number;
}

function scriptHistory(client: FakeClient, recent: Turn[], pages: string[]): Script {
  const script: Script = { pages, requests: 0 };
  client.on("thread/read", (params) => ({
    thread: thread(recent),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: recent.length },
    requestGeneration: params.requestGeneration,
    ...(pages.length > 0 ? { olderCursor: "page-0" } : {}),
  }));
  client.on("thread/turns/list", (params) => {
    script.requests += 1;
    const index = Number(String(params.cursor).split("-")[1]);
    return {
      data: [turn(`old-${index}`, script.pages[index] ?? "")],
      nextCursor: index + 1 < script.pages.length ? `page-${index + 1}` : undefined,
    };
  });
  return script;
}

const jumps: number[] = [];
let holds = 0;
let releases = 0;
let ownsKeyboard = true;

function Harness() {
  const port = useRef<HTMLDivElement>(null);
  const list = useRef<VirtualListHandle>({
    scrollToIndex: () => {},
    getScrollElement: () => port.current,
    isLayoutCurrent: () => true,
    getVisibleRange: () => null,
  });
  const ownerDocument = useOwnedDocument(port);
  const transcript = useTranscript(REF, "pane_a", ownerDocument);
  const { model } = transcript;
  const rows = useMemo(() => (model ? transcriptRowsForProjection(projectThread(model, CONFIG)) : []), [model]);
  const find = useFindInSession({
    ref: REF,
    paneId: "pane_a",
    rows,
    config: CONFIG,
    disclosureScope: "find-test",
    listRef: list,
    ownerDocument,
    jumpToRow: (index) => jumps.push(index),
    holdPosition: () => {
      holds += 1;
    },
    releaseHold: () => {
      releases += 1;
    },
    markGesture: () => {},
    olderPageKey: transcript.olderPageKey,
    olderLoading: transcript.loadingOlder,
    olderError: transcript.olderError,
    olderPermanent: transcript.olderPermanent,
    findOlder: transcript.findOlder,
    cancelFindOlder: transcript.cancelFindOlder,
    ownsKeyboard: () => ownsKeyboard,
    itemLoaded: (itemId) => model?.turns.some((each) => each.items.some((item) => item.id === itemId)) ?? false,
    transcriptMounted: true,
  });
  return (
    <>
      <button type="button" data-testid="elsewhere">
        elsewhere
      </button>
      <button type="button" data-testid="reader-older" onClick={() => void transcript.loadOlder().catch(() => {})}>
        reader older
      </button>
      <div data-testid="reader-older-state" data-error={transcript.olderError !== null} />
      <button type="button" data-testid="jump-latest" onClick={() => find.leaveHistory()}>
        latest
      </button>
      {find.view && <FindBar view={find.view} />}
      <div ref={port} data-testid="port">
        {rows.map((row, index) => {
          const entries: readonly ProjectedEntry[] =
            row.kind === "item"
              ? [row.entry]
              : row.kind === "toolRun"
                ? row.run.entries
                : row.kind === "turnFooter" || row.kind === "seenDivider"
                  ? []
                  : row.entries;
          return entries.map((entry) => (
            <div key={stableEntryKey(entry)} data-view-anchor-id={stableEntryKey(entry)} data-view-anchor-index={index}>
              {entry.kind === "intent" ? entry.rationale : entry.item.text}
            </div>
          ));
        })}
      </div>
    </>
  );
}

async function mount(client: FakeClient): Promise<void> {
  await act(async () => {
    await threadsStore.getState().ensureThread(REF);
  });
  render(<Harness />);
  void client;
}

const bar = () => screen.getByTestId("find-bar");
const field = () => screen.getByRole("searchbox");
const state = () => ({
  status: bar().getAttribute("data-find-status"),
  position: Number(bar().getAttribute("data-find-position")),
  count: Number(bar().getAttribute("data-find-count")),
  more: bar().getAttribute("data-find-more") === "true",
});
const currentAnchor = () =>
  document.querySelector(`[${FIND_CURRENT_ATTRIBUTE}]`)?.getAttribute("data-view-anchor-id") ?? null;

function openFind(): void {
  act(() => {
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "f", code: "KeyF", ctrlKey: true, cancelable: true }));
  });
}

function type(query: string): void {
  fireEvent.change(field(), { target: { value: query } });
}

const older = () => fireEvent.keyDown(field(), { key: "Enter" });
const newer = () => fireEvent.keyDown(field(), { key: "Enter", shiftKey: true });

beforeEach(() => {
  // jsdom has no Range geometry; a match in these plain rows occupies its
  // enclosing entry's test geometry.
  Object.defineProperty(Range.prototype, "getBoundingClientRect", {
    configurable: true,
    value: function (this: Range) {
      return this.startContainer.parentElement?.getBoundingClientRect() ?? new DOMRect();
    },
  });
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetTranscriptPagingForTests();
  resetWorkspaceStoreForTests();
  resetFindRequestsForTests();
  resetMermaidRenderStateForTests();
  jumps.length = 0;
  holds = 0;
  releases = 0;
  ownsKeyboard = true;
});

// The clock a landing settles on. Body reads and the thread store stay on real
// immediates.
const SETTLE_CLOCK: Parameters<typeof useTestDrivenFakeTimers>[0] = {
  toFake: ["performance", "requestAnimationFrame", "cancelAnimationFrame", "setTimeout", "clearTimeout"],
};

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  if (rangeRect) Object.defineProperty(Range.prototype, "getBoundingClientRect", rangeRect);
  else Reflect.deleteProperty(Range.prototype, "getBoundingClientRect");
});

test("typing searches what is loaded, lands on the newest match, and reads no older history", async () => {
  const client = connectReadyFakeClient();
  const script = scriptHistory(
    client,
    [turn("t1", "a needle"), turn("t2", "nothing"), turn("t3", "Needle again")],
    ["older needle"],
  );
  await mount(client);
  openFind();
  expect(document.activeElement).toBe(field());
  expect(state().status).toBe("idle");

  type("needle");
  expect(state()).toEqual({ status: "matches", position: 1, count: 2, more: true });
  expect(currentAnchor()).toBe("t3-item");
  expect(script.requests).toBe(0);

  older();
  expect(state()).toMatchObject({ position: 2, count: 2 });
  expect(currentAnchor()).toBe("t1-item");
  newer();
  expect(currentAnchor()).toBe("t3-item");
  // The newest match has nothing newer: the step is refused, not wrapped.
  expect(screen.getByTestId("find-newer").hasAttribute("disabled")).toBe(true);
});

test("stepping older past the loaded matches reads older pages until one holds a match", async () => {
  const client = connectReadyFakeClient();
  const script = scriptHistory(client, [turn("t1", "needle here")], ["nothing", "still nothing", "an old needle", "x"]);
  await mount(client);
  openFind();
  type("needle");
  expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: true });

  older();
  await waitFor(() => expect(state()).toMatchObject({ status: "matches", position: 2, count: 2 }));
  expect(currentAnchor()).toBe("old-2-item");
  // Three pages were read to reach it, and the one beyond it was left alone.
  expect(script.requests).toBe(3);
  expect(state().more).toBe(true);
});

test("the answer is 'none' only once the start of history is confirmed", async () => {
  const client = connectReadyFakeClient();
  const script = scriptHistory(client, [turn("t1", "hello")], ["older", "oldest"]);
  await mount(client);
  openFind();
  type("needle");
  // Nothing loaded matches, but history has not been read: not an answer yet.
  expect(state()).toEqual({ status: "unsearched", position: 0, count: 0, more: true });
  expect(script.requests).toBe(0);

  older();
  await waitFor(() => expect(state().status).toBe("none"));
  expect(script.requests).toBe(2);
  expect(state().more).toBe(false);
  expect(screen.getByTestId("find-older").hasAttribute("disabled")).toBe(true);
});

test("a refresh after several pages reads back to the current match instead of losing it", async () => {
  const client = connectReadyFakeClient();
  const script = scriptHistory(client, [turn("t1", "needle here")], ["nothing", "an old needle", "nothing more"]);
  await mount(client);
  openFind();
  type("needle");
  older();
  await waitFor(() => expect(currentAnchor()).toBe("old-1-item"));
  const before = state();
  const pagesRead = script.requests;

  // A refresh replaces the loaded window with the newest page: the page that
  // held the match is gone until it is read again.
  await act(async () => {
    await threadsStore.getState().refreshThread(REF);
  });
  await waitFor(() => expect(currentAnchor()).toBe("old-1-item"));
  expect(state()).toEqual(before);
  expect(script.requests).toBeGreaterThan(pagesRead);
  // The match is a row the reader can see again, on the page that brought it.
  expect(screen.getByTestId("port").textContent).toContain("an old needle");

  // And the search carries on from there: the last page holds nothing more.
  older();
  await waitFor(() => expect(state().more).toBe(false));
  expect(state()).toMatchObject({ status: "matches", position: 2, count: 2 });
});

test("a match whose words go away is no longer current, and nothing is read for it", async () => {
  const client = connectReadyFakeClient();
  const script = scriptHistory(client, [turn("t1", "needle here")], ["older"]);
  await mount(client);
  openFind();
  type("needle");
  expect(currentAnchor()).toBe("t1-item");
  type("needle here and more");
  expect(state()).toMatchObject({ status: "unsearched", position: 0, count: 0 });
  expect(currentAnchor()).toBeNull();
  expect(script.requests).toBe(0);
});

test("a search interrupted by a lost connection resumes on reconnect without another step", async () => {
  vi.useFakeTimers();
  const first = connectReadyFakeClient();
  const recent = [turn("t1", "hello")];
  first.on("thread/read", () => ({ thread: thread(recent), olderCursor: "page-0" }));
  let firstRequests = 0;
  first.on("thread/turns/list", (params) => {
    firstRequests += 1;
    // Two pages load, then the connection goes bad.
    if (firstRequests > 2) throw new Error("socket closed");
    const index = Number(String(params.cursor).split("-")[1]);
    return { data: [turn(`old-${index}`, "nothing")], nextCursor: `page-${index + 1}` };
  });
  await mount(first);
  openFind();
  type("needle");
  older();
  await act(async () => {
    await vi.advanceTimersByTimeAsync(2_000);
  });
  expect(firstRequests).toBeGreaterThan(2);
  expect(state().status).toBe("searching");
  expect(screen.getByTestId("port").textContent).toContain("nothing");

  act(() => connectionStore.setState({ client: null, state: "reconnecting" }));
  expect(state().status).toBe("searching");
  const replacement = new FakeClient("ready");
  replacement.on("thread/read", () => ({ thread: thread(recent), olderCursor: "page-0" }));
  replacement.on("thread/turns/list", (params) => {
    const index = Number(String(params.cursor).split("-")[1]);
    return {
      data: [turn(`old-${index}`, index === 3 ? "the old needle" : "nothing")],
      nextCursor: index < 4 ? `page-${index + 1}` : undefined,
    };
  });
  act(() => connectionStore.getState().connect(replacement));
  await act(async () => {
    await vi.advanceTimersByTimeAsync(60_000);
  });
  expect(state()).toMatchObject({ status: "matches", position: 1, count: 1 });
  expect(currentAnchor()).toBe("old-3-item");
});

test("history that can never be read leaves the search incomplete, with the reason", async () => {
  const client = connectReadyFakeClient();
  client.on("thread/read", () => ({ thread: thread([turn("t1", "hello")]), olderCursor: "page-0" }));
  client.on("thread/turns/list", () => {
    throw new WireError("opaque", -32000, { evenerErrorInfo: "upgradeRequired" });
  });
  await mount(client);
  openFind();
  type("needle");
  older();
  await waitFor(() => expect(state().status).toBe("incomplete"));
  // Not "none": the unread history may hold a match.
  expect(state().more).toBe(true);
  expect(screen.getByRole("alert").textContent).not.toBe("");
});

test("closing Find withdraws Find's demand and leaves the reader's standing", async () => {
  vi.useFakeTimers();
  const client = connectReadyFakeClient();
  client.on("thread/read", () => ({ thread: thread([turn("t1", "hello")]), olderCursor: "page-0" }));
  let attempts = 0;
  client.on("thread/turns/list", () => {
    attempts += 1;
    throw new Error("temporary");
  });
  await mount(client);
  const settle = () =>
    act(async () => {
      await vi.advanceTimersByTimeAsync(120_000);
    });

  // Find alone: its retries stop when it closes.
  openFind();
  type("needle");
  older();
  await settle();
  expect(attempts).toBeGreaterThan(1);
  expect(screen.getByTestId("reader-older-state").getAttribute("data-error")).toBe("true");
  fireEvent.keyDown(field(), { key: "Escape" });
  expect(screen.queryByTestId("find-bar")).toBeNull();
  expect(screen.getByTestId("reader-older-state").getAttribute("data-error")).toBe("false");
  await settle();
  const afterClose = attempts;
  await settle();
  expect(attempts).toBe(afterClose);

  // Reader and Find both waiting: closing Find leaves the reader's retries.
  fireEvent.click(screen.getByTestId("reader-older"));
  openFind();
  type("needle");
  older();
  await settle();
  fireEvent.keyDown(field(), { key: "Escape" });
  expect(screen.getByTestId("reader-older-state").getAttribute("data-error")).toBe("true");
  const withReader = attempts;
  await settle();
  expect(attempts).toBeGreaterThan(withReader);
});

test("changing the words withdraws the search for the old ones", async () => {
  vi.useFakeTimers();
  const client = connectReadyFakeClient();
  client.on("thread/read", () => ({ thread: thread([turn("t1", "hello")]), olderCursor: "page-0" }));
  let attempts = 0;
  client.on("thread/turns/list", () => {
    attempts += 1;
    throw new Error("temporary");
  });
  await mount(client);
  openFind();
  type("needle");
  older();
  await act(async () => {
    await vi.advanceTimersByTimeAsync(60_000);
  });
  type("hello");
  expect(state()).toMatchObject({ status: "matches", count: 1 });
  await act(async () => {
    await vi.advanceTimersByTimeAsync(60_000);
  });
  const settled = attempts;
  await act(async () => {
    await vi.advanceTimersByTimeAsync(120_000);
  });
  expect(attempts).toBe(settled);
});

test("Escape closes Find, clears its marks, and returns focus to where it was", async () => {
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle")], []);
  await mount(client);
  const elsewhere = screen.getByTestId("elsewhere");
  elsewhere.focus();
  openFind();
  type("needle");
  expect(currentAnchor()).toBe("t1-item");
  // History is fully loaded, so the single match is the whole answer.
  expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: false });

  fireEvent.keyDown(field(), { key: "Escape" });
  expect(screen.queryByTestId("find-bar")).toBeNull();
  expect(currentAnchor()).toBeNull();
  expect(document.activeElement).toBe(elsewhere);
});

test.each(["scrollbar", "keyboard"])(
  "a reader moving the transcript by %s stops Find's pending landing",
  async (gesture) => {
    const client = connectReadyFakeClient();
    scriptHistory(client, [turn("t1", "needle")], []);
    await mount(client);
    const port = screen.getByTestId("port");
    port.getBoundingClientRect = () => ({ top: 0, bottom: 500, height: 500 }) as DOMRect;
    openFind();
    type("needle");
    const entry = document.querySelector('[data-view-anchor-id="t1-item"]') as HTMLElement;
    entry.getBoundingClientRect = () =>
      ({ top: 2000 - port.scrollTop, bottom: 2100 - port.scrollTop, height: 100 }) as DOMRect;
    await waitFor(() => expect(port.scrollTop).toBeGreaterThan(0));
    act(() => {
      port.scrollTop = 450;
      if (gesture === "scrollbar") fireEvent.scroll(port);
      else fireEvent.keyDown(port, { key: "PageUp" });
    });
    await new Promise((resolve) => setTimeout(resolve, 60));
    expect(port.scrollTop).toBe(450);
  },
);

test("measurement compensation while a match lands does not cancel Find's reveal", async () => {
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle")], []);
  await mount(client);
  const port = screen.getByTestId("port");
  port.getBoundingClientRect = () => ({ top: 0, bottom: 500, height: 500 }) as DOMRect;
  openFind();
  type("needle");
  const entry = document.querySelector('[data-view-anchor-id="t1-item"]') as HTMLElement;
  entry.getBoundingClientRect = () =>
    ({ top: 2000 - port.scrollTop, bottom: 2100 - port.scrollTop, height: 100 }) as DOMRect;
  // VirtualList measures a row above this match and compensates its offset.
  // No pointer, wheel, touch or key event came from the reader.
  act(() => {
    Object.defineProperty(port, "scrollHeight", { configurable: true, value: 3000 });
    port.scrollTop = 200;
    fireEvent.scroll(port);
  });
  expect(port.scrollTop).toBe(200);
  await waitFor(() => expect(port.scrollTop).toBeGreaterThan(1000));
});

test("Find chord opens in a popout and Escape restores focus in that same window", async () => {
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle")], []);
  const frame = document.createElement("iframe");
  document.body.append(frame);
  const popup = frame.contentWindow;
  const popdoc = frame.contentDocument;
  if (!popup || !popdoc) throw new Error("missing popout window");
  await act(async () => {
    await threadsStore.getState().ensureThread(REF);
  });
  const mounted = render(<Harness />, { container: popdoc.body });
  const elsewhere = popdoc.querySelector('[data-testid="elsewhere"]') as HTMLElement;
  elsewhere.focus();
  const chord = new (popup as Window & { KeyboardEvent: typeof KeyboardEvent }).KeyboardEvent("keydown", {
    key: "f",
    code: "KeyF",
    ctrlKey: true,
    bubbles: true,
    cancelable: true,
  });
  act(() => {
    elsewhere.dispatchEvent(chord);
  });
  const field = popdoc.querySelector('input[type="search"]') as HTMLInputElement | null;
  expect(chord.defaultPrevented).toBe(true);
  expect(field).not.toBeNull();
  expect(popdoc.activeElement).toBe(field);
  const frames: FrameRequestCallback[] = [];
  vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => 1);
  vi.spyOn(popup, "requestAnimationFrame").mockImplementation((callback) => {
    frames.push(callback);
    return frames.length;
  });
  const port = popdoc.querySelector('[data-testid="port"]') as HTMLElement;
  const entry = popdoc.querySelector('[data-view-anchor-id="t1-item"]') as HTMLElement;
  port.getBoundingClientRect = () => ({ top: 0, bottom: 500, height: 500 }) as DOMRect;
  entry.getBoundingClientRect = () =>
    ({ top: 2000 - port.scrollTop, bottom: 2100 - port.scrollTop, height: 100 }) as DOMRect;
  Object.defineProperty((popup as Window & { Range: typeof Range }).Range.prototype, "getBoundingClientRect", {
    configurable: true,
    value: () => entry.getBoundingClientRect(),
  });
  if (field) fireEvent.change(field, { target: { value: "needle" } });
  act(() => {
    for (const callback of frames.splice(0)) callback(performance.now());
  });
  expect(port.scrollTop).toBeGreaterThan(1000);
  entry.removeAttribute(FIND_CURRENT_ATTRIBUTE);
  entry.textContent = "needle extended";
  await act(async () => {
    await Promise.resolve();
  });
  act(() => {
    for (const callback of frames.splice(0)) callback(performance.now());
  });
  expect(entry.hasAttribute(FIND_CURRENT_ATTRIBUTE)).toBe(true);
  if (field) fireEvent.keyDown(field, { key: "Escape" });
  expect(popdoc.activeElement).toBe(elsewhere);
  mounted.unmount();
  frame.remove();
});

test("typing ? in a popout Find input does not trigger the cheatsheet shortcut", async () => {
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle")], []);
  const frame = document.createElement("iframe");
  document.body.append(frame);
  const popup = frame.contentWindow;
  const popdoc = frame.contentDocument;
  if (!popup || !popdoc) throw new Error("missing popout window");
  await act(async () => {
    await threadsStore.getState().ensureThread(REF);
  });
  const mounted = render(<Harness />, { container: popdoc.body });
  const elsewhere = popdoc.querySelector('[data-testid="elsewhere"]') as HTMLElement;
  const chord = new (popup as Window & { KeyboardEvent: typeof KeyboardEvent }).KeyboardEvent("keydown", {
    key: "f",
    code: "KeyF",
    ctrlKey: true,
    bubbles: true,
    cancelable: true,
  });
  act(() => elsewhere.dispatchEvent(chord));
  const field = popdoc.querySelector('input[type="search"]') as HTMLInputElement;
  let toggles = 0;
  const unregister = keybindingsRegistry.getState().registerAction(ACTIONS.cheatsheetToggle, () => {
    toggles += 1;
  });
  const typed = new (popup as Window & { KeyboardEvent: typeof KeyboardEvent }).KeyboardEvent("keydown", {
    key: "?",
    code: "Slash",
    shiftKey: true,
    bubbles: true,
    cancelable: true,
  });
  act(() => field.dispatchEvent(typed));
  expect(typed.defaultPrevented).toBe(false);
  expect(toggles).toBe(0);
  unregister();
  mounted.unmount();
  frame.remove();
});

test("moving an existing conversation into a popout moves its Find shortcut too", async () => {
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle")], []);
  await act(async () => {
    await threadsStore.getState().ensureThread(REF);
  });
  const mounted = render(<Harness />);
  const frame = document.createElement("iframe");
  document.body.append(frame);
  const popup = frame.contentWindow;
  const popdoc = frame.contentDocument;
  if (!popup || !popdoc) throw new Error("missing popout window");
  popdoc.body.append(popdoc.adoptNode(mounted.container));
  mounted.rerender(<Harness />);
  const event = new (popup as Window & { KeyboardEvent: typeof KeyboardEvent }).KeyboardEvent("keydown", {
    key: "f",
    code: "KeyF",
    ctrlKey: true,
    bubbles: true,
    cancelable: true,
  });
  act(() => {
    popdoc.querySelector('[data-testid="elsewhere"]')?.dispatchEvent(event);
  });
  expect(event.defaultPrevented).toBe(true);
  expect(popdoc.querySelector('[data-testid="find-bar"]')).not.toBeNull();
  mounted.unmount();
  frame.remove();
});

test("moving an open Find into a popout marks newly mounted text while the opener frames pause", async () => {
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle")], []);
  await act(async () => {
    await threadsStore.getState().ensureThread(REF);
  });
  const mounted = render(<Harness />);
  openFind();
  type("needle");
  expect(currentAnchor()).toBe("t1-item");

  const frame = document.createElement("iframe");
  document.body.append(frame);
  const popup = frame.contentWindow;
  const popdoc = frame.contentDocument;
  if (!popup || !popdoc) throw new Error("missing popout window");
  // The mounted React tree moves without remounting or rerendering Find.
  // The owner-document watcher must rebind the observer itself.
  popdoc.body.append(popdoc.adoptNode(mounted.container));
  vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
  vi.spyOn(popdoc, "visibilityState", "get").mockReturnValue("visible");
  // The opener's frame queue is intentionally not drained.
  vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => 1);
  const frames: FrameRequestCallback[] = [];
  vi.spyOn(popup, "requestAnimationFrame").mockImplementation((callback) => {
    frames.push(callback);
    return frames.length;
  });
  await act(async () => {
    await Promise.resolve();
  });
  const entry = popdoc.querySelector('[data-view-anchor-id="t1-item"]') as HTMLElement;
  entry.removeAttribute(FIND_CURRENT_ATTRIBUTE);
  entry.textContent = "a new needle appears";
  await act(async () => {
    await Promise.resolve();
  });
  act(() => {
    for (const callback of frames.splice(0)) callback(performance.now());
  });
  expect(entry.hasAttribute(FIND_CURRENT_ATTRIBUTE)).toBe(true);
  mounted.unmount();
  frame.remove();
});

test("two sessions in one popout dispatch a global shortcut only once", async () => {
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle")], []);
  const frame = document.createElement("iframe");
  document.body.append(frame);
  const popup = frame.contentWindow;
  const popdoc = frame.contentDocument;
  if (!popup || !popdoc) throw new Error("missing popout window");
  await act(async () => {
    await threadsStore.getState().ensureThread(REF);
  });
  const mounted = render(
    <>
      <Harness />
      <Harness />
    </>,
    { container: popdoc.body },
  );
  let toggles = 0;
  const unregister = keybindingsRegistry.getState().registerAction(ACTIONS.railToggle, () => {
    toggles += 1;
  });
  const chord = new (popup as Window & { KeyboardEvent: typeof KeyboardEvent }).KeyboardEvent("keydown", {
    key: "b",
    code: "KeyB",
    metaKey: true,
    bubbles: true,
    cancelable: true,
  });
  act(() => {
    popdoc.querySelector('[data-testid="elsewhere"]')?.dispatchEvent(chord);
  });
  expect(toggles).toBe(1);
  unregister();
  mounted.unmount();
  frame.remove();
});

test("the find chord belongs to the conversation the keyboard is in", async () => {
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle")], []);
  await mount(client);
  const press = (target: EventTarget) => {
    const event = new KeyboardEvent("keydown", {
      key: "f",
      code: "KeyF",
      ctrlKey: true,
      cancelable: true,
      bubbles: true,
    });
    act(() => {
      target.dispatchEvent(event);
    });
    return event;
  };

  // Elsewhere in the app the chord stays the browser's.
  ownsKeyboard = false;
  expect(press(window).defaultPrevented).toBe(false);
  expect(screen.queryByTestId("find-bar")).toBeNull();

  ownsKeyboard = true;
  expect(press(window).defaultPrevented).toBe(true);
  expect(document.activeElement).toBe(field());

  // Pressed again inside the bar, it falls through to the browser's own find.
  expect(press(field()).defaultPrevented).toBe(false);
  expect(screen.getByTestId("find-bar")).toBeTruthy();

  // From anywhere else in the conversation it brings focus back to the bar.
  screen.getByTestId("elsewhere").focus();
  expect(press(screen.getByTestId("elsewhere")).defaultPrevented).toBe(true);
  expect(document.activeElement).toBe(field());
});

test("a caller can open Find on its words and on the item it picked", async () => {
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle one"), turn("t2", "needle two"), turn("t3", "needle three")], []);
  await mount(client);
  act(() => requestFindInSession(REF, { target: "pane_a", query: "needle", itemId: "t1-item" }));
  expect(state()).toEqual({ status: "matches", position: 3, count: 3, more: false });
  expect(currentAnchor()).toBe("t1-item");
  expect((field() as HTMLInputElement).value).toBe("needle");
  expect(document.activeElement).toBe(field());

  // A request for another seat's conversation is not this one's to take.
  fireEvent.keyDown(field(), { key: "Escape" });
  act(() => requestFindInSession(REF, { target: "pane_b", query: "needle" }));
  expect(screen.queryByTestId("find-bar")).toBeNull();
});

test("a new message leaves the Find shortcut registered and searchable", async () => {
  const client = connectReadyFakeClient();
  const recent = [turn("t1", "first")];
  scriptHistory(client, recent, []);
  await mount(client);
  const handlers = keybindingsRegistry.getState().actions.get(ACTIONS.transcriptFind);

  recent.push(turn("t2", "needle"));
  await act(async () => {
    await threadsStore.getState().refreshThread(REF);
  });
  const refreshed = keybindingsRegistry.getState().actions.get(ACTIONS.transcriptFind);
  openFind();
  type("needle");
  expect(currentAnchor()).toBe("t2-item");
  expect(refreshed).toBe(handlers);
});

test("a match that arrives while Find is open joins the count without moving the reader", async () => {
  const client = connectReadyFakeClient();
  const recent = [turn("t1", "needle one")];
  scriptHistory(client, recent, []);
  await mount(client);
  openFind();
  type("needle");
  expect(state()).toMatchObject({ position: 1, count: 1 });
  jumps.length = 0;

  recent.push(turn("t2", "needle two"));
  await act(async () => {
    await threadsStore.getState().refreshThread(REF);
  });
  await waitFor(() => expect(state().count).toBe(2));
  // The reader's match is now the older of two, and still the current one.
  expect(state().position).toBe(2);
  expect(currentAnchor()).toBe("t1-item");
  expect(jumps).toEqual([]);
});

test("jumping to latest during a search into older history ends that search", async () => {
  vi.useFakeTimers();
  const client = connectReadyFakeClient();
  client.on("thread/read", () => ({ thread: thread([turn("t1", "hello")]), olderCursor: "page-0" }));
  let attempts = 0;
  client.on("thread/turns/list", () => {
    attempts += 1;
    throw new Error("temporary");
  });
  await mount(client);
  const settle = () =>
    act(async () => {
      await vi.advanceTimersByTimeAsync(120_000);
    });
  openFind();
  type("needle");
  older();
  await settle();
  expect(state().status).toBe("searching");

  // The reader chose the live end: an older match arriving later must not
  // pull them back into history.
  fireEvent.click(screen.getByTestId("jump-latest"));
  expect(state().status).toBe("unsearched");
  await settle();
  const after = attempts;
  await settle();
  expect(attempts).toBe(after);
  // Find itself stays open on the same words.
  expect((field() as HTMLInputElement).value).toBe("needle");
});

test("every landing tells the scroll owner the reader left the live end, even with the match already in view", async () => {
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle one"), turn("t2", "needle two")], []);
  await mount(client);
  openFind();
  type("needle");
  await waitFor(() => expect(holds).toBe(1));
  older();
  await waitFor(() => expect(holds).toBe(2));
  // Both entries are mounted, so no row jump was needed for either.
  expect(jumps).toEqual([]);
  // The hold is for the match: it is given back only once there is none.
  expect(releases).toBe(0);
  fireEvent.keyDown(field(), { key: "Escape" });
  await waitFor(() => expect(releases).toBe(1));
});

test("refining the words inside the same entry lands on the new place", async () => {
  useTestDrivenFakeTimers(SETTLE_CLOCK);
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle and, much further down, needle thread")], []);
  await mount(client);
  const el = screen.getByTestId("port");
  // jsdom lays nothing out: give the port a viewport and put the entry far
  // below it, so a landing has somewhere to scroll to.
  el.getBoundingClientRect = () => ({ top: 0, bottom: 500, height: 500, left: 0, right: 100, width: 100 }) as DOMRect;
  openFind();
  type("needle");
  const anchor = document.querySelector('[data-view-anchor-id="t1-item"]') as HTMLElement;
  anchor.getBoundingClientRect = () =>
    ({
      top: 2000 - el.scrollTop,
      bottom: 2100 - el.scrollTop,
      height: 100,
      left: 0,
      right: 100,
      width: 100,
    }) as DOMRect;
  await waitFor(() => expect(el.scrollTop).toBeGreaterThan(0));

  // Long after that landing settled, the reader is elsewhere and types more.
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1_700);
  });
  el.scrollTop = 0;
  type("needle thread");
  await waitFor(() => expect(el.scrollTop).toBeGreaterThan(0));
});

test("a match dropped from a turn that is itself still loaded is read back to", async () => {
  // One long turn, read in fragments: the newest fragment is loaded, an older
  // page of the same turn holds the match.
  const fragment = (itemId: string, text: string): Turn => ({
    id: "long",
    status: "completed",
    itemsView: "fragment",
    items: [{ id: itemId, turnId: "long", type: "agentMessage", text, status: "completed" }],
  });
  const client = connectReadyFakeClient();
  let requests = 0;
  client.on("thread/read", (params) => ({
    thread: thread([fragment("late", "the end of the turn")]),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 1 },
    requestGeneration: params.requestGeneration,
    olderCursor: "page-0",
  }));
  client.on("thread/turns/list", () => {
    requests += 1;
    return { data: [fragment("early", "an early needle")], nextCursor: undefined };
  });
  await mount(client);
  openFind();
  type("needle");
  older();
  await waitFor(() => expect(currentAnchor()).toBe("early"));
  const pagesRead = requests;

  await act(async () => {
    await threadsStore.getState().refreshThread(REF);
  });
  await waitFor(() => expect(currentAnchor()).toBe("early"));
  expect(requests).toBeGreaterThan(pagesRead);
  expect(state()).toMatchObject({ status: "matches", position: 1, count: 1 });
});

test("jumping to latest while Find is reading back to a dropped match gives that match up", async () => {
  vi.useFakeTimers();
  const client = connectReadyFakeClient();
  let failing = false;
  let requests = 0;
  client.on("thread/read", (params) => ({
    thread: thread([turn("t1", "hello")]),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 1 },
    requestGeneration: params.requestGeneration,
    olderCursor: "page-0",
  }));
  client.on("thread/turns/list", () => {
    requests += 1;
    if (failing) throw new Error("temporary");
    return { data: [turn("old-0", "an old needle")], nextCursor: undefined };
  });
  await mount(client);
  const settle = () =>
    act(async () => {
      await vi.advanceTimersByTimeAsync(120_000);
    });
  openFind();
  type("needle");
  older();
  await settle();
  expect(currentAnchor()).toBe("old-0-item");

  // The refresh drops the page; reading it back cannot finish.
  failing = true;
  await act(async () => {
    await threadsStore.getState().refreshThread(REF);
  });
  await settle();
  expect(state().status).toBe("searching");

  fireEvent.click(screen.getByTestId("jump-latest"));
  await settle();
  expect(state().status).toBe("unsearched");
  const after = requests;
  await settle();
  expect(requests).toBe(after);
});

test("the current match stays on its message when loading older history adds an earlier reply", async () => {
  // One long turn read in fragments. The chosen reply's key is its recorded
  // identity, so an older page that brings the round's earlier reply leaves
  // the chosen message where it was.
  const fragment = (itemId: string, text: string): Turn => ({
    id: "long",
    status: "completed",
    itemsView: "fragment",
    items: [{ id: itemId, turnId: "long", type: "agentMessage", text, roundId: "r1", status: "completed" } as never],
  });
  const client = connectReadyFakeClient();
  client.on("thread/read", (params) => ({
    thread: thread([fragment("second", "a beta needle")]),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 1 },
    requestGeneration: params.requestGeneration,
    olderCursor: "page-0",
  }));
  client.on("thread/turns/list", () => ({ data: [fragment("first", "an alpha needle")], nextCursor: undefined }));
  await mount(client);
  openFind();
  type("needle");
  const before = currentAnchor();
  expect(before).not.toBeNull();
  expect(document.querySelector(`[${FIND_CURRENT_ATTRIBUTE}]`)?.textContent).toContain("a beta needle");

  // The reader pages older themselves: the earlier reply arrives and matches too.
  await waitFor(() => expect(holds).toBeGreaterThan(0));
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 50));
  });
  const landings = holds;
  fireEvent.click(screen.getByTestId("reader-older"));
  await waitFor(() => expect(state()).toMatchObject({ count: 2 }));
  // Still on the newest match, the same message, under whatever key it has now.
  await waitFor(() => expect(state()).toMatchObject({ status: "matches", position: 1, count: 2 }));
  await waitFor(() =>
    expect(document.querySelector(`[${FIND_CURRENT_ATTRIBUTE}]`)?.textContent).toContain("a beta needle"),
  );
  // The reader asked for older history, not for the match again: its new
  // key is not a new landing, so nothing pulls them back to it.
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 50));
  });
  expect(holds).toBe(landings);
  expect(jumps).toEqual([]);
});

test("a match whose page a refresh drops is read back to", async () => {
  // A refresh keeps only the later reply of the round; the earlier reply is
  // still the match, and its page is read again.
  const fragment = (itemId: string, text: string): Turn => ({
    id: "long",
    status: "completed",
    itemsView: "fragment",
    items: [{ id: itemId, turnId: "long", type: "agentMessage", text, roundId: "r1", status: "completed" } as never],
  });
  const client = connectReadyFakeClient();
  let requests = 0;
  client.on("thread/read", (params) => ({
    thread: thread([fragment("second", "a beta needle")]),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 1 },
    requestGeneration: params.requestGeneration,
    olderCursor: "page-0",
  }));
  client.on("thread/turns/list", () => {
    requests += 1;
    return { data: [fragment("first", "an alpha needle")], nextCursor: undefined };
  });
  const currentText = () => document.querySelector(`[${FIND_CURRENT_ATTRIBUTE}]`)?.textContent ?? "";
  await mount(client);
  openFind();
  type("needle");
  older();
  await waitFor(() => expect(currentText()).toContain("an alpha needle"));
  const pagesRead = requests;

  await act(async () => {
    await threadsStore.getState().refreshThread(REF);
  });
  await waitFor(() => expect(requests).toBeGreaterThan(pagesRead));
  await waitFor(() => expect(currentText()).toContain("an alpha needle"));
  expect(state()).toMatchObject({ status: "matches", position: 2, count: 2 });
});

test("after jumping to latest, a refresh does not read back to the match the reader left", async () => {
  const client = connectReadyFakeClient();
  const script = scriptHistory(client, [turn("t1", "needle here")], ["nothing", "an old needle"]);
  await mount(client);
  openFind();
  type("needle");
  older();
  await waitFor(() => expect(currentAnchor()).toBe("old-1-item"));

  // The reader goes back to the live end; the search is over, the words stay.
  fireEvent.click(screen.getByTestId("jump-latest"));
  expect((field() as HTMLInputElement).value).toBe("needle");
  const pagesRead = script.requests;

  await act(async () => {
    await threadsStore.getState().refreshThread(REF);
  });
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 100));
  });
  expect(script.requests).toBe(pagesRead);
  expect(state().status).not.toBe("searching");
  expect((field() as HTMLInputElement).value).toBe("needle");
});

test("landing on a match already in view at the live end moves the reader just off the end", async () => {
  // The list follows appended output for a reader at its end, whatever the
  // scroll owner has been told; only being off the end stops that.
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle here")], []);
  await mount(client);
  const port = screen.getByTestId("port");
  Object.defineProperties(port, {
    scrollHeight: { value: 1000, configurable: true },
    clientHeight: { value: 400, configurable: true },
  });
  port.scrollTop = 600;
  openFind();
  type("needle");
  await waitFor(() => expect(port.scrollTop).toBeLessThan(596));
  expect(port.scrollTop).toBeGreaterThan(588);
  // Once off the end the reader is left where they are.
  const rested = port.scrollTop;
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 80));
  });
  expect(port.scrollTop).toBe(rested);
});

test("with no match current, stepping in either direction starts at the newest match", async () => {
  const client = connectReadyFakeClient();
  scriptHistory(client, [turn("t1", "needle one"), turn("t2", "needle two"), turn("t3", "needle three")], []);
  await mount(client);
  openFind();
  type("needle");
  older();
  await waitFor(() => expect(state()).toMatchObject({ position: 2, count: 3 }));

  fireEvent.click(screen.getByTestId("jump-latest"));
  await waitFor(() => expect(state()).toMatchObject({ position: 0, count: 3 }));
  newer();
  await waitFor(() => expect(state()).toMatchObject({ position: 1, count: 3 }));
  expect(currentAnchor()).toBe("t3-item");
});

test("a diagram that fails while Find is open adds its source to the matches", async () => {
  const client = connectReadyFakeClient();
  const source = "flowchart TD\n  A --> hiddenNode";
  scriptHistory(client, [turn("t1", `The flow:\n\n\`\`\`mermaid\n${source}\n\`\`\`\n\nDone.`)], []);
  await mount(client);
  openFind();
  type("hiddenNode");
  expect(state()).toMatchObject({ status: "none", count: 0 });

  // The render resolves after the search, and it fails: the source is now code
  // on screen, so the match must appear without the query changing.
  await act(async () => {
    noteMermaidRender(source, "error");
  });
  expect(state()).toMatchObject({ status: "matches", count: 1 });
});

// A second harness: the REAL scroll coordinator over the same store and paging
// owner, because the interaction under test is between Find's landing and the
// coordinator's lookahead latch. Geometry is injected (jsdom performs no
// layout): the module-level `scrollGeometry` below is what the port reports.
let scrollGeometry: { scrollTop: number; scrollHeight: number; clientHeight: number } = {
  scrollTop: 0,
  scrollHeight: 5000,
  clientHeight: 500,
};
let readerScrolledUp: () => boolean = () => false;

function ScrollHarness() {
  const port = useRef<HTMLDivElement>(null);
  const list = useRef<VirtualListHandle>({
    scrollToIndex: () => {},
    getScrollElement: () => port.current,
    isLayoutCurrent: () => true,
    getVisibleRange: () => null,
  });
  const ownerDocument = useOwnedDocument(port);
  const transcript = useTranscript(REF, "pane_a", ownerDocument);
  const { model } = transcript;
  const rows = useMemo(() => (model ? transcriptRowsForProjection(projectThread(model, CONFIG)) : []), [model]);
  // Reads the module binding, not a captured object: movePort replaces it.
  const measure = useCallback(() => scrollGeometry, []);
  const flow = useTranscriptScroll({
    ref: REF,
    model,
    listRef: list,
    loadOlder: () => transcript.loadOlder(),
    measure,
  });
  readerScrolledUp = flow.isReaderScrolledUp;
  const find = useFindInSession({
    ref: REF,
    paneId: "pane_a",
    rows,
    config: CONFIG,
    disclosureScope: "find-scroll-test",
    listRef: list,
    ownerDocument,
    jumpToRow: flow.jumpToRow,
    holdPosition: flow.holdPosition,
    releaseHold: flow.releaseHold,
    markGesture: flow.markGesture,
    olderPageKey: transcript.olderPageKey,
    olderLoading: transcript.loadingOlder,
    olderError: transcript.olderError,
    olderPermanent: transcript.olderPermanent,
    findOlder: transcript.findOlder,
    cancelFindOlder: transcript.cancelFindOlder,
    ownsKeyboard: () => true,
    itemLoaded: (itemId) => model?.turns.some((each) => each.items.some((item) => item.id === itemId)) ?? false,
    transcriptMounted: true,
  });
  return (
    <>
      {find.view && <FindBar view={find.view} />}
      <div ref={port} data-testid="scroll-port">
        {rows.map((row, index) => {
          const entries: readonly ProjectedEntry[] =
            row.kind === "item"
              ? [row.entry]
              : row.kind === "toolRun"
                ? row.run.entries
                : row.kind === "turnFooter" || row.kind === "seenDivider"
                  ? []
                  : row.entries;
          return entries.map((entry) => (
            <div key={stableEntryKey(entry)} data-view-anchor-id={stableEntryKey(entry)} data-view-anchor-index={index}>
              {entry.kind === "intent" ? entry.rationale : entry.item.text}
            </div>
          ));
        })}
      </div>
    </>
  );
}

function scrollPort(): HTMLElement {
  return screen.getByTestId("scroll-port");
}

function movePort(next: { scrollTop: number }): void {
  scrollGeometry = { ...scrollGeometry, ...next };
  scrollPort().scrollTop = next.scrollTop;
}

function dispatchPortScroll(): void {
  act(() => {
    scrollPort().dispatchEvent(new Event("scroll"));
  });
}

test("a Find landing retires the reader's earlier up-scroll, so typing never pages older history", async () => {
  const client = connectReadyFakeClient();
  const script = scriptHistory(client, [turn("t1", "a needle"), turn("t2", "nothing")], ["older needle"]);
  await act(async () => {
    await threadsStore.getState().ensureThread(REF);
  });
  render(<ScrollHarness />);

  // The reader wheeled up earlier in the session and stopped outside the
  // three-viewport band (1600px from the top of a 500px viewport).
  movePort({ scrollTop: 2000 });
  dispatchPortScroll();
  scrollPort().dispatchEvent(new WheelEvent("wheel", { deltaY: -100, bubbles: true }));
  movePort({ scrollTop: 1600 });
  dispatchPortScroll();
  expect(script.requests).toBe(0);
  expect(readerScrolledUp()).toBe(true);

  // Typing lands Find on the match: the coordinator holds the place, which is
  // the same "the hook placed the reader" transition as a jump.
  openFind();
  type("needle");
  expect(state()).toMatchObject({ status: "matches" });
  expect(script.requests).toBe(0);
  expect(readerScrolledUp()).toBe(false);

  // The geometry now reports a position inside the band. The latch must have
  // been retired by the landing: an armed latch here would page older history
  // the reader never asked for.
  movePort({ scrollTop: 400 });
  dispatchPortScroll();
  expect(script.requests).toBe(0);
});

// An outline transcript: rows carry identity and a short preview, and the
// full bodies come from the cache or the items endpoint. These tests drive
// useFindInSession with a real BodyHydrator, so a hit is only counted once the
// words it would land on are actually searchable.
const HYDRATION_CONFIG = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });

function outlineBody(id: string, text: string, itemNumber: number, omitted = true): ItemModel {
  return {
    id,
    turnId: "turn_a",
    type: "agentMessage",
    text,
    transcriptKey: `key-${id}`,
    position: { entry: 0, item: itemNumber },
    bodyOmitted: omitted,
    status: "completed",
  };
}

function hydrationModel(items: ItemModel[]): ThreadModel {
  return {
    ...makeTranscriptPreviewModel(),
    ref: REF,
    threadId: "thr_a",
    turns: [{ id: "turn_a", status: "completed", items }],
  };
}

function wireOf(item: ItemModel): ThreadItem {
  return {
    id: item.id,
    turnId: item.turnId,
    type: item.type,
    text: item.text,
    transcriptKey: item.transcriptKey,
    position: item.position,
    bodyOmitted: false,
    ...(item.toolName === undefined ? {} : { toolName: item.toolName }),
    ...(item.argumentsJSON === undefined ? {} : { argumentsJson: item.argumentsJSON }),
    ...(item.description === undefined ? {} : { description: item.description }),
    ...(item.output === undefined ? {} : { output: item.output }),
  };
}

function bodyAt(bodies: ReadonlyMap<string, ItemModel>, position: ThreadItemPosition): ItemModel | undefined {
  for (const body of bodies.values()) {
    if (
      body.position?.entry === position.entry &&
      body.position.item === position.item &&
      (body.position.sub ?? 0) === (position.sub ?? 0)
    ) {
      return body;
    }
  }
  return undefined;
}

function servingFetch(bodies: ReadonlyMap<string, ItemModel>) {
  const calls: ThreadItemPosition[][] = [];
  const fetch = async (positions: readonly ThreadItemPosition[]): Promise<ThreadHistoryItemsFetchResponse> => {
    calls.push([...positions]);
    const items: ThreadItem[] = [];
    const remaining: ThreadItemPosition[] = [];
    for (const position of positions) {
      const body = bodyAt(bodies, position);
      if (body === undefined) remaining.push(position);
      else items.push(wireOf(body));
    }
    return remaining.length > 0 ? { items, remainingPositions: remaining } : { items };
  };
  return { calls, fetch };
}

function hydrationHydrator(port?: TranscriptCachePort): BodyHydrator {
  return new BodyHydrator({
    client: { threadHistoryItemsFetch: async () => ({ items: [] }) },
    incarnation: "inc-1",
    ref: REF,
    ...(port === undefined ? {} : { port, hubScope: "hub-scope", cacheKey: "cache-key", requestedRefs: [REF] }),
  });
}

function fakeCachePort(overrides: Partial<TranscriptCachePort> = {}): TranscriptCachePort {
  const fence = { clearEpoch: 0, refGenerations: { [REF]: 0 } };
  return {
    kind: "memory",
    readFence: async () => fence,
    getSessionByRef: async () => ({ fence }),
    putOutline: async () => "applied",
    getBodies: async () => new Map(),
    putBodies: async () => "applied",
    deleteSessionsByRefs: async () => {},
    clear: async () => ({ committed: true, epoch: 1 }),
    count: async () => 0,
    subscribeWrites: () => () => {},
    close: () => {},
    ...overrides,
  };
}

function HydrationHarness({
  model,
  rows: suppliedRows,
  hydrator,
  port,
  itemsFetch,
  olderPageKey = null,
  findOlder = () => {},
  cancelFindOlder = () => {},
}: {
  model: ThreadModel;
  rows?: ReturnType<typeof transcriptRowsForProjection>;
  hydrator: BodyHydrator;
  port?: TranscriptCachePort;
  itemsFetch: (positions: readonly ThreadItemPosition[]) => Promise<ThreadHistoryItemsFetchResponse>;
  olderPageKey?: string | null;
  findOlder?: () => void;
  cancelFindOlder?: () => void;
}) {
  const portEl = useRef<HTMLDivElement>(null);
  const list = useRef<VirtualListHandle>({
    scrollToIndex: () => {},
    getScrollElement: () => portEl.current,
    isLayoutCurrent: () => true,
    getVisibleRange: () => null,
  });
  const ownerDocument = useOwnedDocument(portEl);
  const rows = useMemo(
    () => suppliedRows ?? transcriptRowsForProjection(projectThread(model, HYDRATION_CONFIG)),
    [model, suppliedRows],
  );
  const find = useFindInSession({
    ref: REF,
    paneId: "pane_hydration",
    rows,
    config: HYDRATION_CONFIG,
    cwd: model.cwd,
    disclosureScope: "find-hydration-test",
    listRef: list,
    ownerDocument,
    jumpToRow: () => {},
    holdPosition: () => {},
    releaseHold: () => {},
    markGesture: () => {},
    olderPageKey,
    olderLoading: false,
    olderError: null,
    olderPermanent: false,
    findOlder,
    cancelFindOlder,
    ownsKeyboard: () => true,
    itemLoaded: (itemId) => model.turns.some((turn) => turn.items.some((item) => item.id === itemId)),
    transcriptMounted: true,
    hydrator,
    cachePort: port,
    hubScope: "hub-scope",
    cacheKey: "cache-key",
    incarnation: "inc-1",
    itemsFetch,
  });
  return (
    <>
      <button type="button" data-testid="hydra-open" onClick={find.open}>
        open
      </button>
      <button type="button" data-testid="hydra-leave" onClick={find.leaveHistory}>
        leave
      </button>
      <button type="button" data-testid="hydra-close" onClick={find.view?.close}>
        close
      </button>
      {find.view && <FindBar view={find.view} />}
      <div ref={portEl} data-testid="hydra-port" />
    </>
  );
}

function openHydration(): void {
  fireEvent.click(screen.getByTestId("hydra-open"));
}

function hydraType(query: string): void {
  fireEvent.change(field(), { target: { value: query } });
}

function hydraOlder(): void {
  fireEvent.keyDown(field(), { key: "Enter" });
}

function hydraNewer(): void {
  fireEvent.keyDown(field(), { key: "Enter", shiftKey: true });
}

test("Find leaves transcript rows untouched until there is a query", () => {
  const model = hydrationModel([outlineBody("b", "needle", 0, false)]);
  const rows = transcriptRowsForProjection(projectThread(model, HYDRATION_CONFIG));
  const first = rows[0];
  const read = vi.fn(() => first);
  Object.defineProperty(rows, 0, { get: read });
  const hydrator = hydrationHydrator();
  render(<HydrationHarness model={model} rows={rows} hydrator={hydrator} itemsFetch={servingFetch(new Map()).fetch} />);
  expect(read).not.toHaveBeenCalled();
  openHydration();
  expect(read).not.toHaveBeenCalled();
  hydraType("needle");
  expect(read).toHaveBeenCalled();
  expect(state().count).toBe(1);
  hydrator.close();
});

test("typing in an outline transcript reads no body and counts the unread ones as unsearched", async () => {
  const older = outlineBody("b", "a needle preview", 0);
  const newest = outlineBody("c", "needle in the newest", 1, false);
  const bodies = new Map([["b", { ...older, text: "nothing here", bodyOmitted: false } as ItemModel]]);
  const script = servingFetch(bodies);
  const hydrator = hydrationHydrator();
  render(<HydrationHarness model={hydrationModel([older, newest])} hydrator={hydrator} itemsFetch={script.fetch} />);
  openHydration();
  hydraType("needle");
  expect(script.calls).toEqual([]);
  expect(state()).toEqual({ status: "matches", position: 1, count: 2, more: true });

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: false }));
  expect(script.calls).toEqual([[older.position]]);
  // The scanned body was read transiently, not adopted as a resident body.
  expect(hydrator.bodyFor(older)).toBeUndefined();
  hydrator.close();
});

test("a cached body older than the outline row is fetched again instead of counted as searched", async () => {
  const older = { ...outlineBody("b", "a short preview", 0), version: 2 };
  const stale = { ...older, text: "old output only", bodyOmitted: false, version: 1 };
  const current = { ...older, text: "needle in the current output", bodyOmitted: false };
  const port = fakeCachePort({
    getBodies: async () =>
      new Map([["key-b", { transcriptKey: "key-b", version: 1, item: stale, encodedBytes: 10, accessedAt: 0 }]]),
  });
  const script = servingFetch(new Map([["b", current]]));
  const hydrator = hydrationHydrator(port);
  render(
    <HydrationHarness model={hydrationModel([older])} hydrator={hydrator} port={port} itemsFetch={script.fetch} />,
  );
  openHydration();
  hydraType("needle");
  expect(state()).toMatchObject({ status: "unsearched" });

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: false }));
  expect(script.calls).toEqual([[older.position]]);
  hydrator.close();
});

test("a scanned body with no match does not turn a missing argument into a summary hit", async () => {
  const call = {
    ...outlineBody("call", "", 0),
    type: "commandExecution",
    toolName: "shell",
    description: "run echo",
    argumentsJSON: JSON.stringify({ command: "echo hi" }),
  };
  const body = { ...call, bodyOmitted: false, output: "plain output" };
  const script = servingFetch(new Map([["call", body]]));
  const hydrator = hydrationHydrator();
  render(<HydrationHarness model={hydrationModel([call])} hydrator={hydrator} itemsFetch={script.fetch} />);
  openHydration();
  hydraType("ran a command");
  expect(state()).toMatchObject({ status: "unsearched" });

  hydraOlder();
  await waitFor(() => expect(state()).toMatchObject({ status: "none" }));
  expect(script.calls).toEqual([[call.position]]);
  hydrator.close();
});

test("a stripped shell outline does not regenerate a summary hit from a scanned body", async () => {
  const newest = outlineBody("newest", "ran a command here", 2, false);
  const call = { ...outlineBody("call", "", 1), type: "commandExecution", toolName: "shell", description: "run echo" };
  const body = {
    ...call,
    bodyOmitted: false,
    argumentsJSON: JSON.stringify({ command: `echo ${"x".repeat(3000)}` }),
    output: "plain output",
  };
  const script = servingFetch(new Map([["call", body]]));
  const hydrator = hydrationHydrator();
  render(<HydrationHarness model={hydrationModel([call, newest])} hydrator={hydrator} itemsFetch={script.fetch} />);
  openHydration();
  hydraType("ran a command");
  // The argument-free outline paints a regenerated summary, so it counts
  // until a scan reads the real body and records that it holds no match.
  expect(state()).toEqual({ status: "matches", position: 1, count: 2, more: true });

  hydraOlder();
  await waitFor(() => expect(script.calls).toEqual([[call.position]]));
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: false }));
  // The rejected body is not installed as a resident body, not even a marker.
  expect(hydrator.bodyFor(call)).toBeUndefined();
  hydrator.close();
});

test("an older step verifies the only preview hit when its body is the last unread body", async () => {
  useTestDrivenFakeTimers(SETTLE_CLOCK);
  const call = {
    ...outlineBody("call", "", 0),
    type: "commandExecution",
    toolName: "shell",
    description: "run echo",
  };
  const body = {
    ...call,
    bodyOmitted: false,
    argumentsJSON: JSON.stringify({ command: `echo ${"x".repeat(3000)}` }),
    output: "plain output",
  };
  const script = servingFetch(new Map([["call", body]]));
  const hydrator = hydrationHydrator();
  render(<HydrationHarness model={hydrationModel([call])} hydrator={hydrator} itemsFetch={script.fetch} />);
  openHydration();
  hydraType("Ran a command");
  // The argument-free outline paints the regenerated summary, and its body is
  // the only unread body, so Older must stay available to check it.
  expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: true });
  expect(screen.getByTestId("find-older").hasAttribute("disabled")).toBe(false);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(2_000);
  });
  expect(script.calls).toEqual([]);

  hydraOlder();
  await waitFor(() => expect(script.calls).toEqual([[call.position]]));
  // The full body does not hold the words: the preview hit is removed and the
  // search settles with nothing left unread.
  await waitFor(() => expect(state()).toEqual({ status: "none", position: 0, count: 0, more: false }));
  expect(hydrator.bodyFor(call)).toBeUndefined();
  hydrator.close();
});

test("an older step past a selected preview verifies its body and lands on the older match in one press", async () => {
  const known = outlineBody("known", "needle known", 0, false);
  const preview = outlineBody("preview", "needle preview", 1);
  const bodies = new Map([
    ["preview", { ...preview, text: "needle in the full body", bodyOmitted: false } as ItemModel],
  ]);
  const script = servingFetch(bodies);
  const hydrator = hydrationHydrator();
  render(<HydrationHarness model={hydrationModel([known, preview])} hydrator={hydrator} itemsFetch={script.fetch} />);
  openHydration();
  hydraType("needle");
  // Typing lands on the newest hit: the preview, whose body is still unread.
  expect(state()).toEqual({ status: "matches", position: 1, count: 2, more: true });

  hydraOlder();
  // One press verifies the preview's own body and lands on the older known
  // match instead of re-landing on the row the reader is already on.
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 2, more: false }));
  expect(script.calls).toEqual([[preview.position]]);
  // The verified preview stays a hit through its swept body, but only the
  // landed match is adopted as a resident body.
  expect(hydrator.bodyFor(preview)).toBeUndefined();
  hydrator.close();
});

test("an older sweep evaluates one bounded batch and never fetches the rest after a match", async () => {
  const items = Array.from({ length: 70 }, (_, index) => outlineBody(`m${index}`, `preview ${index}`, index));
  const bodies = new Map(items.map((item) => [item.id, { ...item, text: `body ${item.id}`, bodyOmitted: false }]));
  const newestBody = bodies.get("m69");
  if (newestBody === undefined) throw new Error("missing newest body");
  bodies.set("m69", { ...newestBody, text: "needle in the newest body" });
  const script = servingFetch(bodies);
  const hydrator = hydrationHydrator();
  render(<HydrationHarness model={hydrationModel(items)} hydrator={hydrator} itemsFetch={script.fetch} />);
  openHydration();
  hydraType("needle");
  expect(state()).toMatchObject({ status: "unsearched" });

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: true }));
  expect(script.calls).toHaveLength(1);
  expect(script.calls[0]).toHaveLength(64);
  expect(script.calls[0]?.[0]).toEqual(items[69]?.position);
  hydrator.close();
});

test("stepping older reads a body-only match, pins it, and survives a refused cache write", async () => {
  const hidden = outlineBody("a", "preview of a", 0);
  const newest = outlineBody("c", "needle visible", 1, false);
  const bodies = new Map([["a", { ...hidden, text: "a hidden needle in the body", bodyOmitted: false } as ItemModel]]);
  const script = servingFetch(bodies);
  const putBodies = vi.fn(async () => {
    throw new Error("quota exceeded");
  });
  const port = fakeCachePort({ putBodies: putBodies as TranscriptCachePort["putBodies"] });
  const hydrator = hydrationHydrator(port);
  render(
    <HydrationHarness
      model={hydrationModel([hidden, newest])}
      hydrator={hydrator}
      port={port}
      itemsFetch={script.fetch}
    />,
  );
  openHydration();
  hydraType("needle");
  expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: true });

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 2, more: false }));
  expect(script.calls).toEqual([[hidden.position]]);
  expect(hydrator.isPinned("find", "key-a")).toBe(true);
  expect(hydrator.bodyFor(hidden)?.text).toContain("a hidden needle");
  // The refused write changed nothing about the scan or the landing.
  await waitFor(() => expect(putBodies).toHaveBeenCalledTimes(1));

  // Stepping to an inline match releases the body the previous match pinned.
  hydraNewer();
  expect(state()).toEqual({ status: "matches", position: 1, count: 2, more: false });
  expect(hydrator.isPinned("find", "key-a")).toBe(false);

  // Changing the words withdraws Find's claim on the body.
  hydraType("other");
  expect(hydrator.isPinned("find", "key-a")).toBe(false);
  hydrator.close();
});

test("a body the cache already holds is searched without a network read", async () => {
  const hidden = outlineBody("a", "preview of a", 0);
  const newest = outlineBody("c", "needle visible", 1, false);
  const cached = { ...hidden, text: "a cached needle", bodyOmitted: false } as ItemModel;
  const getBodies = vi.fn(
    async () =>
      new Map([["key-a", { transcriptKey: "key-a", version: 1, item: cached, encodedBytes: 1, accessedAt: 0 }]]),
  );
  const port = fakeCachePort({ getBodies: getBodies as TranscriptCachePort["getBodies"] });
  const fetch = vi.fn(async () => {
    throw new Error("the network must not be read");
  });
  const hydrator = hydrationHydrator(port);
  render(
    <HydrationHarness model={hydrationModel([hidden, newest])} hydrator={hydrator} port={port} itemsFetch={fetch} />,
  );
  openHydration();
  hydraType("needle");
  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 2, more: false }));
  expect(getBodies).toHaveBeenCalled();
  expect(fetch).not.toHaveBeenCalled();
  expect(hydrator.isPinned("find", "key-a")).toBe(true);
  hydrator.close();
});

test("a split body read continues in scan order, so the nearer match lands first", async () => {
  const far = outlineBody("y", "preview y", 0);
  const near = outlineBody("x", "preview x", 1);
  const newest = outlineBody("c", "needle visible", 2, false);
  const farBody = { ...far, text: "a needle far", bodyOmitted: false } as ItemModel;
  const nearBody = { ...near, text: "a needle near", bodyOmitted: false } as ItemModel;
  const calls: ThreadItemPosition[][] = [];
  const fetch = async (positions: readonly ThreadItemPosition[]): Promise<ThreadHistoryItemsFetchResponse> => {
    calls.push([...positions]);
    // The nearer candidate is withheld into the continuation, though the
    // farther one is served first.
    if (calls.length === 1)
      return { items: [wireOf(farBody)], remainingPositions: [near.position as ThreadItemPosition] };
    return { items: [wireOf(nearBody)] };
  };
  const hydrator = hydrationHydrator();
  render(<HydrationHarness model={hydrationModel([far, near, newest])} hydrator={hydrator} itemsFetch={fetch} />);
  openHydration();
  hydraType("needle");
  expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: true });

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 3, more: false }));
  expect(calls).toHaveLength(2);
  expect(calls[0]).toEqual([near.position, far.position]);
  expect(hydrator.isPinned("find", "key-x")).toBe(true);
  hydrator.close();
});

test("stepping newer sweeps forward through the loaded outline and never reads older history", async () => {
  const oldest = outlineBody("a", "needle a", 0, false);
  const middle = outlineBody("b", "preview b", 1);
  const newest = outlineBody("c", "nothing c", 2, false);
  const bodies = new Map([["b", { ...middle, text: "needle b", bodyOmitted: false } as ItemModel]]);
  const script = servingFetch(bodies);
  const findOlder = vi.fn();
  const hydrator = hydrationHydrator();
  render(
    <HydrationHarness
      model={hydrationModel([oldest, middle, newest])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
      olderPageKey="page-0"
      findOlder={findOlder}
    />,
  );
  openHydration();
  hydraType("needle");
  expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: true });

  hydraNewer();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 2, more: true }));
  expect(script.calls).toEqual([[middle.position]]);
  expect(findOlder).not.toHaveBeenCalled();
  expect(hydrator.isPinned("find", "key-b")).toBe(true);
  hydrator.close();
});

test("closing Find while a body is still being read cancels the read and pins nothing", async () => {
  const hidden = outlineBody("a", "preview a", 0);
  const newest = outlineBody("c", "needle visible", 1, false);
  let resolveFetch: ((response: ThreadHistoryItemsFetchResponse) => void) | undefined;
  const fetch = vi.fn(
    () =>
      new Promise<ThreadHistoryItemsFetchResponse>((resolve) => {
        resolveFetch = resolve;
      }),
  );
  const hydrator = hydrationHydrator();
  render(<HydrationHarness model={hydrationModel([hidden, newest])} hydrator={hydrator} itemsFetch={fetch} />);
  openHydration();
  hydraType("needle");
  hydraOlder();
  expect(state().status).toBe("searching");

  fireEvent.keyDown(field(), { key: "Escape" });
  expect(screen.queryByTestId("find-bar")).toBeNull();
  await act(async () => {
    resolveFetch?.({ items: [wireOf({ ...hidden, text: "a hidden needle", bodyOmitted: false } as ItemModel)] });
    await Promise.resolve();
    await Promise.resolve();
  });
  expect(hydrator.isPinned("find", "key-a")).toBe(false);
  expect(hydrator.bodyFor(hidden)).toBeUndefined();
  hydrator.close();
});

test("an older outline chunk is read before its bodies are swept, and the new page's body lands", async () => {
  const newest = outlineBody("c", "needle visible", 1, false);
  const olderBody = outlineBody("a", "preview a", 0);
  const bodies = new Map([["a", { ...olderBody, text: "needle on the older page", bodyOmitted: false } as ItemModel]]);
  const script = servingFetch(bodies);
  const findOlder = vi.fn();
  const hydrator = hydrationHydrator();
  const view = render(
    <HydrationHarness
      model={hydrationModel([newest])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
      olderPageKey="page-0"
      findOlder={findOlder}
    />,
  );
  openHydration();
  hydraType("needle");
  expect(state()).toMatchObject({ status: "matches", count: 1 });

  hydraOlder();
  expect(findOlder).toHaveBeenCalledTimes(1);
  expect(state().status).toBe("searching");

  // The older chunk lands: its row is still only a preview until its body is read.
  view.rerender(
    <HydrationHarness
      model={hydrationModel([olderBody, newest])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
      olderPageKey={null}
      findOlder={findOlder}
    />,
  );
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 2, more: false }));
  expect(script.calls).toEqual([[olderBody.position]]);
  expect(findOlder).toHaveBeenCalledTimes(1);
  hydrator.close();
});

test("an older sweep keeps each scanned body's answer instead of re-reading the scan", async () => {
  const first = outlineBody("first", "preview first", 0);
  const second = outlineBody("second", "preview second", 1);
  const bodies = new Map([
    ["first", { ...first, text: "nothing first", bodyOmitted: false } as ItemModel],
    ["second", { ...second, text: "nothing second", bodyOmitted: false } as ItemModel],
  ]);
  const script = servingFetch(bodies);
  const findOlder = vi.fn();
  const hydrator = hydrationHydrator();
  const view = render(
    <HydrationHarness
      model={hydrationModel([second])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
      olderPageKey="page-0"
      findOlder={findOlder}
    />,
  );
  openHydration();
  hydraType("needle");
  expect(state()).toMatchObject({ status: "unsearched", count: 0 });

  hydraOlder();
  await waitFor(() => expect(findOlder).toHaveBeenCalledTimes(1));
  view.rerender(
    <HydrationHarness
      model={hydrationModel([first, second])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
      olderPageKey={null}
      findOlder={findOlder}
    />,
  );
  await waitFor(() => expect(script.calls).toHaveLength(2));
  await waitFor(() => expect(state()).toMatchObject({ status: "none", count: 0 }));
  expect(script.calls[0]).toEqual([second.position]);
  expect(script.calls[1]).toEqual([first.position]);

  // The scan ended without a match. Its answer is retained per item, so a
  // second older step does not read the same bodies again.
  hydraOlder();
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 40));
  });
  expect(script.calls).toHaveLength(2);
  hydrator.close();
});

test("an unanchored older step lands on a new page's inline match before reading an older body", async () => {
  const recent = outlineBody("recent", "nothing yet", 2, false);
  const olderBody = outlineBody("older", "preview older", 0);
  const inline = outlineBody("inline", "needle visible", 1, false);
  const bodies = new Map([
    ["older", { ...olderBody, text: "needle in the older body", bodyOmitted: false } as ItemModel],
  ]);
  const script = servingFetch(bodies);
  const findOlder = vi.fn();
  const hydrator = hydrationHydrator();
  const view = render(
    <HydrationHarness
      model={hydrationModel([recent])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
      olderPageKey="page-0"
      findOlder={findOlder}
    />,
  );
  openHydration();
  hydraType("needle");
  expect(state()).toMatchObject({ status: "unsearched", count: 0 });

  hydraOlder();
  expect(findOlder).toHaveBeenCalledTimes(1);
  // The page lands with an inline match and an older omitted body. The inline
  // match reads first, so the body is never fetched to outrank it.
  view.rerender(
    <HydrationHarness
      model={hydrationModel([olderBody, inline, recent])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
      olderPageKey={null}
      findOlder={findOlder}
    />,
  );
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: true }));
  expect(script.calls).toEqual([]);
  hydrator.close();
});

test("an older step reads only the bodies before the next known hit and lands on it", async () => {
  const five = outlineBody("five", "needle five", 0);
  const ten = outlineBody("ten", "needle ten", 1, false);
  const twelve = outlineBody("twelve", "preview twelve", 2);
  const fifteen = outlineBody("fifteen", "preview fifteen", 3);
  const twenty = outlineBody("twenty", "needle twenty", 4, false);
  const bodies = new Map([
    ["five", { ...five, text: "needle in five", bodyOmitted: false } as ItemModel],
    ["twelve", { ...twelve, text: "nothing twelve", bodyOmitted: false } as ItemModel],
    ["fifteen", { ...fifteen, text: "nothing fifteen", bodyOmitted: false } as ItemModel],
  ]);
  const script = servingFetch(bodies);
  const hydrator = hydrationHydrator();
  render(
    <HydrationHarness
      model={hydrationModel([five, ten, twelve, fifteen, twenty])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
    />,
  );
  openHydration();
  hydraType("needle");
  expect(state()).toEqual({ status: "matches", position: 1, count: 3, more: true });

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 3, more: true }));
  // The known hit at ten bounds the sweep: the body at five is older than it
  // and waits for the next step.
  expect(script.calls).toEqual([[fifteen.position, twelve.position]]);
  hydrator.close();
});

test("a newer step reads only the bodies before the next known newer hit and lands on it", async () => {
  const ten = outlineBody("ten", "needle ten", 0, false);
  const twelve = outlineBody("twelve", "preview twelve", 1);
  const fifteen = outlineBody("fifteen", "preview fifteen", 2);
  const twenty = outlineBody("twenty", "needle twenty", 3, false);
  const twentyFive = outlineBody("twentyFive", "preview twenty five", 4);
  const bodies = new Map([
    ["twelve", { ...twelve, text: "nothing twelve", bodyOmitted: false } as ItemModel],
    ["fifteen", { ...fifteen, text: "nothing fifteen", bodyOmitted: false } as ItemModel],
    ["twentyFive", { ...twentyFive, text: "needle in twenty five", bodyOmitted: false } as ItemModel],
  ]);
  const script = servingFetch(bodies);
  const hydrator = hydrationHydrator();
  render(
    <HydrationHarness
      model={hydrationModel([ten, twelve, fifteen, twenty, twentyFive])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
    />,
  );
  act(() => requestFindInSession(REF, { target: "pane_hydration", query: "needle", itemId: "ten" }));
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 2, more: true }));

  hydraNewer();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 2, more: true }));
  expect(script.calls).toEqual([[twelve.position, fifteen.position]]);
  hydrator.close();
});

test("a newer step onto a swept match adopts the body the sweep already read", async () => {
  const olderBody = outlineBody("older", "needle older", 0, false);
  const near = outlineBody("near", "needle preview near", 1);
  const far = outlineBody("far", "needle preview far", 2);
  const bodies = new Map([
    ["near", { ...near, text: "needle in the near body", bodyOmitted: false } as ItemModel],
    ["far", { ...far, text: "needle in the far body", bodyOmitted: false } as ItemModel],
  ]);
  const script = servingFetch(bodies);
  const hydrator = hydrationHydrator();
  render(
    <HydrationHarness model={hydrationModel([olderBody, near, far])} hydrator={hydrator} itemsFetch={script.fetch} />,
  );
  act(() => requestFindInSession(REF, { target: "pane_hydration", query: "needle", itemId: "older" }));
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 3, count: 3, more: true }));

  hydraNewer();
  // One sweep reads both unread bodies in one batch and lands on the nearer
  // match; the farther body stays held for the search.
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 3, more: false }));
  expect(script.calls).toEqual([[near.position, far.position]]);
  expect(hydrator.isPinned("find", "key-near")).toBe(true);

  hydraNewer();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 3, more: false }));
  // The sweep already read the far body: the step hands it to the transcript
  // instead of leaving the row to load it again.
  expect(hydrator.isPinned("find", "key-near")).toBe(false);
  expect(hydrator.isPinned("find", "key-far")).toBe(true);
  expect(hydrator.bodyFor(far)?.text).toContain("needle in the far body");
  expect(script.calls).toEqual([[near.position, far.position]]);
  hydrator.close();
});

test("a palette handoff for different words cancels the pending sweep", async () => {
  const oldBody = outlineBody("old", "preview of the body", 0);
  const freshOne = outlineBody("freshOne", "fresh one", 1, false);
  const freshTwo = outlineBody("freshTwo", "fresh two", 2, false);
  let resolveFetch: ((response: ThreadHistoryItemsFetchResponse) => void) | undefined;
  const fetch = vi.fn(
    () =>
      new Promise<ThreadHistoryItemsFetchResponse>((resolve) => {
        resolveFetch = resolve;
      }),
  );
  const hydrator = hydrationHydrator();
  render(
    <HydrationHarness model={hydrationModel([oldBody, freshOne, freshTwo])} hydrator={hydrator} itemsFetch={fetch} />,
  );
  openHydration();
  hydraType("old");
  expect(state()).toMatchObject({ status: "unsearched", count: 0 });
  hydraOlder();
  await waitFor(() => expect(state().status).toBe("searching"));

  act(() => requestFindInSession(REF, { target: "pane_hydration", query: "fresh", itemId: "freshTwo" }));
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 2, more: true }));

  // The previous sweep's read answers after the handoff. It must not move the
  // selection the palette named.
  await act(async () => {
    resolveFetch?.({ items: [wireOf({ ...oldBody, text: "old in the body", bodyOmitted: false } as ItemModel)] });
    await Promise.resolve();
    await Promise.resolve();
  });
  expect(state()).toEqual({ status: "matches", position: 1, count: 2, more: true });
  expect(hydrator.bodyFor(oldBody)).toBeUndefined();
  hydrator.close();
});

test("a swept body that still matches reuses the preview hit instead of duplicating it", async () => {
  const ten = outlineBody("ten", "needle ten", 0, false);
  const preview = outlineBody("preview", "needle preview", 1);
  const twenty = outlineBody("twenty", "needle twenty", 2, false);
  const bodies = new Map([
    ["preview", { ...preview, text: "needle in the full body", bodyOmitted: false } as ItemModel],
  ]);
  const script = servingFetch(bodies);
  const hydrator = hydrationHydrator();
  render(
    <HydrationHarness model={hydrationModel([ten, preview, twenty])} hydrator={hydrator} itemsFetch={script.fetch} />,
  );
  openHydration();
  hydraType("needle");
  expect(state()).toEqual({ status: "matches", position: 1, count: 3, more: true });

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 3, more: false }));
  expect(script.calls).toEqual([[preview.position]]);
  hydrator.close();
});

test("a swept preview whose full body no longer matches drops the stale hit and lands on the next match", async () => {
  const ten = outlineBody("ten", "needle ten", 0, false);
  const preview = outlineBody("preview", "needle preview", 1);
  const twenty = outlineBody("twenty", "needle twenty", 2, false);
  const bodies = new Map([
    ["preview", { ...preview, text: "nothing in the full body", bodyOmitted: false } as ItemModel],
  ]);
  const script = servingFetch(bodies);
  const hydrator = hydrationHydrator();
  render(
    <HydrationHarness model={hydrationModel([ten, preview, twenty])} hydrator={hydrator} itemsFetch={script.fetch} />,
  );
  openHydration();
  hydraType("needle");
  expect(state()).toEqual({ status: "matches", position: 1, count: 3, more: true });

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 2, more: false }));
  expect(script.calls).toEqual([[preview.position]]);
  hydrator.close();
});

test("an unreadable body stops the sweep in the incomplete state instead of clearing it", async () => {
  const hidden = outlineBody("a", "preview a", 0);
  const newest = outlineBody("c", "needle visible", 1, false);
  const fetch = vi.fn(async () => ({ items: [] }) as ThreadHistoryItemsFetchResponse);
  const hydrator = hydrationHydrator();
  render(<HydrationHarness model={hydrationModel([hidden, newest])} hydrator={hydrator} itemsFetch={fetch} />);
  openHydration();
  hydraType("needle");
  expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: true });

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "incomplete", position: 1, count: 1, more: true }));
  expect(fetch).toHaveBeenCalledTimes(1);
  hydrator.close();
});

test("a typing landing holds body fetches while an explicit disclosure on another row still hydrates", async () => {
  useTestDrivenFakeTimers(SETTLE_CLOCK);
  const hidden = outlineBody("a", "preview a", 0);
  const landing = outlineBody("c", "needle preview", 1);
  const fetchCalls: ThreadItemPosition[][] = [];
  const hydrator = new BodyHydrator({
    client: {
      threadHistoryItemsFetch: async (params) => {
        fetchCalls.push([...params.positions]);
        return { items: [] };
      },
    },
    incarnation: "inc-1",
    ref: REF,
  });
  const itemsFetch = vi.fn(async () => ({ items: [] }) as ThreadHistoryItemsFetchResponse);
  render(<HydrationHarness model={hydrationModel([hidden, landing])} hydrator={hydrator} itemsFetch={itemsFetch} />);
  openHydration();
  hydraType("needle");

  // The transcript's viewport scan and an auto-opened disclosure for the
  // landed row stay local while the typing landing settles.
  hydrator.requestItems([landing], "visible");
  hydrator.requestItems([landing], "disclosure", true);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(40);
  });
  expect(fetchCalls).toEqual([]);

  // An automatic disclosure on another row also stays local while the hold
  // is armed; the reader's input is what releases it.
  hydrator.requestItems([hidden], "disclosure", true);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(40);
  });
  expect(fetchCalls).toEqual([]);

  // Extending the words past every loaded match is still typing: it must not
  // release the hold and flush the landing's queued reads.
  hydraType("needle beyond anything loaded");
  await act(async () => {
    await vi.advanceTimersByTimeAsync(2_000);
  });
  expect(fetchCalls).toEqual([]);

  fireEvent.pointerDown(screen.getByTestId("hydra-port"));
  hydrator.requestItems([hidden], "disclosure", true);
  // The release runs the reads the hold deferred, including the landing row,
  // so the neighbor hydrates without a remount.
  await waitFor(() =>
    expect(fetchCalls[0]).toEqual(
      expect.arrayContaining([landing.position as ThreadItemPosition, hidden.position as ThreadItemPosition]),
    ),
  );
  hydrator.close();
});

test("an older step with no current match sweeps from the newest known hit instead of landing on it again", async () => {
  const older = outlineBody("a", "preview a", 0);
  const hidden = outlineBody("hidden", "preview hidden", 1);
  const newest = outlineBody("newest", "needle preview", 2, false);
  const bodies = new Map<string, ItemModel>([
    [hidden.id, { ...hidden, text: "needle in the hidden body", bodyOmitted: false }],
    [older.id, { ...older, text: "preview a", bodyOmitted: false }],
  ]);
  const script = servingFetch(bodies);
  render(
    <HydrationHarness
      model={hydrationModel([older, hidden, newest])}
      hydrator={hydrationHydrator()}
      itemsFetch={script.fetch}
    />,
  );
  openHydration();
  hydraType("needle");
  expect(state()).toMatchObject({ status: "matches", count: 1, position: 1 });

  // The reader leaves the live end for history. The loaded newest match is no
  // longer current, so the older step has no match to anchor its scan.
  fireEvent.click(screen.getByTestId("hydra-leave"));
  expect(state()).toMatchObject({ status: "matches", count: 1, position: 0 });
  hydraOlder();

  await waitFor(() => expect(state()).toMatchObject({ status: "matches", count: 2, position: 2 }));
  expect(script.calls).toEqual([[hidden.position, older.position]]);
  hydratorClose();
});

test("an older step sweeps more than one bounded items read instead of asking for more than the hub accepts", async () => {
  const items: ItemModel[] = [];
  const bodies = new Map<string, ItemModel>();
  for (let number = 0; number < 66; number += 1) {
    const item = outlineBody(`f${number}`, `filler ${number}`, number);
    items.push(item);
    bodies.set(item.id, { ...item, text: `filler ${number}`, bodyOmitted: false });
  }
  const newest = outlineBody("newest", "needle preview", 66, false);
  items.push(newest);
  const script = servingFetch(bodies);
  const itemsFetch = vi.fn(async (positions: readonly ThreadItemPosition[]) => {
    if (positions.length > 64) throw new Error("the hub accepts at most 64 positions");
    return script.fetch(positions);
  });
  render(<HydrationHarness model={hydrationModel(items)} hydrator={hydrationHydrator()} itemsFetch={itemsFetch} />);
  openHydration();
  hydraType("needle");
  hydraOlder();

  await waitFor(() => expect(state()).toMatchObject({ status: "matches", count: 1, position: 1 }));
  expect(itemsFetch.mock.calls.map(([positions]) => positions.length)).toEqual([64, 2]);
  hydratorClose();
});

test("a bounded items read that defers positions twice is still re-asked until the body arrives", async () => {
  const match = outlineBody("match", "preview match", 0);
  const near = outlineBody("near", "filler near", 1);
  const far = outlineBody("far", "filler far", 2);
  const newest = outlineBody("newest", "needle preview", 3, false);
  const bodies = new Map<string, ItemModel>([
    [match.id, { ...match, text: "needle deep in the body", bodyOmitted: false }],
    [near.id, { ...near, text: "filler near", bodyOmitted: false }],
    [far.id, { ...far, text: "filler far", bodyOmitted: false }],
  ]);
  const calls: ThreadItemPosition[][] = [];
  const itemsFetch = vi.fn(async (positions: readonly ThreadItemPosition[]) => {
    calls.push([...positions]);
    const first = positions[0] as ThreadItemPosition;
    const body = bodyAt(bodies, first);
    const remaining = positions.slice(1);
    return remaining.length > 0
      ? { items: [wireOf(body as ItemModel)], remainingPositions: remaining }
      : { items: [wireOf(body as ItemModel)] };
  });
  render(
    <HydrationHarness
      model={hydrationModel([match, near, far, newest])}
      hydrator={hydrationHydrator()}
      itemsFetch={itemsFetch}
    />,
  );
  openHydration();
  hydraType("needle");
  hydraOlder();

  await waitFor(() => expect(state()).toMatchObject({ status: "matches", count: 2, position: 2 }));
  expect(calls.map((positions) => positions.length)).toEqual([3, 2, 1]);
  hydratorClose();
});

test("a redacted thought's summaries are swept as a body the view can unfold", async () => {
  const thought: ItemModel = {
    id: "thought",
    turnId: "turn_a",
    type: "reasoning",
    text: "",
    reasoningSummaries: [],
    transcriptKey: "key-thought",
    position: { entry: 0, item: 0 },
    bodyOmitted: true,
    status: "completed",
  };
  const newest = outlineBody("newest", "needle preview", 1, false);
  const bodies = new Map<string, ItemModel>([
    [
      thought.id,
      {
        ...thought,
        text: "a needle in the thought",
        reasoningSummaries: [["a needle in the thought"]],
        bodyOmitted: false,
      },
    ],
  ]);
  const script = servingFetch(bodies);
  // A thought on a failed turn is the collapsed, redacted row whose summaries
  // its disclosure can still show.
  const model: ThreadModel = {
    ...makeTranscriptPreviewModel(),
    ref: REF,
    threadId: "thr_a",
    turns: [{ id: "turn_a", status: "failed", items: [thought, newest] }],
  };
  render(<HydrationHarness model={model} hydrator={hydrationHydrator()} itemsFetch={script.fetch} />);
  openHydration();
  hydraType("needle");
  hydraOlder();

  await waitFor(() => expect(state()).toMatchObject({ status: "matches", count: 2, position: 2 }));
  expect(script.calls).toEqual([[thought.position]]);
  hydratorClose();
});

test("closing Find cancels the older-history demand its sweep is waiting on", async () => {
  const older = outlineBody("a", "preview a", 0);
  const newest = outlineBody("newest", "needle preview", 1, false);
  const bodies = new Map<string, ItemModel>([[older.id, { ...older, text: "no match here", bodyOmitted: false }]]);
  const script = servingFetch(bodies);
  const findOlder = vi.fn();
  const cancelFindOlder = vi.fn();
  render(
    <HydrationHarness
      model={hydrationModel([older, newest])}
      hydrator={hydrationHydrator()}
      itemsFetch={script.fetch}
      olderPageKey="page-0"
      findOlder={findOlder}
      cancelFindOlder={cancelFindOlder}
    />,
  );
  openHydration();
  hydraType("needle");
  hydraOlder();
  await waitFor(() => expect(findOlder).toHaveBeenCalled());
  fireEvent.click(screen.getByTestId("hydra-close"));
  expect(cancelFindOlder).toHaveBeenCalled();
  hydratorClose();
});

test("a swept body that did not land is not searched after Find closes and reopens", async () => {
  const olderMatch = outlineBody("old", "preview old", 0);
  const landed = outlineBody("landed", "preview landed", 1);
  const newer = outlineBody("newer", "preview newer", 2);
  const newest = outlineBody("newest", "needle preview", 3, false);
  const bodies = new Map<string, ItemModel>([
    [olderMatch.id, { ...olderMatch, text: "needle old body", bodyOmitted: false }],
    [landed.id, { ...landed, text: "needle landed body", bodyOmitted: false }],
    [newer.id, { ...newer, text: "no match", bodyOmitted: false }],
  ]);
  const script = servingFetch(bodies);
  render(
    <HydrationHarness
      model={hydrationModel([olderMatch, landed, newer, newest])}
      hydrator={hydrationHydrator()}
      itemsFetch={script.fetch}
    />,
  );
  openHydration();
  hydraType("needle");
  hydraOlder();
  await waitFor(() => expect(state()).toMatchObject({ status: "matches", count: 3, position: 2 }));

  fireEvent.click(screen.getByTestId("hydra-close"));
  openHydration();
  hydraType("needle");
  // The landed body was adopted; the older body the same read swept was not.
  await waitFor(() => expect(state()).toMatchObject({ status: "matches", count: 2, position: 1 }));
  hydratorClose();
});

test("the reader's gesture releases the typing hold so the same row can hydrate", async () => {
  const hidden = outlineBody("a", "preview a", 0);
  const landing = outlineBody("c", "needle preview", 1);
  const fetchCalls: ThreadItemPosition[][] = [];
  const hydrator = new BodyHydrator({
    client: {
      threadHistoryItemsFetch: async (params) => {
        fetchCalls.push([...params.positions]);
        return { items: [] };
      },
    },
    incarnation: "inc-1",
    ref: REF,
  });
  render(
    <HydrationHarness
      model={hydrationModel([hidden, landing])}
      hydrator={hydrator}
      itemsFetch={async () => ({ items: [] })}
    />,
  );
  openHydration();
  hydraType("needle");
  hydrator.requestItems([landing], "visible");
  hydrator.requestItems([landing], "disclosure", true);
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 40));
  });
  expect(fetchCalls).toEqual([]);

  fireEvent.pointerDown(screen.getByTestId("hydra-port"));
  hydrator.requestItems([landing], "disclosure", true);
  await waitFor(() => expect(fetchCalls[0]).toEqual([landing.position as ThreadItemPosition]));
  hydrator.close();
});

test("landing on a swept body without a transcript key releases the previous find pin", async () => {
  const older = { ...outlineBody("older", "preview older", 0), transcriptKey: undefined };
  const newer = outlineBody("newer", "preview newer", 1);
  const newest = outlineBody("newest", "needle preview", 2, false);
  const script = servingFetch(
    new Map([
      ["older", { ...older, text: "needle in older", bodyOmitted: false, transcriptKey: undefined }],
      ["newer", { ...newer, text: "needle in newer", bodyOmitted: false }],
    ]),
  );
  const hydrator = hydrationHydrator();
  const pinSpy = vi.spyOn(hydrator, "pin");
  const unpinSpy = vi.spyOn(hydrator, "unpin");
  render(
    <HydrationHarness model={hydrationModel([older, newer, newest])} hydrator={hydrator} itemsFetch={script.fetch} />,
  );
  openHydration();
  hydraType("needle");
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: true }));

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 3, more: false }));
  expect(pinSpy).toHaveBeenCalledWith("find", newer.transcriptKey);

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 3, count: 3, more: false }));
  expect(unpinSpy).toHaveBeenCalledWith("find", newer.transcriptKey);
  expect(pinSpy).toHaveBeenCalledTimes(1);
  hydrator.close();
});

test("an older step from a false preview lands on the older hit instead of jumping to the newest hit", async () => {
  const older = outlineBody("older", "needle in older", 0, false);
  const falsePreview = outlineBody("preview", "needle preview", 1);
  const newest = outlineBody("newest", "needle in newest", 2, false);
  const script = servingFetch(new Map([["preview", { ...falsePreview, text: "plain body", bodyOmitted: false }]]));
  const hydrator = hydrationHydrator();
  const { rerender } = render(
    <HydrationHarness model={hydrationModel([older, falsePreview])} hydrator={hydrator} itemsFetch={script.fetch} />,
  );
  openHydration();
  hydraType("needle");
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 2, more: true }));

  rerender(
    <HydrationHarness
      model={hydrationModel([older, falsePreview, newest])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
    />,
  );
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 3, more: true }));

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 2, more: false }));
  expect(script.calls).toEqual([[falsePreview.position]]);
  hydrator.close();
});

test("an older step from a false preview with no loaded older hits waits for older history and lands on the older page hit", async () => {
  const olderPageHit = outlineBody("older-page", "needle in older page", 0, false);
  const falsePreview = outlineBody("preview", "needle preview", 1);
  const newest = outlineBody("newest", "needle in newest", 2, false);
  const script = servingFetch(new Map([["preview", { ...falsePreview, text: "plain body", bodyOmitted: false }]]));
  const hydrator = hydrationHydrator();
  const findOlder = vi.fn();
  const { rerender } = render(
    <HydrationHarness
      model={hydrationModel([falsePreview])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
      olderPageKey="page-1"
      findOlder={findOlder}
    />,
  );
  openHydration();
  hydraType("needle");
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: true }));

  rerender(
    <HydrationHarness
      model={hydrationModel([falsePreview, newest])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
      olderPageKey="page-1"
      findOlder={findOlder}
    />,
  );
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 2, more: true }));

  hydraOlder();
  await waitFor(() => expect(script.calls).toEqual([[falsePreview.position]]));
  await waitFor(() => expect(findOlder).toHaveBeenCalled());
  // Even while waiting for the older page, Find must not jump to the newer hit.
  expect(state()).toEqual({ status: "searching", position: 0, count: 1, more: true });

  // Older page arrives: the resumed sweep lands on the older hit (position 2 of 2),
  // not the newest hit (position 1 of 2).
  rerender(
    <HydrationHarness
      model={hydrationModel([olderPageHit, falsePreview, newest])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
      olderPageKey={null}
      findOlder={findOlder}
    />,
  );
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 2, more: false }));
  hydrator.close();
});

test("a newer step from no current match adopts the newest swept body", async () => {
  const newest = outlineBody("newest", "preview newest", 0);
  const middle = outlineBody("middle", "preview middle", 1);
  const top = outlineBody("top", "needle in top", 2, false);
  const newestBody = { ...newest, text: "needle in newest", bodyOmitted: false };
  const middleBody = { ...middle, text: "needle in middle", bodyOmitted: false };
  const script = servingFetch(
    new Map([
      ["newest", newestBody],
      ["middle", middleBody],
    ]),
  );
  const hydrator = hydrationHydrator();
  const pinSpy = vi.spyOn(hydrator, "pin");
  const { rerender } = render(
    <HydrationHarness model={hydrationModel([newest, middle, top])} hydrator={hydrator} itemsFetch={script.fetch} />,
  );
  openHydration();
  hydraType("needle");
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: true }));

  hydraOlder();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 2, count: 3, more: false }));
  expect(hydrator.bodyFor(newest)).toBeUndefined();

  rerender(
    <HydrationHarness
      model={hydrationModel([
        newest,
        outlineBody("middle", "plain text", 1, false),
        outlineBody("top", "plain text", 2, false),
      ])}
      hydrator={hydrator}
      itemsFetch={script.fetch}
    />,
  );
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 0, count: 1, more: false }));
  expect(hydrator.bodyFor(newest)).toBeUndefined();
  pinSpy.mockClear();

  hydraNewer();
  await waitFor(() => expect(state()).toEqual({ status: "matches", position: 1, count: 1, more: false }));
  expect(pinSpy).toHaveBeenCalledWith("find", newest.transcriptKey);
  expect(hydrator.bodyFor(newest)).toMatchObject({ id: "newest", text: "needle in newest", bodyOmitted: false });
  hydrator.close();
});

function hydratorClose(): void {
  fireEvent.click(screen.getByTestId("hydra-close"));
}
